package main

import (
	"testing"
)

func TestIsNewerVersion(t *testing.T) {
	tests := []struct {
		remote   string
		local    string
		expected bool
	}{
		{"1.6.1", "1.6.0", true},
		{"v1.7.0", "1.6.0", true},
		{"desktop-v2.0.0", "1.6.0", true},
		{"1.6.0-1", "1.6.0", false},
		{"1.6.0", "1.6.0", false},
		{"1.5.9", "1.6.0", false},
		{"1.6.0", "1.6.1", false},
		{"2.0.0", "1.9.9", true},
		{"1.10.0", "1.9.0", true},
	}

	for _, tt := range tests {
		got := isNewerVersion(tt.remote, tt.local)
		if got != tt.expected {
			t.Errorf("isNewerVersion(%q, %q) = %v; want %v", tt.remote, tt.local, got, tt.expected)
		}
	}
}

func TestIsAllowedUpdateURL(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{"https://github.com/goodbrat-lab/sirin-vpn/releases/download/v2.3.0/sirin-setup.exe", true},
		{"http://github.com/goodbrat-lab/sirin-vpn/releases/download/v2.3.0/sirin-setup.exe", false},
		{"https://github.com/goodbrat-lab/sirin-vpn/releases/download/v2.3.0/../evil.exe", false},
		{"https://evil.example.com/goodbrat-lab/sirin-vpn/releases/download/v2.3.0/sirin-setup.exe", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isAllowedUpdateURL(tt.url); got != tt.want {
			t.Errorf("isAllowedUpdateURL(%q) = %v; want %v", tt.url, got, tt.want)
		}
	}
}

func TestSelectDesktopUpdate_FiltersOnlyDesktopTags(t *testing.T) {
	releases := []ghRelease{
		{
			TagName: "router-v9.9.9",
			Assets: []ghAsset{
				{Name: "sirin.exe", BrowserDownloadURL: "https://github.com/goodbrat-lab/sirin-vpn/releases/download/router-v9.9.9/sirin.exe"},
			},
		},
		{
			TagName: "v8.0.0",
			Assets: []ghAsset{
				{Name: "sirin.exe", BrowserDownloadURL: "https://github.com/goodbrat-lab/sirin-vpn/releases/download/v8.0.0/sirin.exe"},
			},
		},
		{
			TagName: "desktop-v2.4.0",
			Body:    "Desktop release",
			Assets: []ghAsset{
				{Name: "Sirin-VPN-2.4.0-Setup.exe", BrowserDownloadURL: "https://github.com/goodbrat-lab/sirin-vpn/releases/download/desktop-v2.4.0/Sirin-VPN-2.4.0-Setup.exe"},
				{Name: "sirin.exe", BrowserDownloadURL: "https://github.com/goodbrat-lab/sirin-vpn/releases/download/desktop-v2.4.0/sirin.exe"},
			},
		},
	}

	info := selectDesktopUpdate(releases, "2.3.10")
	if !info.Available {
		t.Fatalf("expected desktop-v2.4.0 update to be available")
	}
	if info.Tag != "desktop-v2.4.0" || info.LatestVersion != "2.4.0" {
		t.Fatalf("expected desktop-v2.4.0 (2.4.0), got tag=%q latest=%q", info.Tag, info.LatestVersion)
	}
	if info.AssetName != "sirin.exe" {
		t.Fatalf("expected standalone sirin.exe asset, got %q", info.AssetName)
	}

	// Only router releases present -> must NOT report router version as latest desktop version
	routerOnly := []ghRelease{
		{
			TagName: "router-v9.9.9",
			Assets: []ghAsset{
				{Name: "sirin.exe", BrowserDownloadURL: "https://github.com/goodbrat-lab/sirin-vpn/releases/download/router-v9.9.9/sirin.exe"},
			},
		},
	}
	info2 := selectDesktopUpdate(routerOnly, "2.3.10")
	if info2.Available {
		t.Fatalf("router-v* release must never be reported as available desktop update")
	}
	if info2.LatestVersion != "2.3.10" {
		t.Fatalf("expected LatestVersion to remain 2.3.10 when only router releases exist, got %q", info2.LatestVersion)
	}
}
