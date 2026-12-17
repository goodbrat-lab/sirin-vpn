package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

type routerInfo struct {
	UUID        string `json:"uuid"`
	Name        string `json:"name"`
	DeviceID    string `json:"device_id"`
	Hostname    string `json:"hostname"`
	Model       string `json:"model"`
	MAC         string `json:"mac"`
	Version     string `json:"version"`
	VPNUp       bool   `json:"vpn_up"`
	WANIP       string `json:"wan_ip"`
	LastSeenSec int64  `json:"last_seen_sec"`
	Online      bool   `json:"online"`
}

func main() {
	apiURL := flag.String("api", envOr("SIRIN_API_URL", "https://crp.guseynovia.ru"), "URL сервера sirin-api")
	token := flag.String("token", os.Getenv("SIRIN_ADMIN_TOKEN"), "Admin Bearer token (или env SIRIN_ADMIN_TOKEN)")
	listen := flag.String("listen", "", "Локальный адрес проброса (по умолчанию 127.0.0.1:2222 для ssh, 127.0.0.1:8088 для luci)")
	outFile := flag.String("out", "", "Файл для сохранения диагностики (для команды diag)")
	sshKeyPath := flag.String("ssh-key", defaultSSHKeyPath(), "Путь к приватному Ed25519 ключу (~/.ssh/id_ed25519) для криптоподписи команд")
	flag.Parse()

	args := flag.Args()
	if len(args) == 0 {
		printUsage()
		os.Exit(1)
	}
	if strings.TrimSpace(*token) == "" {
		fmt.Fprintln(os.Stderr, "Ошибка: укажите -token или переменную окружения SIRIN_ADMIN_TOKEN")
		os.Exit(1)
	}

	base := strings.TrimRight(*apiURL, "/")
	cmd := strings.ToLower(args[0])

	switch cmd {
	case "list":
		routers, err := fetchRouters(base, *token)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка: %v\n", err)
			os.Exit(1)
		}
		printRoutersTable(routers)

	case "diag":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "Использование: sirin-assist diag <имя|uuid|mac>")
			os.Exit(1)
		}
		privKey, err := loadEd25519PrivateKey(*sshKeyPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка загрузки Ed25519 ключа %s: %v\n", *sshKeyPath, err)
			os.Exit(1)
		}
		r, err := resolveRouter(base, *token, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Запрашиваю диагностику у роутера: %s | %s | MAC=%s | WAN=%s ...\n", r.Name, r.Model, r.MAC, r.WANIP)
		filename, report, err := requestDiag(base, *token, r.UUID, privKey)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка получения диагностики: %v\n", err)
			os.Exit(1)
		}
		if *outFile != "" {
			filename = *outFile
		} else {
			filename = sanitizeDiagFilename(filename)
		}
		if err := os.WriteFile(filename, []byte(report), 0600); err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка записи %s: %v\n", filename, err)
			os.Exit(1)
		}
		fmt.Printf("Готово! Отчёт сохранён в %s (%d байт)\n", filename, len(report))

	case "upgrade":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "Использование: sirin-assist upgrade <имя|uuid|mac> [версия]")
			os.Exit(1)
		}
		privKey, err := loadEd25519PrivateKey(*sshKeyPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка загрузки Ed25519 ключа %s: %v\n", *sshKeyPath, err)
			os.Exit(1)
		}
		targetVer := ""
		if len(args) >= 3 {
			targetVer = strings.TrimPrefix(strings.TrimSpace(args[2]), "router-v")
			targetVer = strings.TrimPrefix(targetVer, "v")
		}
		r, err := resolveRouter(base, *token, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка: %v\n", err)
			os.Exit(1)
		}
		verLabel := targetVer
		if verLabel == "" {
			verLabel = "latest"
		}
		fmt.Printf("Запускаю атомарное обновление (%s) на роутере: %s | %s | MAC=%s | тек.версия=%s ...\n",
			verLabel, r.Name, r.Model, r.MAC, r.Version)
		report, err := requestUpgrade(base, *token, r.UUID, targetVer, privKey)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка удалённого обновления: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(report)

	case "ssh", "luci":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "Использование: sirin-assist %s <имя|uuid|mac>\n", cmd)
			os.Exit(1)
		}
		privKey, err := loadEd25519PrivateKey(*sshKeyPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка загрузки Ed25519 ключа %s: %v\n", *sshKeyPath, err)
			os.Exit(1)
		}
		target := "127.0.0.1:22"
		listenAddr := *listen
		if cmd == "luci" {
			target = "127.0.0.1:80"
			if listenAddr == "" {
				listenAddr = "127.0.0.1:8088"
			}
		} else if listenAddr == "" {
			listenAddr = "127.0.0.1:2222"
		}

		r, err := resolveRouter(base, *token, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Цель: %s | Модель: %s | Host: %s | MAC: %s | WAN: %s | Ver: %s\n",
			r.Name, r.Model, r.Hostname, r.MAC, r.WANIP, r.Version)
		if err := runLocalForwarder(base, *token, r.UUID, target, listenAddr, cmd, privKey); err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка проброса: %v\n", err)
			os.Exit(1)
		}

	default:
		printUsage()
		os.Exit(1)
	}
}

