package server

import (
	"bytes"
	"crypto/cipher"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"sirin/server/internal/config"
	"sirin/server/internal/noise"
	"sirin/server/internal/obfs"
	"sirin/server/internal/tun"
)

type keyEntry struct {
	uuid string
	key  []byte
	aead cipher.AEAD
}

type Server struct {
	cfg        *config.Config
	staticPriv []byte
	conn       *net.UDPConn

	tcpListener net.Listener
	tcpAddr     string

	tun        *tun.Device
	tunEnabled bool

	wrapMu         sync.RWMutex        // защита wrapKeys/wrapEntries
	wrapKeys       map[string][]byte   // UUID -> 32-байтный wrapKey
	wrapEntries    []keyEntry          // предвычисленные AEAD-шифры для быстрого Unwrap без CSPRNG
	clientsPath    string              // путь к clients.json
	clientsModTime time.Time           // mtime последней загрузки
	lastExpiryChk  time.Time           // последняя проверка истечения срока even without mtime change
	activeExpires  map[string]time.Time // UUID -> ExpiresAt из clients.json

	mu       sync.RWMutex
	sessions map[string]*Session // key = addr.String()
	byTunIP  map[string]*Session // key = tunIP.String()

	pktSem      chan struct{} // ограничение конкурентных UDP/TUN обработчиков
	tunSem      chan struct{}
	hsRateMu    sync.Mutex
	hsRate      map[string]time.Time // rate-limit новых рукопожатий по IP
	clientIPSeq atomic.Uint32
	stopCh      chan struct{}
	wg          sync.WaitGroup
}

func New(cfg *config.Config, staticPriv []byte) (*Server, error) {
	if len(staticPriv) != 32 {
		return nil, errors.New("staticPriv должен содержать 32 байта")
	}

	clientsPath := cfg.ClientsPath
	if clientsPath == "" {
		clientsPath = "/etc/sirin/clients.json"
	}

	uuids, expMap, modTime, err := loadAllowedClients(clientsPath, cfg.AllowedUUIDs)
	if err != nil {
		log.Printf("[Sirin Server] WARN: clients.json: %v (fallback на toml)", err)
	}

	wrapKeys := make(map[string][]byte, len(uuids))
	wrapEntries := make([]keyEntry, 0, len(uuids))
	for _, uuid := range uuids {
		key, err := obfs.DeriveWrapKey(uuid)
		if err != nil {
			return nil, fmt.Errorf("derive key %s: %w", uuid, err)
		}
		aead, err := chacha20poly1305.New(key)
		if err != nil {
			return nil, fmt.Errorf("aead %s: %w", uuid, err)
		}
		wrapKeys[uuid] = key
		wrapEntries = append(wrapEntries, keyEntry{uuid: uuid, key: key, aead: aead})
	}
	log.Printf("[Sirin Server] Загружено %d ключей (clients.json + toml fallback)", len(wrapKeys))

	s := &Server{
		cfg:            cfg,
		staticPriv:     append([]byte{}, staticPriv...),
		wrapKeys:       wrapKeys,
		wrapEntries:    wrapEntries,
		clientsPath:    clientsPath,
		clientsModTime: modTime,
		lastExpiryChk:  time.Now(),
		activeExpires:  expMap,
		sessions:       make(map[string]*Session),
		byTunIP:        make(map[string]*Session),
		pktSem:         make(chan struct{}, 256),
		tunSem:         make(chan struct{}, 256),
		hsRate:         make(map[string]time.Time),
		stopCh:         make(chan struct{}),
	}
	s.clientIPSeq.Store(1) // чтобы первый клиент получил .2 (10.77.77.2)

	if cfg.TunName != "" {
		dev, err := tun.Open(cfg.TunName, 1280)
		if err != nil {
			return nil, fmt.Errorf("открытие TUN %s: %w", cfg.TunName, err)
		}
		if err := dev.Configure(cfg.TunIP, cfg.TunNetmask); err != nil {
			_ = dev.Close()
			return nil, fmt.Errorf("настройка TUN %s: %w", cfg.TunName, err)
		}
		if err := dev.AddRoute(cfg.ClientSubnet); err != nil {
			_ = dev.Close()
			return nil, fmt.Errorf("добавление маршрута %s через TUN: %w", cfg.ClientSubnet, err)
		}
		s.tun = dev
		s.tunEnabled = true
	}

	return s, nil
}

