package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"sirin/engine/zapret"
)

// DefaultAntiDPIPort — стандартный локальный порт transparent proxy для Anti-DPI.
const (
	DefaultAntiDPIPort        = 56100
	DefaultAntiDPIDNSPort     = 56256
	DefaultWanProbeTimeoutMs  = 500
	ExactHostBlockedTTL       = 60 * time.Minute
	WildcardBlockedTTL        = 20 * time.Minute
	WildcardFailThreshold     = 2
	antiDPISetTimeout         = 5 * time.Minute
	antiDPIMaxConcurrency     = 256
	antiDPICacheSweepInterval = 5 * time.Minute
)

// DefaultBaseDomains — список базовых доменных зон сервисов для wildcard кэширования блокировок ТСПУ.
var DefaultBaseDomains = zapret.DefaultBaseDomains

// AntiDPIConfig определяет параметры прямого обхода DPI (ТСПУ) по технологиям Zapret 2 без прогона через VPN.
type AntiDPIConfig struct {
	Enabled           bool     `toml:"enabled"`
	Port              int      `toml:"port"`                 // локальный порт слушателя (по умолчанию 56100)
	SplitPos          int      `toml:"split_pos"`            // позиция разбиения: 1, 2 или 0 (split по SNI)
	QUICReject        bool     `toml:"quic_reject"`          // блокировать QUIC (UDP 443), принуждая браузер к TCP 443 HTTP/2
	YouTube           bool     `toml:"youtube"`              // включить для YouTube / GoogleVideo
	Instagram         *bool    `toml:"instagram,omitempty"`  // включить для Instagram / Meta / X (по умолчанию true)
	Discord           bool     `toml:"discord"`              // включить для Discord (веб, шлюз, CDN)
	WanProbeTimeoutMs int      `toml:"wan_probe_timeout_ms"` // таймаут ожидания первого ответа WAN (по умолчанию 500 мс)
	CustomDomains     []string `toml:"custom_domains"`       // пользовательские домены
}

func DefaultAntiDPIConfig() AntiDPIConfig {
	igTrue := true
	return AntiDPIConfig{
		Enabled:           true,
		Port:              DefaultAntiDPIPort,
		SplitPos:          2,
		QUICReject:        true,
		YouTube:           true,
		Instagram:         &igTrue,
		Discord:           true,
		WanProbeTimeoutMs: DefaultWanProbeTimeoutMs,
	}
}

// IsInstagramEnabled возвращает true, если обход для Instagram / Meta / X активен (по умолчанию true).
func (c *AntiDPIConfig) IsInstagramEnabled() bool {
	if c.Instagram == nil {
		return true
	}
	return *c.Instagram
}

// GetTargetDomains возвращает итоговый список доменов для прямого Anti-DPI (Zapret 2).
func (c *AntiDPIConfig) GetTargetDomains() []string {
	return zapret.DefaultTargetDomains(c.YouTube, c.IsInstagramEnabled(), c.Discord, c.CustomDomains)
}

// ExtractSNI парсит ClientHello и извлекает Server Name Indication (SNI) и его смещение в байтовом потоке.
func ExtractSNI(data []byte) (string, int) {
	if len(data) < 43 {
		return "", -1
	}
	// Проверка TLS Handshake Record
	if data[0] != 0x16 {
		return "", -1
	}
	// Проверка типа ClientHello
	if data[5] != 0x01 {
		return "", -1
	}

	pos := 43
	if pos >= len(data) {
		return "", -1
	}
	// Session ID
	sessionIDLen := int(data[pos])
	pos += 1 + sessionIDLen

	if pos+2 > len(data) {
		return "", -1
	}
	// Cipher Suites
	cipherLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2 + cipherLen

	if pos+1 > len(data) {
		return "", -1
	}
	// Compression Methods
	compLen := int(data[pos])
	pos += 1 + compLen

	if pos+2 > len(data) {
		return "", -1
	}
	// Extensions
	extTotalLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2
	end := pos + extTotalLen
	if end > len(data) {
		end = len(data)
	}

	for pos+4 <= end {
		extType := binary.BigEndian.Uint16(data[pos : pos+2])
		extLen := int(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		pos += 4

		if extType == 0x0000 { // server_name extension
			if pos+2 > end {
				return "", -1
			}
			listLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			subPos := pos + 2
			subEnd := subPos + listLen
			if subEnd > end {
				subEnd = end
			}

			for subPos+3 <= subEnd {
				nameType := data[subPos]
				nameLen := int(binary.BigEndian.Uint16(data[subPos+1 : subPos+3]))
				subPos += 3
				if nameType == 0 { // host_name
					if subPos+nameLen <= subEnd {
						sni := string(data[subPos : subPos+nameLen])
						return sni, subPos
					}
				}
				subPos += nameLen
			}
		}
		pos += extLen
	}

	return "", -1
}

// FragmentAndSend отправляет данные в удалённое соединение фрагментами,
// разбивая TLS ClientHello для обхода анализатора пакетов ТСПУ.
func FragmentAndSend(dst net.Conn, data []byte, splitPos int, sniOffset int) error {
	if tcpConn, ok := dst.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}

	cut := splitPos
	if cut <= 0 {
		if sniOffset > 0 && sniOffset < len(data) {
			cut = sniOffset + 1
		} else {
			cut = 2
		}
	}
	if cut >= len(data) {
		cut = len(data) / 2
	}
	if cut <= 0 {
		cut = 1
	}

	// 1-й фрагмент
	if _, err := dst.Write(data[:cut]); err != nil {
		return fmt.Errorf("write frag1: %w", err)
	}

	// TCP_NODELAY (SetNoDelay выше) обеспечивает немедленную отправку первого сегмента,
	// поэтому дополнительная задержка не нужна — ядро само разобьёт на два TCP-пакета.

	// 2-й фрагмент
	if _, err := dst.Write(data[cut:]); err != nil {
		return fmt.Errorf("write frag2: %w", err)
	}

	return nil
}

