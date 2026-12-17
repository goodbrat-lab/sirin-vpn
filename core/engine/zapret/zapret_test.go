package zapret

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"math/big"
	"net"
	"testing"
	"time"
)

func TestBuildAndExtractSNI(t *testing.T) {
	ch := BuildFakeClientHello("www.instagram.com")
	sni, offset := ExtractSNI(ch)
	if sni != "www.instagram.com" {
		t.Fatalf("expected sni 'www.instagram.com', got %q", sni)
	}
	if offset <= 5 || offset+len(sni) > len(ch) {
		t.Fatalf("invalid offset %d for len %d", offset, len(ch))
	}
}

func TestMultiSplitTLSRecordsValid(t *testing.T) {
	ch := BuildFakeClientHello("rr1---sn-gvnuxaxjvh-n8me.googlevideo.com")
	sni, offset := ExtractSNI(ch)

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var received bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := c2.Read(buf)
			if n > 0 {
				received.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	if err := MultiSplitTLSRecordAndSend(c1, ch, sni, offset); err != nil {
		t.Fatalf("MultiSplitTLSRecordAndSend failed: %v", err)
	}
	_ = c1.Close()
	<-done

	// Проверяем, что получено ровно 3 валидных TLS Record, которые при склейке payload дают исходный ClientHello
	raw := received.Bytes()
	var reassembled []byte
	records := 0
	for pos := 0; pos < len(raw); {
		if pos+5 > len(raw) {
			t.Fatalf("truncated record header at %d", pos)
		}
		if raw[pos] != 0x16 {
			t.Fatalf("expected 0x16 handshake record at %d, got 0x%02x", pos, raw[pos])
		}
		rlen := int(binary.BigEndian.Uint16(raw[pos+3 : pos+5]))
		if pos+5+rlen > len(raw) {
			t.Fatalf("record length %d exceeds buffer at %d", rlen, pos)
		}
		reassembled = append(reassembled, raw[pos+5:pos+5+rlen]...)
		pos += 5 + rlen
		records++
	}
	if records != 3 {
		t.Fatalf("expected 3 TLS records from MultiSplit, got %d", records)
	}
	if !bytes.Equal(reassembled, ch[5:]) {
		t.Fatalf("reassembled ClientHello body does not match original")
	}
}

func TestAutoStrategyPromotionAndFallback(t *testing.T) {
	eng := NewEngine(nil)
	ch := BuildFakeClientHello("www.instagram.com")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()

	// Сценарий 1: первая стратегия (StrategyTLSRecSplit) сбрасывается (возвращает TLS Alert 0x15),
	// а вторая стратегия (StrategyOOBSplit) возвращает валидный ServerHello (0x16 0x03 0x03 ...).
	calls := 0
	go func() {
		for {
			cServer, err := ln.Accept()
			if err != nil {
				return
			}
			calls++
			attempt := calls
			go func(c net.Conn, att int) {
				defer c.Close()
				buf := make([]byte, 2048)
				_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				// Даём клиенту дописать все сегменты
				time.Sleep(15 * time.Millisecond)
				_, _ = c.Read(buf)
				if att == 1 {
					// Имитируем блокировку первой стратегии со стороны ТСПУ (TLS Alert)
					_, _ = c.Write([]byte{0x15, 0x03, 0x03, 0x00, 0x02, 0x02, 0x28})
					time.Sleep(30 * time.Millisecond)
					return
				}
				// На второй стратегии отдаём валидный ServerHello и вычитываем остаток буфера,
				// чтобы Winsock не послал TCP RST при закрытии сокета с непрочитанными OOB/сегментами.
				_, _ = c.Write([]byte{0x16, 0x03, 0x03, 0x00, 0x05, 0x02, 0x00, 0x00, 0x01, 0x00})
				_ = c.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
				for {
					if _, rerr := c.Read(buf); rerr != nil {
						break
					}
				}
			}(cServer, attempt)
		}
	}()

	dialFunc := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}

	conn, reply, err := eng.DialAndDesync(context.Background(), dialFunc, "157.240.20.174:443", ch, 2, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("expected DialAndDesync to succeed on 2nd strategy, got err: %v", err)
	}
	_ = conn.Close()
	if len(reply) == 0 || reply[0] != 0x16 {
		t.Fatalf("expected valid ServerHello reply")
	}
	if calls != 2 {
		t.Fatalf("expected 2 strategy attempts, got %d", calls)
	}
	if pref := eng.PreferredStrategy("instagram.com"); pref != StrategyOOBSplit {
		t.Fatalf("expected StrategyOOBSplit to be promoted as preferred for instagram.com, got %v", pref)
	}
}

