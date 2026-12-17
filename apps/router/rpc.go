package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// RPCSchema возвращает схему методов для ubus (rpcd list).
func RPCSchema() map[string]any {
	return map[string]any{
		"status": map[string]any{},
		"get_config": map[string]any{},
		"set_config": map[string]any{
			"gateway":        "str",
			"password":       "str",
			"device_id":      "str",
			"ru_direct":      "bool",
			"tun_mtu":        "int",
			"kill_switch":    "bool",
			"normalize_ttl":  "bool",
			"ttl_mode":       "str",
			"target_ttl":     "int",
			"intercept_dns":  "bool",
			"block_dot":      "bool",
			"block_doh":      "bool",
			"stun_via_vpn":   "bool",
			"dead_drop_urls": "array",
		},
		"get_split_config": map[string]any{},
		"set_split_config": map[string]any{
			"mode":          "str",
			"use_ru_direct": "bool",
			"cidrs":         "array",
			"domains":       "array",
			"ports":         "array",
			"port_mode":     "str",
		},
		"get_antidpi_config": map[string]any{},
		"set_antidpi_config": map[string]any{
			"enabled":        "bool",
			"port":           "int",
			"split_pos":      "int",
			"quic_reject":    "bool",
			"youtube":        "bool",
			"instagram":      "bool",
			"discord":        "bool",
			"custom_domains": "array",
		},
		"get_force_vpn_config": map[string]any{},
		"set_force_vpn_config": map[string]any{
			"enabled":  "bool",
			"services": "array",
			"domains":  "array",
			"cidrs":    "array",
		},
		"get_whitelist_config": map[string]any{},
		"set_whitelist_config": map[string]any{
			"enabled":      "bool",
			"mode":         "str",
			"gateway_port": "int",
			"use_dtls":     "bool",
			"turn_backup":  "str",
			"turn_realm":   "str",
			"relay_target": "str",
			"vk_hashes":    "array",
			"dion_slugs":   "array",
		},
		"get_psn_proxy_config": map[string]any{},
		"set_psn_proxy_config": map[string]any{
			"enabled":           "bool",
			"type":              "str",
			"host":              "str",
			"port":              "int",
			"username":          "str",
			"password":          "str",
			"via":               "str",
			"include_downloads": "bool",
		},
		"get_service_proxy_config": map[string]any{},
		"set_service_proxy_config": map[string]any{
			"enabled":           "bool",
			"services":          "array",
			"type":              "str",
			"host":              "str",
			"port":              "int",
			"username":          "str",
			"password":          "str",
			"via":               "str",
			"fallback":          "str",
			"domains":           "array",
			"exclude_domains":   "array",
			"include_downloads": "bool",
		},
		"set_all_config": map[string]any{
			"config":        "table",
			"split":         "table",
			"antidpi":       "table",
			"force_vpn":     "table",
			"whitelist":     "table",
			"service_proxy": "table",
		},
		"get_ru_direct_info": map[string]any{},
		"reconcile":          map[string]any{},
		"leak_check":         map[string]any{},
		"test_connection":    map[string]any{},
		"get_diag_bundle": map[string]any{
			"lines": "int",
		},
		"check_update":       map[string]any{},
		"apply_update":       map[string]any{},
		"get_update_config":  map[string]any{},
		"set_update_config": map[string]any{
			"enabled":              "bool",
			"check_interval_hours": "int",
			"window_start":         "str",
			"window_end":           "str",
			"jitter_minutes":       "int",
		},
		"upgrade": map[string]any{
			"url": "str",
		},
		"upgrade_status":      map[string]any{},
		"get_metrics_history": map[string]any{},
		"get_lan_devices":     map[string]any{},
		"set_device_policy": map[string]any{
			"mac":    "str",
			"name":   "str",
			"policy": "str",
		},
	}
}