// SplitTLSRecordAndSend разбивает один TLS ClientHello Record на две валидные TLS-записи
// прямо посередине поля SNI (аналог tlsrec + split2 в zapret/byedpi) и отправляет их
// отдельными TCP-сегментами. Это скрывает доменное имя от анализатора ТСПУ.
func SplitTLSRecordAndSend(dst net.Conn, data []byte, splitPos int, sni string, sniOffset int) error {
	if tcpConn, ok := dst.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}

	if len(data) >= 5 && data[0] == 0x16 {
		recLen := int(binary.BigEndian.Uint16(data[3:5]))
		if 5+recLen <= len(data) {
			cutInData := 0
			if sniOffset > 5 && len(sni) > 2 && sniOffset+len(sni)/2 < 5+recLen {
				cutInData = sniOffset + len(sni)/2
			} else if splitPos > 0 && 5+splitPos < 5+recLen {
				cutInData = 5 + splitPos
			}
			if cutInData > 5 && cutInData < 5+recLen {
				part1 := data[5:cutInData]
				part2 := data[cutInData : 5+recLen]
				tail := data[5+recLen:]

				rec1 := make([]byte, 5+len(part1))
				rec1[0] = 0x16
				rec1[1] = data[1]
				rec1[2] = data[2]
				binary.BigEndian.PutUint16(rec1[3:5], uint16(len(part1)))
				copy(rec1[5:], part1)

				rec2 := make([]byte, 5+len(part2)+len(tail))
				rec2[0] = 0x16
				rec2[1] = data[1]
				rec2[2] = data[2]
				binary.BigEndian.PutUint16(rec2[3:5], uint16(len(part2)))
				copy(rec2[5:], part2)
				if len(tail) > 0 {
					copy(rec2[5+len(part2):], tail)
				}

				if len(rec1) > 2 {
					if _, err := dst.Write(rec1[:2]); err != nil {
						return err
					}
					time.Sleep(1 * time.Millisecond)
					if _, err := dst.Write(rec1[2:]); err != nil {
						return err
					}
				} else {
					if _, err := dst.Write(rec1); err != nil {
						return err
					}
				}
				time.Sleep(2 * time.Millisecond)
				_, err := dst.Write(rec2)
				return err
			}
		}
	}

	return FragmentAndSend(dst, data, splitPos, sniOffset)
}

// AntiDPIStats — реальные счётчики работы Zapret 2 (Anti-DPI) на роутере.
type AntiDPIStats struct {
	DirectConns    int64
	DirectBytes    int64
	FallbackConns  int64
	ThrottledConns int64
}

// AntiDPIServer — прозрачный прокси для прямого обхода ТСПУ для выбранных сервисов.
type AntiDPIServer struct {
	cfg                AntiDPIConfig
	mu                 sync.Mutex
	listener           net.Listener
	cancel             context.CancelFunc
	stopped            atomic.Bool
	wg                 sync.WaitGroup
	connSem            chan struct{}
	wanDialer          *net.Dialer
	vpnDialer          *net.Dialer
	bufferPool         sync.Pool
	vpnFallbackCache   sync.Map // ключ: sni или IP или "*.basedomain" (string) -> значение: time.Time (время истечения кэша)
	wildcardFails      sync.Map // ключ: baseDomain (string) -> значение: *failCounter
	promotedIPs        sync.Map // ключ: IP (string) -> значение: time.Time
	promotedDomains    sync.Map // ключ: domain (string) -> значение: time.Time (истечение WildcardBlockedTTL)
	dnsmasqMu          sync.Mutex
	statDirectConns    atomic.Int64
	statDirectBytes    atomic.Int64
	statFallbackConns  atomic.Int64
	statThrottledConns atomic.Int64
}

func (s *AntiDPIServer) SnapshotStats() AntiDPIStats {
	if s == nil {
		return AntiDPIStats{}
	}
	return AntiDPIStats{
		DirectConns:    s.statDirectConns.Load(),
		DirectBytes:    s.statDirectBytes.Load(),
		FallbackConns:  s.statFallbackConns.Load(),
		ThrottledConns: s.statThrottledConns.Load(),
	}
}

func isThrottleMonitoredDomain(sni string) bool {
	low := strings.ToLower(strings.TrimSpace(sni))
	if low == "" {
		return false
	}
	for _, suffix := range []string{"googlevideo.com", "ytimg.com", "cdninstagram.com", "fbcdn.net"} {
		if low == suffix || strings.HasSuffix(low, "."+suffix) {
			return true
		}
	}
	return false
}

func (s *AntiDPIServer) getListener() net.Listener {
	s.mu.Lock()
	ln := s.listener
	s.mu.Unlock()
	return ln
}

