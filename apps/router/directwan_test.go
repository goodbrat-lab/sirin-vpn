package main

import (
	"strings"
	"testing"
)

func TestAIUnlockerDirectWANRulesInNftables(t *testing.T) {
	rules := generateNftablesRules(
		"sirin0",
		"br-lan",
		"bypass",
		[]string{"192.168.1.0/24"},
		[]string{"77.88.8.8/32"},
		"",
		nil,
		nil,
		DefaultOpSecOptions(),
		DefaultAntiDPIConfig(),
		ForceVPNOptions{Enabled: true, HasDomains: true},
		PSNProxyOptions{Enabled: true, ListenPort: 56102},
		SplitDomainOptions{Enabled: true},
	)

	mustContain := []string{
		"set direct_wan_static {",
		"45.15.184.29, 46.29.165.153",
		"iifname \"br-lan\" ip daddr @direct_wan_static return",
		"iifname \"br-lan\" ip daddr @direct_wan_cidrs return",
		"ip daddr @direct_wan_static meta mark set 0x00000002 return",
		"ip daddr @direct_wan_cidrs meta mark set 0x00000002 return",
	}
	for _, want := range mustContain {
		if !strings.Contains(rules, want) {
			t.Errorf("expected nftables rules to contain %q", want)
		}
	}

	// Убеждаемся, что direct_wan_static и direct_wan_cidrs идут раньше force_vpn и antidpi в prerouting
	idxStatic := strings.Index(rules, "ip daddr @direct_wan_static meta mark set 0x00000002 return")
	idxDyn := strings.Index(rules, "ip daddr @direct_wan_cidrs meta mark set 0x00000002 return")
	idxForce := strings.Index(rules, "ip daddr @force_vpn_cidrs meta mark set 0x00000001 return")
	if idxStatic < 0 || idxDyn < 0 || idxForce < 0 || !(idxStatic < idxForce && idxDyn < idxForce) {
		t.Errorf("direct_wan rules must precede force_vpn rules (static=%d, dyn=%d, force=%d)", idxStatic, idxDyn, idxForce)
	}
}

func TestAIUnlockerSmartDNSClassificationAndWarmHosts(t *testing.T) {
	domains := mergeDirectWANDomains([]string{"dl.playstation.net"}, AIUnlockerDirectWANDomains)
	srv := NewSmartDNSServer(SmartDNSConfig{
		DirectWANDomains: domains,
		ForceVPNDomains:  []string{"openai.com", "googleapis.com"},
		AntiDPIDomains:   []string{"youtube.com"},
	})

	for _, host := range []string{
		"nova-app.eu",
		"eu2-aiu.nova-app.eu",
		"ru1.relay-aiu.nova-app.eu",
		"ag-proxy.nova-app.eu",
		"nova.gratis",
		"dl.playstation.net",
	} {
		if got := srv.classifyDomain(host); got != dnsRouteDirectWAN {
			t.Errorf("classifyDomain(%q) = %v, want dnsRouteDirectWAN", host, got)
		}
	}

	warm := AIUnlockerWarmHosts()
	if len(warm) < 20 {
		t.Fatalf("expected at least 20 AI Unlocker warm hosts, got %d", len(warm))
	}
	foundRelay := false
	foundEU2 := false
	for _, h := range warm {
		if h == "ru1.relay-aiu.nova-app.eu" {
			foundRelay = true
		}
		if h == "eu2-aiu.nova-app.eu" {
			foundEU2 = true
		}
	}
	if !foundRelay || !foundEU2 {
		t.Fatalf("expected warm hosts to include ru1.relay-aiu.nova-app.eu and eu2-aiu.nova-app.eu")
	}
}
