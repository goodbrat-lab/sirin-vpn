package server

import (
	"bytes"
	"net"
	"testing"
	"time"

	"sirin/server/internal/config"
	"sirin/server/internal/noise"
	"sirin/server/internal/obfs"
)

// clientSimulator эмулирует поведение мобильного клиента Sirin.
type clientSimulator struct {
	uuid      string
	wrapKey   []byte
	serverPub []byte

	obfsTx *obfs.State
	obfsRx *obfs.State

	ephPriv []byte
	ephPub  []byte
	h       [32]byte
	ck      [32]byte

	send *noise.CipherState
	recv *noise.CipherState
}

func newClientSimulator(uuid string, serverPub []byte) (*clientSimulator, error) {
	wrapKey, err := obfs.DeriveWrapKey(uuid)
	if err != nil {
		return nil, err
	}
	tx, _ := obfs.NewState(wrapKey)
	rx, _ := obfs.NewState(wrapKey)

	c := &clientSimulator{
		uuid:      uuid,
		wrapKey:   wrapKey,
		serverPub: serverPub,
		obfsTx:    tx,
		obfsRx:    rx,
	}

	copy(c.h[:], noise.ProtocolName)
	c.ck = c.h
	c.h = noise.MixHash(c.h, nil)
	c.h = noise.MixHash(c.h, serverPub)

	priv, pub, err := noise.GenerateKeyPair()
	if err != nil {
		return nil, err
	}
	c.ephPriv = priv
	c.ephPub = pub

	return c, nil
}

func (c *clientSimulator) makeMsg1() ([]byte, error) {
	c.h = noise.MixHash(c.h, c.ephPub)
	es, err := noise.ECDH(c.ephPriv, c.serverPub)
	if err != nil {
		return nil, err
	}
	nextCk, tempK := noise.MixKey(c.ck, es)
	c.ck = nextCk

	cs, err := noise.NewCipherState(tempK[:])
	if err != nil {
		return nil, err
	}

	ct, err := cs.Encrypt(c.h[:], []byte{noise.ProtocolVersion})
	if err != nil {
		return nil, err
	}
	c.h = noise.MixHash(c.h, ct)

	noiseMsg1 := append(append([]byte{}, c.ephPub...), ct...) // 49 байт
	return c.obfsTx.Wrap(noiseMsg1)                           // в RTP конверте
}

func (c *clientSimulator) handleMsg2(wire []byte) error {
	plain, err := c.obfsRx.Unwrap(wire)
	if err != nil {
		return err
	}
	rePub := plain[:32]
	ct := plain[32:]

	c.h = noise.MixHash(c.h, rePub)
	ee, err := noise.ECDH(c.ephPriv, rePub)
	if err != nil {
		return err
	}
	nextCk, tempK := noise.MixKey(c.ck, ee)
	c.ck = nextCk

	cs, err := noise.NewCipherState(tempK[:])
	if err != nil {
		return err
	}

	_, err = cs.Decrypt(c.h[:], ct)
	if err != nil {
		return err
	}
	c.h = noise.MixHash(c.h, ct)

	k1, k2 := noise.HKDF2(c.ck[:], nil)
	c.send, _ = noise.NewCipherState(k1[:])
	c.recv, _ = noise.NewCipherState(k2[:])
	return nil
}

func (c *clientSimulator) makeAuth() ([]byte, error) {
	authPlain := []byte("AUTH|" + c.uuid + "|test-device-id|echo")
	enc, err := c.send.Encrypt(nil, authPlain)
	if err != nil {
		return nil, err
	}
	return c.obfsTx.Wrap(enc)
}

func (c *clientSimulator) handleOK(wire []byte) (string, error) {
	plain, err := c.obfsRx.Unwrap(wire)
	if err != nil {
		return "", err
	}
	dec, err := c.recv.Decrypt(nil, plain)
	if err != nil {
		return "", err
	}
	return string(dec), nil
}