type failCounter struct {
	mu        sync.Mutex
	count     int
	lastFail  time.Time
}

func (fc *failCounter) inc() int {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	now := time.Now()
	// Сбрасываем окно сбоев, если с прошлого сбоя прошло больше 10 минут
	if now.Sub(fc.lastFail) > 10*time.Minute {
		fc.count = 0
	}
	fc.count++
	fc.lastFail = now
	return fc.count
}

// matchBaseDomain возвращает базовый домен из DefaultBaseDomains, если sni оканчивается на него.
func matchBaseDomain(sni string) string {
	sni = strings.ToLower(strings.TrimSpace(sni))
	if sni == "" {
		return ""
	}
	for _, base := range DefaultBaseDomains {
		if sni == base || strings.HasSuffix(sni, "."+base) {
			return base
		}
	}
	return ""
}

// isFallbackActive проверяет, находится ли точный хост или базовый wildcard в состоянии fallback (заблокирован ТСПУ).
func (s *AntiDPIServer) isFallbackActive(exactKey string, baseDomain string) bool {
	now := time.Now()

	// 1. Проверяем точный SNI или IP (per-host кэш)
	if exactKey != "" {
		if expVal, ok := s.vpnFallbackCache.Load(exactKey); ok {
			if expTime, ok := expVal.(time.Time); ok {
				if now.Before(expTime) {
					return true
				}
				s.vpnFallbackCache.Delete(exactKey)
			}
		}
	}

	// 2. Проверяем wildcard базу (например, "*.googlevideo.com")
	if baseDomain != "" {
		wildcardKey := "*." + baseDomain
		if expVal, ok := s.vpnFallbackCache.Load(wildcardKey); ok {
			if expTime, ok := expVal.(time.Time); ok {
				if now.Before(expTime) {
					return true
				}
				s.vpnFallbackCache.Delete(wildcardKey)
			}
		}
	}

	return false
}

// recordFailure фиксирует сбой прямого доступа через WAN для точного хоста и базового домена.
func (s *AntiDPIServer) recordFailure(exactKey string, baseDomain string) {
	now := time.Now()

	// 1. Записываем точный SNI/IP на ExactHostBlockedTTL (60 минут)
	if exactKey != "" {
		s.vpnFallbackCache.Store(exactKey, now.Add(ExactHostBlockedTTL))
	}

	// 2. Если есть базовый домен — инкрементируем счетчик сбоев (общий для группы сервиса)
	if baseDomain != "" {
		group := relatedServiceDomains(baseDomain)
		groupKey := group[0]
		val, _ := s.wildcardFails.LoadOrStore(groupKey, &failCounter{})
		fc := val.(*failCounter)
		fails := fc.inc()

		// Если сбоев >= WildcardFailThreshold (2 независимых сбоя) — активируем wildcard блокировку на WildcardBlockedTTL (20 минут)
		if fails >= WildcardFailThreshold {
			wildcardKey := "*." + baseDomain
			s.vpnFallbackCache.Store(wildcardKey, now.Add(WildcardBlockedTTL))
			log.Printf("[antidpi] Зафиксировано %d сбоев для %s -> активирован wildcard fallback %q на %v",
				fails, baseDomain, wildcardKey, WildcardBlockedTTL)
			s.promoteDomainGroupToVPN(baseDomain, now)
		}
	}
}

func relatedServiceDomains(baseDomain string) []string {
	ytGroup := []string{"youtube.com", "googlevideo.com", "ytimg.com", "ggpht.com", "youtu.be", "youtubei.googleapis.com", "yt3.ggpht.com", "wide-youtube.l.google.com"}
	for _, d := range ytGroup {
		if baseDomain == d {
			return ytGroup
		}
	}
	igGroup := []string{"instagram.com", "cdninstagram.com", "fbcdn.net", "facebook.com", "twitter.com", "x.com", "twimg.com", "t.co"}
	for _, d := range igGroup {
		if baseDomain == d {
			return igGroup
		}
	}
	dcGroup := []string{"discord.com", "discordapp.com", "discordapp.net", "discord.gg", "discord.media", "discordapp.io", "discordstatus.com", "dis.gd", "discordcdn.com"}
	for _, d := range dcGroup {
		if baseDomain == d {
			return dcGroup
		}
	}
	return []string{baseDomain}
}

// promoteIPToVPN переводит IP-адрес из @antidpi_cidrs в @force_vpn_cidrs в ядре (nftables),
// чтобы последующие TCP и QUIC (UDP 443) пакеты шли напрямую через sirin0 в ядре Linux без оверхеда userspace-прокси :56100.
func (s *AntiDPIServer) promoteIPToVPN(ipStr string) {
	if s.getListener() == nil || s.stopped.Load() {
		return
	}
	ipStr = strings.TrimSpace(ipStr)
	if ipStr == "" {
		return
	}
	ip := net.ParseIP(ipStr)
	if ip == nil || ip.To4() == nil {
		return
	}
	ipStr = ip.To4().String()

	now := time.Now()
	if expVal, ok := s.promotedIPs.Load(ipStr); ok {
		if expTime, ok := expVal.(time.Time); ok && now.Before(expTime) {
			return
		}
	}
	s.promotedIPs.Store(ipStr, now.Add(WildcardBlockedTTL))

	go func(targetIP string) {
		_ = exec.Command("nft", "add", "element", "ip", "sirin", "force_vpn_cidrs", "{", targetIP, "timeout", "20m", "}").Run()
		_ = exec.Command("nft", "delete", "element", "ip", "sirin", "antidpi_cidrs", "{", targetIP, "}").Run()
	}(ipStr)
}

