package main

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

const (
	metricsHistoryMaxPoints = 288 // 24 часа при шаге 5 минут
	metricsSampleMinGap     = 4*time.Minute + 30*time.Second
)

var metricsHistoryPath = "/tmp/sirin_metrics_24h.json"

// MetricsPoint — одна 5-минутная точка телеметрии для 24-часового дашборда в LuCI.
type MetricsPoint struct {
	TS          int64  `json:"ts"`
	SpeedKbps   int64  `json:"speed_kbps"`
	RttMs       int32  `json:"rtt_ms"`
	LossPct     int32  `json:"loss_pct"`
	ZapretBytes int64  `json:"zapret_bytes"`
	DNSQueries  int64  `json:"dns_queries"`
	DNSHits     int64  `json:"dns_hits"`
	DNSBlocked  int64  `json:"dns_blocked"`
	RelayLabel  string `json:"relay_label,omitempty"`
}

var metricsHistoryMu sync.Mutex

func loadMetricsHistoryLocked() []MetricsPoint {
	data, err := os.ReadFile(metricsHistoryPath)
	if err != nil {
		return nil
	}
	var pts []MetricsPoint
	if err := json.Unmarshal(data, &pts); err != nil {
		return nil
	}
	return pts
}

func ReadMetricsHistory() []MetricsPoint {
	metricsHistoryMu.Lock()
	defer metricsHistoryMu.Unlock()
	pts := loadMetricsHistoryLocked()
	if pts == nil {
		return []MetricsPoint{}
	}
	return pts
}

// AppendMetricsSnapshot добавляет новую точку из RuntimeState в 24-часовой кольцевой буфер.
// Если force == false, не пишет чаще чем раз в metricsSampleMinGap.
func AppendMetricsSnapshot(st RuntimeState, force bool) {
	metricsHistoryMu.Lock()
	defer metricsHistoryMu.Unlock()

	now := time.Now().Unix()
	pts := loadMetricsHistoryLocked()
	if !force && len(pts) > 0 && now-pts[len(pts)-1].TS < int64(metricsSampleMinGap.Seconds()) {
		return
	}

	pt := MetricsPoint{
		TS:          now,
		SpeedKbps:   st.SpeedKbps,
		RttMs:       st.SpeedRttMs,
		LossPct:     st.SpeedLossPct,
		ZapretBytes: st.AntiDPIDirectBytes,
		DNSQueries:  st.DNSQueries,
		DNSHits:     st.DNSCacheHits,
		DNSBlocked:  st.DNSBlocked,
		RelayLabel:  st.RelayLabel,
	}
	pts = append(pts, pt)
	if len(pts) > metricsHistoryMaxPoints {
		pts = pts[len(pts)-metricsHistoryMaxPoints:]
	}

	data, err := json.Marshal(pts)
	if err != nil {
		return
	}
	tmp := metricsHistoryPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err == nil {
		_ = os.Rename(tmp, metricsHistoryPath)
	}
}
