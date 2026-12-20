package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sirin/engine/desktop"
)

const (
	watchdogStatusTickInterval = 10 * time.Second
	watchdogProbeInterval      = 3 * time.Minute
	watchdogConfirmDelay       = 15 * time.Second
	watchdogSwitchCooldown     = 3 * time.Minute
	watchdogUDPRetryCooldown   = 10 * time.Minute
	watchdogMinKbps            = 2000 // < 2 Мбит/с считается деградацией канала
	watchdogMaxLossPct         = 30   // > 30% потерь считается деградацией канала
)

// isStreamFallbackTransport возвращает true, если активный транспорт — резервный TCP/XHTTP/VLESS,
// а не основной быстрый UDP Noise NK.
func isStreamFallbackTransport(winner string) bool {
	tr := strings.ToUpper(classifyTransportFromWinner(winner))
	return strings.Contains(tr, "VLESS") || strings.Contains(tr, "XHTTP") || strings.Contains(tr, "TCP")
}

// collectTCPProbePorts выбирает TCP-порты для pre-flight проверки нового хоста.
// UDP-порты (например 56005) исключаются, чтобы не получать ложный "connection refused" при TCP dial.
func collectTCPProbePorts(entries []ParamsEntry, host string) []int {
	var ports []int
	seen := make(map[int]struct{})
	for _, e := range entries {
		if strings.TrimSpace(e.Host) != strings.TrimSpace(host) || e.Port <= 0 {
			continue
		}
		tr := strings.ToLower(strings.TrimSpace(e.Transport))
		if tr == "udp" || tr == "noise" || tr == "dtls" || tr == "relay" {
			continue
		}
		if _, ok := seen[e.Port]; !ok {
			seen[e.Port] = struct{}{}
			ports = append(ports, e.Port)
		}
	}
	return ports
}

// isProbeDegraded определяет, является ли замер SpeedProbe признаком серьёзной деградации канала.
func isProbeDegraded(st desktop.Status) (bool, string) {
	switch st.SpeedState {
	case 3: // speedStateSilent
		return true, "шлюз не отвечает на ICMP-пробу (100% потерь)"
	case 2: // speedStateDone
		if st.SpeedLossPct > watchdogMaxLossPct {
			return true, fmt.Sprintf("высокие потери пакетов (%d%%)", st.SpeedLossPct)
		}
		if st.SpeedKbps > 0 && st.SpeedKbps < watchdogMinKbps {
			return true, fmt.Sprintf("низкая скорость канала (%d кбит/с < %d кбит/с)", st.SpeedKbps, watchdogMinKbps)
		}
	}
	return false, ""
}

// HealthWatchdog выполняет фоновый мониторинг качества VPN-туннеля, обновляет /tmp/sirin_runtime.json
// и при подтверждённой деградации (2 плохих замера подряд) плавно переключает роутер на лучший сервер.
type HealthWatchdog struct {
	cfg           *Config
	tunnelReady   *atomic.Bool
	getAntiDPI    func() *AntiDPIServer
	getSmartDNS   func() *SmartDNSServer
	onSwitch      func(reason string, nextParams *ParamsResponse)
	onRetryUDP    func(reason string)
	fetchEscalate func(ctx context.Context, apiBase, key string, excludeRelay int, excludeHost string) (*ParamsResponse, bool, error)
	probeTarget   func(ctx context.Context, host string, port int, timeout time.Duration) error

	mu               sync.Mutex
	badConsecutive   int
	lastSwitchAt     time.Time
	lastUDPRetryAt   time.Time
	lastSwitchReason string
	lastSwitchTime   string
}

func NewHealthWatchdog(cfg *Config, tunnelReady *atomic.Bool, getAntiDPI func() *AntiDPIServer, onSwitch func(reason string, nextParams *ParamsResponse)) *HealthWatchdog {
	return &HealthWatchdog{
		cfg:           cfg,
		tunnelReady:   tunnelReady,
		getAntiDPI:    getAntiDPI,
		onSwitch:      onSwitch,
		fetchEscalate: fetchEscalatedParams,
		probeTarget:   probeTCPHostViaWAN,
	}
}

