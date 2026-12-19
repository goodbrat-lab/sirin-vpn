package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"strings"
	"time"
)

// AIUnlockerDirectWANDomains — домены инфраструктуры AI Unlocker (AGUnlocker),
// трафик к которым всегда должен идти напрямую через WAN (mark 0x2)
// в обход VPN-туннеля, Anti-DPI, PSN/Service Proxy и Force VPN.
var AIUnlockerDirectWANDomains = []string{
	"nova-app.eu",
	"nova.gratis",
}

// PlayStationDirectWANDomains — домены PlayStation Network, направляемые единым маршрутом
// напрямую через WAN (mark 0x2), когда пользователь не включил playstation в [force_vpn]
// или [service_proxy]. Исключает рассинхрон IP при тесте скорости PS4/PS5 и разгружает VPS.
var PlayStationDirectWANDomains = []string{
	"playstation.com",
	"playstation.net",
	"playstation.org",
	"sonyentertainmentnetwork.com",
	"sie.com",
	"sony.com",
}

// AIUnlockerDirectWANStaticCIDRs — статические IPv4-адреса AI Unlocker (dns-ai-endpoints.json),
// зашитые в статический nftables-сет @direct_wan_static (переживают reconcileRouting).
var AIUnlockerDirectWANStaticCIDRs = []string{
	"45.15.184.29",
	"46.29.165.153",
}

const directWANWarmRefreshInterval = 4 * time.Hour

// AIUnlockerWarmHosts возвращает список известных хостов AI Unlocker для
// принудительного DNS-прогрева через WAN в @direct_wan_cidrs.
// Это необходимо, поскольку клиент ag_dns.exe / ag_unlocker.exe может резолвить
// их через собственный DoH (1.1.1.1 / 8.8.8.8), минуя dnsmasq/SmartDNS роутера.
func AIUnlockerWarmHosts() []string {
	hosts := make([]string, 0, 24)
	hosts = append(hosts,
		"nova-app.eu",
		"nova.gratis",
		"ru1.relay-aiu.nova-app.eu",
		"ag-proxy.nova-app.eu",
		"ag-proxy2.nova-app.eu",
	)
	for i := 1; i <= 19; i++ {
		hosts = append(hosts, fmt.Sprintf("eu%d-aiu.nova-app.eu", i))
	}
	return hosts
}

// mergeDirectWANDomains объединяет и дедуплицирует списки доменов для Direct WAN.
func mergeDirectWANDomains(lists ...[]string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, list := range lists {
		for _, raw := range list {
			d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
			d = strings.TrimPrefix(d, "*.")
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// WarmDirectWANHosts резолвит указанные хосты через локальный SmartDNSServer
// (который для directSet использует WAN DNS с SO_MARK=0x2 и автоматически заносит
// IPv4-адреса в @direct_wan_cidrs). Возвращает количество успешно прогретых хостов.
func (s *SmartDNSServer) WarmDirectWANHosts(ctx context.Context, hosts []string) int {
	if s == nil || len(hosts) == 0 {
		return 0
	}
	port := s.cfg.Port
	if port <= 0 {
		port = DefaultSmartDNSPort
	}
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			dl := net.Dialer{Timeout: 2 * time.Second}
			return dl.DialContext(ctx, "udp4", fmt.Sprintf("127.0.0.1:%d", port))
		},
	}

	ok := 0
	for _, h := range hosts {
		if ctx.Err() != nil {
			return ok
		}
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if ips, err := resolver.LookupIP(qctx, "ip4", h); err == nil && len(ips) > 0 {
			ok++
		}
		cancel()
	}
	log.Printf("[directwan] Прогрев Direct WAN (AI Unlocker): %d/%d хостов -> @direct_wan_cidrs", ok, len(hosts))
	return ok
}

// StartDirectWANWarmLoop выполняет первичный прогрев Direct WAN хостов сразу после старта
// и периодически обновляет @direct_wan_cidrs до отмены контекста.
func (s *SmartDNSServer) StartDirectWANWarmLoop(ctx context.Context, hosts []string) {
	if s == nil || len(hosts) == 0 {
		return
	}
	s.WarmDirectWANHosts(ctx, hosts)

	ticker := time.NewTicker(directWANWarmRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.WarmDirectWANHosts(ctx, hosts)
		}
	}
}