// ExecuteRPC выполняет RPC-метод и возвращает JSON-строку и код завершения (0 или 1).
func ExecuteRPC(method string, rawInput string, configPath string) (string, int) {
	if configPath == "" {
		configPath = "/etc/sirin/client.toml"
	}

	switch method {
	case "list":
		schema := RPCSchema()
		data, _ := json.Marshal(schema)
		return string(data), 0

	case "status":
		res := rpcStatus(configPath)
		data, _ := json.Marshal(res)
		return string(data), 0

	case "get_config":
		res, err := rpcGetConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "set_config":
		err := rpcSetConfig(configPath, rawInput)
		if err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "get_split_config":
		res, err := rpcGetSplitConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "set_split_config":
		err := rpcSetSplitConfig(configPath, rawInput)
		if err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "get_antidpi_config":
		res, err := rpcGetAntiDPIConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "set_antidpi_config":
		err := rpcSetAntiDPIConfig(configPath, rawInput)
		if err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "get_force_vpn_config":
		res, err := rpcGetForceVPNConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "set_force_vpn_config":
		err := rpcSetForceVPNConfig(configPath, rawInput)
		if err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "get_whitelist_config":
		res, err := rpcGetWhitelistConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "set_whitelist_config":
		err := rpcSetWhitelistConfig(configPath, rawInput)
		if err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "get_psn_proxy_config":
		res, err := rpcGetPSNProxyConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "set_psn_proxy_config":
		err := rpcSetPSNProxyConfig(configPath, rawInput)
		if err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "get_service_proxy_config":
		res, err := rpcGetServiceProxyConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "set_service_proxy_config":
		err := rpcSetServiceProxyConfig(configPath, rawInput)
		if err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "set_all_config":
		err := rpcSetAllConfig(configPath, rawInput)
		if err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "get_ru_direct_info":
		res := rpcGetRuDirectInfo(configPath)
		data, _ := json.Marshal(res)
		return string(data), 0

	case "reconcile":
		st := rpcStatus(configPath)
		running, _ := st["running"].(bool)
		pid, _ := st["pid"].(int)
		if !running || pid <= 0 {
			return `{"ok":true,"success":true,"running":false,"reconciled":false}`, 0
		}
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Signal(syscall.SIGHUP)
		}
		return `{"ok":true,"success":true,"running":true,"reconciled":true}`, 0

	case "leak_check":
		res := rpcLeakCheck(configPath)
		data, _ := json.Marshal(res)
		return string(data), 0

	case "test_connection":
		res := rpcTestConnection(configPath)
		data, _ := json.Marshal(res)
		return string(data), 0

	case "get_diag_bundle":
		res := rpcDiagBundle(configPath, rawInput)
		data, _ := json.Marshal(res)
		return string(data), 0

	case "check_update":
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		info, err := CheckRouterUpdate(ctx)
		if err != nil {
			return errJSON(err), 1
		}
		data, _ := json.Marshal(info)
		return string(data), 0

	case "apply_update":
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		info, err := CheckRouterUpdate(ctx)
		if err != nil {
			return errJSON(err), 1
		}
		if !info.Available {
			return `{"ok":true,"updated":false,"message":"already up to date"}`, 0
		}
		if err := ApplyRouterOTAUpdate(ctx, configPath, info); err != nil {
			return errJSON(err), 1
		}
		res, _ := json.Marshal(map[string]any{
			"ok":      true,
			"updated": true,
			"from":    Version,
			"to":      info.LatestVersion,
		})
		return string(res), 0

	case "get_update_config":
		cfg, err := loadOrCreateConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		u := cfg.GetAutoUpdateConfig()
		res, _ := json.Marshal(map[string]any{
			"enabled":              u.Enabled != nil && *u.Enabled,
			"channel":              u.Channel,
			"check_interval_hours": u.CheckIntervalHours,
			"window_start":         u.WindowStart,
			"window_end":           u.WindowEnd,
			"jitter_minutes":       u.JitterMinutes,
		})
		return string(res), 0

	case "set_update_config":
		var in struct {
			Enabled            *bool   `json:"enabled"`
			CheckIntervalHours *int    `json:"check_interval_hours"`
			WindowStart        *string `json:"window_start"`
			WindowEnd          *string `json:"window_end"`
			JitterMinutes      *int    `json:"jitter_minutes"`
		}
		if err := json.Unmarshal([]byte(rawInput), &in); err != nil {
			return errJSON(err), 1
		}
		cfg, err := loadOrCreateConfig(configPath)
		if err != nil {
			return errJSON(err), 1
		}
		cur := cfg.GetAutoUpdateConfig()
		if in.Enabled != nil {
			cur.Enabled = in.Enabled
		}
		if in.CheckIntervalHours != nil && *in.CheckIntervalHours > 0 {
			cur.CheckIntervalHours = *in.CheckIntervalHours
		}
		if in.WindowStart != nil && strings.TrimSpace(*in.WindowStart) != "" {
			cur.WindowStart = strings.TrimSpace(*in.WindowStart)
		}
		if in.WindowEnd != nil && strings.TrimSpace(*in.WindowEnd) != "" {
			cur.WindowEnd = strings.TrimSpace(*in.WindowEnd)
		}
		if in.JitterMinutes != nil && *in.JitterMinutes >= 0 && *in.JitterMinutes <= 180 {
			cur.JitterMinutes = *in.JitterMinutes
		}
		cfg.AutoUpdate = &cur
		if err := SaveConfig(configPath, cfg); err != nil {
			return errJSON(err), 1
		}
		return `{"ok":true,"success":true}`, 0

	case "get_metrics_history":
		res := map[string]any{
			"ok":      true,
			"points":  ReadMetricsHistory(),
			"runtime": readRuntimeState(),
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "get_lan_devices":
		cfg, _ := loadOrCreateConfig(configPath)
		var rules []DeviceRule
		lanIface := "br-lan"
		if cfg != nil {
			rules = cfg.DeviceRules
			if cfg.LanInterface != "" {
				lanIface = cfg.LanInterface
			}
		}
		res := map[string]any{
			"ok":      true,
			"devices": DiscoverLANDevices(rules, lanIface),
		}
		data, _ := json.Marshal(res)
		return string(data), 0

	case "set_device_policy":
		var in struct {
			MAC    string `json:"mac"`
			Name   string `json:"name"`
			Policy string `json:"policy"`
		}
		if err := json.Unmarshal([]byte(rawInput), &in); err != nil {
			return errJSON(err), 1
		}
		mac, err := normalizeMAC(in.MAC)
		if err != nil {
			return errJSON(err), 1
		}
		pol, err := normalizeDevicePolicy(in.Policy)
		if err != nil {
			return errJSON(err), 1
		}
		if err := mutateConfig(configPath, func(cfg *Config) error {
			var next []DeviceRule
			for _, r := range cfg.DeviceRules {
				if rMac, merr := normalizeMAC(r.MAC); merr == nil && rMac == mac {
					continue
				}
				next = append(next, r)
			}
			if pol != "default" {
				next = append(next, DeviceRule{
					MAC:    mac,
					Name:   strings.TrimSpace(in.Name),
					Policy: pol,
				})
			}
			cfg.DeviceRules = next
			return nil
		}); err != nil {
			return errJSON(err), 1
		}
		// Сигнализируем работающему sirin-client о применении нового правила без перезапуска VPN
		st := rpcStatus(configPath)
		if running, _ := st["running"].(bool); running {
			if pid, _ := st["pid"].(int); pid > 0 {
				if proc, perr := os.FindProcess(pid); perr == nil {
					_ = proc.Signal(syscall.SIGHUP)
				}
			}
		}
		return `{"ok":true,"success":true}`, 0

	default:
		return fmt.Sprintf(`{"error":"Unknown method: %s"}`, method), 1
	}
}