// promoteDomainGroupToVPN переводит группу доменов заблокированного ТСПУ сервиса (например, YouTube/GoogleVideo)
// в wildcard-кэш и очищает @antidpi_cidrs для мгновенного включения QUIC и ядерного fast-path.
func (s *AntiDPIServer) promoteDomainGroupToVPN(baseDomain string, now time.Time) {
	group := relatedServiceDomains(baseDomain)
	newlyPromoted := false
	exp := now.Add(WildcardBlockedTTL)
	for _, d := range group {
		s.vpnFallbackCache.Store("*."+d, exp)
		expired := true
		if expVal, ok := s.promotedDomains.Load(d); ok {
			if expTime, ok := expVal.(time.Time); ok && now.Before(expTime) {
				expired = false
			}
		}
		if expired {
			s.promotedDomains.Store(d, exp)
			newlyPromoted = true
		}
	}
	if !newlyPromoted || s.getListener() == nil || s.stopped.Load() {
		return
	}

	go func() {
		_ = exec.Command("nft", "flush", "set", "ip", "sirin", "antidpi_cidrs").Run()
		log.Printf("[antidpi] Домены %v переведены в ядерный fast-path VPN (@force_vpn_cidrs, QUIC разблокирован)", group)
	}()
}

// NewAntiDPIServer создаёт сервер Anti-DPI.
func NewAntiDPIServer(cfg AntiDPIConfig) *AntiDPIServer {
	if cfg.Port <= 0 {
		cfg.Port = DefaultAntiDPIPort
	}
	return &AntiDPIServer{
		cfg:     cfg,
		connSem: make(chan struct{}, antiDPIMaxConcurrency),
		wanDialer: &net.Dialer{
			Timeout:   3 * time.Second,
			KeepAlive: 30 * time.Second,
			Control:   markWanSocket,
		},
		vpnDialer: &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
			Control:   markVpnSocket,
		},
		bufferPool: sync.Pool{
			New: func() interface{} {
				b := make([]byte, 32*1024)
				return &b
			},
		},
	}
}

// Start запускает слушатель transparent proxy.
// Важно: слушаем на 0.0.0.0:Port, так как nftables `redirect to :Port` в цепочке
// prerouting для трафика из LAN (br-lan) переписывает destination IP на адрес
// входящего интерфейса роутера (например 192.168.1.1:56100), а не на 127.0.0.1.
func (s *AntiDPIServer) Start(ctx context.Context) error {
	addr := fmt.Sprintf("0.0.0.0:%d", s.cfg.Port)
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("antidpi listen on %s: %w", addr, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	if s.connSem == nil {
		s.connSem = make(chan struct{}, antiDPIMaxConcurrency)
	}
	s.stopped.Store(false)
	s.listener = l
	s.cancel = cancel
	s.mu.Unlock()

	log.Printf("[antidpi] Transparent Anti-DPI Proxy запущен на %s (split_pos=%d, quic_reject=%v)",
		addr, s.cfg.SplitPos, s.cfg.QUICReject)

	s.wg.Add(2)
	go s.acceptLoop(ctx, l)
	go s.cleanupLoop(ctx)
	return nil
}

func (s *AntiDPIServer) sweepExpiredCaches(now time.Time) {
	sweep := func(m *sync.Map) {
		m.Range(func(k, v any) bool {
			if exp, ok := v.(time.Time); ok && now.After(exp) {
				m.Delete(k)
			}
			return true
		})
	}
	sweep(&s.vpnFallbackCache)
	sweep(&s.promotedIPs)
	sweep(&s.promotedDomains)
}

func (s *AntiDPIServer) cleanupLoop(ctx context.Context) {
	defer s.wg.Done()
	t := time.NewTicker(antiDPICacheSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.sweepExpiredCaches(now)
		}
	}
}

// Stop останавливает прокси и ждёт завершения активных соединений.
func (s *AntiDPIServer) Stop() {
	s.stopped.Store(true)
	s.mu.Lock()
	cancel := s.cancel
	ln := s.listener
	s.cancel = nil
	s.listener = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
	// Ждём завершения активных соединений не дольше 1.5 сек, чтобы SIGTERM на роутере
	// не зависал на старых keep-alive сокетах и procd не убивал процесс по SIGKILL до cleanupRouting.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		log.Println("[antidpi] Таймаут ожидания активных соединений при остановке (1.5s) — завершаем принудительно")
	}
	log.Println("[antidpi] Transparent Anti-DPI Proxy остановлен")
}

func (s *AntiDPIServer) acceptLoop(ctx context.Context, ln net.Listener) {
	defer s.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				if s.stopped.Load() || errors.Is(err, net.ErrClosed) {
					return
				}
				log.Printf("[antidpi] Ошибка accept: %v", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}

		select {
		case s.connSem <- struct{}{}:
			s.wg.Add(1)
			go func(c net.Conn) {
				defer func() {
					<-s.connSem
					s.wg.Done()
				}()
				s.handleConn(ctx, c)
			}(conn)
		default:
			_ = conn.Close()
		}
	}
}

