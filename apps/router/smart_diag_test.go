package main

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sirin/engine/desktop"
)

func TestRuntimeStateWriteReadAndFormat(t *testing.T) {
	origPath := runtimeStatePath
	runtimeStatePath = filepath.Join(t.TempDir(), "sirin_runtime.json")
	defer func() { runtimeStatePath = origPath }()

	st := RuntimeState{
		State:              "connected",
		Transport:          classifyTransportFromWinner("vless-reality"),
		WinnerRaw:          "vless-reality",
		RelayID:            1,
		RelayLabel:         "Москва (Relay 1)",
		AntiDPIEnabled:     true,
		AntiDPIDirectBytes: 5 * 1024 * 1024,
		SpeedState:         2,
		SpeedKbps:          48000,
		SpeedRttMs:         32,
		SpeedLossPct:       0,
	}
	writeRuntimeState(st)

	got := readRuntimeState()
	if got == nil {
		t.Fatalf("expected runtime state to be read back")
	}
	if got.Transport != "VLESS Reality" {
		t.Fatalf("unexpected transport: %q", got.Transport)
	}
	if got.Quality != "good" {
		t.Fatalf("expected quality=good, got %q", got.Quality)
	}
	summary := formatRuntimeTransportSummary(got)
	if !strings.Contains(summary, "VLESS Reality") || !strings.Contains(summary, "Москва (Relay 1)") || !strings.Contains(summary, "Zapret 2") {
		t.Fatalf("unexpected summary: %q", summary)
	}

	// Проверяем, что при выключенном Anti-DPI префикс Zapret 2 НЕ добавляется
	st.AntiDPIEnabled = false
	st.Transport = classifyTransportFromWinner("xhttp-cdn")
	writeRuntimeState(st)
	got2 := readRuntimeState()
	summary2 := formatRuntimeTransportSummary(got2)
	if strings.Contains(summary2, "Zapret 2") {
		t.Fatalf("expected no Zapret 2 when antidpi_enabled=false, got %q", summary2)
	}
	if !strings.Contains(summary2, "VLESS XHTTP") {
		t.Fatalf("expected VLESS XHTTP, got %q", summary2)
	}
}

func TestHealthWatchdogEscalationAndCooldown(t *testing.T) {
	origRuntime := runtimeStatePath
	runtimeStatePath = filepath.Join(t.TempDir(), "sirin_runtime.json")
	defer func() { runtimeStatePath = origRuntime }()

	origEsc := escalatedParamsPath
	escalatedParamsPath = filepath.Join(t.TempDir(), "sirin_escalated.json")
	defer func() { escalatedParamsPath = origEsc }()

	origMeta := currentLadderMeta
	currentLadderMeta = LadderMeta{
		RelayID:     1,
		RelayName:   "Москва (Relay 1)",
		PrimaryHost: "198.51.100.1",
		PrimaryPort: 443,
	}
	defer func() { currentLadderMeta = origMeta }()

	var ready atomic.Bool
	ready.Store(true)
	var switchedCount atomic.Int32

	cfg := &Config{Password: "11111111-2222-4333-8444-555555555555", APIURL: "https://crp.guseynovia.ru"}
	w := NewHealthWatchdog(cfg, &ready, nil, func(reason string) {
		switchedCount.Add(1)
	})
	w.fetchEscalate = func(ctx context.Context, apiBase, key string, excludeRelay int, excludeHost string) (*ParamsResponse, bool, error) {
		return &ParamsResponse{
			Entries: []ParamsEntry{
				{ID: "r2", Transport: "vless", Host: "198.51.100.2", Port: 443, RelayID: 2, RelayName: "Германия (Relay 2)"},
			},
		}, true, nil
	}

	// 1. Первый плохой замер — НЕ переключаемся (ждём подтверждения)
	badStatus := desktop.Status{SpeedState: 2, SpeedKbps: 500, SpeedLossPct: 45, SpeedRttMs: 180}
	w.probeTarget = func(ctx context.Context, host string, port int, timeout time.Duration) error { return nil }
	now := time.Now()
	if sw, _ := w.EvaluateAndMaybeSwitch(context.Background(), badStatus, now); sw {
		t.Fatalf("expected no switch on first bad probe")
	}

	// 2. Второй плохой замер, но альтернативный сервер недоступен (TCP pre-flight fail) — НЕ переключаемся!
	w.probeTarget = func(ctx context.Context, host string, port int, timeout time.Duration) error {
		return fmt.Errorf("dial timeout")
	}
	if sw, _ := w.EvaluateAndMaybeSwitch(context.Background(), badStatus, now.Add(15*time.Second)); sw {
		t.Fatalf("expected no switch when alternative server fails TCP pre-flight")
	}

	// 3. Альтернативный сервер доступен — переключаемся!
	w.probeTarget = func(ctx context.Context, host string, port int, timeout time.Duration) error { return nil }
	if sw, _ := w.EvaluateAndMaybeSwitch(context.Background(), badStatus, now.Add(30*time.Second)); !sw {
		t.Fatalf("expected switch on confirmed degradation with reachable alternative")
	}
	if switchedCount.Load() != 1 {
		t.Fatalf("expected switchedCount=1, got %d", switchedCount.Load())
	}

	// 4. Сразу после переключения активен cooldown (3 мин) — даже 2 плохих замера не триггерят шторм
	w.EvaluateAndMaybeSwitch(context.Background(), badStatus, now.Add(45*time.Second))
	if sw, _ := w.EvaluateAndMaybeSwitch(context.Background(), badStatus, now.Add(60*time.Second)); sw {
		t.Fatalf("expected cooldown to block immediate re-switch")
	}
}

func TestAntiDPIThrottleDetector(t *testing.T) {
	pool := &sync.Pool{New: func() any { b := make([]byte, 32*1024); return &b }}

	// 1. Эмулируем throttling ТСПУ: после стартовых 70 КБ сервер капает по 1 КБ каждые 50 мс (~160 кбит/с < 400 кбит/с)
	c1, s1 := net.Pipe()
	r1, r2 := net.Pipe()
	defer c1.Close()
	defer r2.Close()

	var throttled atomic.Bool
	var directBytes atomic.Int64

	go func() {
		buf := make([]byte, 32*1024)
		for {
			if _, err := c1.Read(buf); err != nil {
				return
			}
		}
	}()

	go func() {
		// Стартовый burst 70 КБ (проходим зону 64 КБ)
		_, _ = r2.Write(make([]byte, 70*1024))
		// Затем медленный throttling: 1 КБ каждые 50 мс (~20 КБ/с = 160 кбит/с)
		chunk := make([]byte, 1024)
		for i := 0; i < 20; i++ {
			time.Sleep(50 * time.Millisecond)
			if _, err := r2.Write(chunk); err != nil {
				return
			}
		}
		_ = r2.Close()
	}()

	opts := &throttleMonitorOpts{
		minBytesPerSec:       50 * 1024,
		minActiveBytesPerSec: 512,
		lowWindowsTrigger:    3,
		sampleInterval:       60 * time.Millisecond,
		onThrottle: func(totalRx int64, avgKbps int64) {
			throttled.Store(true)
		},
	}

	pipeConnWithMonitors(s1, r1, pool, 0, 0, nil, opts, &directBytes)

	if !throttled.Load() {
		t.Fatalf("expected throttle detector to trigger on 160 kbps stream")
	}
	if directBytes.Load() < 70*1024 {
		t.Fatalf("expected directBytes >= 70KB, got %d", directBytes.Load())
	}
}