func (s *Server) TunEnabled() bool {
	return s.tunEnabled
}

func (s *Server) TCPAddr() string {
	return s.tcpAddr
}

func (s *Server) Start() error {
	addr, err := net.ResolveUDPAddr("udp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("ResolveUDPAddr: %w", err)
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return fmt.Errorf("ListenUDP: %w", err)
	}
	s.conn = conn

	log.Printf("[Sirin Server] UDP-сервер слушает на %s", s.cfg.ListenAddr)

	if s.cfg.TCPListenAddr != "" {
		l, err := net.Listen("tcp", s.cfg.TCPListenAddr)
		if err != nil {
			_ = s.conn.Close()
			return fmt.Errorf("ListenTCP: %w", err)
		}
		s.tcpListener = l
		s.tcpAddr = l.Addr().String()
		log.Printf("[Sirin Server] TCP-сервер слушает на %s", s.tcpAddr)

		s.wg.Add(1)
		go s.tcpAcceptLoop()
	}

	s.wg.Add(2)
	go s.readLoop()
	go s.sessionCleanupLoop()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.syncClientsLoop(s.stopCh)
	}()

	if s.tunEnabled {
		s.wg.Add(1)
		go s.tunReadLoop()
	}

	return nil
}

func (s *Server) Stop() {
	select {
	case <-s.stopCh:
		return
	default:
		close(s.stopCh)
	}

	if s.conn != nil {
		_ = s.conn.Close()
	}
	if s.tcpListener != nil {
		_ = s.tcpListener.Close()
	}
	if s.tunEnabled && s.tun != nil {
		_ = s.tun.Close()
	}

	s.mu.Lock()
	for k, sess := range s.sessions {
		delete(s.sessions, k)
		sess.SetState(StateClosed)
		sess.CloseTCP()
	}
	s.byTunIP = make(map[string]*Session)
	s.mu.Unlock()

	s.wg.Wait()
	log.Printf("[Sirin Server] Сервер остановлен")
}

func (s *Server) readLoop() {
	defer s.wg.Done()
	buf := make([]byte, 2048)

	for {
		n, remoteAddr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-s.stopCh:
				return
			default:
				log.Printf("[Sirin Server] Ошибка чтения UDP: %v", err)
				continue
			}
		}

		pkt := make([]byte, n)
		copy(pkt, buf[:n])

		select {
		case s.pktSem <- struct{}{}:
			s.wg.Add(1)
			go func(data []byte, raddr *net.UDPAddr) {
				defer func() {
					<-s.pktSem
					s.wg.Done()
				}()
				s.handlePacket(data, raddr)
			}(pkt, remoteAddr)
		default:
			// Пул перегружен — сбрасываем пакет вместо OOM-бомбы горутин
		}
	}
}

func (s *Server) handlePacket(pkt []byte, addr *net.UDPAddr) {
	addrKey := addr.String()

	s.mu.RLock()
	sess, exists := s.sessions[addrKey]
	s.mu.RUnlock()

	if !exists {
		s.handleNewSession(addr, pkt)
	} else {
		s.handleExistingSession(sess, pkt)
	}
}

// matchHandshakePacket проверяет первый кадр рукопожатия по предвычисленным AEAD-шифрам (без CSPRNG и лишних аллокаций).
func (s *Server) matchHandshakePacket(pkt []byte) (uuid string, key []byte, msg1 []byte) {
	s.wrapMu.RLock()
	entries := s.wrapEntries
	s.wrapMu.RUnlock()

	for _, e := range entries {
		ro := obfs.NewReadOnlyState(e.aead)
		plain, err := ro.Unwrap(pkt)
		if err != nil {
			continue
		}
		if len(plain) == 49 {
			return e.uuid, e.key, plain
		}
	}
	return "", nil, nil
}