func (s *AntiDPIServer) handleConn(ctx context.Context, clientConn net.Conn) {
	defer clientConn.Close()

	tcpConn, ok := clientConn.(*net.TCPConn)
	if !ok {
		return
	}

	// Получаем оригинальный адрес назначения (SO_ORIGINAL_DST)
	targetAddr, err := getOriginalDst(tcpConn)
	if err != nil {
		log.Printf("[antidpi] Не удалось определить целевой адрес (SO_ORIGINAL_DST): %v", err)
		return
	}

	// Читаем начальный пакет от клиента (ClientHello или HTTP-запрос)
	bufPtr := s.bufferPool.Get().(*[]byte)
	defer s.bufferPool.Put(bufPtr)
	buf := *bufPtr

	_ = clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := clientConn.Read(buf)
	if err != nil && err != io.EOF {
		return
	}
	_ = clientConn.SetReadDeadline(time.Time{})

	if n == 0 {
		return
	}

	// Copy clientHelloData, так как буфер может понадобиться для чтения первого ответа
	clientHelloData := make([]byte, n)
	copy(clientHelloData, buf[:n])
	sni, _ := ExtractSNI(clientHelloData)
	if sni == "" {
		sni, _ = zapret.ExtractHTTPHost(clientHelloData)
	}

	exactKey := sni
	if exactKey == "" {
		exactKey = targetAddr.IP.String()
	}
	baseDomain := matchBaseDomain(sni)

	// Проверяем статус в иерархическом кэше: точный SNI -> wildcard (*.basedomain)
	skipDirectWAN := s.isFallbackActive(exactKey, baseDomain) ||
		zapret.GlobalEngine.IsFallbackActive(sni, targetAddr.IP.String(), baseDomain)

	// 1. Пытаемся подключиться напрямую через физический WAN с каскадом стратегий Zapret 2
	// (tlsrec_sni_split -> oob_tlsrec_split -> fake_lowttl_multisplit -> tlsrec_multisplit)
	if !skipDirectWAN {
		probeTimeout := time.Duration(s.cfg.WanProbeTimeoutMs) * time.Millisecond
		if probeTimeout <= 0 {
			probeTimeout = DefaultWanProbeTimeoutMs * time.Millisecond
		}
		if zapret.GlobalEngine.Logf == nil {
			zapret.GlobalEngine.Logf = log.Printf
		}

		remoteConn, firstReply, desyncErr := zapret.GlobalEngine.DialAndDesync(
			ctx,
			s.wanDialer.DialContext,
			targetAddr.String(),
			clientHelloData,
			s.cfg.SplitPos,
			probeTimeout,
		)
		if desyncErr == nil && remoteConn != nil {
			s.statDirectConns.Add(1)
			if sni != "" {
				GlobalLiveFeed.Record("", sni, "zapret2", "Прямой обход WAN")
			}
			if len(firstReply) > 0 {
				s.statDirectBytes.Add(int64(len(firstReply)))
				if _, werr := clientConn.Write(firstReply); werr != nil {
					remoteConn.Close()
					return
				}
			}
			var throttleOpts *throttleMonitorOpts
			if isThrottleMonitoredDomain(sni) {
				throttleOpts = &throttleMonitorOpts{
					minBytesPerSec:       25 * 1024, // 200 кбит/с — отсекает ТСПУ-шейпинг YouTube, не задевая 128 кбит/с аудио / YouTube Music
					minActiveBytesPerSec: 512,
					lowWindowsTrigger:    6,
					sampleInterval:       time.Second,
					onThrottle: func(totalRx int64, avgKbps int64) {
						s.statThrottledConns.Add(1)
						s.recordFailure(exactKey, baseDomain)
						zapret.GlobalEngine.RecordFailure(sni, targetAddr.IP.String(), baseDomain)
						s.promoteIPToVPN(targetAddr.IP.String())
						log.Printf("[antidpi] Обнаружен throttling ТСПУ (~%d кбит/с, получено %d Б) для %q (%s) -> перевод на VPN",
							avgKbps, totalRx, sni, targetAddr)
					},
				}
			}
			pipeConnWithMonitors(clientConn, remoteConn, &s.bufferPool, len(firstReply), 3*time.Second, func(totalRx int64) {
				s.recordFailure(exactKey, baseDomain)
				zapret.GlobalEngine.RecordFailure(sni, targetAddr.IP.String(), baseDomain)
				s.promoteIPToVPN(targetAddr.IP.String())
				if sni != "" {
					log.Printf("[antidpi] Обрыв/заморозка потока на %d Б (DPI RST/16KB stall) для %q (%s) -> перевод на VPN",
						totalRx, sni, targetAddr)
				}
				if tc, ok := clientConn.(*net.TCPConn); ok {
					_ = tc.SetLinger(0) // мгновенный RST клиенту для переоткрытия через @force_vpn_cidrs
				}
			}, throttleOpts, &s.statDirectBytes)
			remoteConn.Close()
			return
		}

		// Фиксируем сбой: точный SNI/IP попадает в кэш на 60м (также помечается в zapret.GlobalEngine,
		// чтобы ленивый туннель sirin0 в core/engine сразу пропустил пакеты через VPS),
		// а при 2+ сбоях активируется wildcard (*.basedomain) на 20м
		s.recordFailure(exactKey, baseDomain)
		if sni != "" {
			log.Printf("[antidpi] ТСПУ блокирует прямой доступ к %q (%s, base=%q: %v) -> бесшовное переключение на VPS VPN",
				sni, targetAddr, baseDomain, desyncErr)
		}
	}

	// Переводим IP в @force_vpn_cidrs и удаляем из @antidpi_cidrs в nftables,
	// чтобы все последующие пакеты (включая QUIC UDP 443) шли через ядро Linux в sirin0 напрямую
	s.promoteIPToVPN(targetAddr.IP.String())

	// 2. Fallback через защищённый VPN-туннель (SO_MARK = 0x1), если провайдер глушит IP/соединение
	s.statFallbackConns.Add(1)
	if sni != "" {
		GlobalLiveFeed.Record("", sni, "vpn", "VPN fallback (ТСПУ)")
	}
	vpnConn, verr := s.vpnDialer.DialContext(ctx, "tcp", targetAddr.String())
	if verr != nil {
		log.Printf("[antidpi] Ошибка подключения к %s (WAN и VPN fallback): %v", targetAddr, verr)
		return
	}
	defer vpnConn.Close()

	if _, err := vpnConn.Write(clientHelloData); err != nil {
		return
	}

	pipeConn(clientConn, vpnConn, &s.bufferPool)
}