func TestForceVPNYouTubeAndDNSSnooping(t *testing.T) {
	eng := NewEngine(nil)

	if !IsForceVPNDomain("rr1---sn-gvnuxaxjvh-n8me.googlevideo.com") {
		t.Fatalf("expected googlevideo subdomain to be ForceVPN")
	}
	if !IsForceVPNDomain("www.youtube.com.") {
		t.Fatalf("expected youtube.com to be ForceVPN")
	}
	if IsForceVPNDomain("vk.com") {
		t.Fatalf("vk.com must not be ForceVPN")
	}

	// 1. DNS Snooping должен мгновенно кэшировать IP для googlevideo.com и продвинуть всю группу YouTube
	eng.RecordDNSResolvedIPs("rr3---sn-abc.googlevideo.com.", []net.IP{net.IPv4(173, 194, 76, 12)})
	if !eng.IsIPFallbackActive(net.IPv4(173, 194, 76, 12)) {
		t.Fatalf("expected resolved googlevideo IP to be active in VPN fallback cache")
	}
	if !eng.IsIPFallbackActive(net.IPv4(173, 194, 76, 99)) {
		t.Fatalf("expected /24 subnet of googlevideo IP to be active in VPN fallback cache")
	}
	if !eng.IsFallbackActive("i.ytimg.com", "", "ytimg.com") {
		t.Fatalf("expected related YouTube group domain ytimg.com to be promoted to VPN fallback")
	}

	// Обычные домены не должны попадать в VPN-кэш через DNS Snooping
	eng.RecordDNSResolvedIPs("vk.com.", []net.IP{net.IPv4(87, 240, 137, 158)})
	if eng.IsIPFallbackActive(net.IPv4(87, 240, 137, 158)) {
		t.Fatalf("vk.com IP must not be added to VPN fallback cache")
	}

	// 2. DialAndDesync для googlevideo.com НЕ должен звонить в WAN (избегаем 112 B/s троттлинга ТСПУ)
	dialCalled := false
	dialFunc := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCalled = true
		return nil, context.DeadlineExceeded
	}
	ch := BuildFakeClientHello("rr5---sn-xyz.googlevideo.com")
	eng2 := NewEngine(nil)
	_, _, err := eng2.DialAndDesync(context.Background(), dialFunc, "142.250.74.202:443", ch, 2, 200*time.Millisecond)
	if err == nil {
		t.Fatalf("expected DialAndDesync to reject direct WAN for googlevideo.com")
	}
	if dialCalled {
		t.Fatalf("DialAndDesync must not dial WAN for ForceVPN domain googlevideo.com")
	}
	if !eng2.IsIPFallbackActive(net.IPv4(142, 250, 74, 202)) {
		t.Fatalf("expected target IP to be recorded in VPN fallback cache for next L3 fast-path SYN")
	}
}