func (s *Server) allowHandshakeFrom(ip string) bool {
	now := time.Now()
	s.hsRateMu.Lock()
	defer s.hsRateMu.Unlock()
	if len(s.hsRate) > 8192 {
		for k, ts := range s.hsRate {
			if now.Sub(ts) > time.Minute {
				delete(s.hsRate, k)
			}
		}
	}
	if prev, ok := s.hsRate[ip]; ok && now.Sub(prev) < 50*time.Millisecond {
		return false
	}
	s.hsRate[ip] = now
	return true
}

// handleNewSession перебирает зарегистрированные UUID для распаковки первого пакета.
func (s *Server) handleNewSession(addr *net.UDPAddr, pkt []byte) {
	if !s.allowHandshakeFrom(addr.IP.String()) {
		return
	}
	matchedUUID, matchedKey, msg1Payload := s.matchHandshakePacket(pkt)

	if matchedUUID == "" {
		log.Printf("[Sirin Server] Пакет от %s отброшен: нет подходящего UUID", addr.String())
		return
	}

	log.Printf("[Sirin Server] Обнаружен входящий сеанс от %s (UUID: %s)", addr.String(), matchedUUID)

	// 2. Инициализация Noise Responder
	resp, err := noise.NewResponder(s.staticPriv)
	if err != nil {
		log.Printf("[Sirin Server] Ошибка NewResponder: %v", err)
		return
	}

	// 3. Обработка msg1 клиенту
	p1, err := resp.ReadMsg1(msg1Payload)
	if err != nil {
		log.Printf("[Sirin Server] Сбой проверки msg1: %v", err)
		return
	}
	if len(p1) == 0 || p1[0] != noise.ProtocolVersion {
		log.Printf("[Sirin Server] Неверная версия в msg1: %v", p1)
		return
	}

	// 4. Формирование msg2 (Noise.WriteMsg2)
	msg2, err := resp.WriteMsg2([]byte{})
	if err != nil {
		log.Printf("[Sirin Server] Сбой формирования msg2: %v", err)
		return
	}

	// 5. Инициализация состояний obfs для сессии
	obfsRx, err := obfs.NewState(matchedKey)
	if err != nil {
		return
	}
	obfsTx, err := obfs.NewState(matchedKey)
	if err != nil {
		return
	}

	// 6. Упаковка msg2 в RTP и отправка клиенту
	wireMsg2, err := obfsTx.Wrap(msg2)
	if err != nil {
		log.Printf("[Sirin Server] Сбой упаковки msg2: %v", err)
		return
	}
	if _, err := s.conn.WriteToUDP(wireMsg2, addr); err != nil {
		log.Printf("[Sirin Server] Ошибка отправки msg2: %v", err)
		return
	}

	// 7. Завершение рукопожатия Noise: Split()
	if err := resp.Split(); err != nil {
		log.Printf("[Sirin Server] Ошибка Split: %v", err)
		return
	}

	// 8. Регистрация сессии в состоянии StateHandshakeSent
	sess := &Session{
		addr:       addr,
		clientUUID: matchedUUID,
		wrapKey:    matchedKey,
		obfsRx:     obfsRx,
		obfsTx:     obfsTx,
		noise:      resp,
		state:      StateHandshakeSent,
		lastSeen:   time.Now(),
	}

	s.mu.Lock()
	s.sessions[addr.String()] = sess
	s.mu.Unlock()

	log.Printf("[Sirin Server] Msg2 отправлен клиенту %s, ожидаю AUTH", addr.String())
}

