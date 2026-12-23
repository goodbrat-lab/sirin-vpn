package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sirin/engine/desktop"
	"sirin/engine/zapret"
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

	origMeta := getCurrentLadderMeta()
	setCurrentLadderMeta(LadderMeta{
		RelayID:     1,
		RelayName:   "Москва (Relay 1)",
		PrimaryHost: "198.51.100.1",
		PrimaryPort: 443,
	})
	defer func() { setCurrentLadderMeta(origMeta) }()

	var ready atomic.Bool
	ready.Store(true)
	var switchedCount atomic.Int32

	cfg := &Config{Password: "11111111-2222-4333-8444-555555555555", APIURL: "https://crp.guseynovia.ru"}
	var gotNextHost string
	w := NewHealthWatchdog(cfg, &ready, nil, func(reason string, nextParams *ParamsResponse) {
		switchedCount.Add(1)
		if nextParams != nil && len(nextParams.Entries) > 0 {
			gotNextHost = nextParams.Entries[0].Host
		}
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
	if switchedCount.Load() != 1 || gotNextHost != "198.51.100.2" {
		t.Fatalf("expected switchedCount=1 host=198.51.100.2, got count=%d host=%q", switchedCount.Load(), gotNextHost)
	}
	// escalatedParamsPath НЕ должен сохраняться до подтверждения "ready" новой сессии
	if _, err := os.Stat(escalatedParamsPath); !os.IsNotExist(err) {
		t.Fatalf("expected escalatedParamsPath to NOT be persisted before session ready")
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

func TestZapretAutoTuneSelectionAndPersistence(t *testing.T) {
	if got := classifyTransportFromWinner("sirin-main"); got != "Noise UDP" {
		t.Fatalf("expected sirin-main -> Noise UDP, got %q", got)
	}

	origPath := zapretProfilePath
	zapretProfilePath = filepath.Join(t.TempDir(), "zapret_profile.json")
	defer func() {
		zapretProfilePath = origPath
		setZapretProfile(nil)
		zapret.GlobalEngine.SetAllowForceVPNDomainsDirect(false)
		zapret.GlobalEngine.SetDefaultStrategy(zapret.StrategyTLSRecSplit)
	}()

	// Эмулируем провайдера: oob_tlsrec_split пробивает оба сервиса за 40мс,
	// fake_lowttl_multisplit пробивает оба за 80мс, остальные не пробивают.
	probe := func(ctx context.Context, targetAddr, sni string, strat zapret.StrategyID) (time.Duration, bool) {
		switch strat {
		case zapret.StrategyOOBSplit:
			return 40 * time.Millisecond, true
		case zapret.StrategyFakeLowTTLSplit:
			return 80 * time.Millisecond, true
		default:
			return 0, false
		}
	}

	prof := selectBestProviderStrategy(context.Background(), "198.51.100.10:443", "198.51.100.20:443", probe)
	if prof.Strategy != "oob_tlsrec_split" || !prof.YouTubeOK || !prof.DiscordOK || prof.RTTMs != 40 {
		t.Fatalf("unexpected selected profile: %+v", prof)
	}
	saveZapretProfileToDisk(prof)
	applyZapretProfile(prof)

	loaded := loadZapretProfileFromDisk()
	if loaded == nil || loaded.Strategy != "oob_tlsrec_split" {
		t.Fatalf("expected persisted profile oob_tlsrec_split, got %+v", loaded)
	}
	if zapret.GlobalEngine.DefaultStrategy() != zapret.StrategyOOBSplit {
		t.Fatalf("expected GlobalEngine default strategy to be StrategyOOBSplit, got %v", zapret.GlobalEngine.DefaultStrategy())
	}

	// Если ни одна стратегия не пробивает -> vpn-only
	profFail := selectBestProviderStrategy(context.Background(), "198.51.100.10:443", "198.51.100.20:443",
		func(ctx context.Context, targetAddr, sni string, strat zapret.StrategyID) (time.Duration, bool) {
			return 0, false
		})
	if profFail.Strategy != "vpn-only" || profFail.YouTubeOK || profFail.DiscordOK {
		t.Fatalf("expected vpn-only fallback profile, got %+v", profFail)
	}
}

type mockPacketFlow struct {
	inCh  chan []byte
	outCh chan []byte
}

func (m *mockPacketFlow) ReadBatch() []byte {
	pkt, ok := <-m.inCh
	if !ok {
		return nil
	}
	return pkt
}

func (m *mockPacketFlow) WriteBatch(b []byte) bool {
	cp := append([]byte(nil), b...)
	m.outCh <- cp
	return true
}

func TestHotSwapTunSeamlessSwitchAndBuffering(t *testing.T) {
	mock := &mockPacketFlow{
		inCh:  make(chan []byte, 16),
		outCh: make(chan []byte, 16),
	}
	hot := NewHotSwapTun(mock, 32)
	defer func() {
		close(mock.inCh)
		hot.Close()
	}()

	// 1. Первая сессия получает пакет pkt1 и пишет ответ resp1
	s1 := hot.NewSessionFlow()
	mock.inCh <- []byte("pkt1")
	if got := string(s1.ReadBatch()); got != "pkt1" {
		t.Fatalf("session1 expected pkt1, got %q", got)
	}
	if !s1.WriteBatch([]byte("resp1")) {
		t.Fatalf("session1 WriteBatch failed")
	}
	if got := string(<-mock.outCh); got != "resp1" {
		t.Fatalf("expected resp1, got %q", got)
	}

	// 2. Отсоединяем старую сессию (как при Make-Before-Break Hot-Swap)
	s1.Detach()
	if got := s1.ReadBatch(); got != nil {
		t.Fatalf("detached session1 ReadBatch must return nil, got %q", string(got))
	}
	if s1.WriteBatch([]byte("stale")) {
		t.Fatalf("detached session1 WriteBatch must return false")
	}

	// 3. Во время паузы переключения из LAN приходят пакеты pkt2 и pkt3 — они буферизуются в HotSwapTun
	mock.inCh <- []byte("pkt2")
	mock.inCh <- []byte("pkt3")
	time.Sleep(20 * time.Millisecond)

	// 4. Новая сессия s2 мгновенно подхватывает буферизованные пакеты без потери и пишет resp2
	s2 := hot.NewSessionFlow()
	if got := string(s2.ReadBatch()); got != "pkt2" {
		t.Fatalf("session2 expected pkt2, got %q", got)
	}
	if got := string(s2.ReadBatch()); got != "pkt3" {
		t.Fatalf("session2 expected pkt3, got %q", got)
	}
	if !s2.WriteBatch([]byte("resp2")) {
		t.Fatalf("session2 WriteBatch failed")
	}
	if got := string(<-mock.outCh); got != "resp2" {
		t.Fatalf("expected resp2, got %q", got)
	}
}

func TestCurrentLadderMetaConcurrency(t *testing.T) {
	orig := getCurrentLadderMeta()
	defer setCurrentLadderMeta(orig)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		id := i
		go func() {
			defer wg.Done()
			setCurrentLadderMeta(LadderMeta{RelayID: id, RelayName: fmt.Sprintf("Relay %d", id), PrimaryHost: "198.51.100.1", PrimaryPort: 443})
		}()
		go func() {
			defer wg.Done()
			_ = getCurrentLadderMeta()
		}()
	}
	wg.Wait()
}

func TestWatchdogUDPPreFlightSkipAndMultiPort(t *testing.T) {
	origMeta := getCurrentLadderMeta()
	setCurrentLadderMeta(LadderMeta{
		RelayID:     2,
		RelayName:   "Франция",
		PrimaryHost: "198.51.100.2",
		PrimaryPort: 9443,
	})
	defer func() { setCurrentLadderMeta(origMeta) }()

	var ready atomic.Bool
	ready.Store(true)
	var switched atomic.Int32
	var probedPorts []int

	cfg := &Config{Password: "11111111-2222-4333-8444-555555555555", APIURL: "https://crp.guseynovia.ru"}
	w := NewHealthWatchdog(cfg, &ready, nil, func(reason string, nextParams *ParamsResponse) {
		switched.Add(1)
	})
	w.fetchEscalate = func(ctx context.Context, apiBase, key string, excludeRelay int, excludeHost string) (*ParamsResponse, bool, error) {
		return &ParamsResponse{
			Entries: []ParamsEntry{
				{ID: "main-udp", Transport: "udp", Host: "198.51.100.1", Port: 56005, RelayID: 1, RelayName: "Москва"},
				{ID: "main-vless", Transport: "vless", Host: "198.51.100.1", Port: 443, RelayID: 1, RelayName: "Москва"},
				{ID: "main-xhttp", Transport: "xhttp", Host: "198.51.100.1", Port: 8443, RelayID: 1, RelayName: "Москва"},
			},
		}, true, nil
	}
	w.probeTarget = func(ctx context.Context, host string, port int, timeout time.Duration) error {
		probedPorts = append(probedPorts, port)
		if port == 56005 {
			t.Fatalf("TCP pre-flight must NOT be called on UDP port 56005")
		}
		if port == 443 {
			return fmt.Errorf("blocked 443")
		}
		return nil // 8443 доступен
	}

	bad := desktop.Status{SpeedState: 2, SpeedKbps: 400, SpeedLossPct: 0, SpeedRttMs: 120}
	now := time.Now()
	w.EvaluateAndMaybeSwitch(context.Background(), bad, now)
	if sw, _ := w.EvaluateAndMaybeSwitch(context.Background(), bad, now.Add(15*time.Second)); !sw {
		t.Fatalf("expected switch when 443 is blocked but 8443 is reachable (probed=%v)", probedPorts)
	}
	if switched.Load() != 1 {
		t.Fatalf("expected switched=1, got %d", switched.Load())
	}
}

func TestWatchdogUDPRetryOnDegradedXHTTP(t *testing.T) {
	origMeta := getCurrentLadderMeta()
	setCurrentLadderMeta(LadderMeta{
		RelayID:     0,
		RelayName:   "Direct",
		PrimaryHost: "198.51.100.1",
		PrimaryPort: 56005,
	})
	defer func() { setCurrentLadderMeta(origMeta) }()

	var ready atomic.Bool
	ready.Store(true)
	var udpRetries atomic.Int32

	cfg := &Config{Password: "11111111-2222-4333-8444-555555555555", APIURL: "https://crp.guseynovia.ru"}
	w := NewHealthWatchdog(cfg, &ready, nil, nil)
	w.onRetryUDP = func(reason string) {
		udpRetries.Add(1)
	}
	w.fetchEscalate = func(ctx context.Context, apiBase, key string, excludeRelay int, excludeHost string) (*ParamsResponse, bool, error) {
		return nil, false, nil // альтернатив нет
	}

	badXHTTP := desktop.Status{
		Winner:       "sirin-main-xhttp",
		SpeedState:   2,
		SpeedKbps:    500,
		SpeedLossPct: 0,
		SpeedRttMs:   95,
	}
	now := time.Now()
	w.EvaluateAndMaybeSwitch(context.Background(), badXHTTP, now)
	if sw, _ := w.EvaluateAndMaybeSwitch(context.Background(), badXHTTP, now.Add(15*time.Second)); !sw {
		t.Fatalf("expected UDP upgrade retry when degraded on XHTTP with no alternatives")
	}
	if udpRetries.Load() != 1 {
		t.Fatalf("expected udpRetries=1, got %d", udpRetries.Load())
	}

	// В пределах 10m cooldown повторный UDP-retry не должен срабатывать
	w.EvaluateAndMaybeSwitch(context.Background(), badXHTTP, now.Add(4*time.Minute))
	if sw, _ := w.EvaluateAndMaybeSwitch(context.Background(), badXHTTP, now.Add(5*time.Minute)); sw {
		t.Fatalf("expected UDP retry cooldown to prevent immediate re-trigger")
	}
}

func TestParseISPWANDNSFromResolv(t *testing.T) {
	sample := "# Interface wan\nnameserver 127.0.0.1\nnameserver ::1\nnameserver 46.61.250.143\nnameserver 46.61.250.142\n"
	if got := parseISPWANDNSFromResolv(sample); got != "46.61.250.143" {
		t.Fatalf("expected 46.61.250.143, got %q", got)
	}
	if got := parseISPWANDNSFromResolv("nameserver 127.0.0.1\nnameserver 2a00:56c0::1\n"); got != "" {
		t.Fatalf("expected empty for loopback/ipv6 only, got %q", got)
	}
}