func sanitizeDiagFilename(name string) string {
	s := strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if s == "" {
		return "sirin-diag.txt"
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "sirin-diag.txt"
		}
	}
	base := filepath.Base(s)
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return "sirin-diag.txt"
	}
	return base
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func printUsage() {
	fmt.Println("Sirin Remote Assist CLI — удалённый доступ к роутерам за NAT/динамическим IP")
	fmt.Println("Команды:")
	fmt.Println("  sirin-assist list                         — список всех роутеров (имя, модель, MAC, WAN IP, VPN)")
	fmt.Println("  sirin-assist diag <имя|uuid|mac>          — скачать полный диагностический отчёт с роутера")
	fmt.Println("  sirin-assist upgrade <имя|uuid|mac> [ver] — безопасно атомарно обновить роутер (SHA-256 + pre-flight)")
	fmt.Println("  sirin-assist ssh  <имя|uuid|mac>          — пробросить SSH роутера на 127.0.0.1:2222")
	fmt.Println("  sirin-assist luci <имя|uuid|mac>          — пробросить LuCI роутера на http://127.0.0.1:8088")
}

func fetchRouters(base, token string) ([]routerInfo, error) {
	req, _ := http.NewRequest(http.MethodGet, base+"/v1/admin/support/routers", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Routers []routerInfo `json:"routers"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out.Routers, nil
}

func printRoutersTable(routers []routerInfo) {
	if len(routers) == 0 {
		fmt.Println("Нет роутеров, вышедших на связь с Remote Assist.")
		return
	}
	fmt.Printf("%-16s | %-20s | %-14s | %-17s | %-6s | %-4s | %-15s | %s\n",
		"КЛИЕНТ", "МОДЕЛЬ", "HOSTNAME", "MAC", "VER", "VPN", "WAN IP", "СТАТУС")
	fmt.Println(strings.Repeat("-", 116))
	for _, r := range routers {
		vpn := "DOWN"
		if r.VPNUp {
			vpn = "UP"
		}
		st := fmt.Sprintf("offline (%ds)", r.LastSeenSec)
		if r.Online {
			st = fmt.Sprintf("ONLINE (%ds)", r.LastSeenSec)
		}
		fmt.Printf("%-16s | %-20s | %-14s | %-17s | %-6s | %-4s | %-15s | %s\n",
			trunc(r.Name, 16), trunc(r.Model, 20), trunc(r.Hostname, 14), trunc(r.MAC, 17),
			trunc(r.Version, 6), vpn, trunc(r.WANIP, 15), st)
	}
}

func trunc(s string, n int) string {
	if s == "" {
		return "—"
	}
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	return string(runes[:n-1]) + "…"
}

func resolveRouter(base, token, query string) (routerInfo, error) {
	routers, err := fetchRouters(base, token)
	if err != nil {
		return routerInfo{}, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var matches []routerInfo
	for _, r := range routers {
		if strings.ToLower(r.UUID) == q ||
			strings.ToLower(r.Name) == q ||
			strings.ToLower(r.MAC) == q ||
			strings.Contains(strings.ToLower(r.Name), q) ||
			strings.HasPrefix(strings.ToLower(r.UUID), q) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 0 {
		return routerInfo{}, fmt.Errorf("роутер %q не найден (проверьте 'sirin-assist list')", query)
	}
	if len(matches) > 1 {
		var names []string
		for _, m := range matches {
			names = append(names, fmt.Sprintf("%s (%s, %s)", m.Name, m.Model, m.MAC))
		}
		return routerInfo{}, fmt.Errorf("найдено несколько роутеров: %s — уточните запрос", strings.Join(names, "; "))
	}
	return matches[0], nil
}

func defaultSSHKeyPath() string {
	if p := strings.TrimSpace(os.Getenv("SIRIN_ASSIST_KEY")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "id_ed25519"
	}
	return filepath.Join(home, ".ssh", "id_ed25519")
}

func loadEd25519PrivateKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	parsed, err := ssh.ParseRawPrivateKey(raw)
	if err != nil {
		return nil, err
	}
	switch k := parsed.(type) {
	case *ed25519.PrivateKey:
		return *k, nil
	case ed25519.PrivateKey:
		return k, nil
	default:
		return nil, fmt.Errorf("ключ %s не является Ed25519 (получен %T)", path, parsed)
	}
}

func signAssistCommand(priv ed25519.PrivateKey, uuid, action, target string) (int64, string) {
	ts := time.Now().Unix()
	msg := fmt.Sprintf("sirin-assist-v1|%s|%s|%s|%d", uuid, action, target, ts)
	sig := ed25519.Sign(priv, []byte(msg))
	return ts, base64.StdEncoding.EncodeToString(sig)
}

func requestUpgrade(base, token, uuid, targetVer string, priv ed25519.PrivateKey) (string, error) {
	ts, sig := signAssistCommand(priv, uuid, "upgrade", targetVer)
	payload, _ := json.Marshal(map[string]any{
		"uuid":   uuid,
		"action": "upgrade",
		"target": targetVer,
		"ts":     ts,
		"sig":    sig,
	})
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/admin/support/connect", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 95 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Report string `json:"report"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", err
	}
	return out.Report, nil
}

