package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sirin/engine/zapret"
)

func TestFlowOffloadNftablesGeneration(t *testing.T) {
	hw := generateFlowOffloadRules("br-lan", "eth1", "sirin0", true)
	if !strings.Contains(hw, "flags offload") ||
		!strings.Contains(hw, "priority 15;") ||
		!strings.Contains(hw, `ct state established meta mark 0x00000002 ip protocol { tcp, udp } flow add @ft`) {
		t.Fatalf("unexpected hardware flow offload rules:\n%s", hw)
	}
	if strings.Contains(hw, "priority -5") || strings.Contains(hw, "meta mark != 0x00000001") {
		t.Fatalf("legacy unsafe priority or mark check still present:\n%s", hw)
	}
	sw := generateFlowOffloadRules("br-lan", "eth1", "sirin0", false)
	if strings.Contains(sw, "flags offload") {
		t.Fatalf("software flow offload should not have flags offload:\n%s", sw)
	}
	if !isPPPoEOrTunnelWAN("pppoe-wan") || !isPPPoEOrTunnelWAN("l2tp-vpn") || isPPPoEOrTunnelWAN("eth1") {
		t.Fatalf("isPPPoEOrTunnelWAN classification mismatch")
	}
}

func TestNftablesPSNSTUNViaVPNAndDirectExcludes(t *testing.T) {
	ad := DefaultAntiDPIConfig()
	ad.Enabled = false
	rules := generateNftablesRules("sirin0", "br-lan", "bypass", []string{"192.168.1.0/24"}, []string{"77.88.8.0/24"}, "", nil, nil, DefaultOpSecOptions(), ad)
	wantRule := `ip daddr != @split_cidrs udp dport { 3478, 3479, 3480 } meta mark set 0x00000001 return`
	if !strings.Contains(rules, wantRule) {
		t.Fatalf("expected PSN STUN VPN rule %q in nftables:\n%s", wantRule, rules)
	}
	for _, dom := range []string{"playstation.com", "playstation.net", "sonyentertainmentnetwork.com"} {
		found := false
		for _, ex := range PlayStationDirectWANDomains {
			if ex == dom {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected %q in PlayStationDirectWANDomains: %v", dom, PlayStationDirectWANDomains)
		}
	}
}

func TestNftablesInputProtectsWebUI8090(t *testing.T) {
	ad := DefaultAntiDPIConfig()
	ad.Enabled = false
	rules := generateNftablesRules("sirin0", "br-lan", "bypass", []string{"192.168.1.0/24"}, nil, "", nil, nil, DefaultOpSecOptions(), ad)
	for _, want := range []string{
		"chain input {",
		`iifname "br-lan" tcp dport 8090 accept`,
		`iifname "lo" tcp dport 8090 accept`,
		`tcp dport 8090 drop`,
	} {
		if !strings.Contains(rules, want) {
			t.Fatalf("expected %q in nftables rules:\n%s", want, rules)
		}
	}
}

func TestPerServiceZapretAutoTune(t *testing.T) {
	probe := func(ctx context.Context, targetAddr, sni string, strat zapret.StrategyID) (time.Duration, bool) {
		switch sni {
		case "www.youtube.com":
			return 0, false // YouTube заблокирован полностью
		case "discord.com":
			if strat == zapret.StrategyOOBSplit {
				return 35 * time.Millisecond, true
			}
			return 0, false
		case "instagram.com":
			if strat == zapret.StrategyFakeLowTTLSplit {
				return 60 * time.Millisecond, true
			}
			return 0, false
		default:
			return 0, false
		}
	}
	prof := selectPerServiceStrategies(context.Background(), map[string][2]string{
		"youtube":   {"198.51.100.1:443", "www.youtube.com"},
		"discord":   {"198.51.100.2:443", "discord.com"},
		"instagram": {"198.51.100.3:443", "instagram.com"},
	}, probe)

	if prof.YouTubeOK {
		t.Fatalf("expected YouTubeOK=false")
	}
	if !prof.DiscordOK || prof.Services["discord"].Strategy != "oob_tlsrec_split" {
		t.Fatalf("expected discord -> oob_tlsrec_split, got %+v", prof.Services["discord"])
	}
	if !prof.Services["instagram"].OK || prof.Services["instagram"].Strategy != "fake_lowttl_multisplit" {
		t.Fatalf("expected instagram -> fake_lowttl_multisplit, got %+v", prof.Services["instagram"])
	}
}

func TestWebUIServerAndLiveDomainOverride(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "client.toml")
	_ = os.WriteFile(cfgPath, []byte("gateway = \"crp.guseynovia.ru\"\npassword = \"\"\n"), 0600)

	sd := NewSmartDNSServer(SmartDNSConfig{})
	srv := NewWebUIServer(cfgPath, 8090, func() *SmartDNSServer { return sd })
	h := srv.Handler()

	// 1. Главная страница Web UI отдаётся с вшитым HTML
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sirin VPN") {
		t.Fatalf("expected Web UI HTML, got code=%d", rec.Code)
	}

	// 2. Live Feed + мгновенное переопределение домена в 1 клик
	GlobalLiveFeed.Record("192.168.1.50", "example-ai.com", "direct", "test")
	reqLive := httptest.NewRequest(http.MethodGet, "/api/live", nil)
	recLive := httptest.NewRecorder()
	h.ServeHTTP(recLive, reqLive)
	if recLive.Code != http.StatusOK || !strings.Contains(recLive.Body.String(), "example-ai.com") {
		t.Fatalf("expected example-ai.com in /api/live, got: %s", recLive.Body.String())
	}

	body, _ := json.Marshal(map[string]string{"domain": "example-ai.com", "action": "vpn"})

	// 2a. POST без X-Requested-With должен отклоняться (CSRF)
	reqNoCSRF := httptest.NewRequest(http.MethodPost, "/api/domain-override", bytes.NewReader(body))
	recNoCSRF := httptest.NewRecorder()
	h.ServeHTTP(recNoCSRF, reqNoCSRF)
	if recNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF header, got %d", recNoCSRF.Code)
	}

	// 2b. POST с чужим Origin должен отклоняться (CSRF)
	reqBadOrigin := httptest.NewRequest(http.MethodPost, "http://192.168.1.1:8090/api/domain-override", bytes.NewReader(body))
	reqBadOrigin.Header.Set("X-Requested-With", "SirinWebUI")
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	recBadOrigin := httptest.NewRecorder()
	h.ServeHTTP(recBadOrigin, reqBadOrigin)
	if recBadOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on mismatched Origin, got %d", recBadOrigin.Code)
	}

	// 2c. Валидный POST с X-Requested-With и совпадающим Origin
	reqOv := httptest.NewRequest(http.MethodPost, "http://192.168.1.1:8090/api/domain-override", bytes.NewReader(body))
	reqOv.Header.Set("X-Requested-With", "SirinWebUI")
	reqOv.Header.Set("Origin", "http://192.168.1.1:8090")
	recOv := httptest.NewRecorder()
	h.ServeHTTP(recOv, reqOv)
	if recOv.Code != http.StatusOK {
		t.Fatalf("domain override failed: %d %s", recOv.Code, recOv.Body.String())
	}
	if got := sd.classifyDomain("example-ai.com"); got != dnsRouteForceVPN {
		t.Fatalf("expected SmartDNS to immediately classify example-ai.com as ForceVPN, got %v", got)
	}

	// 3. Переключение того же домена vpn -> direct -> block должно удалять его из остальных списков
	for _, act := range []string{"direct", "block"} {
		b, _ := json.Marshal(map[string]string{"domain": "example-ai.com", "action": act})
		req2 := httptest.NewRequest(http.MethodPost, "/api/domain-override", bytes.NewReader(b))
		req2.Header.Set("X-Requested-With", "SirinWebUI")
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("override %s failed: %d %s", act, rec2.Code, rec2.Body.String())
		}
	}
	cfgAfter, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfgAfter.ForceVPN != nil && len(cfgAfter.ForceVPN.Domains) != 0 {
		t.Fatalf("expected ForceVPN.Domains to be cleaned, got %v", cfgAfter.ForceVPN.Domains)
	}
	if cfgAfter.SplitTunnel != nil && len(cfgAfter.SplitTunnel.Domains) != 0 {
		t.Fatalf("expected SplitTunnel.Domains to be cleaned, got %v", cfgAfter.SplitTunnel.Domains)
	}
	if cfgAfter.DNSFilter == nil || len(cfgAfter.DNSFilter.CustomBlock) != 1 || cfgAfter.DNSFilter.CustomBlock[0] != "example-ai.com" {
		t.Fatalf("expected example-ai.com only in DNSFilter.CustomBlock, got %+v", cfgAfter.DNSFilter)
	}
}