// handleExistingSession обрабатывает пакеты в рамках уже опознанной сессии.
func (s *Server) handleExistingSession(sess *Session, pkt []byte) {
	sess.Touch()

	// 1. Распаковка RTP/ChaCha20-Poly1305
	sess.mu.Lock()
	rx := sess.obfsRx
	sess.mu.Unlock()
	plain, err := rx.Unwrap(pkt)
	if err != nil || len(plain) == 0 {
		return
	}

	st := sess.State()

	switch st {
	case StateHandshakeSent:
		sess.mu.Lock()
		if sess.state != StateHandshakeSent {
			sess.mu.Unlock()
			return
		}
		// Ожидается сообщение AUTH, зашифрованное через Noise
		decrypted, err := sess.noise.DecryptAuth(plain)
		if err != nil {
			sess.mu.Unlock()
			log.Printf("[Sirin Server] Ошибка DecryptAuth от %s: %v", sess.addr.String(), err)
			return
		}

		authStr := string(decrypted)
		parts := strings.Split(authStr, "|")
		// Ожидаемый формат: AUTH|<uuid>|<device>|<caps>
		if len(parts) < 2 || parts[0] != "AUTH" {
			sess.mu.Unlock()
			log.Printf("[Sirin Server] Некорректный синтаксис AUTH от %s: %q", sess.addr.String(), authStr)
			return
		}

		// 1) Снятие блокировок в строгом порядке: сначала читаем нужное из sess, затем отпускаем sess.mu,
		// и только потом берём s.mu (предотвращаем AB-BA deadlock с sessionCleanupLoop/syncClientsOnce).
		clientUUID := parts[1]
		if clientUUID != sess.clientUUID {
			sess.mu.Unlock()
			log.Printf("[Sirin Server] Несовпадение UUID в AUTH (%s != %s)", clientUUID, sess.clientUUID)
			return
		}
		sess.mu.Unlock()

		s.mu.Lock()
		tunIP, err := s.allocateTunIPLocked(sess)
		s.mu.Unlock()
		if err != nil {
			log.Printf("[Sirin Server] Не удалось выделить туннельный IP для %s: %v", sess.addr.String(), err)
			return
		}

		sess.mu.Lock()
		if sess.state == StateClosed {
			sess.mu.Unlock()
			s.mu.Lock()
			if s.byTunIP[tunIP.String()] == sess {
				delete(s.byTunIP, tunIP.String())
			}
			s.mu.Unlock()
			return
		}
		sess.tunIP = tunIP
		sess.state = StateAuthenticated

		caps := ""
		if len(parts) >= 4 {
			caps = parts[3]
		}
		wantFS := strings.Contains(caps, "fs")

		// Формирование ответа: OK|<tunIP>|<gatewayIP>|<netmaskHex>|echo[,fs]
		respCaps := "echo"
		if wantFS {
			respCaps = "echo,fs"
		}
		okResp := fmt.Sprintf("OK|%s|%s|ffffff00|%s", tunIP.String(), s.cfg.TunIP, respCaps)
		encResp, err := sess.noise.EncryptResponse([]byte(okResp))
		sess.mu.Unlock()
		if err != nil {
			log.Printf("[Sirin Server] Ошибка шифрования ответа OK: %v", err)
			return
		}

		wireResp, err := sess.obfsTx.Wrap(encResp)
		if err != nil {
			log.Printf("[Sirin Server] Ошибка упаковки ответа OK: %v", err)
			return
		}

		if _, err := s.conn.WriteToUDP(wireResp, sess.addr); err != nil {
			log.Printf("[Sirin Server] Ошибка отправки OK: %v", err)
			return
		}

		// Если клиент поддерживает Forward Secrecy (fs), переключаем data-plane на ключи Noise NK Split()
		if wantFS {
			if c2s, s2c, ok := sess.noise.TransportKeys(); ok {
				rxKey, txKey := obfs.DeriveFSKeys(c2s, s2c)
				if newRx, rErr := obfs.NewState(rxKey); rErr == nil {
					if newTx, tErr := obfs.NewState(txKey); tErr == nil {
						sess.mu.Lock()
						sess.obfsRx = newRx
						sess.obfsTx = newTx
						sess.mu.Unlock()
					}
				}
			}
		}

		log.Printf("[Sirin Server] Клиент %s успешно авторизован! Выделен IP %s (fs=%v)", sess.addr.String(), tunIP.String(), wantFS)

	case StateAuthenticated:
		// Трафик после авторизации: keepalive (< 20 байт) либо сырой IP-пакет
		if len(plain) < 20 {
			// Keepalive метка: отвечаем зеркальным эхо клиенту
			sess.mu.Lock()
			tx := sess.obfsTx
			sess.mu.Unlock()
			echoWire, err := tx.Wrap(plain)
			if err == nil {
				_, _ = s.conn.WriteToUDP(echoWire, sess.addr)
			}
			return
		}

		// Разбор IP пакета + защита от подмены source IP (IP Spoofing)
		version := plain[0] >> 4
		if version == 4 {
			if len(plain) >= 20 {
				expectedIP := sess.TunIP().To4()
				if expectedIP == nil || !bytes.Equal(plain[12:16], expectedIP) {
					return
				}
				if s.tunEnabled {
					if _, err := s.tun.Write(plain); err != nil {
						log.Printf("[Sirin Server] tun write from %s: %v", sess.addr.String(), err)
					}
				} else {
					dstIP := net.IPv4(plain[16], plain[17], plain[18], plain[19]).String()
					log.Printf("[Sirin Server] IPv4 from %s: %d bytes dst=%s (no TUN)",
						sess.addr.String(), len(plain), dstIP)
				}
			}
		} else if version == 6 {
			// IPv6 сбрасывается (как и в клиенте)
			return
		}
	}
}

