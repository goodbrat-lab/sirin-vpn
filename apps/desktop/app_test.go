package main

import (
	"sync/atomic"
	"testing"
	"time"

	"sirin/engine/desktop"
)

func TestKillSwitchPreservesRoutesDuringReconnect(t *testing.T) {
	var routeCleanups atomic.Int32
	var dnsCleanups atomic.Int32
	reconnCh := make(chan string, 1)

	app := &App{
		state:         "connected",
		wantConnected: true,
		lastKey:       "test-uuid-key",
		config:        &LocalConfig{KillSwitch: true},
		cleanupRoutesFn: func() error {
			routeCleanups.Add(1)
			return nil
		},
		cleanupDNSFn: func(_ string) error {
			dnsCleanups.Add(1)
			return nil
		},
		reconnectFn: func(key string) {
			reconnCh <- key
		},
	}

	events := make(chan desktop.Event, 2)
	events <- desktop.Event{Kind: "stopped", Reason: "network drop"}
	close(events)

	app.handleEvents(events)

	select {
	case gotKey := <-reconnCh:
		if gotKey != "test-uuid-key" {
			t.Fatalf("expected reconnect key %q, got %q", "test-uuid-key", gotKey)
		}
	case <-time.After(time.Second):
		t.Fatal("expected reconnectFn to be called on unexpected stop")
	}

	if routeCleanups.Load() != 0 || dnsCleanups.Load() != 0 {
		t.Fatalf("KillSwitch=true must NOT cleanup routes/DNS during reconnect (got route=%d, dns=%d)",
			routeCleanups.Load(), dnsCleanups.Load())
	}

	// Explicit Disconnect() must release Kill Switch routes and DNS
	if err := app.Disconnect(); err != nil {
		t.Fatalf("Disconnect() error: %v", err)
	}
	if routeCleanups.Load() != 1 || dnsCleanups.Load() != 1 {
		t.Fatalf("explicit Disconnect() must cleanup routes/DNS once (got route=%d, dns=%d)",
			routeCleanups.Load(), dnsCleanups.Load())
	}
	if app.wantConnected || app.reconnecting || app.state != "disconnected" {
		t.Fatalf("unexpected state after Disconnect: wantConnected=%v reconnecting=%v state=%q",
			app.wantConnected, app.reconnecting, app.state)
	}
}

func TestKillSwitchDisabledCleansUpImmediately(t *testing.T) {
	var routeCleanups atomic.Int32
	var dnsCleanups atomic.Int32
	reconnCh := make(chan string, 1)

	app := &App{
		state:         "connected",
		wantConnected: true,
		lastKey:       "test-uuid-key",
		config:        &LocalConfig{KillSwitch: false},
		cleanupRoutesFn: func() error {
			routeCleanups.Add(1)
			return nil
		},
		cleanupDNSFn: func(_ string) error {
			dnsCleanups.Add(1)
			return nil
		},
		reconnectFn: func(key string) {
			reconnCh <- key
		},
	}

	events := make(chan desktop.Event, 2)
	events <- desktop.Event{Kind: "stopped", Reason: "network drop"}
	close(events)

	app.handleEvents(events)

	select {
	case <-reconnCh:
	case <-time.After(time.Second):
		t.Fatal("expected reconnectFn to be called")
	}

	if routeCleanups.Load() != 1 || dnsCleanups.Load() != 1 {
		t.Fatalf("KillSwitch=false must cleanup routes/DNS immediately on unexpected stop (got route=%d, dns=%d)",
			routeCleanups.Load(), dnsCleanups.Load())
	}
}

func TestBuildLadderSupportsTCPAndTLS(t *testing.T) {
	resp := &ParamsResponse{
		Status: "answered",
		Entries: []ParamsEntry{
			{ID: "t1", Host: "198.51.100.10", Port: 443, Transport: "tcp"},
			{ID: "s1", Host: "198.51.100.11", Port: 443, Transport: "tls", SNI: "example.com"},
		},
	}
	ladder, gw, err := buildLadder(resp, "key", nil)
	if err != nil {
		t.Fatalf("buildLadder failed: %v", err)
	}
	if gw != "198.51.100.10" {
		t.Fatalf("expected gateway 198.51.100.10, got %q", gw)
	}
	if ladder.Len() != 2 {
		t.Fatalf("expected 2 ladder steps (tcp + tls), got %d", ladder.Len())
	}
}

func TestResolveDesktopVLESSUUIDNoHardcodedFallback(t *testing.T) {
	t.Setenv("SIRIN_VLESS_UUID", "")
	if got := resolveDesktopVLESSUUID(""); got != "" {
		t.Fatalf("expected empty UUID when unset, got %q", got)
	}
	if got := resolveDesktopVLESSUUID("11111111-2222-3333-4444-555555555555"); got != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("unexpected explicit UUID: %q", got)
	}
}

func TestGetStatusExposesSpeedFields(t *testing.T) {
	app := &App{state: "disconnected"}
	st := app.GetStatus()
	for _, field := range []string{"speedState", "speedKbps", "speedLossPct", "speedRttMs"} {
		if _, ok := st[field]; !ok {
			t.Errorf("GetStatus() missing expected field %q", field)
		}
	}
}