func pipeConn(c1, c2 net.Conn, pool *sync.Pool) {
	pipeConnWithStallDetect(c1, c2, pool, 0, 0, nil)
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func isConnResetErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset by peer") || strings.Contains(msg, "forcibly closed by the remote host")
}

type throttleMonitorOpts struct {
	minBytesPerSec       int64
	minActiveBytesPerSec int64
	lowWindowsTrigger    int
	sampleInterval       time.Duration
	onThrottle           func(totalRx int64, avgKbps int64)
}

// pipeConnWithStallDetect соединяет clientConn и remoteConn, дополнительно отслеживая:
//  1. «тихую заморозку ТСПУ на 16 КБ» (клиент отправил запрос и ждёт ответа, totalRx в [1..64 КБ],
//     а входящий поток от сервера замер на 0 Б/с дольше stallTimeout);
//  2. ранний TCP RST (ECONNRESET) от ТСПУ после TLS handshake (totalRx <= 64 КБ).
func pipeConnWithStallDetect(clientConn, remoteConn net.Conn, pool *sync.Pool, initialServerBytes int, stallTimeout time.Duration, onStall func(totalRx int64)) {
	pipeConnWithMonitors(clientConn, remoteConn, pool, initialServerBytes, stallTimeout, onStall, nil, nil)
}

func pipeConnWithMonitors(clientConn, remoteConn net.Conn, pool *sync.Pool, initialServerBytes int, stallTimeout time.Duration, onStall func(totalRx int64), throttle *throttleMonitorOpts, directBytesCounter *atomic.Int64) {
	errCh := make(chan error, 2)
	done := make(chan struct{})

	var totalServerRx atomic.Int64
	var lastServerRxNano atomic.Int64
	var lastClientTxNano atomic.Int64
	var waitingForServer atomic.Bool
	var onFailOnce sync.Once
	triggerFail := func(rx int64) {
		if onStall != nil {
			onFailOnce.Do(func() {
				onStall(rx)
			})
		}
	}
	nowNano := time.Now().UnixNano()
	if initialServerBytes > 0 {
		totalServerRx.Store(int64(initialServerBytes))
		lastServerRxNano.Store(nowNano)
	}

	if stallTimeout > 0 && onStall != nil {
		go func() {
			tick := stallTimeout / 3
			if tick < 50*time.Millisecond {
				tick = 50 * time.Millisecond
			}
			if tick > time.Second {
				tick = time.Second
			}
			t := time.NewTicker(tick)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					rxTotal := totalServerRx.Load()
					if rxTotal <= 0 || rxTotal > 64*1024 || !waitingForServer.Load() {
						continue
					}
					cTx := lastClientTxNano.Load()
					sRx := lastServerRxNano.Load()
					now := time.Now().UnixNano()
					if time.Duration(now-sRx) >= stallTimeout && time.Duration(now-cTx) <= stallTimeout+3*time.Second {
						triggerFail(rxTotal)
						_ = remoteConn.Close()
						_ = clientConn.Close()
						return
					}
				}
			}
		}()
	}

	if throttle != nil && throttle.onThrottle != nil && throttle.lowWindowsTrigger > 0 {
		interval := throttle.sampleInterval
		if interval <= 0 {
			interval = time.Second
		}
		go func() {
			t := time.NewTicker(interval)
			defer t.Stop()
			prevRx := totalServerRx.Load()
			lowStreak := 0
			var accBytes int64
			for {
				select {
				case <-done:
					return
				case <-t.C:
					curRx := totalServerRx.Load()
					delta := curRx - prevRx
					prevRx = curRx
					// Детектор throttling включается только после прохождения начальной зоны 64 КБ
					if curRx <= 64*1024 {
						lowStreak = 0
						accBytes = 0
						continue
					}
					bytesPerSec := delta * int64(time.Second) / int64(interval)
					if bytesPerSec >= throttle.minActiveBytesPerSec && bytesPerSec < throttle.minBytesPerSec {
						lowStreak++
						accBytes += delta
						if lowStreak >= throttle.lowWindowsTrigger {
							totalDur := time.Duration(lowStreak) * interval
							avgKbps := (accBytes * 8) / maxInt64(int64(totalDur/time.Millisecond), 1)
							throttle.onThrottle(curRx, avgKbps)
							_ = remoteConn.Close()
							_ = clientConn.Close()
							return
						}
					} else {
						lowStreak = 0
						accBytes = 0
					}
				}
			}
		}()
	}

	// remote -> client
	go func() {
		bufPtr := pool.Get().(*[]byte)
		defer pool.Put(bufPtr)
		buf := *bufPtr
		for {
			nr, rerr := remoteConn.Read(buf)
			if nr > 0 {
				totalServerRx.Add(int64(nr))
				if directBytesCounter != nil {
					directBytesCounter.Add(int64(nr))
				}
				lastServerRxNano.Store(time.Now().UnixNano())
				waitingForServer.Store(false)
				if _, werr := clientConn.Write(buf[:nr]); werr != nil {
					errCh <- werr
					return
				}
			}
			if rerr != nil {
				if rxTotal := totalServerRx.Load(); rxTotal <= 64*1024 && isConnResetErr(rerr) {
					triggerFail(rxTotal)
				}
				errCh <- rerr
				return
			}
		}
	}()

	// client -> remote
	go func() {
		bufPtr := pool.Get().(*[]byte)
		defer pool.Put(bufPtr)
		buf := *bufPtr
		for {
			nr, rerr := clientConn.Read(buf)
			if nr > 0 {
				lastClientTxNano.Store(time.Now().UnixNano())
				waitingForServer.Store(true)
				if _, werr := remoteConn.Write(buf[:nr]); werr != nil {
					errCh <- werr
					return
				}
			}
			if rerr != nil {
				errCh <- rerr
				return
			}
		}
	}()

	<-errCh
	close(done)
	_ = clientConn.Close()
	_ = remoteConn.Close()
	<-errCh
}