func (s *Server) tunReadLoop() {
	defer s.wg.Done()
	buf := make([]byte, 2048)

	for {
		select {
		case <-s.stopCh:
			return
		default:
		}

		n, err := s.tun.Read(buf)
		if err != nil {
			select {
			case <-s.stopCh:
				return
			default:
			}
			log.Printf("[Sirin Server] tun read: %v", err)
			continue
		}

		if n < 20 {
			continue // IPv4 минимум 20 байт
		}

		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		select {
		case s.tunSem <- struct{}{}:
			s.wg.Add(1)
			go func(data []byte) {
				defer func() {
					<-s.tunSem
					s.wg.Done()
				}()
				s.handleTunPacket(data)
			}(pkt)
		default:
		}
	}
}

func (s *Server) handleTunPacket(pkt []byte) {
	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return
	}
	dstIP := net.IPv4(pkt[16], pkt[17], pkt[18], pkt[19]).String()

	s.mu.RLock()
	sess := s.byTunIP[dstIP]
	s.mu.RUnlock()

	if sess == nil {
		// Нет сессии — отбрасываем
		return
	}

	sess.mu.Lock()
	tx := sess.obfsTx
	sess.mu.Unlock()
	wire, err := tx.Wrap(pkt)
	if err != nil {
		log.Printf("[Sirin Server] Ошибка obfsTx.Wrap для туннельного пакета клиенту %s: %v", sess.RemoteAddr(), err)
		return
	}

	if sess.streamLink != nil {
		if err := sess.streamLink.WriteFrame(wire); err != nil {
			log.Printf("[Sirin Server] Ошибка отправки туннельного пакета по TCP клиенту %s: %v", sess.RemoteAddr(), err)
		}
	} else if s.conn != nil && sess.addr != nil {
		if _, err := s.conn.WriteToUDP(wire, sess.addr); err != nil {
			log.Printf("[Sirin Server] Ошибка отправки туннельного пакета клиенту %s: %v", sess.addr.String(), err)
		}
	}
}

func (s *Server) tcpAcceptLoop() {
	defer s.wg.Done()

	for {
		conn, err := s.tcpListener.Accept()
		if err != nil {
			select {
			case <-s.stopCh:
				return
			default:
				log.Printf("[Sirin Server] Ошибка Accept TCP: %v", err)
				continue
			}
		}

		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.handleTCPConn(c)
		}(conn)
	}
}