func errJSON(err error) string {
	b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
	return string(b)
}

func loadOrCreateConfig(configPath string) (*Config, error) {
	cfg, err := LoadConfig(configPath)
	if err == nil {
		return cfg, nil
	}
	if os.IsNotExist(err) {
		defaultUseRu := true
		defaultKillSwitch := true
		return &Config{
			Gateway:      "crp.guseynovia.ru",
			TunName:      "sirin0",
			TunMTU:       1280,
			LanInterface: "br-lan",
			DeviceID:     "router-01",
			APIURL:       "https://crp.guseynovia.ru",
			KillSwitch:   &defaultKillSwitch,
			SplitTunnel: &SplitTunnelConfig{
				Mode:        "bypass",
				UseRuDirect: &defaultUseRu,
			},
		}, nil
	}
	return nil, err
}

func rpcStatus(configPath string) map[string]any {
	running := false
	pid := 0
	uptimeSec := int64(0)

	// Читаем PID из /var/run/sirin.pid или ищем в /proc
	pidBytes, err := os.ReadFile("/var/run/sirin.pid")
	if err == nil {
		p, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
		if err == nil && p > 0 {
			if stat, err := os.Stat(fmt.Sprintf("/proc/%d", p)); err == nil {
				running = true
				pid = p
				uptimeSec = int64(time.Since(stat.ModTime()).Seconds())
				if uptimeSec < 0 {
					uptimeSec = 0
				}
			}
		}
	}

	if !running {
		myPID := os.Getpid()
		entries, err := os.ReadDir("/proc")
		if err == nil {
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
					running = true
					pid = p
					if stat, err := os.Stat(fmt.Sprintf("/proc/%d", p)); err == nil {
						uptimeSec = int64(time.Since(stat.ModTime()).Seconds())
						if uptimeSec < 0 {
							uptimeSec = 0
						}
					}
					break
				}
			}
		}
	}

	enabled := false
	if matches, err := filepath.Glob("/etc/rc.d/S*sirin"); err == nil && len(matches) > 0 {
		enabled = true
	}

	transport := ""
	var rtState *RuntimeState
	if running {
		if rt := readRuntimeState(); rt != nil {
			rtState = rt
			transport = formatRuntimeTransportSummary(rt)
		}
		if transport == "" {
			transport = "Подключение..."
		}
	}

	res := map[string]any{
		"ok":         true,
		"running":    running,
		"enabled":    enabled,
		"pid":        pid,
		"version":    Version,
		"transport":  transport,
		"uptime_sec": uptimeSec,
	}
	if rtState != nil {
		res["runtime"] = rtState
	}
	if assistSt := readRemoteAssistStatus(); assistSt != nil {
		// Remote Assist теперь работает как независимый Out-of-Band сервис (/etc/init.d/sirin-assist),
		// поэтому его статус отображается в LuCI даже при выключенном VPN!
		res["remote_assist"] = assistSt
	} else {
		res["remote_assist"] = map[string]any{
			"enabled":   true,
			"connected": false,
			"auth":      "Ed25519",
		}
	}
	return res
}

