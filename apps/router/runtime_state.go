package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

const runtimeStateFilePath = "/tmp/sirin_runtime.json"

// RuntimeState — единый честный источник правды о реальном состоянии Sirin на роутере.
// Записывается процессом sirin-client в /tmp/sirin_runtime.json и читается rpcStatus() / LuCI,
// полностью заменяя ненадёжное «угадывание» режима по grep logread.
type RuntimeState struct {
	State              string `json:"state"`                          // connecting | connected | degraded | switching | stopped
	Transport          string `json:"transport"`                      // VLESS Reality | VLESS XHTTP | Noise UDP | Whitelist TURN | Подключение...
	WinnerRaw          string `json:"winner_raw,omitempty"`           // исходное имя ступени engine.Winner()
	ServerHost         string `json:"server_host,omitempty"`          // активный хост/IP сервера
	RelayID            int    `json:"relay_id"`                       // 0 = Direct NL, >0 = Relay ID
	RelayLabel         string `json:"relay_label,omitempty"`          // например: "Москва (Relay 1)" / "Германия (Relay 2)" / "Нидерланды (Direct)"
	AntiDPIEnabled     bool              `json:"antidpi_enabled"`                // реально ли включён и работает Anti-DPI (Zapret 2)
	AntiDPIStrategy    string            `json:"antidpi_strategy,omitempty"`     // подобранная под провайдера стратегия Zapret 2
	AntiDPIServices    map[string]string `json:"antidpi_services,omitempty"`     // персональные стратегии по сервисам (youtube/discord/instagram/rutracker)
	AntiDPIDirectConns int64             `json:"antidpi_direct_conns"`           // сколько соединений прошло напрямую через Zapret 2
	AntiDPIDirectBytes int64  `json:"antidpi_direct_bytes"`           // сколько байт сэкономлено на VPS через Zapret 2
	AntiDPIFallback    int64  `json:"antidpi_fallback_conns"`         // сколько соединений переведено в VPN (RST/block)
	AntiDPIThrottled   int64  `json:"antidpi_throttled_conns"`        // сколько потоков переведено в VPN из-за throttling ТСПУ
	DNSQueries         int64  `json:"dns_queries,omitempty"`          // всего запросов через SmartDNS
	DNSCacheHits       int64  `json:"dns_cache_hits,omitempty"`       // попаданий в in-memory кэш SmartDNS
	DNSBlocked         int64  `json:"dns_blocked,omitempty"`          // заблокировано рекламы/DoH-canary
	DNSNftBatches      int64  `json:"dns_nft_batches,omitempty"`      // батчевых обновлений nftables
	SpeedState         int32  `json:"speed_state"`                    // 0=none, 1=running, 2=done, 3=silent
	SpeedKbps          int64  `json:"speed_kbps"`                     // измеренная скорость туннеля (кбит/с)
	SpeedRttMs         int32  `json:"speed_rtt_ms"`                   // измеренный RTT внутри туннеля (мс)
	SpeedLossPct       int32  `json:"speed_loss_pct"`                 // измеренные потери пакетов (%)
	Quality            string `json:"quality"`                        // unknown | probing | good | degraded | poor
	LastSwitchReason   string `json:"last_switch_reason,omitempty"`   // причина последнего автопереключения сервера
	LastSwitchAt       string `json:"last_switch_at,omitempty"`       // время последнего автопереключения (RFC3339)
	UpdatedAt          int64  `json:"updated_at"`                     // unix timestamp
}

var (
	runtimeStateMu   sync.Mutex
	runtimeStatePath = runtimeStateFilePath
)

func classifyTransportFromWinner(winner string) string {
	low := strings.ToLower(strings.TrimSpace(winner))
	if low == "" {
		return ""
	}
	switch {
	case strings.Contains(low, "xhttp"):
		return "VLESS XHTTP"
	case strings.Contains(low, "vless") || strings.Contains(low, "reality"):
		return "VLESS Reality"
	case strings.Contains(low, "vk") || strings.Contains(low, "dion") || strings.Contains(low, "turn") || strings.Contains(low, "relay"):
		return "Whitelist TURN"
	case strings.Contains(low, "udp") || strings.Contains(low, "direct") || strings.Contains(low, "noise") || strings.Contains(low, "dtls") || strings.Contains(low, "sirin-main") || low == "main":
		return "Noise UDP"
	default:
		return strings.TrimSpace(winner)
	}
}

func classifyQuality(speedState int32, kbps int64, lossPct int32) string {
	switch speedState {
	case 0:
		return "unknown"
	case 1:
		return "probing"
	case 3:
		return "poor"
	case 2:
		if lossPct > 30 || (kbps > 0 && kbps < 2000) {
			return "poor"
		}
		if lossPct > 10 || (kbps > 0 && kbps < 5000) {
			return "degraded"
		}
		return "good"
	default:
		return "unknown"
	}
}

func formatRuntimeTransportSummary(st *RuntimeState) string {
	if st == nil {
		return ""
	}
	tr := strings.TrimSpace(st.Transport)
	if tr == "" {
		if st.State == "connecting" || st.State == "switching" {
			return "Подключение..."
		}
		return ""
	}
	parts := []string{tr}
	if strings.TrimSpace(st.RelayLabel) != "" {
		parts = append(parts, strings.TrimSpace(st.RelayLabel))
	}
	summary := strings.Join(parts, " • ")
	if st.AntiDPIEnabled {
		summary += " + Zapret 2"
	}
	return summary
}

func writeRuntimeState(st RuntimeState) {
	runtimeStateMu.Lock()
	defer runtimeStateMu.Unlock()
	st.UpdatedAt = time.Now().Unix()
	if st.Quality == "" {
		st.Quality = classifyQuality(st.SpeedState, st.SpeedKbps, st.SpeedLossPct)
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := runtimeStatePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err == nil {
		_ = os.Rename(tmp, runtimeStatePath)
	}
}

func readRuntimeState() *RuntimeState {
	runtimeStateMu.Lock()
	path := runtimeStatePath
	runtimeStateMu.Unlock()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st RuntimeState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil
	}
	return &st
}

func removeRuntimeState() {
	runtimeStateMu.Lock()
	path := runtimeStatePath
	runtimeStateMu.Unlock()
	_ = os.Remove(path)
}

func formatBytesShort(b int64) string {
	switch {
	case b >= 1024*1024*1024:
		return fmt.Sprintf("%.1f ГБ", float64(b)/(1024*1024*1024))
	case b >= 1024*1024:
		return fmt.Sprintf("%.1f МБ", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%d КБ", b/1024)
	default:
		return fmt.Sprintf("%d Б", b)
	}
}