func (s *Server) handleTCPConn(conn net.Conn) {
	defer conn.Close()

	remoteAddr := conn.RemoteAddr().String()

	// 1. Проверить, что соединение от 127.0.0.1 (от Xray)
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil || host != "127.0.0.1" {
		log.Printf("[Sirin Server] TCP from non-local %s — drop", remoteAddr)
		return
	}

	link := NewStreamLink(conn)

	// 2. Читаем первый кадр: msg1 (со строгим сроком ожидания)
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	pkt, err := link.ReadFrame()
	if err != nil {
		log.Printf("[Sirin Server] Ошибка чтения первого TCP-кадра от %s: %v", remoteAddr, err)
		return
	}

	// 3. Подбор UUID для первого кадра
	matchedUUID, matchedKey, msg1Payload := s.matchHandshakePacket(pkt)

	if matchedUUID == "" {
		log.Printf("[Sirin Server] TCP-пакет от %s отброшен: нет подходящего UUID", remoteAddr)
		return
	}

	log.Printf("[Sirin Server] Обнаружен входящий TCP-сеанс от %s (UUID: %s)", remoteAddr, matchedUUID)

	// 4. Инициализация Noise Responder
	resp, err := noise.NewResponder(s.staticPriv)
	if err != nil {
		log.Printf("[Sirin Server] Ошибка NewResponder: %v", err)
		return
	}

	// 5. Обработка msg1
	p1, err := resp.ReadMsg1(msg1Payload)
	if err != nil {
		log.Printf("[Sirin Server] Сбой проверки msg1: %v", err)
		return
	}
	if len(p1) == 0 || p1[0] != noise.ProtocolVersion {
		log.Printf("[Sirin Server] Неверная версия в msg1: %v", p1)
		return
	}

	// 6. Формирование msg2
	msg2, err := resp.WriteMsg2([]byte{})
	if err != nil {
		log.Printf("[Sirin Server] Сбой формирования msg2: %v", err)
		return
	}

	// 7. Инициализация obfs состояний
	obfsRx, err := obfs.NewState(matchedKey)
	if err != nil {
		return
	}
	obfsTx, err := obfs.NewState(matchedKey)
	if err != nil {
		return
	}

	// 8. Упаковка msg2 и отправка клиенту в streamlink кадре
	wireMsg2, err := obfsTx.Wrap(msg2)
	if err != nil {
		log.Printf("[Sirin Server] Сбой упаковки msg2: %v", err)
		return
	}
	if err := link.WriteFrame(wireMsg2); err != nil {
		log.Printf("[Sirin Server] Ошибка отправки msg2 по TCP: %v", err)
		return
	}

	// 9. Завершение рукопожатия Noise
	if err := resp.Split(); err != nil {
		log.Printf("[Sirin Server] Ошибка Split: %v", err)
		return
	}

	// 10. Создание сессии
	sess := &Session{
		tcpConn:    conn,
		streamLink: link,
		remoteStr:  remoteAddr,
		clientUUID: matchedUUID,
		wrapKey:    matchedKey,
		obfsRx:     obfsRx,
		obfsTx:     obfsTx,
		noise:      resp,
		state:      StateHandshakeSent,
		lastSeen:   time.Now(),
	}

	s.mu.Lock()
	s.sessions[remoteAddr] = sess
	s.mu.Unlock()

	defer func() {
		ipToDel := sess.TunIP()
		s.mu.Lock()
		delete(s.sessions, remoteAddr)
		if ipToDel != nil {
			ipKey := ipToDel.String()
			if s.byTunIP[ipKey] == sess {
				delete(s.byTunIP, ipKey)
			}
		}
		s.mu.Unlock()
		sess.SetState(StateClosed)
		log.Printf("[Sirin Server] TCP-сессия %s завершена", remoteAddr)
	}()

	log.Printf("[Sirin Server] Msg2 отправлен TCP-клиенту %s, ожидаю AUTH", remoteAddr)

	// 11. Цикл чтения последующих кадров (AUTH, keepalive, IPv4)
	sessionTTL := time.Duration(s.cfg.SessionTTL) * time.Second
	if sessionTTL <= 0 {
		sessionTTL = 120 * time.Second
	}
	for {
		if sess.State() == StateHandshakeSent {
			_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		} else {
			_ = conn.SetReadDeadline(time.Now().Add(sessionTTL))
		}
		frame, err := link.ReadFrame()
		if err != nil {
			select {
			case <-s.stopCh:
				return
			default:
				return
			}
		}

		sess.Touch()

		sess.mu.Lock()
		rx := sess.obfsRx
		sess.mu.Unlock()
		plain, err := rx.Unwrap(frame)
		if err != nil || len(plain) == 0 {
			continue
		}

		st := sess.State()
		switch st {
		case StateHandshakeSent:
			sess.mu.Lock()
			decrypted, err := sess.noise.DecryptAuth(plain)
			if err != nil {
				sess.mu.Unlock()
				log.Printf("[Sirin Server] Ошибка DecryptAuth от %s: %v", remoteAddr, err)
				return
			}

			authStr := string(decrypted)
			parts := strings.Split(authStr, "|")
			if len(parts) < 2 || parts[0] != "AUTH" {
				sess.mu.Unlock()
				log.Printf("[Sirin Server] Некорректный синтаксис AUTH от %s: %q", remoteAddr, authStr)
				return
			}

			clientUUID := parts[1]
			if clientUUID != sess.clientUUID {
				sess.mu.Unlock()
				log.Printf("[Sirin Server] Несовпадение UUID в AUTH (%s != %s)", clientUUID, sess.clientUUID)
				return
			}
			sess.mu.Unlock()

			s.mu.Lock()
			tunIP, err := s.allocateTunIPLocked(sess)
			s.mu.Unlock()
			if err != nil {
				log.Printf("[Sirin Server] Не удалось выделить туннельный IP для %s: %v", remoteAddr, err)
				return
			}

			sess.mu.Lock()
			if sess.state == StateClosed {
				sess.mu.Unlock()
				s.mu.Lock()
				if s.byTunIP[tunIP.String()] == sess {
					delete(s.byTunIP, tunIP.String())
				}
				s.mu.Unlock()
				return
			}
			sess.tunIP = tunIP
			sess.state = StateAuthenticated

			caps := ""
			if len(parts) >= 4 {
				caps = parts[3]
			}
			wantFS := strings.Contains(caps, "fs")
			respCaps := "echo"
			if wantFS {
				respCaps = "echo,fs"
			}

			okResp := fmt.Sprintf("OK|%s|%s|ffffff00|%s", tunIP.String(), s.cfg.TunIP, respCaps)
			encResp, err := sess.noise.EncryptResponse([]byte(okResp))
			sess.mu.Unlock()
			if err != nil {
				log.Printf("[Sirin Server] Ошибка шифрования ответа OK: %v", err)
				return
			}

			wireResp, err := sess.obfsTx.Wrap(encResp)
			if err != nil {
				log.Printf("[Sirin Server] Ошибка упаковки ответа OK: %v", err)
				return
			}

			if err := link.WriteFrame(wireResp); err != nil {
				log.Printf("[Sirin Server] Ошибка отправки OK по TCP: %v", err)
				return
			}

			if wantFS {
				if c2s, s2c, ok := sess.noise.TransportKeys(); ok {
					rxKey, txKey := obfs.DeriveFSKeys(c2s, s2c)
					if newRx, rErr := obfs.NewState(rxKey); rErr == nil {
						if newTx, tErr := obfs.NewState(txKey); tErr == nil {
							sess.mu.Lock()
							sess.obfsRx = newRx
							sess.obfsTx = newTx
							sess.mu.Unlock()
						}
					}
				}
			}

			log.Printf("[Sirin Server] TCP-клиент %s успешно авторизован! Выделен IP %s (fs=%v)", remoteAddr, tunIP.String(), wantFS)

		case StateAuthenticated:
			if len(plain) < 20 {
				// Keepalive метка: отвечаем зеркальным эхо клиенту
				sess.mu.Lock()
				tx := sess.obfsTx
				sess.mu.Unlock()
				echoWire, err := tx.Wrap(plain)
				if err == nil {
					_ = link.WriteFrame(echoWire)
				}
				continue
			}

			// Разбор IP пакета + защита от подмены source IP
			version := plain[0] >> 4
			if version == 4 && len(plain) >= 20 {
				expectedIP := sess.TunIP().To4()
				if expectedIP == nil || !bytes.Equal(plain[12:16], expectedIP) {
					continue
				}
				if s.tunEnabled {
					if _, err := s.tun.Write(plain); err != nil {
						log.Printf("[Sirin Server] tun write from %s: %v", remoteAddr, err)
					}
				} else {
					dstIP := net.IPv4(plain[16], plain[17], plain[18], plain[19]).String()
					log.Printf("[Sirin Server] IPv4 from %s: %d bytes dst=%s (no TUN)",
						remoteAddr, len(plain), dstIP)
				}
			}
		}
	}
}

