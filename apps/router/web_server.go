package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

const webUICSRFHeader = "X-Requested-With"
const webUICSRFValue = "SirinWebUI"

//go:embed webui/index.html
var embeddedWebUIHTML []byte

const DefaultWebUIPort = 8090

// WebUIServer обслуживает современный встроенный интерфейс Sirin (:8090)
// напрямую из Go-бинарника без зависимости от LuCI, rpcd и кэша OpenWrt.
type WebUIServer struct {
	configPath  string
	port        int
	startedAt   time.Time
	getSmartDNS func() *SmartDNSServer
	onReload    func()
	srv         *http.Server
}

func NewWebUIServer(configPath string, port int, getSmartDNS func() *SmartDNSServer) *WebUIServer {
	if port <= 0 {
		port = DefaultWebUIPort
	}
	return &WebUIServer{
		configPath:  configPath,
		port:        port,
		startedAt:   time.Now(),
		getSmartDNS: getSmartDNS,
	}
}

func (w *WebUIServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", w.handleIndex)
	mux.HandleFunc("/api/status", w.handleStatus)
	mux.HandleFunc("/api/metrics", w.handleMetrics)
	mux.HandleFunc("/api/live", w.handleLive)
	mux.HandleFunc("/api/devices", w.handleDevices)
	mux.HandleFunc("/api/devices/policy", w.handleDevicePolicy)
	mux.HandleFunc("/api/domain-override", w.handleDomainOverride)
	mux.HandleFunc("/api/config", w.handleConfig)
	mux.HandleFunc("/api/logs", w.handleLogs)
	mux.HandleFunc("/api/diag", w.handleDiag)
	mux.HandleFunc("/api/service/", w.handleService)
	return w.csrfMiddleware(mux)
}

func (w *WebUIServer) csrfMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if r.Header.Get(webUICSRFHeader) != webUICSRFValue {
				writeWebJSON(rw, http.StatusForbidden, map[string]any{"ok": false, "error": "CSRF check failed: missing X-Requested-With header"})
				return
			}
			if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					writeWebJSON(rw, http.StatusForbidden, map[string]any{"ok": false, "error": "CSRF check failed: origin mismatch"})
					return
				}
			}
			if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
				u, err := url.Parse(referer)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					writeWebJSON(rw, http.StatusForbidden, map[string]any{"ok": false, "error": "CSRF check failed: referer mismatch"})
					return
				}
			}
		}
		next.ServeHTTP(rw, r)
	})
}

func detectInterfaceIPv4(ifaceName string) string {
	if strings.TrimSpace(ifaceName) == "" {
		return ""
	}
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() {
			return ip4.String()
		}
	}
	return ""
}

func resolveWebUIBindAddr(configPath string, port int) string {
	lanIface := "br-lan"
	if cfg, err := loadOrCreateConfig(configPath); err == nil && cfg != nil && strings.TrimSpace(cfg.LanInterface) != "" {
		lanIface = strings.TrimSpace(cfg.LanInterface)
	}
	if ip := detectInterfaceIPv4(lanIface); ip != "" {
		return fmt.Sprintf("%s:%d", ip, port)
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func (w *WebUIServer) triggerReload() {
	if w.onReload != nil {
		w.onReload()
		return
	}
	signalSelfHUP()
}

func (w *WebUIServer) Start(ctx context.Context) error {
	bindAddr := resolveWebUIBindAddr(w.configPath, w.port)
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return err
	}
	w.srv = &http.Server{
		Handler:           w.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = w.srv.Shutdown(shutCtx)
	}()
	go func() {
		if err := w.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[webui] Ошибка HTTP-сервера: %v", err)
		}
	}()
	log.Printf("[webui] Встроенный современный Web UI доступен на http://%s", bindAddr)
	return nil
}

func writeWebJSON(rw http.ResponseWriter, code int, v any) {
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(code)
	_ = json.NewEncoder(rw).Encode(v)
}

func (w *WebUIServer) handleIndex(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(rw, r)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	_, _ = rw.Write(embeddedWebUIHTML)
}

func (w *WebUIServer) handleStatus(rw http.ResponseWriter, r *http.Request) {
	st := rpcStatus(w.configPath)
	// WebUIServer работает внутри самого процесса sirin-client, а rpcStatus пропускает os.Getpid()
	// (рассчитан на внешний вызов `sirin-client rpc status`), поэтому дополняем статус текущим процессом.
	if running, _ := st["running"].(bool); !running {
		st["running"] = true
		st["pid"] = os.Getpid()
		st["uptime_sec"] = int64(time.Since(w.startedAt).Seconds())
		if rt := readRuntimeState(); rt != nil {
			st["runtime"] = rt
			st["transport"] = formatRuntimeTransportSummary(rt)
		} else {
			st["transport"] = "Подключение..."
		}
	}
	writeWebJSON(rw, http.StatusOK, st)
}