func TestFullHandshakeFlow(t *testing.T) {
	staticPriv, staticPub, err := noise.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}

	testUUID := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	cfg := &config.Config{
		ListenAddr:   "127.0.0.1:0",
		TunIP:        "10.77.77.1",
		ClientSubnet: "10.77.77.0/24",
		AllowedUUIDs: []string{testUUID},
		SessionTTL:   120,
	}

	srv, err := New(cfg, staticPriv)
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start server: %v", err)
	}
	defer srv.Stop()

	serverUDPAddr := srv.conn.LocalAddr().(*net.UDPAddr)

	clientConn, err := net.DialUDP("udp", nil, serverUDPAddr)
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer clientConn.Close()

	client, err := newClientSimulator(testUUID, staticPub)
	if err != nil {
		t.Fatalf("newClientSimulator: %v", err)
	}

	// 1. Отправляем Msg1
	msg1Wire, err := client.makeMsg1()
	if err != nil {
		t.Fatalf("makeMsg1: %v", err)
	}
	if _, err := clientConn.Write(msg1Wire); err != nil {
		t.Fatalf("write msg1: %v", err)
	}

	// 2. Ждём Msg2
	buf := make([]byte, 2048)
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := clientConn.Read(buf)
	if err != nil {
		t.Fatalf("read msg2: %v", err)
	}

	if err := client.handleMsg2(buf[:n]); err != nil {
		t.Fatalf("handleMsg2: %v", err)
	}

	// 3. Отправляем AUTH
	authWire, err := client.makeAuth()
	if err != nil {
		t.Fatalf("makeAuth: %v", err)
	}
	if _, err := clientConn.Write(authWire); err != nil {
		t.Fatalf("write auth: %v", err)
	}

	// 4. Ждём OK
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = clientConn.Read(buf)
	if err != nil {
		t.Fatalf("read OK: %v", err)
	}

	okStr, err := client.handleOK(buf[:n])
	if err != nil {
		t.Fatalf("handleOK: %v", err)
	}

	if !bytes.HasPrefix([]byte(okStr), []byte("OK|10.77.77.2|10.77.77.1")) {
		t.Fatalf("неожиданный ответ OK: %s", okStr)
	}
}

func TestUnknownUUIDDropped(t *testing.T) {
	staticPriv, staticPub, _ := noise.GenerateKeyPair()
	cfg := &config.Config{
		ListenAddr:   "127.0.0.1:0",
		TunIP:        "10.77.77.1",
		ClientSubnet: "10.77.77.0/24",
		AllowedUUIDs: []string{"valid-uuid-1", "valid-uuid-2"},
		SessionTTL:   120,
	}

	srv, _ := New(cfg, staticPriv)
	_ = srv.Start()
	defer srv.Stop()

	clientConn, _ := net.DialUDP("udp", nil, srv.conn.LocalAddr().(*net.UDPAddr))
	defer clientConn.Close()

	// Клиент с неизвестным UUID
	client, _ := newClientSimulator("unregistered-unknown-uuid", staticPub)
	msg1Wire, _ := client.makeMsg1()
	_, _ = clientConn.Write(msg1Wire)

	buf := make([]byte, 2048)
	_ = clientConn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	_, err := clientConn.Read(buf)
	if err == nil {
		t.Fatal("ожидалось молчание сервера на неизвестный UUID, получен ответ")
	}
}

func TestKeepaliveEcho(t *testing.T) {
	staticPriv, staticPub, _ := noise.GenerateKeyPair()
	testUUID := "test-uuid-for-echo"
	cfg := &config.Config{
		ListenAddr:   "127.0.0.1:0",
		TunIP:        "10.77.77.1",
		ClientSubnet: "10.77.77.0/24",
		AllowedUUIDs: []string{testUUID},
		SessionTTL:   120,
	}

	srv, _ := New(cfg, staticPriv)
	_ = srv.Start()
	defer srv.Stop()

	clientConn, _ := net.DialUDP("udp", nil, srv.conn.LocalAddr().(*net.UDPAddr))
	defer clientConn.Close()

	client, _ := newClientSimulator(testUUID, staticPub)

	// Проходим рукопожатие и авторизацию
	msg1, _ := client.makeMsg1()
	_, _ = clientConn.Write(msg1)

	buf := make([]byte, 2048)
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _ := clientConn.Read(buf)
	_ = client.handleMsg2(buf[:n])

	auth, _ := client.makeAuth()
	_, _ = clientConn.Write(auth)

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _ = clientConn.Read(buf)
	_, _ = client.handleOK(buf[:n])

	// Отправляем метку keepalive (4 нулевых байта)
	keepaliveMarker := []byte{0, 0, 0, 0}
	wireEcho, err := client.obfsTx.Wrap(keepaliveMarker)
	if err != nil {
		t.Fatalf("Wrap keepalive: %v", err)
	}
	if _, err := clientConn.Write(wireEcho); err != nil {
		t.Fatalf("Write keepalive: %v", err)
	}

	// Читаем зеркальное эхо от сервера
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = clientConn.Read(buf)
	if err != nil {
		t.Fatalf("Read echo response: %v", err)
	}

	unwrappedEcho, err := client.obfsRx.Unwrap(buf[:n])
	if err != nil {
		t.Fatalf("Unwrap echo: %v", err)
	}

	if !bytes.Equal(unwrappedEcho, keepaliveMarker) {
		t.Fatalf("эхо не совпадает: %v != %v", unwrappedEcho, keepaliveMarker)
	}
}

