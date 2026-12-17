package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetricsHistoryRingBuffer(t *testing.T) {
	origPath := metricsHistoryPath
	metricsHistoryPath = filepath.Join(t.TempDir(), "metrics_24h.json")
	defer func() { metricsHistoryPath = origPath }()

	AppendMetricsSnapshot(RuntimeState{SpeedKbps: 42000, SpeedRttMs: 45, AntiDPIDirectBytes: 1024 * 1024, DNSQueries: 100, DNSCacheHits: 60}, true)
	AppendMetricsSnapshot(RuntimeState{SpeedKbps: 55000, SpeedRttMs: 38, AntiDPIDirectBytes: 2048 * 1024, DNSQueries: 150, DNSCacheHits: 95}, true)

	pts := ReadMetricsHistory()
	if len(pts) != 2 {
		t.Fatalf("expected 2 points, got %d", len(pts))
	}
	if pts[0].SpeedKbps != 42000 || pts[1].SpeedKbps != 55000 || pts[1].DNSHits != 95 {
		t.Fatalf("unexpected points: %+v", pts)
	}
}

func TestDiscoverLANDevicesAndNftablesDeviceRules(t *testing.T) {
	dir := t.TempDir()
	origLeases, origARP := dhcpLeasesPath, procNetARPPath
	dhcpLeasesPath = filepath.Join(dir, "dhcp.leases")
	procNetARPPath = filepath.Join(dir, "arp")
	defer func() {
		dhcpLeasesPath = origLeases
		procNetARPPath = origARP
	}()

	leases := "1799999999 aa:bb:cc:dd:ee:01 192.168.1.50 Apple-TV *\n" +
		"1799999999 aa:bb:cc:dd:ee:02 192.168.1.51 PS5-Console *\n"
	_ = os.WriteFile(dhcpLeasesPath, []byte(leases), 0644)
	_ = os.WriteFile(procNetARPPath, []byte("IP address HW type Flags HW address Mask Device\n"), 0644)

	rules := []DeviceRule{
		{MAC: "AA:BB:CC:DD:EE:01", Name: "Apple-TV", Policy: "vpn"},
		{MAC: "aa:bb:cc:dd:ee:02", Name: "PS5-Console", Policy: "direct"},
	}

	devs := DiscoverLANDevices(rules, "br-lan")
	if len(devs) != 2 {
		t.Fatalf("expected 2 LAN devices, got %d", len(devs))
	}
	polByMAC := map[string]string{}
	for _, d := range devs {
		polByMAC[d.MAC] = d.Policy
	}
	if polByMAC["aa:bb:cc:dd:ee:01"] != "vpn" || polByMAC["aa:bb:cc:dd:ee:02"] != "direct" {
		t.Fatalf("unexpected device policies: %+v", polByMAC)
	}

	nft := generateNftablesRules("sirin0", "br-lan", "bypass", []string{"192.168.1.0/24"}, nil, "only", nil, nil, rules)
	if !strings.Contains(nft, "ether saddr aa:bb:cc:dd:ee:01 meta mark set 0x00000001 return") {
		t.Fatalf("expected VPN MAC rule in nftables:\n%s", nft)
	}
	if !strings.Contains(nft, "ether saddr aa:bb:cc:dd:ee:02 meta mark set 0x00000002 return") {
		t.Fatalf("expected direct WAN MAC rule in nftables:\n%s", nft)
	}
}
