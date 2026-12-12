package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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

func newRemoteAssistHTTPClient(timeout time.Duration) *http.Client {
	// Идём через физический WAN (SO_MARK = 0x2), чтобы удалённый доступ работал
	// даже если сам VPN-туннель sirin0 упал или завис!
	d := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   markWanSocket,
	}
	tr := &http.Transport{
		DialContext:         d.DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     60 * time.Second,
		MaxIdleConns:        4,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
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