func (w *WebUIServer) handleMetrics(rw http.ResponseWriter, r *http.Request) {
	writeWebJSON(rw, http.StatusOK, map[string]any{
		"ok":      true,
		"points":  ReadMetricsHistory(),
		"runtime": readRuntimeState(),
	})
}

func (w *WebUIServer) handleLive(rw http.ResponseWriter, r *http.Request) {
	writeWebJSON(rw, http.StatusOK, map[string]any{
		"ok":     true,
		"events": GlobalLiveFeed.Snapshot(150),
	})
}

func (w *WebUIServer) handleDevices(rw http.ResponseWriter, r *http.Request) {
	cfg, _ := loadOrCreateConfig(w.configPath)
	var rules []DeviceRule
	lanIface := "br-lan"
	if cfg != nil {
		rules = cfg.DeviceRules
		if cfg.LanInterface != "" {
			lanIface = cfg.LanInterface
		}
	}
	writeWebJSON(rw, http.StatusOK, map[string]any{
		"ok":      true,
		"devices": DiscoverLANDevices(rules, lanIface),
	})
}

func (w *WebUIServer) handleDevicePolicy(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeWebJSON(rw, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var body json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 16*1024)).Decode(&body); err != nil {
		writeWebJSON(rw, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	out, code := ExecuteRPC("set_device_policy", string(body), w.configPath)
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	if code != 0 {
		rw.WriteHeader(http.StatusBadRequest)
	} else {
		w.triggerReload()
	}
	_, _ = rw.Write([]byte(out))
}

func (w *WebUIServer) handleDomainOverride(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeWebJSON(rw, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var in struct {
		Domain string `json:"domain"`
		Action string `json:"action"` // "vpn" | "direct" | "block"
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 8*1024)).Decode(&in); err != nil {
		writeWebJSON(rw, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	dom := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(in.Domain), "."))
	act := strings.ToLower(strings.TrimSpace(in.Action))
	if dom == "" || (act != "vpn" && act != "direct" && act != "block") {
		writeWebJSON(rw, http.StatusBadRequest, map[string]any{"ok": false, "error": "укажите domain и action (vpn|direct|block)"})
		return
	}

	err := mutateConfig(w.configPath, func(cfg *Config) error {
		switch act {
		case "vpn":
			if cfg.SplitTunnel != nil {
				cfg.SplitTunnel.Domains = removeStrFold(cfg.SplitTunnel.Domains, dom)
			}
			if cfg.DNSFilter != nil {
				cfg.DNSFilter.CustomBlock = removeStrFold(cfg.DNSFilter.CustomBlock, dom)
			}
			if cfg.ForceVPN == nil {
				en := true
				cfg.ForceVPN = &ForceVPNConfig{Enabled: &en}
			}
			cfg.ForceVPN.Domains = appendUniqueStr(cfg.ForceVPN.Domains, dom)
		case "direct":
			if cfg.ForceVPN != nil {
				cfg.ForceVPN.Domains = removeStrFold(cfg.ForceVPN.Domains, dom)
			}
			if cfg.DNSFilter != nil {
				cfg.DNSFilter.CustomBlock = removeStrFold(cfg.DNSFilter.CustomBlock, dom)
			}
			if cfg.SplitTunnel == nil {
				cfg.SplitTunnel = &SplitTunnelConfig{Mode: "bypass"}
			}
			cfg.SplitTunnel.Domains = appendUniqueStr(cfg.SplitTunnel.Domains, dom)
		case "block":
			if cfg.ForceVPN != nil {
				cfg.ForceVPN.Domains = removeStrFold(cfg.ForceVPN.Domains, dom)
			}
			if cfg.SplitTunnel != nil {
				cfg.SplitTunnel.Domains = removeStrFold(cfg.SplitTunnel.Domains, dom)
			}
			if cfg.DNSFilter == nil {
				en := true
				cfg.DNSFilter = &DNSFilterConfig{Enabled: &en}
			}
			cfg.DNSFilter.CustomBlock = appendUniqueStr(cfg.DNSFilter.CustomBlock, dom)
		}
		return nil
	})
	if err != nil {
		writeWebJSON(rw, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if w.getSmartDNS != nil {
		if sd := w.getSmartDNS(); sd != nil {
			sd.AddDynamicRule(dom, act)
		}
	}
	GlobalLiveFeed.Record("WebUI", dom, act, "Правило в 1 клик")
	writeWebJSON(rw, http.StatusOK, map[string]any{"ok": true, "domain": dom, "action": act})
}

func appendUniqueStr(list []string, item string) []string {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), item) {
			return list
		}
	}
	return append(list, item)
}

func removeStrFold(list []string, item string) []string {
	if len(list) == 0 {
		return list
	}
	out := make([]string, 0, len(list))
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), item) {
			continue
		}
		out = append(out, x)
	}
	return out
}