func TestTunDisabledFallback(t *testing.T) {
	staticPriv, staticPub, err := noise.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}

	testUUID := "fallback-test-uuid"
	cfg := &config.Config{
		ListenAddr:   "127.0.0.1:0",
		TunName:      "", // TUN отключен
		TunIP:        "10.77.77.1",
		TunNetmask:   "255.255.255.0",
		ClientSubnet: "10.77.77.0/24",
		AllowedUUIDs: []string{testUUID},
		SessionTTL:   60,
	}

	srv, err := New(cfg, staticPriv)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if srv.TunEnabled() {
		t.Fatalf("ожидалось tunEnabled == false")
	}

	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Stop()

	serverUDPAddr := srv.conn.LocalAddr().(*net.UDPAddr)
	clientConn, err := net.DialUDP("udp", nil, serverUDPAddr)
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer clientConn.Close()

	client, err := newClientSimulator(testUUID, staticPub)
	if err != nil {
		t.Fatalf("newClientSimulator: %v", err)
	}

	// Handshake
	msg1, _ := client.makeMsg1()
	_, _ = clientConn.Write(msg1)

	buf := make([]byte, 2048)
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _ := clientConn.Read(buf)
	_ = client.handleMsg2(buf[:n])

	auth, _ := client.makeAuth()
	_, _ = clientConn.Write(auth)

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _ = clientConn.Read(buf)
	_, _ = client.handleOK(buf[:n])

	// Отправляем симулированный IPv4 пакет (20 байт)
	fakeIPv4Packet := make([]byte, 20)
	fakeIPv4Packet[0] = 0x45                                     // IPv4, Header length = 5 (20 bytes)
	copy(fakeIPv4Packet[12:16], net.ParseIP("10.77.77.2").To4()) // src
	copy(fakeIPv4Packet[16:20], net.ParseIP("1.1.1.1").To4())    // dst

	wirePkt, err := client.obfsTx.Wrap(fakeIPv4Packet)
	if err != nil {
		t.Fatalf("Wrap fake IPv4: %v", err)
	}
	if _, err := clientConn.Write(wirePkt); err != nil {
		t.Fatalf("Write fake IPv4: %v", err)
	}

	// Даём серверу обработать пакет и залогировать
	time.Sleep(50 * time.Millisecond)

	// Проверка отклонения пакета с подменённым Source IP (не вызывает панику и не проходит)
	spoofed := make([]byte, 20)
	spoofed[0] = 0x45
	copy(spoofed[12:16], net.ParseIP("10.77.77.99").To4())
	copy(spoofed[16:20], net.ParseIP("1.1.1.1").To4())
	spoofWire, err := client.obfsTx.Wrap(spoofed)
	if err != nil {
		t.Fatalf("Wrap spoofed IPv4: %v", err)
	}
	if _, err := clientConn.Write(spoofWire); err != nil {
		t.Fatalf("Write spoofed IPv4: %v", err)
	}
	// Повторная отправка того же зашифрованного пакета (anti-replay) тоже должна безопасно игнорироваться
	if _, err := clientConn.Write(spoofWire); err != nil {
		t.Fatalf("Replay spoofed IPv4: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
}

func TestForwardSecrecyRekeyAndKeepalive(t *testing.T) {
	staticPriv, staticPub, err := noise.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}

	testUUID := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	cfg := &config.Config{
		ListenAddr:   "127.0.0.1:0",
		TunIP:        "10.77.77.1",
		ClientSubnet: "10.77.77.0/24",
		AllowedUUIDs: []string{testUUID},
		SessionTTL:   60,
	}

	srv, err := New(cfg, staticPriv)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Stop()

	serverUDPAddr := srv.conn.LocalAddr().(*net.UDPAddr)
	clientConn, err := net.DialUDP("udp", nil, serverUDPAddr)
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer clientConn.Close()

	client, err := newClientSimulator(testUUID, staticPub)
	if err != nil {
		t.Fatalf("newClientSimulator: %v", err)
	}

	msg1, _ := client.makeMsg1()
	_, _ = clientConn.Write(msg1)

	buf := make([]byte, 2048)
	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := clientConn.Read(buf)
	if err != nil {
		t.Fatalf("read msg2: %v", err)
	}
	if err := client.handleMsg2(buf[:n]); err != nil {
		t.Fatalf("handleMsg2: %v", err)
	}

	// Запрашиваем fs capability
	authPlain := []byte("AUTH|" + client.uuid + "|fs-device|echo,fs")
	encAuth, _ := client.send.Encrypt(nil, authPlain)
	authWire, _ := client.obfsTx.Wrap(encAuth)
	_, _ = clientConn.Write(authWire)

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = clientConn.Read(buf)
	if err != nil {
		t.Fatalf("read OK: %v", err)
	}
	okStr, err := client.handleOK(buf[:n])
	if err != nil {
		t.Fatalf("handleOK: %v", err)
	}
	if !bytes.Contains([]byte(okStr), []byte("echo,fs")) {
		t.Fatalf("expected echo,fs in OK, got %q", okStr)
	}

	// Переключаем ключи обфускации на FS (симметрично серверу: сервер rxKey=c2s->fs, txKey=s2c->fs)
	c2s := make([]byte, 32)
	s2c := make([]byte, 32)
	k1, k2 := noise.HKDF2(client.ck[:], nil)
	copy(c2s, k1[:])
	copy(s2c, k2[:])
	txKey, rxKey := obfs.DeriveFSKeys(c2s, s2c)
	fsTx, _ := obfs.NewState(txKey)
	fsRx, _ := obfs.NewState(rxKey)

	// Отправляем keepalive (<20 байт), зашифрованный FS-ключом, и ждём echo
	kaWire, err := fsTx.Wrap([]byte("PING"))
	if err != nil {
		t.Fatalf("fsTx.Wrap: %v", err)
	}
	if _, err := clientConn.Write(kaWire); err != nil {
		t.Fatalf("Write keepalive: %v", err)
	}

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = clientConn.Read(buf)
	if err != nil {
		t.Fatalf("read FS keepalive echo: %v", err)
	}
	echoPlain, err := fsRx.Unwrap(buf[:n])
	if err != nil {
		t.Fatalf("fsRx.Unwrap echo: %v", err)
	}
	if string(echoPlain) != "PING" {
		t.Fatalf("expected PING echo, got %q", string(echoPlain))
	}
	// Повтор того же кадра должен быть отклонён anti-replay окном
	if _, err := fsRx.Unwrap(buf[:n]); err == nil {
		t.Fatal("expected replay detection on duplicate obfs packet")
	}
}

