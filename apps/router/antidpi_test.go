package main

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// makeTestClientHello генерирует валидный ClientHello с заданным SNI для тестов парсинга и фрагментации.
func makeTestClientHello(sni string) []byte {
	var buf bytes.Buffer

	// TLS Record Header (5 bytes)
	buf.WriteByte(0x16)         // Handshake
	buf.Write([]byte{0x03, 0x01}) // TLS 1.0 (Record Version)
	buf.Write([]byte{0x00, 0x00}) // Placeholder for Record Length

	// Handshake Header (4 bytes)
	handshakeStart := buf.Len()
	buf.WriteByte(0x01)                 // ClientHello
	buf.Write([]byte{0x00, 0x00, 0x00}) // Placeholder for Handshake Length

	// Handshake Body
	buf.Write([]byte{0x03, 0x03}) // Client Version (TLS 1.2)
	buf.Write(make([]byte, 32))   // Random (32 bytes)
	buf.WriteByte(0x00)           // Session ID Length (0)

	// Cipher Suites
	buf.Write([]byte{0x00, 0x02, 0x13, 0x01}) // 1 suite: TLS_AES_128_GCM_SHA256

	// Compression Methods
	buf.Write([]byte{0x01, 0x00}) // 1 method: null

	// Extensions Length placeholder
	extStart := buf.Len()
	buf.Write([]byte{0x00, 0x00})

	// Server Name Extension (SNI)
	buf.Write([]byte{0x00, 0x00}) // Extension Type: server_name (0x0000)
	sniExtLenPlaceholder := buf.Len()
	buf.Write([]byte{0x00, 0x00}) // Extension Length placeholder

	sniListStart := buf.Len()
	// Server Name List Length
	sniBytes := []byte(sni)
	serverNameListLen := uint16(3 + len(sniBytes))
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], serverNameListLen)
	buf.Write(lenBuf[:])

	// Server Name Type (0 = host_name)
	buf.WriteByte(0x00)

	// Host Name Length
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(sniBytes)))
	buf.Write(lenBuf[:])
	buf.Write(sniBytes)

	// Update SNI Extension Length
	sniExtLen := uint16(buf.Len() - sniListStart)
	allBytes := buf.Bytes()
	binary.BigEndian.PutUint16(allBytes[sniExtLenPlaceholder:sniExtLenPlaceholder+2], sniExtLen)

	// Update Extensions Length
	totalExtLen := uint16(buf.Len() - extStart - 2)
	binary.BigEndian.PutUint16(allBytes[extStart:extStart+2], totalExtLen)

	// Update Handshake Length
	handshakeLen := uint32(buf.Len() - handshakeStart - 4)
	allBytes[handshakeStart+1] = byte(handshakeLen >> 16)
	allBytes[handshakeStart+2] = byte(handshakeLen >> 8)
	allBytes[handshakeStart+3] = byte(handshakeLen)

	// Update Record Length
	recordLen := uint16(buf.Len() - 5)
	binary.BigEndian.PutUint16(allBytes[3:5], recordLen)

	return allBytes
}

func TestExtractSNI(t *testing.T) {
	testCases := []string{
		"googlevideo.com",
		"rr1---sn-ax87enel.googlevideo.com",
		"discord.com",
		"gateway.discord.gg",
		"rutracker.org",
	}

	for _, expectedSNI := range testCases {
		data := makeTestClientHello(expectedSNI)
		gotSNI, offset := ExtractSNI(data)

		if gotSNI != expectedSNI {
			t.Errorf("ExtractSNI: ожидался %q, получено %q", expectedSNI, gotSNI)
		}
		if offset <= 0 || offset >= len(data) {
			t.Errorf("ExtractSNI: некорректное смещение %d для длины %d", offset, len(data))
		}
		// Проверяем, что по указанному смещению действительно лежит имя хоста
		extracted := string(data[offset : offset+len(expectedSNI)])
		if extracted != expectedSNI {
			t.Errorf("Срез по offset %d дает %q, ожидалось %q", offset, extracted, expectedSNI)
		}
	}
}