func TestWebUIConfigNoPlaintextSecretAndDeviceReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "client.toml")
	secret := "11111111-2222-4333-8444-555555555555"
	_ = os.WriteFile(cfgPath, []byte("gateway = \"crp.guseynovia.ru\"\nlan_interface = \"br-lan99\"\npassword = \""+secret+"\"\n"), 0600)

	// Bind address must never be 0.0.0.0; fallback to 127.0.0.1 when LAN interface is unavailable
	if addr := resolveWebUIBindAddr(cfgPath, 8090); addr != "127.0.0.1:8090" {
		t.Fatalf("expected 127.0.0.1:8090 fallback, got %q", addr)
	}

	reloaded := false
	srv := NewWebUIServer(cfgPath, 8090, nil)
	srv.onReload = func() { reloaded = true }
	h := srv.Handler()

	// GET /api/config must NOT expose plaintext password
	recGet := httptest.NewRecorder()
	h.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /api/config failed: %d", recGet.Code)
	}
	if strings.Contains(recGet.Body.String(), secret) {
		t.Fatalf("GET /api/config leaked plaintext password: %s", recGet.Body.String())
	}
	var cfgResp map[string]any
	if err := json.Unmarshal(recGet.Body.Bytes(), &cfgResp); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if cfgResp["password"] != "" || cfgResp["password_set"] != true {
		t.Fatalf("expected password=\"\" and password_set=true, got %+v", cfgResp)
	}

	// POST /api/config with empty password must keep existing secret
	reqPost := httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{"password":"","kill_switch":true}`))
	reqPost.Header.Set("X-Requested-With", "SirinWebUI")
	recPost := httptest.NewRecorder()
	h.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusOK {
		t.Fatalf("POST /api/config failed: %d %s", recPost.Code, recPost.Body.String())
	}
	cfgLoaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfgLoaded.Password != secret {
		t.Fatalf("empty password overwrote existing secret: got %q", cfgLoaded.Password)
	}

	// POST /api/devices/policy must trigger in-process reload callback
	reqPol := httptest.NewRequest(http.MethodPost, "/api/devices/policy", strings.NewReader(`{"mac":"aa:bb:cc:dd:ee:ff","name":"Phone","policy":"vpn"}`))
	reqPol.Header.Set("X-Requested-With", "SirinWebUI")
	recPol := httptest.NewRecorder()
	h.ServeHTTP(recPol, reqPol)
	if recPol.Code != http.StatusOK {
		t.Fatalf("POST /api/devices/policy failed: %d %s", recPol.Code, recPol.Body.String())
	}
	if !reloaded {
		t.Fatalf("expected handleDevicePolicy to trigger reload callback")
	}

	// Embedded HTML must use escHtml and delegated data-* handlers, never inline onclick with domain/mac
	html := string(embeddedWebUIHTML)
	for _, mustHave := range []string{"function escHtml(", "X-Requested-With", "SirinWebUI", "data-override-domain", "data-dev-mac", "password_set"} {
		if !strings.Contains(html, mustHave) {
			t.Fatalf("expected %q in embedded webui/index.html", mustHave)
		}
	}
	for _, mustNotHave := range []string{`onclick="overrideDom(`, `onclick="setDevPol(`} {
		if strings.Contains(html, mustNotHave) {
			t.Fatalf("found unsafe inline handler %q in embedded webui/index.html", mustNotHave)
		}
	}
}
