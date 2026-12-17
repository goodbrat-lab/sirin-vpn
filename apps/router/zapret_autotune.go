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
	zapretProfileTTL     = 6 * time.Hour
	zapretProbeTimeout   = 1200 * time.Millisecond
	zapretRetuneInterval = 6 * time.Hour
)

var zapretProfilePath = "/etc/sirin/zapret_profile.json"

// ZapretServiceResult хранит подобранную рабочую стратегию Zapret 2 для конкретного сервиса.
type ZapretServiceResult struct {
	Strategy string `json:"strategy"` // "fake_lowttl_multisplit" | "oob_tlsrec_split" | "vpn-only"
	OK       bool   `json:"ok"`
	RTTMs    int64  `json:"rtt_ms"`
}

// ZapretProviderProfile хранит персональные стратегии Zapret 2 по сервисам для провайдера роутера.
type ZapretProviderProfile struct {
	Strategy   string                         `json:"strategy"`            // лучшая общая стратегия (или "vpn-only")
	YouTubeOK  bool                           `json:"youtube_ok"`          // пробивает ли YouTube напрямую
	DiscordOK  bool                           `json:"discord_ok"`          // пробивает ли Discord напрямую
	RTTMs      int64                          `json:"rtt_ms"`              // средний RTT (мс)
	Services   map[string]ZapretServiceResult `json:"services,omitempty"`  // персональные стратегии: youtube, discord, instagram, rutracker
	TestedAt   int64                          `json:"tested_at"`           // unix timestamp
	TestedAtRF string                         `json:"tested_at_rfc3339"`   // RFC3339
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
	if curZapretProfile.Services != nil {
		cp.Services = make(map[string]ZapretServiceResult, len(curZapretProfile.Services))
		for k, v := range curZapretProfile.Services {
			cp.Services[k] = v
		}
	}
	return &cp
}

