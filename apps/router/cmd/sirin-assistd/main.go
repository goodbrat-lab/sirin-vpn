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
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var Version = "2.3.21"

const (
	defaultSupportSSHPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDB1YUpOSOHkMsj+Moy/r67NHVfDVT/XS7dPbmR/mhE/ crp@guseynovia.ru"
	assistStatusFilePath    = "/tmp/sirin_assist_status.json"
	assistPIDFilePath       = "/var/run/sirin-assist.pid"
	assistAPIIPCachePath    = "/etc/sirin/assist_api_ip.cache"
	assistDefaultAPIHost    = "crp.guseynovia.ru"
	assistSigMaxSkewSec     = 120
	placeholderUUID         = "REPLACE_WITH_YOUR_UUID"
)

type assistConfig struct {
	Password     string
	APIURL       string
	DeviceID     string
	LanInterface string
	TunName      string
	Enabled      bool
}

type assistStatus struct {
	Enabled    bool   `json:"enabled"`
	Connected  bool   `json:"connected"`
	Standalone bool   `json:"standalone"`
	Version    string `json:"version,omitempty"`
	Auth       string `json:"auth"`
	API        string `json:"api,omitempty"`
	Model      string `json:"model,omitempty"`
	MAC        string `json:"mac,omitempty"`
	LastOK     string `json:"last_ok,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	UpdatedAt  int64  `json:"updated_at"`
}

type assistTask struct {
	SessionID string `json:"session_id"`
	Action    string `json:"action"` // "none", "diag", "tunnel", "upgrade"
	Target    string `json:"target"`
	Timestamp int64  `json:"ts"`
	Signature string `json:"sig"`
}

func main() {
	configPath := flag.String("config", "/etc/sirin/client.toml", "путь к конфигурационному файлу Sirin")
	showVersion := flag.Bool("version", false, "показать версию и выйти")
	flag.Parse()

	if *showVersion {
		fmt.Printf("sirin-assist v%s (standalone Out-of-Band OpenWrt daemon)\n", Version)
		return
	}

	signal.Ignore(syscall.SIGHUP)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		cancel()
	}()

	runDaemon(ctx, *configPath)
}

func writeAssistStatus(st assistStatus) {
	st.UpdatedAt = time.Now().Unix()
	st.Standalone = true
	st.Version = Version
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := assistStatusFilePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err == nil {
		_ = os.Rename(tmp, assistStatusFilePath)
	}
}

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

func verifyTaskSignature(pubKey ed25519.PublicKey, routerUUID string, task assistTask, now time.Time) error {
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

// loadAssistConfigResilient читает верхнеуровневые параметры из /etc/sirin/client.toml
// без зависимости от строгого TOML-парсера (выдерживает синтаксические ошибки в секциях ниже).
func loadAssistConfigResilient(configPath string) *assistConfig {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil
	}
	cfg := &assistConfig{
		APIURL:       "https://" + assistDefaultAPIHost,
		LanInterface: "br-lan",
		TunName:      "sirin0",
		Enabled:      true,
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
			if v != placeholderUUID {
				cfg.Password = v
			}
		case "api_url":
			if v != "" {
				cfg.APIURL = strings.TrimRight(v, "/")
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
			cfg.Enabled = strings.EqualFold(v, "true") || v == "1"
		}
	}
	return cfg
}

func lookupHostViaWanDNS(ctx context.Context, host, dnsServer string) string {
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
	cachedAPIIPMu  sync.Mutex
	cachedAPIIPMem string
)

func saveCachedAPIIP(ipStr string) {
	ipStr = strings.TrimSpace(ipStr)
	if ip := net.ParseIP(ipStr); ip == nil || ip.To4() == nil {
		return
	}
	cachedAPIIPMu.Lock()
	defer cachedAPIIPMu.Unlock()
	if cachedAPIIPMem == ipStr {
		return
	}
	if cachedAPIIPMem == "" {
		if diskIP := loadCachedAPIIP(); diskIP == ipStr {
			cachedAPIIPMem = diskIP
			return
		}
	}
	_ = os.MkdirAll(filepath.Dir(assistAPIIPCachePath), 0755)
	if err := os.WriteFile(assistAPIIPCachePath, []byte(ipStr+"\n"), 0644); err == nil {
		cachedAPIIPMem = ipStr
	}
}

func loadCachedAPIIP() string {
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
	d := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   markWanSocket,
	}
	dialContext := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, splitErr := net.SplitHostPort(addr)
		lowHost := strings.ToLower(host)
		useAPICache := splitErr == nil && !strings.HasSuffix(lowHost, "github.com") && !strings.HasSuffix(lowHost, "githubusercontent.com")
		conn, err := d.DialContext(ctx, network, addr)
		if err == nil {
			if useAPICache {
				if tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr); ok && tcpAddr.IP != nil {
					saveCachedAPIIP(tcpAddr.IP.String())
				}
			}
			return conn, nil
		}
		if splitErr == nil && net.ParseIP(host) == nil {
			var candidates []string
			for _, dnsSrv := range []string{"77.88.8.8:53", "1.1.1.1:53"} {
				if ip := lookupHostViaWanDNS(ctx, host, dnsSrv); ip != "" {
					candidates = append(candidates, ip)
					break
				}
			}
			if useAPICache {
				if cached := loadCachedAPIIP(); cached != "" {
					candidates = append(candidates, cached)
				}
			}
			for _, ip := range candidates {
				if fbConn, fbErr := d.DialContext(ctx, network, net.JoinHostPort(ip, port)); fbErr == nil {
					if useAPICache {
						saveCachedAPIIP(ip)
					}
					return fbConn, nil
				}
			}
		}
		return nil, err
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:         dialContext,
			TLSHandshakeTimeout: 5 * time.Second,
			IdleConnTimeout:     60 * time.Second,
			MaxIdleConns:        4,
		},
		Timeout: timeout,
	}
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

func detectVPNUp(tunName string) bool {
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

func runDaemon(ctx context.Context, configPath string) {
	_ = os.WriteFile(assistPIDFilePath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0644)
	defer os.Remove(assistPIDFilePath)
	defer os.Remove(assistStatusFilePath)

	ensureSupportSSHKey(defaultSupportSSHPubKey)
	supportPubKey, err := parseOpenSSHEd25519PubKey(defaultSupportSSHPubKey)
	if err != nil {
		log.Printf("[sirin-assist] Ошибка разбора Ed25519-ключа поддержки: %v", err)
		return
	}

	pollClient := newWanHTTPClient(25 * time.Second)
	ioClient := newWanHTTPClient(25 * time.Second)

	log.Printf("[sirin-assist] Запущен автономный Out-of-Band демон v%s (config=%s)", Version, configPath)

	for {
		if ctx.Err() != nil {
			return
		}
		cfg := loadAssistConfigResilient(configPath)
		if cfg == nil || strings.TrimSpace(cfg.Password) == "" {
			hostname, model, mac := detectRouterIdentity("br-lan")
			writeAssistStatus(assistStatus{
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
		if !cfg.Enabled {
			writeAssistStatus(assistStatus{Enabled: false, Connected: false, Auth: "Ed25519"})
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		apiBase := cfg.APIURL
		if apiBase == "" {
			apiBase = "https://" + assistDefaultAPIHost
		}
		hostname, model, mac := detectRouterIdentity(cfg.LanInterface)
		vpnUp := detectVPNUp(cfg.TunName)

		st := assistStatus{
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
			st.LastError = err.Error()
			writeAssistStatus(st)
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
			if rerr != nil {
				st.LastError = rerr.Error()
			} else {
				st.LastError = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			writeAssistStatus(st)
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
		writeAssistStatus(st)

		var task assistTask
		if err := json.Unmarshal(body, &task); err != nil || task.Action == "" || task.Action == "none" {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}

		if err := verifyTaskSignature(supportPubKey, cfg.Password, task, time.Now()); err != nil {
			log.Printf("[sirin-assist] ОТКЛОНЕНО (чужой): action=%q target=%q session=%s: %v",
				task.Action, task.Target, shortID(task.SessionID), err)
			closeSession(apiBase, cfg.Password, task.SessionID, ioClient)
			continue
		}

		switch task.Action {
		case "diag":
			go handleDiag(ctx, ioClient, apiBase, cfg.Password, configPath, task.SessionID)
		case "upgrade":
			go handleUpgrade(ctx, ioClient, apiBase, cfg.Password, task.SessionID, task.Target)
		case "tunnel":
			go handleTunnel(ctx, ioClient, apiBase, cfg.Password, task.SessionID, task.Target)
		}
	}
}

func handleDiag(ctx context.Context, client *http.Client, apiBase, key, configPath, sessID string) {
	log.Printf("[sirin-assist] Запрошена удалённая диагностика (session=%s)", shortID(sessID))
	var payload []byte

	// 1. Пробуем штатный сборщик диагностики через sirin-client
	if out, err := exec.CommandContext(ctx, "/usr/bin/sirin-client", "--config", configPath, "rpc", "get_diag_bundle", "{}").Output(); err == nil && len(bytes.TrimSpace(out)) > 0 {
		payload = bytes.TrimSpace(out)
	} else {
		// 2. Аварийный автономный сборщик, если sirin-client отсутствует или повреждён!
		var b strings.Builder
		b.WriteString(fmt.Sprintf("=== SIRIN EMERGENCY OUT-OF-BAND DIAG (sirin-assist v%s) ===\n", Version))
		b.WriteString(fmt.Sprintf("sirin-client rpc error: %v\n\n", err))
		for _, c := range []struct{ title, cmd string }{
			{"UNAME", "uname -a"},
			{"PROCESSES", "ps w | grep -E 'sirin|dropbear|dnsmasq'"},
			{"DISK", "df -h"},
			{"IP ROUTE", "ip route show; echo '--- table 100 ---'; ip route show table 100 2>/dev/null; echo '--- table 200 ---'; ip route show table 200 2>/dev/null"},
			{"NFT TABLES", "nft list tables 2>/dev/null"},
			{"LOGREAD TAIL", "logread 2>/dev/null | grep -i sirin | tail -n 120"},
		} {
			b.WriteString("=== " + c.title + " ===\n")
			co, _ := exec.CommandContext(ctx, "sh", "-c", c.cmd).CombinedOutput()
			b.Write(co)
			b.WriteString("\n")
		}
		payload, _ = json.Marshal(map[string]any{
			"ok":       true,
			"filename": fmt.Sprintf("sirin-emergency-diag-%s.txt", time.Now().Format("20060102-150405")),
			"report":   b.String(),
		})
	}

	u := fmt.Sprintf("%s/v1/support/diag?key=%s&session=%s", apiBase, url.QueryEscape(key), url.QueryEscape(sessID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		log.Printf("[sirin-assist] Диагностика отправлена (HTTP %d, %d байт)", resp.StatusCode, len(payload))
	}
}

func sendReport(ctx context.Context, client *http.Client, apiBase, key, sessID, filename, report string) {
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
	if err == nil {
		_ = resp.Body.Close()
	}
}

func archName() string {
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

func fetchLatestVersion(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/goodbrat-lab/sirin-vpn/releases?per_page=10", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "sirin-assist-standalone")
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

func handleUpgrade(ctx context.Context, reportClient *http.Client, apiBase, key, sessID, targetVer string) {
	upCtx, cancel := context.WithTimeout(ctx, 85*time.Second)
	defer cancel()

	dlClient := newWanHTTPClient(60 * time.Second)
	arch := archName()
	ver := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(targetVer), "router-v"), "v")
	if ver == "" {
		var err error
		ver, err = fetchLatestVersion(upCtx, dlClient)
		if err != nil {
			sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
				fmt.Sprintf("ERROR: не удалось определить последнюю версию: %v", err))
			return
		}
	}

	assetName := fmt.Sprintf("sirin-full-%s-%s.tar.gz", ver, arch)
	baseURL := fmt.Sprintf("https://github.com/goodbrat-lab/sirin-vpn/releases/download/router-v%s/", ver)
	archiveURL := baseURL + assetName
	sumsURL := baseURL + "checksums.txt"

	log.Printf("[sirin-assist] Запуск атомарного обновления до v%s (%s)...", ver, assetName)

	reqSums, _ := http.NewRequestWithContext(upCtx, http.MethodGet, sumsURL, nil)
	respSums, err := dlClient.Do(reqSums)
	if err != nil || respSums.StatusCode != http.StatusOK {
		if respSums != nil {
			_ = respSums.Body.Close()
		}
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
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
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: %s не найден в checksums.txt", assetName))
		return
	}

	tmpDir := fmt.Sprintf("/tmp/sirin_assist_up_%d", time.Now().UnixNano())
	if err := os.MkdirAll(tmpDir, 0700); err != nil {
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt", fmt.Sprintf("ERROR: mkdir: %v", err))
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
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: не удалось скачать %s: %v", archiveURL, err))
		return
	}
	fOut, err := os.Create(archivePath)
	if err != nil {
		_ = respPkg.Body.Close()
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt", fmt.Sprintf("ERROR: create: %v", err))
		return
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(fOut, hasher), io.LimitReader(respPkg.Body, 40*1024*1024))
	_ = respPkg.Body.Close()
	_ = fOut.Close()
	if copyErr != nil {
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt", fmt.Sprintf("ERROR: загрузка: %v", copyErr))
		return
	}
	if actualSHA := hex.EncodeToString(hasher.Sum(nil)); actualSHA != expectedSHA {
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: SHA-256 mismatch (expected %s, got %s)", expectedSHA, actualSHA))
		return
	}

	extractDir := filepath.Join(tmpDir, "root")
	if err := extractTarGzSafe(archivePath, extractDir); err != nil {
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt", fmt.Sprintf("ERROR: распаковка: %v", err))
		return
	}
	stagedClient := filepath.Join(extractDir, "usr", "bin", "sirin-client")
	_ = os.Chmod(stagedClient, 0755)
	verOut, err := exec.CommandContext(upCtx, stagedClient, "-version").CombinedOutput()
	if err != nil {
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt",
			fmt.Sprintf("ERROR: pre-flight sirin-client -version не пройден: %v", err))
		return
	}

	_ = atomicInstallFile("/usr/bin/sirin-client", "/usr/bin/sirin-client.prev", 0755)
	if err := atomicInstallFile(stagedClient, "/usr/bin/sirin-client", 0755); err != nil {
		sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt", fmt.Sprintf("ERROR: замена sirin-client: %v", err))
		return
	}

	// Автономный бинарник sirin-assist обновляем отдельно и только после его собственного pre-flight!
	assistUpdated := false
	stagedAssist := filepath.Join(extractDir, "usr", "bin", "sirin-assist")
	if _, serr := os.Stat(stagedAssist); serr == nil {
		_ = os.Chmod(stagedAssist, 0755)
		if _, aerr := exec.CommandContext(upCtx, stagedAssist, "-version").CombinedOutput(); aerr == nil {
			_ = atomicInstallFile("/usr/bin/sirin-assist", "/usr/bin/sirin-assist.prev", 0755)
			if atomicInstallFile(stagedAssist, "/usr/bin/sirin-assist", 0755) == nil {
				assistUpdated = true
			}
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

	if matches, err := filepath.Glob("/tmp/luci-indexcache*"); err == nil {
		for _, m := range matches {
			_ = os.RemoveAll(m)
		}
	}
	_ = os.RemoveAll("/tmp/luci-modulecache")

	msg := fmt.Sprintf("OK: роутер обновлён до v%s (%s, SHA-256 OK, pre-flight: %s, standalone-assist=%v). Перезапуск служб через 1 сек...",
		ver, assetName, strings.TrimSpace(string(verOut)), assistUpdated)
	log.Printf("[sirin-assist] %s", msg)
	sendReport(upCtx, reportClient, apiBase, key, sessID, "upgrade.txt", msg)

	_ = exec.Command("sh", "-c", "(sleep 1; [ -x /etc/init.d/sirin-assist ] && /etc/init.d/sirin-assist enable >/dev/null 2>&1 || true; /etc/init.d/rpcd restart >/dev/null 2>&1 || true; /etc/init.d/uhttpd restart >/dev/null 2>&1 || true; /etc/init.d/sirin restart >/dev/null 2>&1 || true; sleep 2; [ -x /etc/init.d/sirin-assist ] && /etc/init.d/sirin-assist restart >/dev/null 2>&1 || true) </dev/null >/dev/null 2>&1 &").Start()
}

func isAllowedTarget(target string) bool {
	return target == "127.0.0.1:22" || target == "127.0.0.1:80"
}

func handleTunnel(ctx context.Context, client *http.Client, apiBase, key, sessID, target string) {
	if !isAllowedTarget(target) {
		log.Printf("[sirin-assist] Отклонён недопустимый target %q", target)
		return
	}

	sessCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	localConn, err := net.DialTimeout("tcp", target, 3*time.Second)
	if err != nil {
		log.Printf("[sirin-assist] Не удалось открыть локальный %s: %v", target, err)
		closeSession(apiBase, key, sessID, client)
		return
	}
	defer localConn.Close()
	defer closeSession(apiBase, key, sessID, client)
	stopWatch := context.AfterFunc(sessCtx, func() {
		_ = localConn.Close()
	})
	defer stopWatch()

	log.Printf("[sirin-assist] Открыт удалённый туннель к %s (session=%s)", target, shortID(sessID))
	ioURL := fmt.Sprintf("%s/v1/support/io?key=%s&session=%s", apiBase, url.QueryEscape(key), url.QueryEscape(sessID))

	var wg sync.WaitGroup
	wg.Add(2)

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
	log.Printf("[sirin-assist] Удалённый туннель к %s завершён (session=%s)", target, shortID(sessID))
}

func closeSession(apiBase, key, sessID string, client *http.Client) {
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

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
