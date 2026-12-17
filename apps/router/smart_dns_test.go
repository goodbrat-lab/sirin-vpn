package main

import (
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"testing"
)

func buildTestDNSQuery(txID uint16, qname string, qtype uint16) []byte {
	pkt := make([]byte, 12)
	binary.BigEndian.PutUint16(pkt[0:2], txID)
	binary.BigEndian.PutUint16(pkt[2:4], 0x0100) // RD=1
	binary.BigEndian.PutUint16(pkt[4:6], 1)      // QDCOUNT=1
	for _, lbl := range strings.Split(qname, ".") {
		pkt = append(pkt, byte(len(lbl)))
		pkt = append(pkt, []byte(lbl)...)
	}
	pkt = append(pkt, 0x00)
	tail := make([]byte, 4)
	binary.BigEndian.PutUint16(tail[0:2], qtype)
	binary.BigEndian.PutUint16(tail[2:4], 1) // IN
	return append(pkt, tail...)
}

func TestSmartDNSClassificationAndPolicies(t *testing.T) {
	srv := NewSmartDNSServer(SmartDNSConfig{
		BlockDoH:         true,
		BlockDomains:     []string{"ads.example.com"},
		PSNProxyDomains:  []string{"playstation.net"},
		DirectWANDomains: []string{"dl.playstation.net"},
		ForceVPNDomains:  []string{"openai.com"},
		AntiDPIDomains:   []string{"youtube.com", "googlevideo.com"},
		SplitDomains:     []string{"custom.org"},
		SplitMode:        "bypass",
	})

	cases := []struct {
		host string
		want smartDNSRouteKind
	}{
		{"sub.ads.example.com", dnsRouteBlock},
		{"use-application-dns.net", dnsRouteBlock},
		{"auth.playstation.net", dnsRoutePSNProxy},
		{"api.openai.com", dnsRouteForceVPN},
		{"rr1.sn.googlevideo.com", dnsRouteAntiDPI},
		{"sub.custom.org", dnsRouteSplit},
		{"example.org", dnsRouteDefault},
	}
	for _, tc := range cases {
		if got := srv.classifyDomain(tc.host); got != tc.want {
			t.Errorf("classifyDomain(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}

	// Проверяем единый конфиг dnsmasq
	conf := srv.BuildDnsmasqConfig()
	if !strings.Contains(conf, "127.0.0.1#56353") || !strings.Contains(conf, "openai.com") || !strings.Contains(conf, "use-application-dns.net") {
		t.Fatalf("unexpected unified dnsmasq config:\n%s", conf)
	}
}

func TestSmartDNSCacheReplyAndNftBatcher(t *testing.T) {
	srv := NewSmartDNSServer(SmartDNSConfig{Port: 56353})

	// 1. Парсинг вопроса и NXDOMAIN / NOERROR
	q := buildTestDNSQuery(0x1234, "use-application-dns.net", 1)
	name, qtype, ok := parseDNSQuestion(q)
	if !ok || name != "use-application-dns.net" || qtype != 1 {
		t.Fatalf("parseDNSQuestion failed: ok=%v name=%q qtype=%d", ok, name, qtype)
	}
	nx := buildDNSReplyHeader(q, 3)
	if len(nx) < 12 || nx[0] != 0x12 || nx[1] != 0x34 || (nx[3]&0x0f) != 3 {
		t.Fatalf("expected valid NXDOMAIN reply")
	}

	// 2. Кэш с подменой Transaction ID
	fakeReply := buildDNSReplyHeader(q, 0)
	srv.cachePut("1|youtube.com", fakeReply)
	q2 := buildTestDNSQuery(0xABCD, "youtube.com", 1)
	cached := srv.cacheGet("1|youtube.com", q2)
	if len(cached) < 2 || cached[0] != 0xAB || cached[1] != 0xCD {
		t.Fatalf("expected cache hit with rewritten txID 0xABCD")
	}

	// 3. Батчер nftables объединяет IP из нескольких наборов в 1 атомарный скрипт
	var appliedScript string
	srv.nftApplyFunc = func(script string) error {
		appliedScript = script
		return nil
	}
	srv.enqueueNftIPs("antidpi_cidrs", []net.IP{net.ParseIP("142.250.1.1"), net.ParseIP("142.250.1.2")}, "5m")
	srv.enqueueNftIPs("force_vpn_cidrs", []net.IP{net.ParseIP("104.18.1.1")}, "30m")
	srv.flushNftBatch()

	if !strings.Contains(appliedScript, "add element ip sirin antidpi_cidrs { 142.250.1.1 timeout 5m, 142.250.1.2 timeout 5m }") ||
		!strings.Contains(appliedScript, "add element ip sirin force_vpn_cidrs { 104.18.1.1 timeout 30m }") {
		t.Fatalf("unexpected nft batch script:\n%s", appliedScript)
	}
	if srv.SnapshotStats().NftBatches != 1 {
		t.Fatalf("expected NftBatches=1, got %d", srv.SnapshotStats().NftBatches)
	}
}

func TestSmartDNSAddDynamicRuleFlushesSubdomainsAndNftKnownLifecycle(t *testing.T) {
	srv := NewSmartDNSServer(SmartDNSConfig{Port: 56353})
	q := buildTestDNSQuery(0x1111, "example.com", 1)
	rep := buildDNSReplyHeader(q, 0)

	srv.cachePut("1|example.com", rep)
	srv.cachePut("1|api.example.com", rep)
	srv.cachePut("16|cdn.example.com", rep)
	srv.cachePut("1|other.com", rep)

	srv.AddDynamicRule("example.com", "vpn")

	if srv.cacheGet("1|example.com", q) != nil || srv.cacheGet("1|api.example.com", q) != nil || srv.cacheGet("16|cdn.example.com", q) != nil {
		t.Fatalf("expected AddDynamicRule to flush domain and subdomains across qtypes")
	}
	if srv.cacheGet("1|other.com", q) == nil {
		t.Fatalf("expected unrelated domain to remain cached")
	}

	// Failed nftApplyFunc must NOT mark nftKnown
	srv.nftApplyFunc = func(script string) error { return errors.New("nft failed") }
	if !srv.enqueueNftIPs("force_vpn_cidrs", []net.IP{net.ParseIP("1.2.3.4")}, "30m") {
		t.Fatalf("expected IP to be enqueued")
	}
	srv.flushNftBatch()
	if !srv.enqueueNftIPs("force_vpn_cidrs", []net.IP{net.ParseIP("1.2.3.4")}, "30m") {
		t.Fatalf("expected failed nft batch NOT to populate nftKnown")
	}

	// Successful nftApplyFunc marks nftKnown; ClearNftKnown resets it
	srv.nftApplyFunc = func(script string) error { return nil }
	srv.flushNftBatch()
	if srv.enqueueNftIPs("force_vpn_cidrs", []net.IP{net.ParseIP("1.2.3.4")}, "30m") {
		t.Fatalf("expected IP to be deduplicated via nftKnown after successful flush")
	}
	srv.ClearNftKnown()
	if !srv.enqueueNftIPs("force_vpn_cidrs", []net.IP{net.ParseIP("1.2.3.4")}, "30m") {
		t.Fatalf("expected IP to be re-enqueued after ClearNftKnown")
	}
}