func setZapretProfile(p *ZapretProviderProfile) {
	zapretProfileMu.Lock()
	if p != nil {
		cp := *p
		if p.Services != nil {
			cp.Services = make(map[string]ZapretServiceResult, len(p.Services))
			for k, v := range p.Services {
				cp.Services[k] = v
			}
		}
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

var serviceDomainGroups = map[string][]string{
	"youtube":   {"youtube.com", "googlevideo.com", "ytimg.com", "ggpht.com", "youtu.be"},
	"discord":   {"discord.com", "discordapp.com", "discord.gg", "discordapp.net", "discord.media"},
	"instagram": {"instagram.com", "cdninstagram.com", "fbcdn.net"},
	"rutracker": {"rutracker.org", "rutracker.net"},
}

func applyZapretProfile(p *ZapretProviderProfile) {
	if p == nil {
		return
	}
	setZapretProfile(p)
	if strat, ok := zapret.ParseStrategyID(p.Strategy); ok {
		zapret.GlobalEngine.SetDefaultStrategy(strat)
	}
	zapret.GlobalEngine.SetAllowForceVPNDomainsDirect(p.YouTubeOK)

	// Применяем персональную стратегию для каждого сервиса отдельно!
	if len(p.Services) > 0 {
		for svc, res := range p.Services {
			if !res.OK {
				continue
			}
			if strat, ok := zapret.ParseStrategyID(res.Strategy); ok {
				for _, dom := range serviceDomainGroups[svc] {
					zapret.GlobalEngine.RecordSuccess(dom, strat)
				}
			}
		}
		return
	}
	// Совместимость со старым форматом без Services
	if strat, ok := zapret.ParseStrategyID(p.Strategy); ok {
		if p.YouTubeOK {
			for _, dom := range serviceDomainGroups["youtube"] {
				zapret.GlobalEngine.RecordSuccess(dom, strat)
			}
		}
		if p.DiscordOK {
			for _, dom := range serviceDomainGroups["discord"] {
				zapret.GlobalEngine.RecordSuccess(dom, strat)
			}
		}
	}
}

type probeStrategyFn func(ctx context.Context, targetAddr, sni string, strat zapret.StrategyID) (time.Duration, bool)

func probeBestStrategyForService(ctx context.Context, targetAddr, sni string, probe probeStrategyFn) ZapretServiceResult {
	if targetAddr == "" {
		return ZapretServiceResult{Strategy: "vpn-only", OK: false}
	}
	bestRTT := time.Hour
	var bestStrat string
	found := false
	for _, strat := range zapret.AllStrategies() {
		if ctx.Err() != nil {
			break
		}
		if rtt, ok := probe(ctx, targetAddr, sni, strat); ok {
			if !found || rtt < bestRTT {
				found = true
				bestRTT = rtt
				bestStrat = strat.String()
			}
		}
	}
	if !found {
		return ZapretServiceResult{Strategy: "vpn-only", OK: false}
	}
	return ZapretServiceResult{
		Strategy: bestStrat,
		OK:       true,
		RTTMs:    bestRTT.Milliseconds(),
	}
}

// selectBestProviderStrategy подбирает персональные стратегии по каждому сервису и общую стратегию провайдера.
func selectBestProviderStrategy(ctx context.Context, ytAddr, dcAddr string, probe probeStrategyFn) *ZapretProviderProfile {
	return selectPerServiceStrategies(ctx, map[string][2]string{
		"youtube": {ytAddr, "www.youtube.com"},
		"discord": {dcAddr, "discord.com"},
	}, probe)
}

func selectPerServiceStrategies(ctx context.Context, targets map[string][2]string, probe probeStrategyFn) *ZapretProviderProfile {
	services := make(map[string]ZapretServiceResult, len(targets))
	var bestOverall string
	var bestRTT int64 = 1<<62 - 1

	for svc, pair := range targets {
		res := probeBestStrategyForService(ctx, pair[0], pair[1], probe)
		services[svc] = res
		if res.OK && res.RTTMs < bestRTT {
			bestRTT = res.RTTMs
			bestOverall = res.Strategy
		}
	}
	if bestOverall == "" {
		bestOverall = "vpn-only"
		bestRTT = 0
	}
	now := time.Now()
	return &ZapretProviderProfile{
		Strategy:   bestOverall,
		YouTubeOK:  services["youtube"].OK,
		DiscordOK:  services["discord"].OK,
		RTTMs:      bestRTT,
		Services:   services,
		TestedAt:   now.Unix(),
		TestedAtRF: now.UTC().Format(time.RFC3339),
	}
}

// RunZapretAutoTuneLoop при старте применяет сохранённый профиль провайдера (если свежий < 6ч)
// или запускает фоновый персональный автоподбор стратегий Zapret 2 по сервисам через WAN (SO_MARK = 0x2).
func RunZapretAutoTuneLoop(ctx context.Context, splitPos int) {
	if cached := loadZapretProfileFromDisk(); cached != nil && len(cached.Services) > 0 {
		applyZapretProfile(cached)
		log.Printf("[zapret-autotune] Загружен персональный профиль провайдера: overall=%s (YT=%v, DC=%v, IG=%v, RT=%v)",
			cached.Strategy, cached.Services["youtube"].Strategy, cached.Services["discord"].Strategy,
			cached.Services["instagram"].Strategy, cached.Services["rutracker"].Strategy)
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
	log.Printf("[zapret-autotune] Запуск персонального автоподбора Zapret 2 по сервисам (YouTube/Discord/Instagram/Rutracker)...")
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

	targets := map[string][2]string{
		"youtube":   {resolveHost("www.youtube.com"), "www.youtube.com"},
		"discord":   {resolveHost("discord.com"), "discord.com"},
		"instagram": {resolveHost("instagram.com"), "instagram.com"},
		"rutracker": {resolveHost("rutracker.org"), "rutracker.org"},
	}

	probe := func(pCtx context.Context, targetAddr, sni string, strat zapret.StrategyID) (time.Duration, bool) {
		return zapret.GlobalEngine.ProbeStrategy(pCtx, wanDialer.DialContext, targetAddr, sni, strat, splitPos, zapretProbeTimeout)
	}

	profile := selectPerServiceStrategies(ctx, targets, probe)
	applyZapretProfile(profile)
	saveZapretProfileToDisk(profile)
	log.Printf("[zapret-autotune] Персональный профиль готов: overall=%s | YT=%s | DC=%s | IG=%s | RT=%s",
		profile.Strategy,
		profile.Services["youtube"].Strategy,
		profile.Services["discord"].Strategy,
		profile.Services["instagram"].Strategy,
		profile.Services["rutracker"].Strategy)
}