func TestExtractSNI_InvalidData(t *testing.T) {
	// Пустые данные или мусор
	if sni, _ := ExtractSNI(nil); sni != "" {
		t.Errorf("Ожидался пустой SNI для nil")
	}
	if sni, _ := ExtractSNI([]byte{0x16, 0x03, 0x01}); sni != "" {
		t.Errorf("Ожидался пустой SNI для слишком короткого пакета")
	}
	// Не-TLS трафик (например, HTTP GET)
	httpData := []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if sni, _ := ExtractSNI(httpData); sni != "" {
		t.Errorf("Ожидался пустой SNI для HTTP запроса")
	}
}

func TestAntiDPIConfig_GetTargetDomains(t *testing.T) {
	cfg := DefaultAntiDPIConfig()
	cfg.CustomDomains = []string{"custom.blocked.site"}

	domains := cfg.GetTargetDomains()

	foundYouTube := false
	foundDiscord := false
	foundCustom := false

	for _, d := range domains {
		if strings.Contains(d, "googlevideo.com") {
			foundYouTube = true
		}
		if strings.Contains(d, "discord.com") {
			foundDiscord = true
		}
		if d == "custom.blocked.site" {
			foundCustom = true
		}
	}

	if !foundYouTube {
		t.Errorf("YouTube домены должны присутствовать при youtube=true")
	}
	if !foundDiscord {
		t.Errorf("Discord домены должны присутствовать при discord=true")
	}
	if !foundCustom {
		t.Errorf("Пользовательские домены должны присутствовать в списке")
	}
}

// mockConn имитирует сетевое соединение и записывает переданные фрагменты
type mockConn struct {
	net.Conn
	chunks [][]byte
}

func (m *mockConn) Write(b []byte) (int, error) {
	chunk := make([]byte, len(b))
	copy(chunk, b)
	m.chunks = append(m.chunks, chunk)
	return len(b), nil
}

func (m *mockConn) SetNoDelay(bool) error { return nil }

func TestFragmentAndSend(t *testing.T) {
	rawClientHello := makeTestClientHello("rr1---sn-ax87enel.googlevideo.com")
	sni, offset := ExtractSNI(rawClientHello)

	mock := &mockConn{}
	err := FragmentAndSend(mock, rawClientHello, 2, offset)
	if err != nil {
		t.Fatalf("FragmentAndSend завершился с ошибкой: %v", err)
	}

	if len(mock.chunks) != 2 {
		t.Fatalf("Ожидалось ровно 2 фрагмента, получено %d", len(mock.chunks))
	}

	// Первый фрагмент должен быть длиной 2 байта
	if len(mock.chunks[0]) != 2 {
		t.Errorf("Ожидался split_pos=2 в первом фрагменте, получено: %d", len(mock.chunks[0]))
	}

	// Сумма фрагментов должна в точности восстанавливать исходный ClientHello
	reconstructed := append(mock.chunks[0], mock.chunks[1]...)
	if !bytes.Equal(reconstructed, rawClientHello) {
		t.Errorf("Восстановленные данные не совпадают с исходными")
	}

	_ = sni
}

func TestSplitTLSRecordAndSend(t *testing.T) {
	sniHost := "www.youtube.com"
	rawClientHello := makeTestClientHello(sniHost)
	sni, offset := ExtractSNI(rawClientHello)

	mock := &mockConn{}
	err := SplitTLSRecordAndSend(mock, rawClientHello, 2, sni, offset)
	if err != nil {
		t.Fatalf("SplitTLSRecordAndSend завершился с ошибкой: %v", err)
	}

	if len(mock.chunks) < 2 {
		t.Fatalf("Ожидалось минимум 2 TCP-сегмента, получено %d", len(mock.chunks))
	}

	// Ни один отдельный сегмент не должен содержать полное имя SNI
	for i, ch := range mock.chunks {
		if bytes.Contains(ch, []byte(sniHost)) {
			t.Errorf("Сегмент %d содержит неразбитый SNI %q", i, sniHost)
		}
	}
}

