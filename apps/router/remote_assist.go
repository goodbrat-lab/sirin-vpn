package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Публичный Ed25519-ключ администратора поддержки ("свой - чужой"):
	// 1) автоматически добавляется в /etc/dropbear/authorized_keys для безопасного входа по SSH;
	// 2) используется для локальной криптографической проверки подписи каждой команды Remote Assist.
	defaultSupportSSHPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDB1YUpOSOHkMsj+Moy/r67NHVfDVT/XS7dPbmR/mhE/ crp@guseynovia.ru"
	assistStatusFilePath    = "/tmp/sirin_assist_status.json"
	assistPIDFilePath       = "/var/run/sirin-assist.pid"
	assistAPIIPCachePath    = "/etc/sirin/assist_api_ip.cache"
	assistDefaultAPIHost    = "crp.guseynovia.ru"
	assistSigMaxSkewSec     = 120
)

type remoteAssistStatus struct {
	Enabled   bool   `json:"enabled"`
	Connected bool   `json:"connected"`
	Auth      string `json:"auth"`
	API       string `json:"api,omitempty"`
	Model     string `json:"model,omitempty"`
	MAC       string `json:"mac,omitempty"`
	LastOK    string `json:"last_ok,omitempty"`
	LastError string `json:"last_error,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
}

func writeRemoteAssistStatus(st remoteAssistStatus) {
	st.UpdatedAt = time.Now().Unix()
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := assistStatusFilePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err == nil {
		_ = os.Rename(tmp, assistStatusFilePath)
	}
}

func readRemoteAssistStatus() *remoteAssistStatus {
	data, err := os.ReadFile(assistStatusFilePath)
	if err != nil {
		return nil
	}
	var st remoteAssistStatus
	if err := json.Unmarshal(data, &st); err != nil {
		return nil
	}
	if time.Now().Unix()-st.UpdatedAt > 90 {
		st.Connected = false
	}
	return &st
}

// parseOpenSSHEd25519PubKey извлекает сырой 32-байтовый ed25519.PublicKey из строки формата "ssh-ed25519 AAAA... comment".
func parseOpenSSHEd25519PubKey(authorizedKey string) (ed25519.PublicKey, error) {
	fields := strings.Fields(strings.TrimSpace(authorizedKey))
	if len(fields) < 2 || fields[0] != "ssh-ed25519" {
		return nil, fmt.Errorf("invalid ssh-ed25519 key format")
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return nil, err
	}
	if len(blob) < 4 {
		return nil, fmt.Errorf("truncated key blob")
	}
	typeLen := int(binary.BigEndian.Uint32(blob[:4]))
	if 4+typeLen+4 > len(blob) || string(blob[4:4+typeLen]) != "ssh-ed25519" {
		return nil, fmt.Errorf("unexpected key type in blob")
	}
	pos := 4 + typeLen
	keyLen := int(binary.BigEndian.Uint32(blob[pos : pos+4]))
	pos += 4
	if keyLen != ed25519.PublicKeySize || pos+keyLen > len(blob) {
		return nil, fmt.Errorf("invalid ed25519 pubkey length: %d", keyLen)
	}
	out := make(ed25519.PublicKey, ed25519.PublicKeySize)
	copy(out, blob[pos:pos+keyLen])
	return out, nil
}

// verifyAssistTaskSignature проверяет Ed25519-подпись команды ("свой - чужой") и окно свежести +/-120s.
func verifyAssistTaskSignature(pubKey ed25519.PublicKey, routerUUID string, task remoteAssistTask, now time.Time) error {
	if len(pubKey) != ed25519.PublicKeySize {
		return fmt.Errorf("support public key not configured")
	}
	if task.Timestamp <= 0 || strings.TrimSpace(task.Signature) == "" {
		return fmt.Errorf("missing Ed25519 signature")
	}
	diff := now.Unix() - task.Timestamp
	if diff < 0 {
		diff = -diff
	}
	if diff > assistSigMaxSkewSec {
		return fmt.Errorf("command timestamp expired (skew=%ds)", diff)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(task.Signature))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return fmt.Errorf("invalid signature encoding")
	}
	msg := fmt.Sprintf("sirin-assist-v1|%s|%s|%s|%d", routerUUID, task.Action, task.Target, task.Timestamp)
	if !ed25519.Verify(pubKey, []byte(msg), sigBytes) {
		return fmt.Errorf("Ed25519 signature verification failed")
	}
	return nil
}

// ensureSupportSSHKey идемпотентно добавляет публичный ключ поддержки в /etc/dropbear/authorized_keys.
func ensureSupportSSHKey(pubKeyLine string) {
	pubKeyLine = strings.TrimSpace(pubKeyLine)
	if pubKeyLine == "" {
		return
	}
	const authPath = "/etc/dropbear/authorized_keys"
	if err := os.MkdirAll(filepath.Dir(authPath), 0700); err != nil {
		return
	}
	existing, _ := os.ReadFile(authPath)
	fields := strings.Fields(pubKeyLine)
	if len(fields) >= 2 && strings.Contains(string(existing), fields[1]) {
		return
	}
	var b strings.Builder
	b.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString(pubKeyLine + "\n")
	if err := os.WriteFile(authPath, []byte(b.String()), 0600); err == nil {
		log.Printf("[assist] Публичный SSH-ключ поддержки добавлен в %s", authPath)
	}
}

// IsRemoteAssistEnabled возвращает true по умолчанию (чтобы админ мог удалённо
// диагностировать роутеры клиентов за динамическим IP без ручной настройки на стороне клиента).
func (c *Config) IsRemoteAssistEnabled() bool {
	if c == nil || c.RemoteAssist == nil {
		return true
	}
	return *c.RemoteAssist
}

type remoteAssistTask struct {
	SessionID string `json:"session_id"`
	Action    string `json:"action"` // "none", "diag", "tunnel"
	Target    string `json:"target"` // "127.0.0.1:22" или "127.0.0.1:80"
	Timestamp int64  `json:"ts"`
	Signature string `json:"sig"`
}

func lookupHostViaWanDNS(ctx context.Context, host string, dnsServer string) string {
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 3 * time.Second, Control: markWanSocket}
			return d.DialContext(ctx, "udp", dnsServer)
		},
	}
	ips, err := r.LookupHost(ctx, host)
	if err != nil {
		return ""
	}
	for _, ipStr := range ips {
		if ip := net.ParseIP(ipStr); ip != nil && ip.To4() != nil {
			return ipStr
		}
	}
	return ""
}

var (
	cachedAssistAPIIPMu  sync.Mutex
	cachedAssistAPIIPMem string
)

func saveCachedAssistAPIIP(ipStr string) {
	ipStr = strings.TrimSpace(ipStr)
	if ip := net.ParseIP(ipStr); ip == nil || ip.To4() == nil {
		return
	}
	cachedAssistAPIIPMu.Lock()
	defer cachedAssistAPIIPMu.Unlock()
	if cachedAssistAPIIPMem == ipStr {
		return
	}
	if cachedAssistAPIIPMem == "" {
		if diskIP := loadCachedAssistAPIIP(); diskIP == ipStr {
			cachedAssistAPIIPMem = diskIP
			return
		}
	}
	_ = os.MkdirAll(filepath.Dir(assistAPIIPCachePath), 0755)
	if err := os.WriteFile(assistAPIIPCachePath, []byte(ipStr+"\n"), 0644); err == nil {
		cachedAssistAPIIPMem = ipStr
	}
}

func loadCachedAssistAPIIP() string {
	b, err := os.ReadFile(assistAPIIPCachePath)
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(b))
	if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
		return s
	}
	return ""
}

func newWanHTTPClient(timeout time.Duration) *http.Client {
	return newWanHTTPClientInternal(timeout, false)
}

func newRemoteAssistHTTPClient(timeout time.Duration) *http.Client {
	return newWanHTTPClientInternal(timeout, true)
}

func newWanHTTPClientInternal(timeout time.Duration, useAPICache bool) *http.Client {
	// Идём через физический WAN (SO_MARK = 0x2), чтобы удалённый доступ работал
	// даже если сам VPN-туннель sirin0 упал или завис!
	// Если локальный dnsmasq на роутере сломан, пробуем прямой резолв через WAN DNS (77.88.8.8 / 1.1.1.1)
	// и локальный кэш последнего рабочего IP (/etc/sirin/assist_api_ip.cache), сохраняя TLS SNI.
	d := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   markWanSocket,
	}
	dialContext := func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := d.DialContext(ctx, network, addr)
		if err == nil {
			if useAPICache {
				if tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr); ok && tcpAddr.IP != nil {
					saveCachedAssistAPIIP(tcpAddr.IP.String())
				}
			}
			return conn, nil
		}
		host, port, splitErr := net.SplitHostPort(addr)
		if splitErr == nil && net.ParseIP(host) == nil {
			var candidates []string
			for _, dnsSrv := range []string{"77.88.8.8:53", "1.1.1.1:53"} {
				if ip := lookupHostViaWanDNS(ctx, host, dnsSrv); ip != "" {
					candidates = append(candidates, ip)
					break
				}
			}
			if useAPICache {
				if cached := loadCachedAssistAPIIP(); cached != "" {
					candidates = append(candidates, cached)
				}
			}
			for _, ip := range candidates {
				if fbConn, fbErr := d.DialContext(ctx, network, net.JoinHostPort(ip, port)); fbErr == nil {
					if useAPICache {
						saveCachedAssistAPIIP(ip)
					}
					return fbConn, nil
				}
			}
		}
		return nil, err
	}
	tr := &http.Transport{
		DialContext:         dialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     60 * time.Second,
		MaxIdleConns:        4,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

// isAssistDaemonRunning проверяет, запущен ли отдельный независимый процесс sirin-client -assist-daemon.
func isAssistDaemonRunning() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	myPID := os.Getpid()
	if b, err := os.ReadFile(assistPIDFilePath); err == nil {
		if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 && p != myPID {
			if cmdBytes, cerr := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", p)); cerr == nil {
				cmdStr := strings.ReplaceAll(string(cmdBytes), "\x00", " ")
				if strings.Contains(cmdStr, "sirin-assist") || (strings.Contains(cmdStr, "sirin-client") && strings.Contains(cmdStr, "assist-daemon")) {
					return true
				}
			}
		}
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := strconv.Atoi(e.Name())
		if err != nil || p <= 0 || p == myPID {
			continue
		}
		cmdBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", p))
		if err != nil || len(cmdBytes) == 0 {
			continue
		}
		cmdStr := strings.ReplaceAll(string(cmdBytes), "\x00", " ")
		if strings.Contains(cmdStr, "sirin-assist") || (strings.Contains(cmdStr, "sirin-client") && strings.Contains(cmdStr, "assist-daemon")) {
			return true
		}
	}
	return false
}

// isMainSirinRunning проверяет, запущен ли основной VPN-процесс sirin-client (исключая rpc и -assist-daemon).
func isMainSirinRunning() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	myPID := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := strconv.Atoi(e.Name())
		if err != nil || p <= 0 || p == myPID {
			continue
		}
		cmdBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", p))
		if err != nil || len(cmdBytes) == 0 {
			continue
		}
		cmdStr := strings.ReplaceAll(string(cmdBytes), "\x00", " ")
		if strings.Contains(cmdStr, "sirin-client") &&
			!strings.Contains(cmdStr, " rpc ") &&
			!strings.Contains(cmdStr, "assist-daemon") {
			return true
		}
	}
	return false
}

func detectVPNInterfaceUp(tunName string) bool {
	if strings.TrimSpace(tunName) == "" {
		tunName = "sirin0"
	}
	if !isMainSirinRunning() {
		return false
	}
	iface, err := net.InterfaceByName(tunName)
	if err != nil {
		return false
	}
	return iface.Flags&net.FlagUp != 0
}

// loadAssistConfigResilient пытается загрузить client.toml штатно, а при синтаксической ошибке
// в TOML всё равно извлекает password / api_url / device_id / remote_assist построчно,
// чтобы Out-of-Band удалёнка оставалась живой даже при сломанном конфиге!
func loadAssistConfigResilient(configPath string) *Config {
	if cfg, err := LoadConfig(configPath); err == nil && cfg != nil {
		return cfg
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil
	}
	cfg := &Config{
		TunName:      "sirin0",
		LanInterface: "br-lan",
		APIURL:       "https://" + assistDefaultAPIHost,
	}
	inSection := false
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if strings.HasPrefix(s, "[") {
			inSection = true
			continue
		}
		if inSection {
			continue
		}
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(s[:eq])
		v := strings.TrimSpace(s[eq+1:])
		if idx := strings.Index(v, " #"); idx >= 0 {
			v = strings.TrimSpace(v[:idx])
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "password":
			cfg.Password = v
		case "api_url":
			if v != "" {
				cfg.APIURL = v
			}
		case "device_id":
			cfg.DeviceID = v
		case "lan_interface":
			if v != "" {
				cfg.LanInterface = v
			}
		case "tun_name":
			if v != "" {
				cfg.TunName = v
			}
		case "remote_assist":
			b := strings.EqualFold(v, "true") || v == "1"
			cfg.RemoteAssist = &b
		}
	}
	if strings.TrimSpace(cfg.Password) == "" {
		return nil
	}
	return cfg
}

// RunRemoteAssistDaemon запускает полностью независимый (Out-of-Band) цикл удалённой поддержки.
// Он не зависит от состояния VPN-демона sirin-client: работает даже при выключенном,
// перезапускающемся или сломанном Sirin, и автоматически подхватывает изменения client.toml.
func RunRemoteAssistDaemon(ctx context.Context, configPath string) {
	_ = os.WriteFile(assistPIDFilePath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0644)
	defer os.Remove(assistPIDFilePath)
	defer os.Remove(assistStatusFilePath)

	ensureSupportSSHKey(defaultSupportSSHPubKey)
	supportPubKey, keyErr := parseOpenSSHEd25519PubKey(defaultSupportSSHPubKey)
	if keyErr != nil {
		log.Printf("[assist] Ошибка разбора Ed25519-ключа поддержки: %v", keyErr)
		return
	}

	pollClient := newRemoteAssistHTTPClient(25 * time.Second)
	ioClient := newRemoteAssistHTTPClient(25 * time.Second)

	log.Printf("[assist-daemon] Запущен независимый Out-of-Band сервис удалённой поддержки v%s (config=%s)", Version, configPath)

	for {
		if ctx.Err() != nil {
			return
		}
		cfg := loadAssistConfigResilient(configPath)
		if cfg == nil || strings.TrimSpace(cfg.Password) == "" {
			hostname, model, mac := detectRouterIdentity("br-lan")
			writeRemoteAssistStatus(remoteAssistStatus{
				Enabled:   true,
				Connected: false,
				Auth:      "Ed25519",
				Model:     model,
				MAC:       mac,
				LastError: fmt.Sprintf("ожидание ключа в %s (host=%s)", configPath, hostname),
			})
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
				continue
			}
		}
		if !cfg.IsRemoteAssistEnabled() {
			writeRemoteAssistStatus(remoteAssistStatus{Enabled: false, Connected: false, Auth: "Ed25519"})
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		apiBase := resolveRemoteAssistAPI(cfg)
		hostname, model, mac := detectRouterIdentity(cfg.LanInterface)
		vpnUp := detectVPNInterfaceUp(cfg.TunName)

		st := remoteAssistStatus{
			Enabled:   true,
			Connected: false,
			Auth:      "Ed25519",
			API:       apiBase,
			Model:     model,
			MAC:       mac,
		}

		q := url.Values{}
		q.Set("key", cfg.Password)
		q.Set("version", Version)
		q.Set("device_id", cfg.DeviceID)
		if hostname != "" {
			q.Set("hostname", hostname)
		}
		if model != "" {
			q.Set("model", model)
		}
		if mac != "" {
			q.Set("mac", mac)
		}
		if vpnUp {
			q.Set("vpn_up", "true")
		} else {
			q.Set("vpn_up", "false")
		}

		pollURL := apiBase + "/v1/support/poll?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		resp, err := pollClient.Do(req)
		if err != nil {
			st.Connected = false
			st.LastError = err.Error()
			writeRemoteAssistStatus(st)
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
				continue
			}
		}

		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		_ = resp.Body.Close()
		if rerr != nil || resp.StatusCode != http.StatusOK {
			st.Connected = false
			if rerr != nil {
				st.LastError = rerr.Error()
			} else {
				st.LastError = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			writeRemoteAssistStatus(st)
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		st.Connected = true
		st.LastError = ""
		st.LastOK = time.Now().UTC().Format(time.RFC3339)
		writeRemoteAssistStatus(st)

		var task remoteAssistTask
		if err := json.Unmarshal(body, &task); err != nil || task.Action == "" || task.Action == "none" {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}

		if err := verifyAssistTaskSignature(supportPubKey, cfg.Password, task, time.Now()); err != nil {
			log.Printf("[assist] ОТКЛОНЕНО (чужой): action=%q target=%q session=%s: %v",
				task.Action, task.Target, shortAssistID(task.SessionID), err)
			closeRemoteAssistSession(apiBase, cfg.Password, task.SessionID, ioClient)
			continue
		}

		switch task.Action {
		case "diag":
			go handleRemoteAssistDiag(ctx, ioClient, apiBase, cfg.Password, configPath, task.SessionID)
		case "upgrade":
			go handleRemoteAssistUpgrade(ctx, ioClient, apiBase, cfg.Password, configPath, task.SessionID, task.Target)
		case "tunnel":
			go handleRemoteAssistTunnel(ctx, ioClient, apiBase, cfg.Password, task.SessionID, task.Target)
		}
	}
}

func resolveRemoteAssistAPI(cfg *Config) string {
	base := ""
	if cfg != nil {
		base = strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	}
	if base == "" {
		base = "https://crp.guseynovia.ru"
	}
	return base
}

func detectRouterIdentity(lanIface string) (hostname, model, mac string) {
	if h, err := os.Hostname(); err == nil {
		hostname = strings.TrimSpace(h)
	}
	if b, err := os.ReadFile("/tmp/sysinfo/model"); err == nil {
		model = strings.TrimSpace(string(b))
	}
	if lanIface == "" {
		lanIface = "br-lan"
	}
	if b, err := os.ReadFile("/sys/class/net/" + lanIface + "/address"); err == nil {
		mac = strings.TrimSpace(string(b))
	}
	return hostname, model, mac
}

// RunRemoteAssistLoop держит фоновый исходящий long-poll канал до sirin-api (:443),
// позволяя администратору в любой момент снять диагностику или открыть SSH/LuCI туннель
// к роутеру за динамическим IP / CGNAT.
func RunRemoteAssistLoop(ctx context.Context, cfg *Config, configPath string, tunnelReady *atomic.Bool) {
	if cfg == nil || !cfg.IsRemoteAssistEnabled() || strings.TrimSpace(cfg.Password) == "" {
		writeRemoteAssistStatus(remoteAssistStatus{Enabled: false, Connected: false, Auth: "Ed25519"})
		return
	}
	defer os.Remove(assistStatusFilePath)

	ensureSupportSSHKey(defaultSupportSSHPubKey)
	supportPubKey, keyErr := parseOpenSSHEd25519PubKey(defaultSupportSSHPubKey)
	if keyErr != nil {
		log.Printf("[assist] Ошибка разбора Ed25519-ключа поддержки: %v", keyErr)
		return
	}

	apiBase := resolveRemoteAssistAPI(cfg)
	pollClient := newRemoteAssistHTTPClient(25 * time.Second)
	ioClient := newRemoteAssistHTTPClient(25 * time.Second)
	hostname, model, mac := detectRouterIdentity(cfg.LanInterface)

	st := remoteAssistStatus{
		Enabled:   true,
		Connected: false,
		Auth:      "Ed25519",
		API:       apiBase,
		Model:     model,
		MAC:       mac,
	}
	writeRemoteAssistStatus(st)

	log.Printf("[assist] Always-Ready Remote Assist активен (API: %s, auth=Ed25519, model=%q, host=%q, mac=%s)", apiBase, model, hostname, mac)

	for {
		if ctx.Err() != nil {
			return
		}

		vpnUp := tunnelReady != nil && tunnelReady.Load()
		q := url.Values{}
		q.Set("key", cfg.Password)
		q.Set("version", Version)
		q.Set("device_id", cfg.DeviceID)
		if hostname != "" {
			q.Set("hostname", hostname)
		}
		if model != "" {
			q.Set("model", model)
		}
		if mac != "" {
			q.Set("mac", mac)
		}
		if vpnUp {
			q.Set("vpn_up", "true")
		} else {
			q.Set("vpn_up", "false")
		}

		pollURL := apiBase + "/v1/support/poll?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		resp, err := pollClient.Do(req)
		if err != nil {
			st.Connected = false
			st.LastError = err.Error()
			writeRemoteAssistStatus(st)
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
				continue
			}
		}

		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		_ = resp.Body.Close()
		if rerr != nil || resp.StatusCode != http.StatusOK {
			st.Connected = false
			if rerr != nil {
				st.LastError = rerr.Error()
			} else {
				st.LastError = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			writeRemoteAssistStatus(st)
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		st.Connected = true
		st.LastError = ""
		st.LastOK = time.Now().UTC().Format(time.RFC3339)
		writeRemoteAssistStatus(st)

		var task remoteAssistTask
		if err := json.Unmarshal(body, &task); err != nil || task.Action == "" || task.Action == "none" {
			// Короткая пауза между циклами long-poll (сам сервер держит запрос до 10с)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}

		if err := verifyAssistTaskSignature(supportPubKey, cfg.Password, task, time.Now()); err != nil {
			log.Printf("[assist] ОТКЛОНЕНО (чужой): action=%q target=%q session=%s: %v",
				task.Action, task.Target, shortAssistID(task.SessionID), err)
			closeRemoteAssistSession(apiBase, cfg.Password, task.SessionID, ioClient)
			continue
		}

		switch task.Action {
		case "diag":
			go handleRemoteAssistDiag(ctx, ioClient, apiBase, cfg.Password, configPath, task.SessionID)
		case "upgrade":
			go handleRemoteAssistUpgrade(ctx, ioClient, apiBase, cfg.Password, configPath, task.SessionID, task.Target)
		case "tunnel":
			go handleRemoteAssistTunnel(ctx, ioClient, apiBase, cfg.Password, task.SessionID, task.Target)
		}
	}
}

func handleRemoteAssistDiag(ctx context.Context, client *http.Client, apiBase, key, configPath, sessID string) {
	log.Printf("[assist] Запрошена удалённая диагностика (session=%s)", shortAssistID(sessID))
	bundle := rpcDiagBundle(configPath, "")
	payload, err := json.Marshal(bundle)
	if err != nil {
		return
	}
	u := fmt.Sprintf("%s/v1/support/diag?key=%s&session=%s", apiBase, url.QueryEscape(key), url.QueryEscape(sessID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[assist] Ошибка отправки диагностики: %v", err)
		return
	}
	_ = resp.Body.Close()
	log.Printf("[assist] Диагностика отправлена (HTTP %d, %d байт)", resp.StatusCode, len(payload))
}

func sendRemoteAssistReport(ctx context.Context, client *http.Client, apiBase, key, sessID, filename, report string) {
	payload, err := json.Marshal(map[string]any{
		"ok":       true,
		"filename": filename,
		"report":   report,
	})
	if err != nil {
		return
	}
	u := fmt.Sprintf("%s/v1/support/diag?key=%s&session=%s", apiBase, url.QueryEscape(key), url.QueryEscape(sessID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[assist] Ошибка отправки ответа: %v", err)
		return
	}
	_ = resp.Body.Close()
}

func assistArchName() string {
	switch runtime.GOARCH {
	case "arm64":
		return "arm64"
	case "arm":
		return "armv7"
	case "mipsle":
		return "mipsle"
	case "mips":
		return "mips"
	case "amd64":
		return "x86_64"
	default:
		return runtime.GOARCH
	}
}

func atomicInstallFile(srcPath, dstPath string, mode os.FileMode) error {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return err
	}
	tmpDst := dstPath + ".new"
	if err := os.WriteFile(tmpDst, data, mode); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	if err := os.Chmod(tmpDst, mode); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	if err := os.Rename(tmpDst, dstPath); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	return nil
}

func fetchLatestRouterVersion(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/goodbrat-lab/sirin-vpn/releases?per_page=10", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "sirin-router-assist")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub API HTTP %d", resp.StatusCode)
	}
	var releases []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&releases); err != nil {
		return "", err
	}
	for _, r := range releases {
		if !r.Draft && !r.Prerelease && strings.HasPrefix(r.TagName, "router-v") {
			return strings.TrimPrefix(r.TagName, "router-v"), nil
		}
	}
	return "", fmt.Errorf("релиз router-v* не найден")
}

func extractTarGzSafe(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	cleanDest := filepath.Clean(destDir)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(filepath.Clean("/"+hdr.Name), string(os.PathSeparator))
		if rel == "" || rel == "." || strings.Contains(rel, "..") {
			continue
		}
		target := filepath.Join(cleanDest, rel)
		if !strings.HasPrefix(target, cleanDest+string(os.PathSeparator)) && target != cleanDest {
			return fmt.Errorf("unsafe tar path: %s", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0777)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(out, io.LimitReader(tr, 40*1024*1024))
			_ = out.Close()
			if cerr != nil {
				return cerr
			}
		}
	}
	return nil
}

// handleRemoteAssistUpgrade безопасно и атомарно обновляет роутер из официального sirin-full-<ver>-<arch>.tar.gz:
// проверка SHA-256 -> распаковка -> pre-flight тест бинарника (-version) -> бэкап .prev -> same-FS atomic rename -> рестарт.
func handleRemoteAssistUpgrade(ctx context.Context, reportClient *http.Client, apiBase, key, configPath, sessID, targetVer string) {
	upCtx, cancel := context.WithTimeout(ctx, 85*time.Second)
	defer cancel()

	dlClient := newWanHTTPClient(60 * time.Second)
	arch := assistArchName()
	ver := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(targetVer), "router-v"), "v")
	if ver == "" {
		var err error
		ver, err = fetchLatestRouterVersion(upCtx, dlClient)
		if err != nil {
			sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
				fmt.Sprintf("ERROR: не удалось определить последнюю версию: %v", err))
			return
		}
	}

	assetName := fmt.Sprintf("sirin-full-%s-%s.tar.gz", ver, arch)
	baseURL := fmt.Sprintf("https://github.com/goodbrat-lab/sirin-vpn/releases/download/router-v%s/", ver)
	archiveURL := baseURL + assetName
	sumsURL := baseURL + "checksums.txt"

	log.Printf("[assist] Запуск атомарного обновления до v%s (%s)...", ver, assetName)

	// 1. Скачиваем checksums.txt
	reqSums, _ := http.NewRequestWithContext(upCtx, http.MethodGet, sumsURL, nil)
	respSums, err := dlClient.Do(reqSums)
	if err != nil || respSums.StatusCode != http.StatusOK {
		if respSums != nil {
			_ = respSums.Body.Close()
		}
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: не удалось скачать checksums.txt (%s): %v", sumsURL, err))
		return
	}
	sumsBytes, _ := io.ReadAll(io.LimitReader(respSums.Body, 256*1024))
	_ = respSums.Body.Close()

	expectedSHA := ""
	for _, line := range strings.Split(string(sumsBytes), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == assetName {
			expectedSHA = strings.ToLower(fields[0])
			break
		}
	}
	if expectedSHA == "" {
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: %s не найден в checksums.txt (релиз router-v%s должен содержать sirin-full-*.tar.gz)", assetName, ver))
		return
	}

	// 2. Скачиваем архив и считаем SHA-256
	tmpDir := fmt.Sprintf("/tmp/sirin_assist_up_%d", time.Now().UnixNano())
	if err := os.MkdirAll(tmpDir, 0700); err != nil {
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: mkdir %s: %v", tmpDir, err))
		return
	}
	defer os.RemoveAll(tmpDir)

	archivePath := filepath.Join(tmpDir, assetName)
	reqPkg, _ := http.NewRequestWithContext(upCtx, http.MethodGet, archiveURL, nil)
	respPkg, err := dlClient.Do(reqPkg)
	if err != nil || respPkg.StatusCode != http.StatusOK {
		if respPkg != nil {
			_ = respPkg.Body.Close()
		}
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: не удалось скачать %s: %v", archiveURL, err))
		return
	}
	fOut, err := os.Create(archivePath)
	if err != nil {
		_ = respPkg.Body.Close()
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: create %s: %v", archivePath, err))
		return
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(fOut, hasher), io.LimitReader(respPkg.Body, 40*1024*1024))
	_ = respPkg.Body.Close()
	_ = fOut.Close()
	if copyErr != nil {
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: ошибка загрузки архива: %v", copyErr))
		return
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA != expectedSHA {
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: SHA-256 mismatch (expected %s, got %s)", expectedSHA, actualSHA))
		return
	}

	// 3. Распаковка и pre-flight проверка бинарника ДО замены
	extractDir := filepath.Join(tmpDir, "root")
	if err := extractTarGzSafe(archivePath, extractDir); err != nil {
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: распаковка архива: %v", err))
		return
	}
	stagedBin := filepath.Join(extractDir, "usr", "bin", "sirin-client")
	if _, err := os.Stat(stagedBin); err != nil {
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			"ERROR: в архиве отсутствует usr/bin/sirin-client")
		return
	}
	_ = os.Chmod(stagedBin, 0755)
	verOut, err := exec.CommandContext(upCtx, stagedBin, "-version").CombinedOutput()
	if err != nil {
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: pre-flight тест -version не пройден: %v (%s)", err, strings.TrimSpace(string(verOut))))
		return
	}

	// 4. Бэкап текущего бинарника и атомарная замена на той же ФС (без ETXTBSY)
	_ = atomicInstallFile("/usr/bin/sirin-client", "/usr/bin/sirin-client.prev", 0755)
	if err := atomicInstallFile(stagedBin, "/usr/bin/sirin-client", 0755); err != nil {
		sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: атомарная замена /usr/bin/sirin-client: %v", err))
		return
	}

	// Автономный бинарник /usr/bin/sirin-assist (если присутствует в архиве и прошёл -version)
	stagedAssist := filepath.Join(extractDir, "usr", "bin", "sirin-assist")
	if _, serr := os.Stat(stagedAssist); serr == nil {
		_ = os.Chmod(stagedAssist, 0755)
		if _, aerr := exec.CommandContext(upCtx, stagedAssist, "-version").CombinedOutput(); aerr == nil {
			_ = atomicInstallFile("/usr/bin/sirin-assist", "/usr/bin/sirin-assist.prev", 0755)
			_ = atomicInstallFile(stagedAssist, "/usr/bin/sirin-assist", 0755)
		}
	}

	installPairs := []struct {
		rel  string
		dst  string
		mode os.FileMode
	}{
		{"etc/init.d/sirin", "/etc/init.d/sirin", 0755},
		{"etc/init.d/sirin-assist", "/etc/init.d/sirin-assist", 0755},
		{"etc/hotplug.d/iface/99-sirin", "/etc/hotplug.d/iface/99-sirin", 0755},
		{"etc/sirin/client.toml.example", "/etc/sirin/client.toml.example", 0644},
		{"usr/libexec/rpcd/sirin", "/usr/libexec/rpcd/sirin", 0755},
		{"usr/share/rpcd/acl.d/luci-app-sirin.json", "/usr/share/rpcd/acl.d/luci-app-sirin.json", 0644},
		{"usr/share/luci/menu.d/luci-app-sirin.json", "/usr/share/luci/menu.d/luci-app-sirin.json", 0644},
		{"www/luci-static/resources/view/sirin/overview.js", "/www/luci-static/resources/view/sirin/overview.js", 0644},
	}
	for _, p := range installPairs {
		src := filepath.Join(extractDir, filepath.FromSlash(p.rel))
		if _, err := os.Stat(src); err == nil {
			_ = atomicInstallFile(src, p.dst, p.mode)
		}
	}

	// 5. Очистка кэша LuCI
	if matches, err := filepath.Glob("/tmp/luci-indexcache*"); err == nil {
		for _, m := range matches {
			_ = os.RemoveAll(m)
		}
	}
	_ = os.RemoveAll("/tmp/luci-modulecache")

	msg := fmt.Sprintf("OK: роутер обновлён до v%s (%s, SHA-256 OK, pre-flight: %s). Перезапуск служб через 1 сек...",
		ver, assetName, strings.TrimSpace(string(verOut)))
	log.Printf("[assist] %s", msg)
	sendRemoteAssistReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt", msg)

	// 6. Безопасный отложенный рестарт служб (сначала rpcd/uhttpd/sirin, затем мягкий рестарт sirin-assist)
	_ = exec.Command("sh", "-c", "(sleep 1; [ -x /etc/init.d/sirin-assist ] && /etc/init.d/sirin-assist enable >/dev/null 2>&1 || true; /etc/init.d/rpcd restart >/dev/null 2>&1 || true; /etc/init.d/uhttpd restart >/dev/null 2>&1 || true; /etc/init.d/sirin restart >/dev/null 2>&1 || true; sleep 2; [ -x /etc/init.d/sirin-assist ] && /etc/init.d/sirin-assist restart >/dev/null 2>&1 || true) </dev/null >/dev/null 2>&1 &").Start()
}

func isAllowedAssistTarget(target string) bool {
	return target == "127.0.0.1:22" || target == "127.0.0.1:80"
}

func handleRemoteAssistTunnel(ctx context.Context, client *http.Client, apiBase, key, sessID, target string) {
	if !isAllowedAssistTarget(target) {
		log.Printf("[assist] Отклонён недопустимый target %q", target)
		return
	}

	sessCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	localConn, err := net.DialTimeout("tcp", target, 3*time.Second)
	if err != nil {
		log.Printf("[assist] Не удалось открыть локальный %s: %v", target, err)
		closeRemoteAssistSession(apiBase, key, sessID, client)
		return
	}
	defer localConn.Close()
	defer closeRemoteAssistSession(apiBase, key, sessID, client)
	stopWatch := context.AfterFunc(sessCtx, func() {
		_ = localConn.Close()
	})
	defer stopWatch()

	log.Printf("[assist] Открыт удалённый туннель к %s (session=%s)", target, shortAssistID(sessID))

	ioURL := fmt.Sprintf("%s/v1/support/io?key=%s&session=%s", apiBase, url.QueryEscape(key), url.QueryEscape(sessID))

	var wg sync.WaitGroup
	wg.Add(2)

	// 1. Local TCP -> Admin (POST /v1/support/io)
	go func() {
		defer wg.Done()
		defer cancel()
		buf := make([]byte, 32*1024)
		for {
			_ = localConn.SetReadDeadline(time.Now().Add(60 * time.Second))
			n, rerr := localConn.Read(buf)
			if n > 0 {
				req, err := http.NewRequestWithContext(sessCtx, http.MethodPost, ioURL, bytes.NewReader(buf[:n]))
				if err != nil {
					return
				}
				req.Header.Set("Content-Type", "application/octet-stream")
				resp, err := client.Do(req)
				if err != nil {
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusGone || resp.StatusCode >= 400 {
					return
				}
			}
			if rerr != nil {
				if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
					if sessCtx.Err() != nil {
						return
					}
					continue
				}
				return
			}
		}
	}()

	// 2. Admin -> Local TCP (GET /v1/support/io)
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			if sessCtx.Err() != nil {
				return
			}
			req, err := http.NewRequestWithContext(sessCtx, http.MethodGet, ioURL, nil)
			if err != nil {
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				if sessCtx.Err() != nil {
					return
				}
				time.Sleep(500 * time.Millisecond)
				continue
			}
			data, rerr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusGone || resp.StatusCode >= 400 {
				return
			}
			if rerr == nil && len(data) > 0 {
				if _, werr := localConn.Write(data); werr != nil {
					return
				}
			}
		}
	}()

	wg.Wait()
	log.Printf("[assist] Удалённый туннель к %s завершён (session=%s)", target, shortAssistID(sessID))
}

func closeRemoteAssistSession(apiBase, key, sessID string, client *http.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	u := fmt.Sprintf("%s/v1/support/io?key=%s&session=%s", apiBase, url.QueryEscape(key), url.QueryEscape(sessID))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

func shortAssistID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