func (w *HealthWatchdog) BuildRuntimeSnapshot(stateOverride string) RuntimeState {
	st := desktop.CurrentStatus()
	meta := getCurrentLadderMeta()

	state := stateOverride
	if state == "" {
		if w.tunnelReady != nil && w.tunnelReady.Load() {
			state = "connected"
		} else {
			state = "connecting"
		}
	}
	quality := classifyQuality(st.SpeedState, st.SpeedKbps, st.SpeedLossPct)
	if state == "connected" && (quality == "poor" || quality == "degraded") {
		state = "degraded"
	}

	var adEnabled bool
	var adStats AntiDPIStats
	if w.getAntiDPI != nil {
		if srv := w.getAntiDPI(); srv != nil {
			adEnabled = true
			adStats = srv.SnapshotStats()
		}
	} else if w.cfg != nil {
		adEnabled = w.cfg.IsAntiDPIEnabled()
	}

	w.mu.Lock()
	swReason := w.lastSwitchReason
	swAt := w.lastSwitchTime
	w.mu.Unlock()

	tr := classifyTransportFromWinner(st.Winner)
	if tr == "" && state == "connecting" {
		tr = "Подключение..."
	}

	srvHost := meta.PrimaryHost
	if srvHost == "" {
		srvHost = st.ResolvedAddr
	}

	var adStrategy string
	var adServices map[string]string
	if prof := CurrentZapretProfile(); prof != nil {
		adStrategy = prof.Strategy
		if len(prof.Services) > 0 {
			adServices = make(map[string]string, len(prof.Services))
			for k, v := range prof.Services {
				adServices[k] = v.Strategy
			}
		}
	}

	var dnsStats SmartDNSStats
	if w.getSmartDNS != nil {
		if sd := w.getSmartDNS(); sd != nil {
			dnsStats = sd.SnapshotStats()
		}
	}

	return RuntimeState{
		State:              state,
		Transport:          tr,
		WinnerRaw:          st.Winner,
		ServerHost:         srvHost,
		RelayID:            meta.RelayID,
		RelayLabel:         meta.RelayName,
		AntiDPIEnabled:     adEnabled,
		AntiDPIStrategy:    adStrategy,
		AntiDPIServices:    adServices,
		AntiDPIDirectConns: adStats.DirectConns,
		AntiDPIDirectBytes: adStats.DirectBytes,
		AntiDPIFallback:    adStats.FallbackConns,
		AntiDPIThrottled:   adStats.ThrottledConns,
		DNSQueries:         dnsStats.Queries,
		DNSCacheHits:       dnsStats.CacheHits,
		DNSBlocked:         dnsStats.Blocked,
		DNSNftBatches:      dnsStats.NftBatches,
		SpeedState:         st.SpeedState,
		SpeedKbps:          st.SpeedKbps,
		SpeedRttMs:         st.SpeedRttMs,
		SpeedLossPct:       st.SpeedLossPct,
		Quality:            quality,
		LastSwitchReason:   swReason,
		LastSwitchAt:       swAt,
	}
}

// EvaluateAndMaybeSwitch проверяет результат замера скорости и при 2 плохих замерах подряд
// пытается найти и проверить альтернативный сервер через /v1/params?escalate=1.
func (w *HealthWatchdog) EvaluateAndMaybeSwitch(ctx context.Context, st desktop.Status, now time.Time) (switched bool, reason string) {
	degraded, why := isProbeDegraded(st)
	w.mu.Lock()
	if !degraded {
		w.badConsecutive = 0
		w.mu.Unlock()
		return false, ""
	}
	w.badConsecutive++
	count := w.badConsecutive
	inCooldown := !w.lastSwitchAt.IsZero() && now.Sub(w.lastSwitchAt) < watchdogSwitchCooldown
	w.mu.Unlock()

	if count < 2 {
		log.Printf("[watchdog] Первичный сигнал деградации канала: %s (ждём подтверждающий замер через %s)", why, watchdogConfirmDelay)
		return false, why
	}
	if inCooldown {
		log.Printf("[watchdog] Деградация (%s), но активен cooldown автопереключения (%s)", why, watchdogSwitchCooldown)
		return false, why
	}
	if w.cfg == nil || w.cfg.Password == "" || w.fetchEscalate == nil {
		return false, why
	}

	meta := getCurrentLadderMeta()
	log.Printf("[watchdog] Подтверждена деградация (%s) на %q (%s) -> запрос лучшего сервера...", why, meta.RelayName, meta.PrimaryHost)
	escCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	tryUDPRetry := func(cause string) (bool, string) {
		if w.onRetryUDP == nil || !isStreamFallbackTransport(st.Winner) {
			return false, why
		}
		w.mu.Lock()
		udpInCooldown := !w.lastUDPRetryAt.IsZero() && now.Sub(w.lastUDPRetryAt) < watchdogUDPRetryCooldown
		if !udpInCooldown {
			w.badConsecutive = 0
			w.lastUDPRetryAt = now
			w.lastSwitchAt = now
			w.lastSwitchReason = fmt.Sprintf("UDP-upgrade (%s)", why)
			w.lastSwitchTime = now.UTC().Format(time.RFC3339)
		}
		w.mu.Unlock()
		if udpInCooldown {
			return false, why
		}
		reason := fmt.Sprintf("возврат с резервного %s на UDP (%s; %s)", classifyTransportFromWinner(st.Winner), why, cause)
		writeRuntimeState(w.BuildRuntimeSnapshot("switching"))
		log.Printf("[watchdog] Make-Before-Break %s", reason)
		w.onRetryUDP(reason)
		return true, reason
	}

	resp, avail, err := w.fetchEscalate(escCtx, resolveRemoteAssistAPI(w.cfg), w.cfg.Password, meta.RelayID, meta.PrimaryHost)
	if err != nil {
		log.Printf("[watchdog] Не удалось запросить альтернативный сервер: %v (остаёмся на текущем)", err)
		return tryUDPRetry("API недоступен")
	}
	if !avail || resp == nil || len(resp.Entries) == 0 {
		log.Printf("[watchdog] Альтернативных здоровых серверов сейчас нет — сохраняем текущее соединение без разрыва")
		return tryUDPRetry("альтернатив нет")
	}

	next := resp.Entries[0]
	if next.Host == meta.PrimaryHost && next.Port == meta.PrimaryPort {
		log.Printf("[watchdog] Сервер вернул тот же маршрут (%s:%d) — переключение не требуется", next.Host, next.Port)
		return tryUDPRetry("тот же маршрут")
	}

	if w.probeTarget != nil {
		tcpPorts := collectTCPProbePorts(resp.Entries, next.Host)
		if len(tcpPorts) > 0 {
			var lastErr error
			reachable := false
			for _, p := range tcpPorts {
				probeCtx, pCancel := context.WithTimeout(ctx, 2500*time.Millisecond)
				perr := w.probeTarget(probeCtx, next.Host, p, 2*time.Second)
				pCancel()
				if perr == nil {
					reachable = true
					break
				}
				lastErr = perr
			}
			if !reachable {
				log.Printf("[watchdog] Альтернативный сервер %s (TCP порты %v) не прошёл pre-flight (%v) — отмена переключения", next.Host, tcpPorts, lastErr)
				return tryUDPRetry("альтернатива не прошла pre-flight")
			}
		} else {
			log.Printf("[watchdog] Альтернативный сервер %s:%d использует только UDP — пропускаем TCP pre-flight", next.Host, next.Port)
		}
	}

	switchReason := fmt.Sprintf("%s -> %s (%s)", why, next.RelayName, next.Host)
	w.mu.Lock()
	w.badConsecutive = 0
	w.lastSwitchAt = now
	w.lastSwitchReason = switchReason
	w.lastSwitchTime = now.UTC().Format(time.RFC3339)
	w.mu.Unlock()

	writeRuntimeState(w.BuildRuntimeSnapshot("switching"))
	log.Printf("[watchdog] Make-Before-Break переход на %s (%s:%d): %s", next.RelayName, next.Host, next.Port, why)
	if w.onSwitch != nil {
		w.onSwitch(switchReason, resp)
	}
	return true, switchReason
}