func TestBuildRawFakeTCPv4Packet_MD5SigAndBadSeq(t *testing.T) {
	payload := BuildFakeClientHello("www.vk.com")
	srcIP := [4]byte{192, 168, 1, 10}
	dstIP := [4]byte{104, 18, 32, 7}
	baseSeq := uint32(100000)
	baseAck := uint32(200000)

	// 1. MD5 Signature (Option 19) + exact seq + badsum
	pktMD5 := buildRawFakeTCPv4Packet(srcIP, dstIP, 54321, 443, baseSeq, baseAck, 4, payload, false, true)
	if len(pktMD5) != 20+40+len(payload) {
		t.Fatalf("expected pktMD5 len %d, got %d", 20+40+len(payload), len(pktMD5))
	}
	if pktMD5[8] != 4 {
		t.Fatalf("expected TTL 4, got %d", pktMD5[8])
	}
	tcpMD5 := pktMD5[20:]
	if gotSeq := binary.BigEndian.Uint32(tcpMD5[4:8]); gotSeq != baseSeq {
		t.Fatalf("expected exact seq %d, got %d", baseSeq, gotSeq)
	}
	if dataOff := int(tcpMD5[12]>>4) * 4; dataOff != 40 {
		t.Fatalf("expected TCP header len 40 with MD5 option, got %d", dataOff)
	}
	if tcpMD5[20] != 19 || tcpMD5[21] != 18 {
		t.Fatalf("expected TCP MD5 option (kind=19, len=18), got kind=%d len=%d", tcpMD5[20], tcpMD5[21])
	}
	badsum := binary.BigEndian.Uint16(tcpMD5[16:18])
	tcpCopy := make([]byte, len(tcpMD5))
	copy(tcpCopy, tcpMD5)
	tcpCopy[16] = 0
	tcpCopy[17] = 0
	realSum := tcpIPv4Checksum(srcIP, dstIP, tcpCopy)
	if badsum != realSum^0x1234 {
		t.Fatalf("expected badsum 0x%04x (real 0x%04x ^ 0x1234), got 0x%04x", realSum^0x1234, realSum, badsum)
	}
	if badsum == realSum {
		t.Fatalf("badsum must differ from valid TCP checksum 0x%04x", realSum)
	}

	// Verify IPv4 header checksum is valid
	var ipSum uint32
	for i := 0; i < 20; i += 2 {
		ipSum += uint32(binary.BigEndian.Uint16(pktMD5[i : i+2]))
	}
	for (ipSum >> 16) > 0 {
		ipSum = (ipSum & 0xffff) + (ipSum >> 16)
	}
	if uint16(ipSum) != 0xffff {
		t.Fatalf("invalid IPv4 header checksum: 0x%04x", ipSum)
	}

	// Verify IP.ID is randomized across packets (not static 0x1337)
	allSame := true
	firstID := binary.BigEndian.Uint16(pktMD5[4:6])
	for i := 0; i < 8; i++ {
		p := buildRawFakeTCPv4Packet(srcIP, dstIP, 54321, 443, baseSeq, baseAck, 4, payload, false, true)
		if binary.BigEndian.Uint16(p[4:6]) != firstID {
			allSame = false
			break
		}
	}
	if allSame {
		t.Fatalf("expected randomized IP.ID, got identical 0x%04x across 8 packets", firstID)
	}

	// 2. BadSeq (seq - 10000) + TTL=6 + badsum
	pktBadSeq := buildRawFakeTCPv4Packet(srcIP, dstIP, 54321, 443, baseSeq, baseAck, 6, payload, true, false)
	if len(pktBadSeq) != 20+20+len(payload) {
		t.Fatalf("expected pktBadSeq len %d, got %d", 20+20+len(payload), len(pktBadSeq))
	}
	if pktBadSeq[8] != 6 {
		t.Fatalf("expected TTL 6, got %d", pktBadSeq[8])
	}
	tcpBad := pktBadSeq[20:]
	if gotSeq := binary.BigEndian.Uint32(tcpBad[4:8]); gotSeq != baseSeq-10000 {
		t.Fatalf("expected badseq %d, got %d", baseSeq-10000, gotSeq)
	}
}