func (w *WebUIServer) handleConfig(rw http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		cfg, err := loadOrCreateConfig(w.configPath)
		if err != nil {
			writeWebJSON(rw, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		pw := strings.TrimSpace(cfg.Password)
		if pw == "REPLACE_WITH_YOUR_UUID" {
			pw = ""
		}
		var fvServices []string
		if cfg.ForceVPN != nil {
			fvServices = cfg.ForceVPN.Services
		}
		writeWebJSON(rw, http.StatusOK, map[string]any{
			"ok":                  true,
			"password":            "",
			"password_set":        pw != "",
			"ru_direct":           cfg.IsRuDirectActive(),
			"kill_switch":         cfg.IsKillSwitchEnabled(),
			"antidpi_enabled":     cfg.IsAntiDPIEnabled(),
			"block_doh":           cfg.GetOpSecOptions().BlockDoH,
			"dns_filter_enabled":  cfg.IsDNSFilterEnabled(),
			"force_vpn_enabled":   cfg.IsForceVPNEnabled(),
			"force_vpn_services":  fvServices,
		})
		return
	}
	if r.Method == http.MethodPost {
		var in struct {
			Password         *string  `json:"password"`
			RuDirect         *bool    `json:"ru_direct"`
			KillSwitch       *bool    `json:"kill_switch"`
			AntiDPIEnabled   *bool    `json:"antidpi_enabled"`
			BlockDoH         *bool    `json:"block_doh"`
			DNSFilterEnabled *bool    `json:"dns_filter_enabled"`
			ForceVPNEnabled  *bool    `json:"force_vpn_enabled"`
			ForceVPNServices []string `json:"force_vpn_services"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 32*1024)).Decode(&in); err != nil {
			writeWebJSON(rw, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		err := mutateConfig(w.configPath, func(cfg *Config) error {
			if in.Password != nil {
				if trimmed := strings.TrimSpace(*in.Password); trimmed != "" {
					cfg.Password = trimmed
				}
			}
			if in.RuDirect != nil {
				v := *in.RuDirect
				cfg.RuDirect = &v
				if cfg.SplitTunnel == nil {
					cfg.SplitTunnel = &SplitTunnelConfig{Mode: "bypass"}
				}
				cfg.SplitTunnel.UseRuDirect = &v
			}
			if in.KillSwitch != nil {
				v := *in.KillSwitch
				cfg.KillSwitch = &v
			}
			if in.AntiDPIEnabled != nil {
				if cfg.AntiDPI == nil {
					def := DefaultAntiDPIConfig()
					cfg.AntiDPI = &def
				}
				cfg.AntiDPI.Enabled = *in.AntiDPIEnabled
			}
			if in.BlockDoH != nil {
				v := *in.BlockDoH
				cfg.BlockDoH = &v
			}
			if in.DNSFilterEnabled != nil {
				v := *in.DNSFilterEnabled
				if cfg.DNSFilter == nil {
					cfg.DNSFilter = &DNSFilterConfig{}
				}
				cfg.DNSFilter.Enabled = &v
			}
			if in.ForceVPNEnabled != nil {
				v := *in.ForceVPNEnabled
				if cfg.ForceVPN == nil {
					cfg.ForceVPN = &ForceVPNConfig{}
				}
				cfg.ForceVPN.Enabled = &v
			}
			if in.ForceVPNServices != nil {
				if cfg.ForceVPN == nil {
					en := true
					cfg.ForceVPN = &ForceVPNConfig{Enabled: &en}
				}
				cfg.ForceVPN.Services = in.ForceVPNServices
			}
			return nil
		})
		if err != nil {
			writeWebJSON(rw, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeWebJSON(rw, http.StatusOK, map[string]any{"ok": true})
		return
	}
	writeWebJSON(rw, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET/POST only"})
}

func (w *WebUIServer) handleLogs(rw http.ResponseWriter, r *http.Request) {
	out, _ := exec.Command("sh", "-c", "(logread 2>/dev/null || cat /var/log/messages 2>/dev/null) | grep -i sirin | tail -n 150").Output()
	writeWebJSON(rw, http.StatusOK, map[string]any{
		"ok":   true,
		"logs": string(out),
	})
}

func (w *WebUIServer) handleDiag(rw http.ResponseWriter, r *http.Request) {
	writeWebJSON(rw, http.StatusOK, rpcDiagBundle(w.configPath, "{}"))
}

func (w *WebUIServer) handleService(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeWebJSON(rw, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/api/service/")
	if action != "start" && action != "stop" && action != "restart" {
		writeWebJSON(rw, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid action"})
		return
	}
	writeWebJSON(rw, http.StatusOK, map[string]any{"ok": true, "action": action})
	go func() {
		time.Sleep(300 * time.Millisecond)
		if err := spawnDetachedServiceAction(action); err != nil {
			log.Printf("[webui] Ошибка запуска /etc/init.d/sirin %s: %v", action, err)
		}
	}()
}
