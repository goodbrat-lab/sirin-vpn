package main

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"sirin/engine/zapret"
)

const (
	zapretProfileTTL      = 6 * time.Hour
	zapretProbeTimeout    = 1200 * time.Millisecond
	zapretRetuneInterval  = 6 * time.Hour
)

var zapretProfilePath = "/etc/sirin/zapret_profile.json"

// ZapretProviderProfile хранит подобранную под провайдера роутера стратегию Zapret 2.
type ZapretProviderProfile struct {
	Strategy   string `json:"strategy"`            // например: "fake_lowttl_multisplit" | "oob_tlsrec_split" | "vpn-only"
	YouTubeOK  bool   `json:"youtube_ok"`          // пробивает ли стратегия www.youtube.com напрямую через WAN
	DiscordOK  bool   `json:"discord_ok"`          // пробивает ли стратегия discord.com напрямую через WAN
	RTTMs      int64  `json:"rtt_ms"`              // время получения валидного ServerHello (мс)
	TestedAt   int64  `json:"tested_at"`           // unix timestamp
	TestedAtRF string `json:"tested_at_rfc3339"`   // человекочитаемое время
}

var (
	zapretProfileMu  sync.RWMutex
	curZapretProfile *ZapretProviderProfile
)

func CurrentZapretProfile() *ZapretProviderProfile {
	zapretProfileMu.RLock()
	defer zapretProfileMu.RUnlock()
	if curZapretProfile == nil {
		return nil
	}
	cp := *curZapretProfile
	return &cp
}

func setZapretProfile(p *ZapretProviderProfile) {
	zapretProfileMu.Lock()
	if p != nil {
		cp := *p
		curZapretProfile = &cp
	} else {
		curZapretProfile = nil
	}
	zapretProfileMu.Unlock()
}

func loadZapretProfileFromDisk() *ZapretProviderProfile {
	b, err := os.ReadFile(zapretProfilePath)
	if err != nil {
		return nil
	}
	var p ZapretProviderProfile
	if err := json.Unmarshal(b, &p); err != nil || p.Strategy == "" {
		return nil
	}
	if time.Since(time.Unix(p.TestedAt, 0)) > zapretProfileTTL {
		return nil
	}
	return &p
}

func saveZapretProfileToDisk(p *ZapretProviderProfile) {
	if p == nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(zapretProfilePath), 0755)
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return
	}
	tmp := zapretProfilePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err == nil {
		_ = os.Rename(tmp, zapretProfilePath)
	}
}

func applyZapretProfile(p *ZapretProviderProfile) {
	if p == nil {
		return
	}
	setZapretProfile(p)
	if strat, ok := zapret.ParseStrategyID(p.Strategy); ok {
		zapret.GlobalEngine.SetDefaultStrategy(strat)
		if p.YouTubeOK {
			zapret.GlobalEngine.SetAllowForceVPNDomainsDirect(true)
			zapret.GlobalEngine.RecordSuccess("youtube.com", strat)
			zapret.GlobalEngine.RecordSuccess("googlevideo.com", strat)
		} else {
			zapret.GlobalEngine.SetAllowForceVPNDomainsDirect(false)
		}
		if p.DiscordOK {
			zapret.GlobalEngine.RecordSuccess("discord.com", strat)
		}
	} else {
		zapret.GlobalEngine.SetAllowForceVPNDomainsDirect(false)
	}
}

type probeStrategyFn func(ctx context.Context, targetAddr, sni string, strat zapret.StrategyID) (time.Duration, bool)