func requestDiag(base, token, uuid string, priv ed25519.PrivateKey) (string, string, error) {
	ts, sig := signAssistCommand(priv, uuid, "diag", "")
	payload, _ := json.Marshal(map[string]any{
		"uuid":   uuid,
		"action": "diag",
		"ts":     ts,
		"sig":    sig,
	})
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/admin/support/connect", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Filename string `json:"filename"`
		Report   string `json:"report"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", err
	}
	if out.Filename == "" {
		out.Filename = "sirin-diag.txt"
	}
	return out.Filename, out.Report, nil
}

func openTunnelSession(base, token, uuid, target string, priv ed25519.PrivateKey) (string, error) {
	ts, sig := signAssistCommand(priv, uuid, "tunnel", target)
	payload, _ := json.Marshal(map[string]any{
		"uuid":   uuid,
		"action": "tunnel",
		"target": target,
		"ts":     ts,
		"sig":    sig,
	})
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/admin/support/connect", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.SessionID == "" {
		return "", fmt.Errorf("некорректный ответ сервера: %s", string(body))
	}
	return out.SessionID, nil
}

func runLocalForwarder(base, token, uuid, target, listenAddr, mode string, priv ed25519.PrivateKey) error {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		fmt.Println("\nОстановка проброса...")
		cancel()
		_ = ln.Close()
	}()

	if mode == "ssh" {
		_, port, _ := net.SplitHostPort(listenAddr)
		fmt.Printf("Слушаю %s -> %s. Подключайтесь: ssh -p %s root@127.0.0.1\n", listenAddr, target, port)
	} else {
		fmt.Printf("Слушаю %s -> %s. Откройте в браузере: http://%s\n", listenAddr, target, listenAddr)
	}

	client := &http.Client{Timeout: 25 * time.Second}
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		go handleLocalConn(ctx, client, base, token, uuid, target, conn, priv)
	}
}

func handleLocalConn(ctx context.Context, client *http.Client, base, token, uuid, target string, conn net.Conn, priv ed25519.PrivateKey) {
	defer conn.Close()
	sessID, err := openTunnelSession(base, token, uuid, target, priv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[assist] Ошибка создания сессии: %v\n", err)
		return
	}
	ioURL := fmt.Sprintf("%s/v1/admin/support/io?session=%s", base, url.QueryEscape(sessID))
	defer func() {
		req, _ := http.NewRequest(http.MethodDelete, ioURL, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)

	// Local TCP -> Remote router
	go func() {
		defer wg.Done()
		defer cancel()
		buf := make([]byte, 32*1024)
		for {
			_ = conn.SetReadDeadline(time.Now().Add(60 * time.Second))
			n, rerr := conn.Read(buf)
			if n > 0 {
				req, err := http.NewRequestWithContext(sessCtx, http.MethodPost, ioURL, bytes.NewReader(buf[:n]))
				if err != nil {
					return
				}
				req.Header.Set("Authorization", "Bearer "+token)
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

	// Remote router -> Local TCP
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
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			data, rerr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusGone || resp.StatusCode >= 400 {
				return
			}
			if rerr == nil && len(data) > 0 {
				if _, werr := conn.Write(data); werr != nil {
					return
				}
			}
		}
	}()

	wg.Wait()
}