func rpcGetConfig(configPath string) (map[string]any, error) {
	cfg, err := loadOrCreateConfig(configPath)
	if err != nil {
		return nil, err
	}

	opsec := cfg.GetOpSecOptions()
	return map[string]any{
		"gateway":        cfg.Gateway,
		"password":       cfg.Password,
		"device_id":      cfg.DeviceID,
		"ru_direct":      cfg.IsRuDirectActive(),
		"tun_mtu":        cfg.TunMTU,
		"kill_switch":    cfg.IsKillSwitchEnabled(),
		"normalize_ttl":  opsec.NormalizeTTL,
		"ttl_mode":       opsec.TTLMode,
		"target_ttl":     opsec.TargetTTL,
		"intercept_dns":  opsec.InterceptDNS,
		"block_dot":      opsec.BlockDoT,
		"block_doh":      opsec.BlockDoH,
		"stun_via_vpn":   opsec.StunViaVPN,
		"dead_drop_urls": cfg.DeadDropURLs,
	}, nil
}

func mutateConfig(configPath string, fn func(*Config) error) error {
	cfg, err := loadOrCreateConfig(configPath)
	if err != nil {
		return err
	}
	if err := fn(cfg); err != nil {
		return err
	}
	return SaveConfig(configPath, cfg)
}

func rpcSetConfig(configPath, rawInput string) error {
	return mutateConfig(configPath, func(cfg *Config) error { return applySetConfig(cfg, rawInput) })
}

func applySetConfig(cfg *Config, rawInput string) error {

	var input struct {
		Gateway      *string   `json:"gateway"`
		Password     *string   `json:"password"`
		DeviceID     *string   `json:"device_id"`
		RuDirect     *bool     `json:"ru_direct"`
		TunMTU       *int      `json:"tun_mtu"`
		KillSwitch   *bool     `json:"kill_switch"`
		NormalizeTTL *bool     `json:"normalize_ttl"`
		TTLMode      *string   `json:"ttl_mode"`
		TargetTTL    *int      `json:"target_ttl"`
		InterceptDNS *bool     `json:"intercept_dns"`
		BlockDoT     *bool     `json:"block_dot"`
		BlockDoH     *bool     `json:"block_doh"`
		StunViaVPN   *bool     `json:"stun_via_vpn"`
		DeadDropURLs *[]string `json:"dead_drop_urls"`
	}

	if err := json.Unmarshal([]byte(rawInput), &input); err != nil {
		return fmt.Errorf("invalid json input: %w", err)
	}

	if input.Gateway != nil {
		gw := strings.TrimSpace(*input.Gateway)
		if gw != "" {
			cfg.Gateway = gw
		}
	}
	if input.Password != nil {
		pw := strings.TrimSpace(*input.Password)
		if pw != "" && !strings.Contains(pw, "…") && !strings.Contains(pw, "...") {
			cfg.Password = pw
		}
	}
	if input.DeviceID != nil {
		cfg.DeviceID = strings.TrimSpace(*input.DeviceID)
	}
	if input.TunMTU != nil && *input.TunMTU >= 576 && *input.TunMTU <= 1500 {
		cfg.TunMTU = *input.TunMTU
	}
	if input.KillSwitch != nil {
		cfg.KillSwitch = input.KillSwitch
	}
	if input.NormalizeTTL != nil {
		cfg.NormalizeTTL = input.NormalizeTTL
	}
	if input.TTLMode != nil {
		m := strings.ToLower(strings.TrimSpace(*input.TTLMode))
		if m == "preserve" || m == "fixed" {
			cfg.TTLMode = m
		}
	}
	if input.TargetTTL != nil && *input.TargetTTL >= 1 && *input.TargetTTL <= 255 {
		cfg.TargetTTL = *input.TargetTTL
	}
	if input.InterceptDNS != nil {
		cfg.InterceptDNS = input.InterceptDNS
	}
	if input.BlockDoT != nil {
		cfg.BlockDoT = input.BlockDoT
	}
	if input.BlockDoH != nil {
		cfg.BlockDoH = input.BlockDoH
	}
	if input.StunViaVPN != nil {
		cfg.StunViaVPN = input.StunViaVPN
	}
	if input.DeadDropURLs != nil {
		cfg.DeadDropURLs = *input.DeadDropURLs
	}
	if input.RuDirect != nil {
		cfg.RuDirect = input.RuDirect
		if cfg.SplitTunnel != nil {
			cfg.SplitTunnel.UseRuDirect = input.RuDirect
		}
	}

	return nil
}

func rpcGetSplitConfig(configPath string) (map[string]any, error) {
	cfg, err := loadOrCreateConfig(configPath)
	if err != nil {
		return nil, err
	}

	st := cfg.SplitTunnel
	if st == nil {
		defaultUseRu := true
		st = &SplitTunnelConfig{
			Mode:        "bypass",
			UseRuDirect: &defaultUseRu,
		}
	}

	return map[string]any{
		"mode":          st.Mode,
		"use_ru_direct": cfg.IsRuDirectActive(),
		"cidrs":         st.CIDRs,
		"domains":       st.Domains,
		"ports":         st.Ports,
		"port_mode":     st.PortMode,
	}, nil
}

func rpcSetSplitConfig(configPath, rawInput string) error {
	return mutateConfig(configPath, func(cfg *Config) error { return applySetSplitConfig(cfg, rawInput) })
}

