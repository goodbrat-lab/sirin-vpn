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
		!strings.Contains(hw, `meta mark != 0x00000001 oifname != "sirin0"`) ||
		!strings.Contains(hw, "flow add @ft") {
		t.Fatalf("unexpected hardware flow offload rules:\n%s", hw)
	}
	sw := generateFlowOffloadRules("br-lan", "eth1", "sirin0", false)
	if strings.Contains(sw, "flags offload") {
		t.Fatalf("software flow offload should not have flags offload:\n%s", sw)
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
	reqOv := httptest.NewRequest(http.MethodPost, "/api/domain-override", bytes.NewReader(body))
	recOv := httptest.NewRecorder()
	h.ServeHTTP(recOv, reqOv)
	if recOv.Code != http.StatusOK {
		t.Fatalf("domain override failed: %d %s", recOv.Code, recOv.Body.String())
	}
	if got := sd.classifyDomain("example-ai.com"); got != dnsRouteForceVPN {
		t.Fatalf("expected SmartDNS to immediately classify example-ai.com as ForceVPN, got %v", got)
	}
}