func TestHandshakeRateLimitCapAndGlobalBucket(t *testing.T) {
	staticPriv, _, _ := noise.GenerateKeyPair()
	cfg := &config.Config{
		ListenAddr:   "127.0.0.1:0",
		TunIP:        "10.77.77.1",
		AllowedUUIDs: []string{"test-uuid"},
	}
	srv, err := New(cfg, staticPriv)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Заполняем hsRate до потолка свежими записями
	now := time.Now()
	srv.hsRateMu.Lock()
	for i := 0; i < maxHSRateEntries; i++ {
		srv.hsRate[net.IPv4(10, byte(i>>16), byte(i>>8), byte(i)).String()] = now
	}
	srv.hsRateMu.Unlock()

	// Новый неизвестный IP должен быть отклонён, а карта не должна расти выше maxHSRateEntries
	if srv.allowHandshakeFrom("203.0.113.99") {
		t.Fatal("expected new unknown IP to be rejected when hsRate is at hard cap")
	}
	srv.hsRateMu.Lock()
	gotLen := len(srv.hsRate)
	srv.hsRateMu.Unlock()
	if gotLen != maxHSRateEntries {
		t.Fatalf("hsRate grew past cap: got %d, want %d", gotLen, maxHSRateEntries)
	}

	// Просроченные записи (> 1 мин) очищаются и освобождают место
	srv.hsRateMu.Lock()
	srv.hsRate["10.0.0.0"] = now.Add(-2 * time.Minute)
	srv.hsRateMu.Unlock()
	if !srv.allowHandshakeFrom("203.0.113.99") {
		t.Fatal("expected new IP to be allowed after expired entry was purged")
	}

	// Глобальный токен-бакет: допускает burst=100, затем режет
	allowed := 0
	for i := 0; i < 150; i++ {
		if srv.allowGlobalHandshake() {
			allowed++
		}
	}
	if allowed < 99 || allowed > 105 {
		t.Fatalf("expected ~100 global handshakes allowed in burst, got %d", allowed)
	}
}