func applySetSplitConfig(cfg *Config, rawInput string) error {

	var input struct {
		Mode        *string   `json:"mode"`
		UseRuDirect *bool     `json:"use_ru_direct"`
		CIDRs       *[]string `json:"cidrs"`
		Domains     *[]string `json:"domains"`
		Ports       *[]any    `json:"ports"`
		PortMode    *string   `json:"port_mode"`
	}

	if err := json.Unmarshal([]byte(rawInput), &input); err != nil {
		return fmt.Errorf("invalid json input: %w", err)
	}

	if cfg.SplitTunnel == nil {
		defaultUseRu := true
		cfg.SplitTunnel = &SplitTunnelConfig{
			Mode:        "bypass",
			UseRuDirect: &defaultUseRu,
		}
	}

	if input.Mode != nil {
		cfg.SplitTunnel.Mode = *input.Mode
	}
	if input.UseRuDirect != nil {
		cfg.SplitTunnel.UseRuDirect = input.UseRuDirect
		cfg.RuDirect = input.UseRuDirect
	}
	if input.CIDRs != nil {
		cfg.SplitTunnel.CIDRs = *input.CIDRs
	}
	if input.Domains != nil {
		cfg.SplitTunnel.Domains = *input.Domains
	}
	if input.Ports != nil {
		cfg.SplitTunnel.RawPorts = *input.Ports
	}
	if input.PortMode != nil {
		cfg.SplitTunnel.PortMode = *input.PortMode
	}

	if err := cfg.SplitTunnel.Validate(); err != nil {
		return err
	}

	return nil
}

func rpcGetAntiDPIConfig(configPath string) (map[string]any, error) {
	cfg, err := loadOrCreateConfig(configPath)
	if err != nil {
		return nil, err
	}

	ad := cfg.AntiDPI
	if ad == nil {
		def := DefaultAntiDPIConfig()
		ad = &def
	}

	customDomains := ad.CustomDomains
	if customDomains == nil {
		customDomains = []string{}
	}

	return map[string]any{
		"enabled":        ad.Enabled,
		"port":           ad.Port,
		"split_pos":      ad.SplitPos,
		"quic_reject":    ad.QUICReject,
		"youtube":        ad.YouTube,
		"instagram":      ad.IsInstagramEnabled(),
		"discord":        ad.Discord,
		"custom_domains": customDomains,
	}, nil
}

func rpcSetAntiDPIConfig(configPath, rawInput string) error {
	return mutateConfig(configPath, func(cfg *Config) error { return applySetAntiDPIConfig(cfg, rawInput) })
}

func applySetAntiDPIConfig(cfg *Config, rawInput string) error {

	var input struct {
		Enabled       *bool     `json:"enabled"`
		Port          *int      `json:"port"`
		SplitPos      *int      `json:"split_pos"`
		QUICReject    *bool     `json:"quic_reject"`
		YouTube       *bool     `json:"youtube"`
		Instagram     *bool     `json:"instagram"`
		Discord       *bool     `json:"discord"`
		CustomDomains *[]string `json:"custom_domains"`
	}
	if err := json.Unmarshal([]byte(rawInput), &input); err != nil {
		return fmt.Errorf("invalid json input: %w", err)
	}

	ad := cfg.AntiDPI
	if ad == nil {
		def := DefaultAntiDPIConfig()
		ad = &def
	}

	if input.Enabled != nil {
		ad.Enabled = *input.Enabled
	}
	if input.Port != nil && *input.Port > 0 && *input.Port <= 65535 {
		ad.Port = *input.Port
	}
	if input.SplitPos != nil && (*input.SplitPos >= 0 && *input.SplitPos <= 100) {
		ad.SplitPos = *input.SplitPos
	}
	if input.QUICReject != nil {
		ad.QUICReject = *input.QUICReject
	}
	if input.YouTube != nil {
		ad.YouTube = *input.YouTube
	}
	if input.Instagram != nil {
		ad.Instagram = input.Instagram
	}
	if input.Discord != nil {
		ad.Discord = *input.Discord
	}
	if input.CustomDomains != nil {
		var validDomains []string
		for _, d := range *input.CustomDomains {
			d = strings.TrimSpace(d)
			if d != "" {
				if norm, err := ValidateDomain(d); err == nil {
					validDomains = append(validDomains, norm)
				}
			}
		}
		ad.CustomDomains = validDomains
	}

	cfg.AntiDPI = ad
	return nil
}

