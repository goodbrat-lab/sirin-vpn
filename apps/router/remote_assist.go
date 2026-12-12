package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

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
		return
	}
	apiBase := resolveRemoteAssistAPI(cfg)
	pollClient := newRemoteAssistHTTPClient(25 * time.Second)
	ioClient := newRemoteAssistHTTPClient(25 * time.Second)
	hostname, model, mac := detectRouterIdentity(cfg.LanInterface)

	log.Printf("[assist] Always-Ready Remote Assist активен (API: %s, model=%q, host=%q, mac=%s)", apiBase, model, hostname, mac)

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
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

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