func TestMatchHandshakePrevalidation(t *testing.T) {
	staticPriv, _, _ := noise.GenerateKeyPair()
	cfg := &config.Config{
		ListenAddr:   "127.0.0.1:0",
		TunIP:        "10.77.77.1",
		AllowedUUIDs: []string{"test-uuid"},
	}
	srv, _ := New(cfg, staticPriv)

	// Слишком короткий пакет
	if uuid, _, _ := srv.matchHandshakePacket(make([]byte, 77)); uuid != "" {
		t.Fatalf("expected short packet rejected, got %q", uuid)
	}
	// Неверная версия RTP (V=1 вместо V=2)
	badVer := make([]byte, 100)
	badVer[0] = 0x40
	if uuid, _, _ := srv.matchHandshakePacket(badVer); uuid != "" {
		t.Fatalf("expected non-RTPv2 packet rejected, got %q", uuid)
	}
}

func TestHandshakeSentExpiryAndNoAuthLockout(t *testing.T) {
	staticPriv, _, _ := noise.GenerateKeyPair()
	uuid := "lockout-test-uuid"
	cfg := &config.Config{
		ListenAddr:   "127.0.0.1:0",
		TunIP:        "10.77.77.1",
		AllowedUUIDs: []string{uuid},
		SessionTTL:   120,
	}
	srv, err := New(cfg, staticPriv)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	now := time.Now()
	// Добавляем 20 незавершённых сессий StateHandshakeSent на тот же UUID
	srv.mu.Lock()
	for i := 0; i < 20; i++ {
		k := net.UDPAddr{IP: net.IPv4(198, 51, 100, byte(i+1)), Port: 10000 + i}
		srv.sessions[k.String()] = &Session{
			addr:       &k,
			clientUUID: uuid,
			state:      StateHandshakeSent,
			createdAt:  now.Add(-20 * time.Second),
			lastSeen:   now.Add(-20 * time.Second),
		}
	}
	// Легитимная сессия того же UUID должна успешно зарезервировать IP (незавершённые не исчерпывают лимит)
	legit := &Session{
		clientUUID: uuid,
		state:      StateHandshakeSent,
		createdAt:  now,
		lastSeen:   now,
	}
	srv.sessions["198.51.100.200:5555"] = legit
	ip, err := srv.reserveTunIPLocked(legit)
	srv.mu.Unlock()
	if err != nil || ip == nil {
		t.Fatalf("pending StateHandshakeSent sessions must not lock out auth: ip=%v err=%v", ip, err)
	}
	srv.commitTunIP("198.51.100.200:5555", ip, legit)
	legit.SetState(StateAuthenticated)

	// cleanupExpiredSessions должен вычистить 20 просроченных StateHandshakeSent (> 15s), но оставить legit
	srv.cleanupExpiredSessions(now)
	srv.mu.RLock()
	remaining := len(srv.sessions)
	_, legitExists := srv.sessions["198.51.100.200:5555"]
	srv.mu.RUnlock()
	if remaining != 1 || !legitExists {
		t.Fatalf("expected only 1 authenticated session remaining after 15s handshake expiry, got %d (legit=%v)", remaining, legitExists)
	}
}