func rpcGetForceVPNConfig(configPath string) (map[string]any, error) {
	cfg, err := loadOrCreateConfig(configPath)
	if err != nil {
		return nil, err
	}

	enabled := true
	var services []string
	var domains []string
	var cidrs []string

	if cfg.ForceVPN != nil {
		if cfg.ForceVPN.Enabled != nil {
			enabled = *cfg.ForceVPN.Enabled
		}
		services = cfg.ForceVPN.Services
		domains = cfg.ForceVPN.Domains
		cidrs = cfg.ForceVPN.CIDRs
	} else {
		services = []string{"ai", "dev", "media", "spotify", "autodesk", "adobe", "jetbrains", "figma", "notion", "canva", "nvidia", "playstation"}
	}
	if services == nil {
		services = []string{}
	}
	if domains == nil {
		domains = []string{}
	}
	if cidrs == nil {
		cidrs = []string{}
	}

	return map[string]any{
		"enabled":  enabled,
		"services": services,
		"domains":  domains,
		"cidrs":    cidrs,
	}, nil
}

func rpcSetForceVPNConfig(configPath, rawInput string) error {
	return mutateConfig(configPath, func(cfg *Config) error { return applySetForceVPNConfig(cfg, rawInput) })
}

func applySetForceVPNConfig(cfg *Config, rawInput string) error {

	var input struct {
		Enabled  *bool     `json:"enabled"`
		Services *[]string `json:"services"`
		Domains  *[]string `json:"domains"`
		CIDRs    *[]string `json:"cidrs"`
	}
	if err := json.Unmarshal([]byte(rawInput), &input); err != nil {
		return fmt.Errorf("invalid json input: %w", err)
	}

	fv := cfg.ForceVPN
	if fv == nil {
		fv = &ForceVPNConfig{}
	}

	if input.Enabled != nil {
		fv.Enabled = input.Enabled
	}
	if input.Services != nil {
		fv.Services = *input.Services
	}
	if input.Domains != nil {
		fv.Domains = *input.Domains
	}
	if input.CIDRs != nil {
		fv.CIDRs = *input.CIDRs
	}

	if err := fv.Validate(); err != nil {
		return err
	}

	cfg.ForceVPN = fv
	return nil
}

func rpcGetWhitelistConfig(configPath string) (map[string]any, error) {
	cfg, err := loadOrCreateConfig(configPath)
	if err != nil {
		return nil, err
	}

	wl := cfg.GetWhitelistFallbackConfig()
	return map[string]any{
		"enabled":      wl.Enabled,
		"mode":         wl.Mode,
		"gateway_port": wl.GatewayPort,
		"use_dtls":     wl.UseDTLS,
		"turn_backup":  wl.TurnBackup,
		"turn_realm":   wl.TurnRealm,
		"relay_target": wl.RelayTarget,
		"vk_hashes":    wl.VKHashes,
		"dion_slugs":   wl.DionSlugs,
	}, nil
}

func rpcSetWhitelistConfig(configPath, rawInput string) error {
	return mutateConfig(configPath, func(cfg *Config) error { return applySetWhitelistConfig(cfg, rawInput) })
}

func applySetWhitelistConfig(cfg *Config, rawInput string) error {

	var input WhitelistFallbackConfig
	if err := json.Unmarshal([]byte(rawInput), &input); err != nil {
		return fmt.Errorf("invalid json input: %w", err)
	}

	cfg.WhitelistFallback = &input
	return nil
}

func rpcGetPSNProxyConfig(configPath string) (map[string]any, error) {
	cfg, err := loadOrCreateConfig(configPath)
	if err != nil {
		return nil, err
	}

	sp := cfg.GetServiceProxyConfig()
	if sp == nil {
		def := DefaultServiceProxyConfig()
		sp = &def
	}

	enabled := false
	if sp.Enabled != nil {
		enabled = *sp.Enabled
	}

	return map[string]any{
		"enabled":           enabled,
		"type":              sp.Type,
		"host":              sp.Host,
		"port":              sp.Port,
		"username":          sp.Username,
		"password":          sp.Password,
		"via":               sp.Via,
		"include_downloads": sp.IncludeDownloads,
	}, nil
}

func rpcSetPSNProxyConfig(configPath, rawInput string) error {
	return mutateConfig(configPath, func(cfg *Config) error { return applySetPSNProxyConfig(cfg, rawInput) })
}

func applySetPSNProxyConfig(cfg *Config, rawInput string) error {

	var input PSNProxyConfig
	if err := json.Unmarshal([]byte(rawInput), &input); err != nil {
		return fmt.Errorf("invalid json input: %w", err)
	}

	if err := input.Validate(); err != nil {
		return err
	}
	if strings.Contains(input.Password, "…") || strings.Contains(input.Password, "...") {
		if old := cfg.GetServiceProxyConfig(); old != nil && old.Password != "" {
			input.Password = old.Password
		}
	}

	cfg.PSNProxy = &input
	if cfg.ServiceProxy != nil {
		cfg.ServiceProxy = input.ToServiceProxyConfig()
	}
	return nil
}