func TestAntiDPI_WildcardAndBaseDomain(t *testing.T) {
	// 1. Проверка сопоставления базового домена
	cases := []struct {
		sni      string
		expected string
	}{
		{"rr1---sn-ax87enel.googlevideo.com", "googlevideo.com"},
		{"googlevideo.com", "googlevideo.com"},
		{"m.youtube.com", "youtube.com"},
		{"youtube.com", "youtube.com"},
		{"cdn.discordapp.com", "discordapp.com"},
		{"unrelated.example.com", ""},
	}

	for _, c := range cases {
		got := matchBaseDomain(c.sni)
		if got != c.expected {
			t.Errorf("matchBaseDomain(%q): ожидалось %q, получено %q", c.sni, c.expected, got)
		}
	}

	// 2. Проверка иерархического кэша и порога 2 сбоев
	server := NewAntiDPIServer(DefaultAntiDPIConfig())

	sni1 := "rr1---sn-1.googlevideo.com"
	sni2 := "rr2---sn-2.googlevideo.com"
	base := "googlevideo.com"

	// Изначально fallback не активен
	if server.isFallbackActive(sni1, base) {
		t.Fatalf("isFallbackActive не должен быть активен изначально")
	}

	// 1-й сбой: точный хост sni1 должен стать активным (на 60м), но wildcard еще нет (нужно 2 сбоя)
	server.recordFailure(sni1, base)

	if !server.isFallbackActive(sni1, base) {
		t.Errorf("После 1-го сбоя exactKey %s должен быть активен", sni1)
	}
	// sni2 еще не падал, и wildcard не должен быть активен при 1 сбое
	if server.isFallbackActive(sni2, base) {
		t.Errorf("После 1-го сбоя wildcard *.googlevideo.com не должен быть активен для %s", sni2)
	}

	// 2-й сбой (другой субдомен sni2)
	server.recordFailure(sni2, base)

	// Теперь wildcard *.googlevideo.com активен!
	// Любой новый субдомен должен определяться как fallback (в туннель)
	sni3 := "rr3---sn-3.googlevideo.com"
	if !server.isFallbackActive(sni3, base) {
		t.Errorf("После 2 сбоев wildcard *.googlevideo.com должен быть активен для нового субдомена %s", sni3)
	}

	// Несвязанный домен не должен страдать
	otherSNI := "api.github.com"
	if server.isFallbackActive(otherSNI, matchBaseDomain(otherSNI)) {
		t.Errorf("Несвязанный домен %s не должен быть затронут wildcard кэшем", otherSNI)
	}
}

func TestPipeConnWithStallDetect_16KBFreeze(t *testing.T) {
	c1, clientApp := net.Pipe()
	c2, remoteSrv := net.Pipe()
	defer clientApp.Close()
	defer remoteSrv.Close()

	pool := sync.Pool{
		New: func() interface{} {
			b := make([]byte, 4096)
			return &b
		},
	}

	var stalled atomic.Bool
	var stalledBytes atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		pipeConnWithStallDetect(c1, c2, &pool, 16*1024, 250*time.Millisecond, func(totalRx int64) {
			stalled.Store(true)
			stalledBytes.Store(totalRx)
		})
	}()

	// Клиент отправляет HTTP-запрос после получения первых 16 КБ, но сервер/ТСПУ молчит
	_, _ = clientApp.Write([]byte("GET /chunk HTTP/1.1\r\nHost: example.com\r\n\r\n"))

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("pipeConnWithStallDetect должен был оборвать зависшее на 16 КБ соединение")
	}

	if !stalled.Load() || stalledBytes.Load() != 16*1024 {
		t.Fatalf("ожидался вызов onStall с 16384 байтами, получено stalled=%v bytes=%d", stalled.Load(), stalledBytes.Load())
	}
}