func TestFakeQUICInitialAndHTTPBlockRedirect(t *testing.T) {
	q0 := buildFakeQUICInitialPacket(0)
	q1 := buildFakeQUICInitialPacket(1)
	if len(q0) < 72 || len(q1) <= len(q0) {
		t.Fatalf("expected varied non-trivial QUIC fake lengths, got %d and %d", len(q0), len(q1))
	}
	if q0[0] != 0xc3 || q0[4] != 0x01 {
		t.Fatalf("unexpected QUIC v1 Initial header: %x", q0[:5])
	}
	if bytes.Equal(q0[24:], make([]byte, len(q0)-24)) {
		t.Fatalf("expected non-zero fake QUIC payload")
	}

	blockRedirect := []byte("HTTP/1.1 302 Found\r\nLocation: http://warning.rt.ru/?id=123\r\n\r\n")
	if !isInvalidServerResponse(false, blockRedirect) {
		t.Fatalf("expected ISP 302 warning redirect to be detected as invalid server response")
	}
	normalRedirect := []byte("HTTP/1.1 302 Found\r\nLocation: https://example.com/login\r\n\r\n")
	if isInvalidServerResponse(false, normalRedirect) {
		t.Fatalf("normal 302 redirect must not be treated as ISP block page")
	}
}

func testSelfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "example.com"},
		DNSNames:     []string{"example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
}

func TestBuildFakeClientHello_AcceptedByTLSServer(t *testing.T) {
	cert := testSelfSignedCert(t)
	for _, tc := range []struct {
		name   string
		minVer uint16
		maxVer uint16
	}{
		{"TLS1.2", tls.VersionTLS12, tls.VersionTLS12},
		{"TLS1.3", tls.VersionTLS13, tls.VersionTLS13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cClient, cServer := net.Pipe()
			defer cClient.Close()
			defer cServer.Close()

			go func() {
				srv := tls.Server(cServer, &tls.Config{
					Certificates: []tls.Certificate{cert},
					MinVersion:   tc.minVer,
					MaxVersion:   tc.maxVer,
				})
				_ = srv.SetDeadline(time.Now().Add(2 * time.Second))
				_ = srv.Handshake()
			}()

			ch := BuildFakeClientHello("example.com")
			if _, err := cClient.Write(ch); err != nil {
				t.Fatalf("write ClientHello: %v", err)
			}
			_ = cClient.SetReadDeadline(time.Now().Add(2 * time.Second))
			reply := make([]byte, 4096)
			n, err := cClient.Read(reply)
			if err != nil || n < 5 {
				t.Fatalf("read ServerHello failed: n=%d err=%v", n, err)
			}
			if reply[0] != 0x16 {
				t.Fatalf("expected TLS Handshake ServerHello (0x16), got 0x%02x (bytes=%x)", reply[0], reply[:min(n, 16)])
			}
			if isInvalidServerResponse(true, reply[:n]) {
				t.Fatalf("ServerHello was rejected by isInvalidServerResponse")
			}
		})
	}
}

func TestOOBAndFakeSplit_NoDoubleSend(t *testing.T) {
	ch := BuildFakeClientHello("www.instagram.com")
	sni, offset := ExtractSNI(ch)

	for _, tc := range []struct {
		name string
		fn   func(net.Conn) error
	}{
		{"OOBSplit", func(c net.Conn) error { return OOBSplitTLSRecordAndSend(c, ch, sni, offset) }},
		{"FakeLowTTLSplit", func(c net.Conn) error { return FakeLowTTLSplitAndSend(c, ch, sni, offset) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()

			var received bytes.Buffer
			done := make(chan struct{})
			go func() {
				defer close(done)
				buf := make([]byte, 4096)
				for {
					n, err := c2.Read(buf)
					if n > 0 {
						received.Write(buf[:n])
					}
					if err != nil {
						return
					}
				}
			}()

			if err := tc.fn(c1); err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			_ = c1.Close()
			<-done

			raw := received.Bytes()
			var reassembled []byte
			for pos := 0; pos < len(raw); {
				if pos+5 > len(raw) || raw[pos] != 0x16 {
					t.Fatalf("invalid TLS record at %d", pos)
				}
				rlen := int(binary.BigEndian.Uint16(raw[pos+3 : pos+5]))
				if pos+5+rlen > len(raw) {
					t.Fatalf("truncated TLS record at %d", pos)
				}
				reassembled = append(reassembled, raw[pos+5:pos+5+rlen]...)
				pos += 5 + rlen
			}
			if !bytes.Equal(reassembled, ch[5:]) {
				t.Fatalf("reassembled payload len=%d does not match original len=%d", len(reassembled), len(ch[5:]))
			}
		})
	}
}