func rpcGetServiceProxyConfig(configPath string) (map[string]any, error) {
	cfg, err := loadOrCreateConfig(configPath)
	if err != nil {
		return nil, err
	}

	sp := cfg.GetServiceProxyConfig()
	if sp == nil {
		def := DefaultServiceProxyConfig()
		sp = &def
	}

	enabled := false
	if sp.Enabled != nil {
		enabled = *sp.Enabled
	}

	return map[string]any{
		"enabled":           enabled,
		"services":          sp.Services,
		"type":              sp.Type,
		"host":              sp.Host,
		"port":              sp.Port,
		"username":          sp.Username,
		"password":          sp.Password,
		"via":               sp.Via,
		"fallback":          sp.Fallback,
		"domains":           sp.Domains,
		"exclude_domains":   sp.ExcludeDomains,
		"include_downloads": sp.IncludeDownloads,
	}, nil
}

func rpcSetServiceProxyConfig(configPath, rawInput string) error {
	return mutateConfig(configPath, func(cfg *Config) error { return applySetServiceProxyConfig(cfg, rawInput) })
}

func applySetServiceProxyConfig(cfg *Config, rawInput string) error {

	var input ServiceProxyConfig
	if err := json.Unmarshal([]byte(rawInput), &input); err != nil {
		return fmt.Errorf("invalid json input: %w", err)
	}
	if strings.Contains(input.Password, "…") || strings.Contains(input.Password, "...") {
		if old := cfg.GetServiceProxyConfig(); old != nil && old.Password != "" {
			input.Password = old.Password
		}
	}

	if err := input.Validate(); err != nil {
		return err
	}

	cfg.ServiceProxy = &input
	return nil
}