func (s *Server) sessionCleanupLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			ttl := time.Duration(s.cfg.SessionTTL) * time.Second
			now := time.Now()

			// Сначала собираем просроченные сессии под s.mu без вложенного вызова sess.mu,
			// затем закрываем их (соблюдаем строгую иерархию блокировок).
			s.mu.RLock()
			allSessions := make([]struct {
				key  string
				sess *Session
			}, 0, len(s.sessions))
			for k, sess := range s.sessions {
				allSessions = append(allSessions, struct {
					key  string
					sess *Session
				}{key: k, sess: sess})
			}
			s.mu.RUnlock()

			var stale []struct {
				key   string
				sess  *Session
				tunIP net.IP
			}
			for _, item := range allSessions {
				if now.Sub(item.sess.LastSeen()) > ttl {
					stale = append(stale, struct {
						key   string
						sess  *Session
						tunIP net.IP
					}{key: item.key, sess: item.sess, tunIP: item.sess.TunIP()})
				}
			}

			if len(stale) > 0 {
				s.mu.Lock()
				for _, item := range stale {
					if cur, exists := s.sessions[item.key]; exists && cur == item.sess {
						delete(s.sessions, item.key)
						if item.tunIP != nil {
							ipKey := item.tunIP.String()
							if s.byTunIP[ipKey] == item.sess {
								delete(s.byTunIP, ipKey)
							}
						}
					}
				}
				s.mu.Unlock()
				for _, item := range stale {
					item.sess.SetState(StateClosed)
					item.sess.CloseTCP()
					log.Printf("[Sirin Server] Сессия %s закрыта по таймауту неактивности", item.key)
				}
			}
		}
	}
}

