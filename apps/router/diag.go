package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	reConfigSecretKV = regexp.MustCompile(`(?im)^(\s*(?:password|username|token|secret)\s*=\s*)"[^"]*"`)
	reConfigSecretArr = regexp.MustCompile(`(?im)^(\s*(?:vk_hashes|dion_slugs)\s*=\s*)\[[^\]]*\]`)
	reUUID           = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
)

// redactSensitiveConfig маскирует пароли, UUID и хеши VK/DION перед включением в диагностический отчёт.
func redactSensitiveConfig(raw string) string {
	out := reConfigSecretKV.ReplaceAllString(raw, `${1}"***REDACTED***"`)
	out = reConfigSecretArr.ReplaceAllString(out, `${1}["***REDACTED***"]`)
	out = reUUID.ReplaceAllString(out, "***UUID-REDACTED***")
	return out
}

// summarizeNftablesOutput сокращает гигантский список элементов @split_cidrs (8600+ CIDR РФ)
// до одной строки со счётчиком, оставляя все остальные сеты (@antidpi_cidrs, @force_vpn_cidrs) и правила целиком.
func summarizeNftablesOutput(raw string) string {
	lines := strings.Split(raw, "\n")
	var out []string
	inSplitSet := false
	inSplitElements := false
	splitElemCount := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "set split_cidrs") {
			inSplitSet = true
			out = append(out, line)
			continue
		}
		if inSplitSet {
			if inSplitElements {
				splitElemCount += strings.Count(trimmed, ",")
				if strings.Contains(trimmed, "}") {
					splitElemCount++
					out = append(out, fmt.Sprintf("        elements = { <%d entries omitted> }", splitElemCount))
					inSplitElements = false
					splitElemCount = 0
				}
				continue
			}
			if strings.HasPrefix(trimmed, "elements = {") {
				if strings.Contains(trimmed, "}") {
					count := strings.Count(trimmed, ",") + 1
					out = append(out, fmt.Sprintf("        elements = { <%d entries omitted> }", count))
				} else {
					inSplitElements = true
					splitElemCount = strings.Count(trimmed, ",")
				}
				continue
			}
			if trimmed == "}" {
				inSplitSet = false
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func runCmdBrief(timeout time.Duration, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	res := strings.TrimSpace(string(out))
	if err != nil && res == "" {
		return fmt.Sprintf("(err: %v)", err)
	}
	return res
}

func probeHTTPSHost(ctx context.Context, host, path string, markVPN bool) string {
	start := time.Now()
	d := &net.Dialer{Timeout: 3500 * time.Millisecond}
	if markVPN {
		d.Control = markVpnSocket
	}
	tr := &http.Transport{
		DialContext: func(c context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(c, "tcp4", addr)
		},
		TLSClientConfig:     &tls.Config{ServerName: host},
		TLSHandshakeTimeout: 3500 * time.Millisecond,
		DisableKeepAlives:   true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		Timeout:   4500 * time.Millisecond,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+host+path, nil)
	if err != nil {
		return fmt.Sprintf("ERR(%v)", err)
	}
	resp, err := client.Do(req)
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		return fmt.Sprintf("FAIL(%v, %s)", err, elapsed)
	}
	_ = resp.Body.Close()
	return fmt.Sprintf("OK HTTP %d (%s)", resp.StatusCode, elapsed)
}

func collectConnectivityProbes() string {
	targets := []struct {
		name string
		host string
		path string
	}{
		{"YouTube", "www.youtube.com", "/"},
		{"Instagram", "www.instagram.com", "/"},
		{"Telegram API", "api.telegram.org", "/"},
		{"Sirin API", "crp.guseynovia.ru", "/health"},
	}

	results := make([]string, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, name, host, path string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			ips, derr := net.DefaultResolver.LookupHost(ctx, host)
			dnsStr := "ERR"
			if derr == nil && len(ips) > 0 {
				if len(ips) > 3 {
					ips = ips[:3]
				}
				dnsStr = strings.Join(ips, ",")
			} else if derr != nil {
				dnsStr = fmt.Sprintf("ERR(%v)", derr)
			}

			defRes := probeHTTPSHost(ctx, host, path, false)
			vpnRes := probeHTTPSHost(ctx, host, path, true)
			results[idx] = fmt.Sprintf("%-13s | DNS: %-34s | default: %-22s | vpn(0x1): %s",
				name, dnsStr, defRes, vpnRes)
		}(i, t.name, t.host, t.path)
	}
	wg.Wait()
	return strings.Join(results, "\n")
}