func TestBuildDnsmasqAntiDPIContent(t *testing.T) {
	c := BuildDnsmasqAntiDPIContent([]string{"youtube.com", "googlevideo.com"}, DefaultAntiDPIDNSPort, true)
	if !strings.Contains(c, "server=/youtube.com/googlevideo.com/127.0.0.1#56256\n") {
		t.Fatalf("ожидался локальный форвардер AntiDPI DNS 56256:\n%s", c)
	}
	if !strings.Contains(c, "nftset=/youtube.com/googlevideo.com/4#ip#sirin#antidpi_cidrs\n") {
		t.Fatalf("ожидался nftset для antidpi_cidrs:\n%s", c)
	}
	if strings.Contains(c, "force_vpn_cidrs") {
		t.Fatalf("AntiDPI не должен направлять трафик сразу в force_vpn_cidrs")
	}
}

type resetRemoteConn struct {
	net.Conn
}

func (r *resetRemoteConn) Read([]byte) (int, error) {
	return 0, syscall.ECONNRESET
}

func TestPipeConnWithStallDetect_EarlyTCPReset(t *testing.T) {
	c1, clientApp := net.Pipe()
	c2, remoteSrv := net.Pipe()
	defer clientApp.Close()
	defer remoteSrv.Close()

	pool := sync.Pool{
		New: func() interface{} {
			b := make([]byte, 4096)
			return &b
		},
	}

	var failed atomic.Bool
	var failedBytes atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Большой stallTimeout (5s), чтобы убедиться, что срабатывает именно ECONNRESET, а не таймер.
		pipeConnWithStallDetect(c1, &resetRemoteConn{Conn: c2}, &pool, 1024, 5*time.Second, func(totalRx int64) {
			failed.Store(true)
			failedBytes.Store(totalRx)
		})
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatalf("pipeConnWithStallDetect должен был немедленно завершить соединение при раннем ECONNRESET")
	}

	if !failed.Load() || failedBytes.Load() != 1024 {
		t.Fatalf("ожидался вызов onStall с 1024 байтами при раннем ECONNRESET, получено failed=%v bytes=%d", failed.Load(), failedBytes.Load())
	}
}

func TestPipeConnWithStallDetect_LateTCPResetIgnored(t *testing.T) {
	c1, clientApp := net.Pipe()
	c2, remoteSrv := net.Pipe()
	defer clientApp.Close()
	defer remoteSrv.Close()

	pool := sync.Pool{
		New: func() interface{} {
			b := make([]byte, 4096)
			return &b
		},
	}

	var failed atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		pipeConnWithStallDetect(c1, &resetRemoteConn{Conn: c2}, &pool, 128*1024, 5*time.Second, func(totalRx int64) {
			failed.Store(true)
		})
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatalf("pipeConnWithStallDetect должен был завершиться при ECONNRESET")
	}

	if failed.Load() {
		t.Fatalf("поздний ECONNRESET (> 64 КБ) не должен вызывать fallback на VPN")
	}
}

func TestPromoteDomainGroupToVPN_RePromotesAfterTTL(t *testing.T) {
	server := NewAntiDPIServer(DefaultAntiDPIConfig())
	t0 := time.Now()
	server.promoteDomainGroupToVPN("googlevideo.com", t0)

	expVal, ok := server.promotedDomains.Load("googlevideo.com")
	if !ok {
		t.Fatalf("ожидалась запись googlevideo.com в promotedDomains")
	}
	exp1, ok := expVal.(time.Time)
	if !ok || !exp1.Equal(t0.Add(WildcardBlockedTTL)) {
		t.Fatalf("ожидалось время истечения %v, получено %v", t0.Add(WildcardBlockedTTL), expVal)
	}

	// После истечения WildcardBlockedTTL повторный вызов должен обновить срок
	t1 := t0.Add(WildcardBlockedTTL + time.Minute)
	server.promoteDomainGroupToVPN("googlevideo.com", t1)
	expVal2, _ := server.promotedDomains.Load("googlevideo.com")
	exp2 := expVal2.(time.Time)
	if !exp2.Equal(t1.Add(WildcardBlockedTTL)) {
		t.Fatalf("после истечения TTL ожидалось обновление до %v, получено %v", t1.Add(WildcardBlockedTTL), exp2)
	}
}