// discoverDnsmasqConfDirs находит активные директории conf-dir для dnsmasq на OpenWrt
// (включая /tmp/dnsmasq.cfg*.d из /var/etc/dnsmasq.conf.* и /tmp/dnsmasq.d).
func discoverDnsmasqConfDirs() []string {
	dirSet := map[string]bool{
		"/tmp/dnsmasq.d": true,
	}

	if matches, err := filepath.Glob("/var/etc/dnsmasq.conf*"); err == nil {
		for _, m := range matches {
			data, err := os.ReadFile(m)
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "conf-dir=") {
					val := strings.TrimPrefix(line, "conf-dir=")
					if idx := strings.Index(val, ","); idx != -1 {
						val = val[:idx]
					}
					val = strings.TrimSpace(val)
					if val != "" {
						dirSet[val] = true
					}
				}
			}
		}
	}

	if matches, err := filepath.Glob("/tmp/dnsmasq*.d"); err == nil {
		for _, m := range matches {
			dirSet[m] = true
		}
	}

	var dirs []string
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	return dirs
}

// SetupDnsmasqAntiDPI генерирует конфигурационный файл для dnsmasq,
// который автоматически добавляет все разрешаемые IP-адреса YouTube и Discord
// в nftables set @antidpi_cidrs таблицы ip sirin.
func SetupDnsmasqAntiDPI(domains []string) error {
	if err := WriteDnsmasqAntiDPI(domains); err != nil {
		return err
	}
	if len(domains) > 0 {
		restartDnsmasq()
	}
	return nil
}

// BuildDnsmasqAntiDPIContent формирует правила dnsmasq для Anti-DPI (перенаправление DNS на локальный AntiDPIDNSServer -> @antidpi_cidrs).
func BuildDnsmasqAntiDPIContent(domains []string, dnsPort int, withNFTSet bool) string {
	if len(domains) == 0 {
		return ""
	}
	if dnsPort <= 0 {
		dnsPort = DefaultAntiDPIDNSPort
	}
	var b strings.Builder
	b.WriteString("# Sirin Anti-DPI (Zapret 2): DNS -> 127.0.0.1#56256 -> @antidpi_cidrs\n")
	for i := 0; i < len(domains); i += dnsmasqDomainsPerLineMax {
		end := i + dnsmasqDomainsPerLineMax
		if end > len(domains) {
			end = len(domains)
		}
		joined := strings.Join(domains[i:end], "/")
		b.WriteString(fmt.Sprintf("server=/%s/127.0.0.1#%d\n", joined, dnsPort))
		if withNFTSet {
			b.WriteString(fmt.Sprintf("nftset=/%s/4#ip#sirin#antidpi_cidrs\n", joined))
		}
	}
	return b.String()
}

// WriteDnsmasqAntiDPI записывает конфиг целевых сервисов для dnsmasq с маршрутизацией в Anti-DPI (@antidpi_cidrs).
func WriteDnsmasqAntiDPI(domains []string) error {
	if len(domains) == 0 {
		return nil
	}
	content := BuildDnsmasqAntiDPIContent(domains, DefaultAntiDPIDNSPort, hasDnsmasqNFTSet())
	return writeDnsmasqDropIn(antiDPIDnsmasqFilename, content)
}