// rpcDiagBundle собирает полный анонимизированный диагностический отчёт роутера
// для оперативного поиска и исправления багов.
func rpcDiagBundle(configPath string, rawInput string) map[string]any {
	linesLimit := 300
	if strings.TrimSpace(rawInput) != "" {
		var req struct {
			Lines int `json:"lines"`
		}
		if err := json.Unmarshal([]byte(rawInput), &req); err == nil && req.Lines > 0 {
			linesLimit = req.Lines
		}
	}
	if linesLimit < 50 {
		linesLimit = 50
	}
	if linesLimit > 1000 {
		linesLimit = 1000
	}

	now := time.Now().UTC()
	var b strings.Builder

	fmt.Fprintf(&b, "=== SIRIN ROUTER DIAGNOSTIC BUNDLE ===\n")
	fmt.Fprintf(&b, "Generated (UTC): %s\n", now.Format(time.RFC3339))
	fmt.Fprintf(&b, "Client Version:  %s\n", Version)

	// 1. System & status
	b.WriteString("\n--- [1. SYSTEM & SERVICE STATUS] ---\n")
	st := rpcStatus(configPath)
	stJSON, _ := json.Marshal(st)
	fmt.Fprintf(&b, "status: %s\n", string(stJSON))
	fmt.Fprintf(&b, "uname:  %s\n", runCmdBrief(2*time.Second, "uname", "-a"))
	if rel, err := os.ReadFile("/etc/openwrt_release"); err == nil {
		fmt.Fprintf(&b, "openwrt_release:\n%s\n", strings.TrimSpace(string(rel)))
	}
	fmt.Fprintf(&b, "uptime: %s\n", runCmdBrief(2*time.Second, "uptime"))
	fmt.Fprintf(&b, "memory:\n%s\n", runCmdBrief(2*time.Second, "free"))
	fmt.Fprintf(&b, "disk:\n%s\n", runCmdBrief(2*time.Second, "df", "-h", "/tmp", "/overlay"))

	// 2. TUN interface
	b.WriteString("\n--- [2. INTERFACE sirin0] ---\n")
	b.WriteString(runCmdBrief(2*time.Second, "ip", "-s", "addr", "show", "sirin0") + "\n")

	// 3. Routing & IPv6
	b.WriteString("\n--- [3. ROUTING & IPV6] ---\n")
	b.WriteString("ip rule:\n" + runCmdBrief(2*time.Second, "ip", "rule", "show") + "\n")
	b.WriteString("table main (default/sirin):\n" + runCmdBrief(2*time.Second, "ip", "-4", "route", "show") + "\n")
	b.WriteString("table 100 (VPN):\n" + runCmdBrief(2*time.Second, "ip", "route", "show", "table", "100") + "\n")
	b.WriteString("table 200 (WAN):\n" + runCmdBrief(2*time.Second, "ip", "route", "show", "table", "200") + "\n")
	b.WriteString("ipv6 default:\n" + runCmdBrief(2*time.Second, "ip", "-6", "route", "show", "default") + "\n")
	fmt.Fprintf(&b, "uci ipv6: filter_aaaa=%s ra=%s dhcpv6=%s wan6.auto=%s\n",
		runCmdBrief(2*time.Second, "uci", "-q", "get", "dhcp.@dnsmasq[0].filter_aaaa"),
		runCmdBrief(2*time.Second, "uci", "-q", "get", "dhcp.lan.ra"),
		runCmdBrief(2*time.Second, "uci", "-q", "get", "dhcp.lan.dhcpv6"),
		runCmdBrief(2*time.Second, "uci", "-q", "get", "network.wan6.auto"),
	)

	// 4. nftables
	b.WriteString("\n--- [4. NFTABLES & FW4] ---\n")
	nftMain := runCmdBrief(3*time.Second, "nft", "list", "table", "ip", "sirin")
	b.WriteString(summarizeNftablesOutput(nftMain) + "\n")
	b.WriteString("\n" + runCmdBrief(2*time.Second, "nft", "list", "table", "inet", "sirin_opsec") + "\n")
	b.WriteString("\n" + runCmdBrief(2*time.Second, "nft", "list", "table", "inet", "sirin_killswitch") + "\n")
	b.WriteString("\nfw4 accept_to_wan:\n" + runCmdBrief(2*time.Second, "nft", "list", "chain", "inet", "fw4", "accept_to_wan") + "\n")

	// 5. dnsmasq drop-ins
	b.WriteString("\n--- [5. DNSMASQ DROP-INS] ---\n")
	foundDropIns := 0
	for _, dir := range discoverDnsmasqConfDirs() {
		matches, _ := filepath.Glob(filepath.Join(dir, "sirin*.conf"))
		for _, m := range matches {
			foundDropIns++
			data, err := os.ReadFile(m)
			if err != nil {
				continue
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			preview := lines
			if len(preview) > 25 {
				preview = append(preview[:25], fmt.Sprintf("... (%d lines total)", len(lines)))
			}
			fmt.Fprintf(&b, "[%s] (%d lines):\n%s\n", m, len(lines), strings.Join(preview, "\n"))
		}
	}
	if foundDropIns == 0 {
		b.WriteString("(no sirin*.conf drop-ins found)\n")
	}

	// 6. Redacted config
	b.WriteString("\n--- [6. CONFIG (REDACTED)] ---\n")
	if rawCfg, err := os.ReadFile(configPath); err == nil {
		b.WriteString(redactSensitiveConfig(string(rawCfg)) + "\n")
	} else {
		fmt.Fprintf(&b, "(cannot read %s: %v)\n", configPath, err)
	}

	// 7. Connectivity probes
	b.WriteString("\n--- [7. LIVE CONNECTIVITY PROBES] ---\n")
	b.WriteString(collectConnectivityProbes() + "\n")

	// 8. System logs
	fmt.Fprintf(&b, "\n--- [8. SYSTEM LOGS (last %d lines)] ---\n", linesLimit)
	rawLogs := runCmdBrief(3*time.Second, "logread")
	if rawLogs != "" {
		allLines := strings.Split(rawLogs, "\n")
		var filtered []string
		for _, l := range allLines {
			low := strings.ToLower(l)
			if strings.Contains(low, "sirin") ||
				strings.Contains(low, "antidpi") ||
				strings.Contains(low, "forcevpn") ||
				strings.Contains(low, "dnsmasq") ||
				strings.Contains(low, "oom") ||
				strings.Contains(low, "out of memory") {
				filtered = append(filtered, redactSensitiveConfig(l))
			}
		}
		if len(filtered) > linesLimit {
			filtered = filtered[len(filtered)-linesLimit:]
		}
		b.WriteString(strings.Join(filtered, "\n") + "\n")
	} else {
		b.WriteString("(logread empty)\n")
	}

	report := b.String()
	// Ограничиваем размер отчёта до 160 КБ (лимит ubus JSON-ответа на OpenWrt).
	const maxReportBytes = 160 * 1024
	if len(report) > maxReportBytes {
		report = report[:maxReportBytes] + "\n... [TRUNCATED AT 160KB] ...\n"
	}

	return map[string]any{
		"ok":         true,
		"filename":   fmt.Sprintf("sirin-diag-%s.txt", now.Format("20060102-150405")),
		"size_bytes": len(report),
		"report":     report,
	}
}