func rpcSetAllConfig(configPath string, rawInput string) error {
	var payload struct {
		Config       json.RawMessage `json:"config"`
		Split        json.RawMessage `json:"split"`
		AntiDPI      json.RawMessage `json:"antidpi"`
		ForceVPN     json.RawMessage `json:"force_vpn"`
		Whitelist    json.RawMessage `json:"whitelist"`
		ServiceProxy json.RawMessage `json:"service_proxy"`
	}
	if err := json.Unmarshal([]byte(rawInput), &payload); err != nil {
		return fmt.Errorf("invalid json input: %w", err)
	}
	return mutateConfig(configPath, func(cfg *Config) error {
		steps := []struct {
			raw json.RawMessage
			fn  func(*Config, string) error
		}{
			{payload.Config, applySetConfig},
			{payload.Split, applySetSplitConfig},
			{payload.AntiDPI, applySetAntiDPIConfig},
			{payload.ForceVPN, applySetForceVPNConfig},
			{payload.Whitelist, applySetWhitelistConfig},
			{payload.ServiceProxy, applySetServiceProxyConfig},
		}
		for _, s := range steps {
			if len(s.raw) > 0 && string(s.raw) != "null" {
				if err := s.fn(cfg, string(s.raw)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func rpcGetRuDirectInfo(configPath string) map[string]any {
	cfg, err := loadOrCreateConfig(configPath)
	enabled := true
	if err == nil {
		enabled = cfg.IsRuDirectActive()
	}

	subnetsCount := 0
	zonePath := "embedded:ru-ranges.txt"
	if data, err := os.ReadFile("/etc/sirin/russia.zone"); err == nil {
		zonePath = "/etc/sirin/russia.zone"
		for _, l := range strings.Split(string(data), "\n") {
			l = strings.TrimSpace(l)
			if l != "" && !strings.HasPrefix(l, "#") {
				subnetsCount++
			}
		}
	} else {
		for _, l := range strings.Split(ruRangesData, "\n") {
			l = strings.TrimSpace(l)
			if l != "" && !strings.HasPrefix(l, "#") {
				subnetsCount++
			}
		}
	}

	return map[string]any{
		"ok":            true,
		"enabled":       enabled,
		"count":         subnetsCount,
		"subnets_count": subnetsCount,
		"file":          zonePath,
	}
}

func rpcLeakCheck(configPath string) map[string]any {
	dnsOk := true
	dnsMsg := "Защита DNS активна"
	ipv6Ok := true
	ipv6Msg := "Утечек IPv6 не обнаружено"
	udpOk := true
	udpDrops := 0
	var recommendations []string

	cfg, _ := loadOrCreateConfig(configPath)
	if cfg != nil && !cfg.GetOpSecOptions().InterceptDNS {
		dnsOk = false
		dnsMsg = "Отключён перехват порта 53 (intercept_dns = false): возможны утечки DNS"
		recommendations = append(recommendations, dnsMsg)
	} else if noresolvOut, err := exec.Command("uci", "-q", "get", "dhcp.@dnsmasq[0].noresolv").Output(); err == nil {
		noresolv := strings.TrimSpace(string(noresolvOut))
		_, hasFV := os.Stat("/tmp/dnsmasq.d/sirin-forcevpn.conf")
		_, hasAD := os.Stat("/tmp/dnsmasq.d/sirin-antidpi.conf")
		if noresolv != "1" && hasFV != nil && hasAD != nil {
			dnsOk = false
			dnsMsg = "dnsmasq использует DNS провайдера (noresolv != 1): возможна утечка DNS"
			recommendations = append(recommendations, dnsMsg)
		}
	}

	// Проверка IPv6 default route и filter_aaaa / sirin_killswitch
	if v6Out, err := exec.Command("ip", "-6", "route", "show", "default").Output(); err == nil && strings.Contains(string(v6Out), "default") {
		filterAAAA := ""
		if fOut, ferr := exec.Command("uci", "-q", "get", "dhcp.@dnsmasq[0].filter_aaaa").Output(); ferr == nil {
			filterAAAA = strings.TrimSpace(string(fOut))
		}
		hasKS := exec.Command("nft", "list", "table", "inet", "sirin_killswitch").Run() == nil
		if filterAAAA != "1" && !hasKS {
			ipv6Ok = false
			ipv6Msg = "Активен IPv6 default-маршрут без filter_aaaa=1 / Kill Switch: возможна утечка трафика мимо туннеля"
			recommendations = append(recommendations, ipv6Msg)
		}
	}

	// Проверка UDP-дропов ядра
	if data, err := os.ReadFile("/proc/net/udp"); err == nil {
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if i == 0 {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) > 0 {
				if v, perr := strconv.Atoi(fields[len(fields)-1]); perr == nil && v > 0 {
					udpDrops += v
				}
			}
		}
	}
	udpMsg := fmt.Sprintf("Норма (drops=%d)", udpDrops)
	if udpDrops > 100 {
		udpOk = false
		udpMsg = fmt.Sprintf("Потери UDP-буфера ядра (drops=%d)", udpDrops)
		recommendations = append(recommendations, udpMsg)
	}

	return map[string]any{
		"ok":              true,
		"dns_ok":          dnsOk,
		"dns_msg":         dnsMsg,
		"dns_leak":        !dnsOk,
		"ipv6_ok":         ipv6Ok,
		"ipv6_msg":        ipv6Msg,
		"ipv6_leak":       !ipv6Ok,
		"udp_ok":          udpOk,
		"udp_drops":       udpDrops,
		"udp_msg":         udpMsg,
		"recommendations": recommendations,
	}
}

func rpcTestConnection(configPath string) map[string]any {
	cfg, _ := loadOrCreateConfig(configPath)
	gw := "crp.guseynovia.ru"
	zapEnabled := true
	splitMode := "bypass"
	if cfg != nil {
		if cfg.Gateway != "" {
			gw = cfg.Gateway
		}
		zapEnabled = cfg.IsAntiDPIEnabled()
		if cfg.SplitTunnel != nil && cfg.SplitTunnel.Mode != "" {
			splitMode = cfg.SplitTunnel.Mode
		}
	}

	ruDirectViaTunnel := false
	ruStatus := "Маршрут проверен (77.88.8.8 -> WAN)"
	if out, err := exec.Command("ip", "route", "get", "77.88.8.8").Output(); err == nil {
		s := string(out)
		if cfg != nil && cfg.TunName != "" && strings.Contains(s, cfg.TunName) {
			ruDirectViaTunnel = true
			ruStatus = "Идёт через защищённый VPN-туннель"
		}
	}

	zapOk := false
	zapStatus := "Отключён"
	if zapEnabled {
		c := &http.Client{Timeout: 4 * time.Second}
		if resp, err := c.Get("https://www.youtube.com/generate_204"); err == nil {
			_ = resp.Body.Close()
			zapOk = true
			zapStatus = "Доступ к YouTube через Zapret 2 подтверждён"
		} else {
			zapStatus = fmt.Sprintf("Нет ответа по HTTPS (%v)", err)
		}
	}

	publicIP := ""
	ipOk := false
	c := &http.Client{Timeout: 4 * time.Second}
	if resp, err := c.Get("https://api.ipify.org"); err == nil {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 128))
		_ = resp.Body.Close()
		ipStr := strings.TrimSpace(string(body))
		if net.ParseIP(ipStr) != nil {
			publicIP = ipStr
			ipOk = true
		}
	}

	var rttMs int64 = -1
	start := time.Now()
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort(gw, "443"), 3*time.Second); err == nil {
		rttMs = time.Since(start).Milliseconds()
		_ = conn.Close()
	}

	return map[string]any{
		"ok":                  ipOk || zapOk || rttMs >= 0,
		"rtt_ms":              rttMs,
		"gateway_ip":          gw,
		"public_ip":           publicIP,
		"ip_ok":               ipOk,
		"rudirect_via_tunnel": ruDirectViaTunnel,
		"split_mode":          splitMode,
		"ru_status":           ruStatus,
		"zapret_enabled":      zapEnabled,
		"zapret_ok":           zapOk,
		"zapret_status":       zapStatus,
		"tested_at":           time.Now().Unix(),
	}
}

// ReadStdinOrArg считывает ввод из аргумента или stdin.
func ReadStdinOrArg(arg string) string {
	arg = strings.TrimSpace(arg)
	if arg != "" {
		return arg
	}
	stat, err := os.Stdin.Stat()
	if err == nil && (stat.Mode()&os.ModeCharDevice) == 0 {
		bytes, err := io.ReadAll(os.Stdin)
		if err == nil {
			return strings.TrimSpace(string(bytes))
		}
	}
	return ""
}