// CleanupDnsmasqAntiDPI удаляет конфигурационный файл dnsmasq.
func CleanupDnsmasqAntiDPI() {
	removeDnsmasqDropIn(antiDPIDnsmasqFilename)
	restartDnsmasq()
}

// AntiDPIDNSServer перенаправляет DNS-запросы Anti-DPI доменов через чистый DNS в VPN (SO_MARK = 0x1)
// и наполняет nftables set @antidpi_cidrs (работает даже на dnsmasq-basic без nftset).
type AntiDPIDNSServer struct {
	port   int
	udpLn  *net.UDPConn
	cancel context.CancelFunc
	wg     sync.WaitGroup
	sem    chan struct{}
	mu     sync.Mutex
	known  map[string]time.Time
	nftMu  sync.Mutex
}

func NewAntiDPIDNSServer(port int) *AntiDPIDNSServer {
	if port <= 0 {
		port = DefaultAntiDPIDNSPort
	}
	return &AntiDPIDNSServer{
		port:  port,
		sem:   make(chan struct{}, 64),
		known: make(map[string]time.Time),
	}
}

func (s *AntiDPIDNSServer) Start(ctx context.Context) error {
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: s.port}
	uln, err := net.ListenUDP("udp", addr)
	if err != nil {
		return fmt.Errorf("antidpi_dns listen %s: %w", addr, err)
	}
	s.udpLn = uln
	ctx, s.cancel = context.WithCancel(ctx)
	s.wg.Add(1)
	go s.loop(ctx)
	log.Printf("[antidpi] Локальный DNS-форвардер @antidpi_cidrs запущен на 127.0.0.1:%d", s.port)
	return nil
}

func (s *AntiDPIDNSServer) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.udpLn != nil {
		_ = s.udpLn.Close()
	}
	s.wg.Wait()
}

func (s *AntiDPIDNSServer) loop(ctx context.Context) {
	defer s.wg.Done()
	buf := make([]byte, 4096)
	for {
		n, from, err := s.udpLn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		q := append([]byte(nil), buf[:n]...)
		select {
		case s.sem <- struct{}{}:
			s.wg.Add(1)
			go func() {
				defer func() {
					<-s.sem
					s.wg.Done()
				}()
				s.forward(ctx, q, from)
			}()
		default:
		}
	}
}

func (s *AntiDPIDNSServer) forward(ctx context.Context, q []byte, from *net.UDPAddr) {
	dialer := &net.Dialer{Timeout: 2 * time.Second, Control: markVpnSocket}
	for _, ns := range []string{"1.1.1.1", "8.8.8.8"} {
		conn, err := dialer.DialContext(ctx, "udp", net.JoinHostPort(ns, "53"))
		if err != nil {
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := conn.Write(q); err != nil {
			conn.Close()
			continue
		}
		resp := make([]byte, 4096)
		n, err := conn.Read(resp)
		conn.Close()
		if err != nil || n == 0 {
			continue
		}
		resp = resp[:n]
		if ips := ParseDNSAnswerIPv4(resp); len(ips) > 0 {
			s.addToSet(ips)
		}
		_, _ = s.udpLn.WriteToUDP(resp, from)
		return
	}
}

func (s *AntiDPIDNSServer) addToSet(ips []net.IP) {
	now := time.Now()
	var fresh []string
	s.mu.Lock()
	if len(s.known) > 512 {
		for k, exp := range s.known {
			if now.After(exp) {
				delete(s.known, k)
			}
		}
	}
	for _, ip := range ips {
		ip4 := ip.To4()
		if ip4 == nil {
			continue
		}
		k := ip4.String()
		if exp, ok := s.known[k]; ok && exp.Sub(now) > time.Minute {
			continue
		}
		s.known[k] = now.Add(antiDPISetTimeout)
		fresh = append(fresh, k)
	}
	s.mu.Unlock()
	if len(fresh) == 0 {
		return
	}
	sort.Strings(fresh)
	var withTO []string
	for _, ip := range fresh {
		withTO = append(withTO, ip+" timeout 5m")
	}
	s.nftMu.Lock()
	defer s.nftMu.Unlock()
	_ = exec.Command("nft", "delete", "element", "ip", "sirin", "antidpi_cidrs", "{ "+strings.Join(fresh, ", ")+" }").Run()
	_ = exec.Command("nft", "add", "element", "ip", "sirin", "antidpi_cidrs", "{ "+strings.Join(withTO, ", ")+" }").Run()
}

// Warm прогревает @antidpi_cidrs ключевыми доменами сразу после запуска.
func (s *AntiDPIDNSServer) Warm(ctx context.Context, domains []string) {
	if len(domains) == 0 {
		return
	}
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 2 * time.Second}
			return d.DialContext(ctx, "udp", fmt.Sprintf("127.0.0.1:%d", s.port))
		},
	}
	warmed := 0
	for _, dom := range domains {
		if ctx.Err() != nil {
			return
		}
		qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if ips, err := resolver.LookupIP(qCtx, "ip4", dom); err == nil && len(ips) > 0 {
			warmed++
			s.addToSet(ips)
		}
		cancel()
	}
	log.Printf("[antidpi] Прогрев @antidpi_cidrs завершён (%d/%d доменов)", warmed, len(domains))
}