// selectBestProviderStrategy прогоняет все 4 стратегии Zapret 2 против YouTube и Discord
// и выбирает стратегию с наилучшим покрытием (YouTube+Discord) и минимальным RTT.
func selectBestProviderStrategy(ctx context.Context, ytAddr, dcAddr string, probe probeStrategyFn) *ZapretProviderProfile {
	bestScore := -1
	bestRTT := time.Hour
	var bestProfile *ZapretProviderProfile

	for _, strat := range zapret.AllStrategies() {
		if ctx.Err() != nil {
			break
		}
		var ytOK, dcOK bool
		var rttSum time.Duration
		var rttCnt int64

		if ytAddr != "" {
			if rtt, ok := probe(ctx, ytAddr, "www.youtube.com", strat); ok {
				ytOK = true
				rttSum += rtt
				rttCnt++
			}
		}
		if dcAddr != "" {
			if rtt, ok := probe(ctx, dcAddr, "discord.com", strat); ok {
				dcOK = true
				rttSum += rtt
				rttCnt++
			}
		}

		score := 0
		if ytOK {
			score += 2 // YouTube имеет наибольший вес (максимальная экономия трафика VPS)
		}
		if dcOK {
			score += 1
		}
		if score == 0 {
			continue
		}
		avgRTT := rttSum / time.Duration(rttCnt)
		if score > bestScore || (score == bestScore && avgRTT < bestRTT) {
			bestScore = score
			bestRTT = avgRTT
			now := time.Now()
			bestProfile = &ZapretProviderProfile{
				Strategy:   strat.String(),
				YouTubeOK:  ytOK,
				DiscordOK:  dcOK,
				RTTMs:      avgRTT.Milliseconds(),
				TestedAt:   now.Unix(),
				TestedAtRF: now.UTC().Format(time.RFC3339),
			}
		}
	}

	if bestProfile == nil {
		now := time.Now()
		return &ZapretProviderProfile{
			Strategy:   "vpn-only",
			YouTubeOK:  false,
			DiscordOK:  false,
			RTTMs:      0,
			TestedAt:   now.Unix(),
			TestedAtRF: now.UTC().Format(time.RFC3339),
		}
	}
	return bestProfile
}

// RunZapretAutoTuneLoop при старте применяет сохранённый профиль провайдера (если свежий < 6ч)
// или запускает фоновый автоподбор лучшей стратегии Zapret 2 через физический WAN (SO_MARK = 0x2).
func RunZapretAutoTuneLoop(ctx context.Context, splitPos int) {
	if cached := loadZapretProfileFromDisk(); cached != nil {
		applyZapretProfile(cached)
		log.Printf("[zapret-autotune] Загружен профиль провайдера: strategy=%s (YouTube=%v, Discord=%v, RTT=%d мс)",
			cached.Strategy, cached.YouTubeOK, cached.DiscordOK, cached.RTTMs)
	} else {
		runOneZapretAutoTune(ctx, splitPos)
	}

	ticker := time.NewTicker(zapretRetuneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOneZapretAutoTune(ctx, splitPos)
		}
	}
}

func runOneZapretAutoTune(ctx context.Context, splitPos int) {
	log.Printf("[zapret-autotune] Запуск фонового автоподбора стратегии Zapret 2 под вашего провайдера...")
	wanDialer := &net.Dialer{
		Timeout: zapretProbeTimeout,
		Control: markWanSocket,
	}

	resolveHost := func(host string) string {
		for _, dnsSrv := range []string{"77.88.8.8:53", "1.1.1.1:53"} {
			if ip := lookupHostViaWanDNS(ctx, host, dnsSrv); ip != "" {
				return net.JoinHostPort(ip, "443")
			}
		}
		if ips, err := net.DefaultResolver.LookupHost(ctx, host); err == nil {
			for _, ipStr := range ips {
				if ip := net.ParseIP(ipStr); ip != nil && ip.To4() != nil {
					return net.JoinHostPort(ipStr, "443")
				}
			}
		}
		return ""
	}

	ytAddr := resolveHost("www.youtube.com")
	dcAddr := resolveHost("discord.com")
	if ytAddr == "" && dcAddr == "" {
		log.Printf("[zapret-autotune] Не удалось разрезолвить тестовые домены через WAN — пропуск автоподбора")
		return
	}

	probe := func(pCtx context.Context, targetAddr, sni string, strat zapret.StrategyID) (time.Duration, bool) {
		return zapret.GlobalEngine.ProbeStrategy(pCtx, wanDialer.DialContext, targetAddr, sni, strat, splitPos, zapretProbeTimeout)
	}

	profile := selectBestProviderStrategy(ctx, ytAddr, dcAddr, probe)
	applyZapretProfile(profile)
	saveZapretProfileToDisk(profile)
	log.Printf("[zapret-autotune] Подобрана стратегия для провайдера: strategy=%s (YouTube=%v, Discord=%v, RTT=%d мс)",
		profile.Strategy, profile.YouTubeOK, profile.DiscordOK, profile.RTTMs)
}