// allocateTunIPLocked выделяет свободный туннельный IP из диапазона .2..254
// (исключая адрес сети .0, шлюз .1 и broadcast .255), ограничивая пул на одного клиента (макс 16 активных сессий на UUID).
// Требует удержания s.mu.
func (s *Server) allocateTunIPLocked(sess *Session) (net.IP, error) {
	// Защита от исчерпания пула 253 IP-адресов одним скомпрометированным/заспамленным UUID
	const maxSessionsPerUUID = 16
	if sess.clientUUID != "" {
		var count int
		for _, other := range s.sessions {
			if other != sess && other.clientUUID == sess.clientUUID {
				count++
			}
		}
		if count >= maxSessionsPerUUID {
			return nil, fmt.Errorf("превышен лимит одновременных сессий (%d) для UUID", maxSessionsPerUUID)
		}
	}

	baseIP := net.ParseIP(s.cfg.TunIP).To4()
	if baseIP == nil {
		baseIP = net.IPv4(10, 77, 77, 1).To4()
	}
	for i := 0; i < 253; i++ {
		seq := s.clientIPSeq.Add(1)
		hostOctet := byte((seq-2)%253 + 2)
		candidate := net.IPv4(baseIP[0], baseIP[1], baseIP[2], hostOctet)
		key := candidate.String()
		if existing, busy := s.byTunIP[key]; !busy || existing == nil {
			s.byTunIP[key] = sess
			return candidate, nil
		}
	}
	return nil, fmt.Errorf("пул туннельных IP (%d.%d.%d.2..254) исчерпан", baseIP[0], baseIP[1], baseIP[2])
}