func (w *HealthWatchdog) Run(ctx context.Context) {
	statusTick := time.NewTicker(watchdogStatusTickInterval)
	defer statusTick.Stop()

	probeTick := time.NewTicker(watchdogProbeInterval)
	defer probeTick.Stop()

	// Первичная оценка после стартового SpeedProbe (через 10 сек после подъёма)
	firstCheck := time.NewTimer(10 * time.Second)
	defer firstCheck.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-statusTick.C:
			snap := w.BuildRuntimeSnapshot("")
			writeRuntimeState(snap)
			AppendMetricsSnapshot(snap, false)
		case <-firstCheck.C:
			if w.tunnelReady != nil && w.tunnelReady.Load() {
				st := desktop.CurrentStatus()
				snap := w.BuildRuntimeSnapshot("")
				writeRuntimeState(snap)
				AppendMetricsSnapshot(snap, true)
				if degraded, _ := isProbeDegraded(st); degraded {
					w.EvaluateAndMaybeSwitch(ctx, st, time.Now())
					// Если это был 1-й плохой замер — запускаем подтверждающий через watchdogConfirmDelay
					go w.confirmAndSwitch(ctx)
				}
			}
		case <-probeTick.C:
			if w.tunnelReady == nil || !w.tunnelReady.Load() {
				continue
			}
			if desktop.TriggerSpeedProbe() {
				select {
				case <-ctx.Done():
					return
				case <-time.After(6 * time.Second):
				}
			}
			st := desktop.CurrentStatus()
			writeRuntimeState(w.BuildRuntimeSnapshot(""))
			if degraded, _ := isProbeDegraded(st); degraded {
				switched, _ := w.EvaluateAndMaybeSwitch(ctx, st, time.Now())
				if !switched {
					go w.confirmAndSwitch(ctx)
				}
			} else {
				w.EvaluateAndMaybeSwitch(ctx, st, time.Now())
			}
		}
	}
}

func (w *HealthWatchdog) confirmAndSwitch(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(watchdogConfirmDelay):
	}
	if w.tunnelReady == nil || !w.tunnelReady.Load() {
		return
	}
	if desktop.TriggerSpeedProbe() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(6 * time.Second):
		}
	}
	st := desktop.CurrentStatus()
	writeRuntimeState(w.BuildRuntimeSnapshot(""))
	w.EvaluateAndMaybeSwitch(ctx, st, time.Now())
}
