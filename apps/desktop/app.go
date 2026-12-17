package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"sirin/desktop/protector"
	"sirin/desktop/route"
	"sirin/desktop/tun"
	"sirin/engine"
	"sirin/engine/desktop"
)

// App — сервис управления VPN для Wails v3
type App struct {
	mu            sync.Mutex
	state         string // "disconnected", "connecting", "connected", "error"
	handle        *desktop.Handle
	tun           *tun.Interface
	prot          *protector.WindowsProtector
	cancel        context.CancelFunc
	logs          []string
	wantConnected bool
	reconnecting  bool
	lastKey       string
	config        *LocalConfig

	// Хуки для unit-тестов (в проде nil — вызываются реальные функции)
	cleanupRoutesFn func() error
	cleanupDNSFn    func(string) error
	reconnectFn     func(string)
}

func NewApp() *App {
	cfg, _ := LoadConfig()
	return &App{
		state:  "disconnected",
		logs:   make([]string, 0, 100),
		config: cfg,
	}
}

func (a *App) isKillSwitchEnabledLocked() bool {
	if a.config != nil {
		return a.config.KillSwitch
	}
	if cfg, err := LoadConfig(); err == nil && cfg != nil {
		a.config = cfg
		return cfg.KillSwitch
	}
	return true
}

func (a *App) cleanupRoutes() {
	if a.cleanupRoutesFn != nil {
		_ = a.cleanupRoutesFn()
	} else {
		_ = route.Cleanup()
	}
	if a.cleanupDNSFn != nil {
		_ = a.cleanupDNSFn("Sirin")
	} else {
		_ = route.CleanupDNS("Sirin")
	}
}

func (a *App) startReconnect(key string) {
	if a.reconnectFn != nil {
		a.reconnectFn(key)
		return
	}
	a.reconnectLoop(key)
}

// ParamsResponse — формат ответа /v1/params
type ParamsResponse struct {
	Contract   string        `json:"contract"`
	Status     string        `json:"status"`
	Generation int           `json:"generation"`
	TTL        int           `json:"ttl"`
	Now        int64         `json:"now"`
	Relay      ParamsRelay   `json:"relay"`
	Ladder     ParamsLadder  `json:"ladder"`
	Entries    []ParamsEntry `json:"entries"`
}

type ParamsRelay struct {
	Enabled    bool     `json:"enabled"`
	Port       int      `json:"port"`
	DTLS       bool     `json:"dtls"`
	TURNBackup string   `json:"turn_backup"`
	TURNRealm  string   `json:"turn_realm"`
	Target     string   `json:"target"`
	VKHashes   []string `json:"vk_hashes"`
	DionSlugs  []string `json:"dion_slugs"`
}

type ParamsLadder struct {
	DirectProbeEveryAttempts int `json:"direct_probe_every_attempts"`
	DirectSkipAfterFails     int `json:"direct_skip_after_fails"`
	SecondRoundMs            int `json:"second_round_ms"`
	DirectProbeIntervalMs    int `json:"direct_probe_interval_ms"`
}

type ParamsEntry struct {
	ID         string   `json:"id"`
	Host       string   `json:"host"`
	Port       int      `json:"port"`
	DTLS       bool     `json:"dtls"`
	Transport  string   `json:"transport"`
	UUID       string   `json:"uuid,omitempty"`
	SNI        string   `json:"sni"`
	SNIs       []string `json:"snis"`
	PBK        string   `json:"pbk"`
	SID        string   `json:"sid"`
	Path       string   `json:"path,omitempty"`
	Mode       string   `json:"mode,omitempty"`
	TurnBackup string   `json:"turn_backup,omitempty"`
	TurnRealm  string   `json:"turn_realm,omitempty"`
	VKHashes   []string `json:"vk_hashes,omitempty"`
	DionSlugs  []string `json:"dion_slugs,omitempty"`
}

// ServiceShutdown вызывается Wails v3 при завершении работы приложения и гарантирует очистку маршрутов и Wintun.
func (a *App) ServiceShutdown() error {
	return a.Disconnect()
}

// Connect инициирует подключение
func (a *App) Connect(key string) error {
	// Cleanup на случай если прошлый запуск упал с активными маршрутами
	// (но не трогаем маршруты Kill Switch во время авто-переподключения)
	a.mu.Lock()
	preserveRoutes := a.reconnecting && a.isKillSwitchEnabledLocked()
	a.mu.Unlock()
	if !preserveRoutes {
		_ = route.Cleanup()
	}

	ctx, cancel := context.WithCancel(context.Background())

	a.mu.Lock()
	if a.state == "connecting" || a.state == "connected" {
		a.mu.Unlock()
		cancel()
		return fmt.Errorf("уже подключается или подключено")
	}
	a.state = "connecting"
	a.wantConnected = true
	a.cancel = cancel
	a.mu.Unlock()
	a.emitState("connecting", "")

	failConnect := func(msg string, err error) error {
		cancel()
		a.mu.Lock()
		if ctx.Err() != nil && a.state == "disconnected" {
			a.mu.Unlock()
			return fmt.Errorf("подключение отменено")
		}
		a.state = "error"
		a.cancel = nil
		a.mu.Unlock()
		a.emitState("error", msg)
		a.emitLog(msg, "error")
		return err
	}

	key = strings.TrimSpace(key)
	if key != "" {
		_ = a.SaveKey(key)
	} else {
		key = a.GetKey()
	}
	if key == "" {
		return failConnect("Ключ доступа не указан", fmt.Errorf("ключ доступа не указан"))
	}
	a.mu.Lock()
	a.lastKey = key
	a.mu.Unlock()

	a.emitLog("Запрос параметров подключения...", "info")

	localCfg, _ := LoadConfig()
	var deadDropURLs []string
	var deadDropPubKey string
	if localCfg != nil {
		a.mu.Lock()
		a.config = localCfg
		a.mu.Unlock()
		deadDropURLs = localCfg.DeadDropURLs
		deadDropPubKey = localCfg.DeadDropPublicKey
	}

	params, source, err := fetchParams(ctx, key, deadDropURLs, deadDropPubKey, a.emitLog)
	if ctx.Err() != nil {
		a.mu.Lock()
		a.state = "disconnected"
		a.cancel = nil
		a.mu.Unlock()
		a.emitState("disconnected", "")
		return fmt.Errorf("подключение отменено")
	}
	if err != nil {
		return failConnect(fmt.Sprintf("Ошибка получения параметров: %v", err), err)
	}
	if source != "api" {
		a.emitLog(fmt.Sprintf("Параметры успешно получены из резервного источника [%s]", source), "info")
	}

	var wlCfg *WhitelistFallbackConfig
	if localCfg != nil {
		wlCfg = localCfg.WhitelistFallback
	}

	ladder, gateway, err := buildLadder(params, key, wlCfg)
	if err != nil {
		return failConnect(fmt.Sprintf("Ошибка сборки лестницы: %v", err), err)
	}

	a.emitLog("Создание сетевого адаптера Wintun...", "info")
	tunDev, err := tun.New("Sirin", 1280)
	if err != nil {
		return failConnect(fmt.Sprintf("Ошибка Wintun: %v", err), err)
	}

	if ctx.Err() != nil {
		tunDev.Close()
		a.mu.Lock()
		a.state = "disconnected"
		a.cancel = nil
		a.mu.Unlock()
		a.emitState("disconnected", "")
		return fmt.Errorf("подключение отменено")
	}

	a.mu.Lock()
	a.tun = tunDev
	a.mu.Unlock()

	winProt := protector.New(physicalIfaceIndex())
	a.mu.Lock()
	a.prot = winProt
	a.mu.Unlock()

	cachedFallback := ""
	if len(params.Entries) > 0 {
		cachedFallback = params.Entries[0].Host
	}

	cfg := desktop.Config{
		Gateway:        gateway,
		CachedFallback: cachedFallback,
		Ladder:         ladder,
		Password:       key,
		DeviceID:       deviceID(),
		Protector:      winProt,
		ClampMSS:       true,
		TunnelDNS:      desktop.DefaultTunnelDNS,
		LogFunc:        func(s string) { a.emitLog(s, "info") },
	}

	a.emitLog(fmt.Sprintf("Подключение к шлюзу %s...", gateway), "info")
	handle, events, err := desktop.Start(ctx, cfg, tunDev)
	if err != nil {
		a.mu.Lock()
		isCancelled := ctx.Err() != nil && a.state == "disconnected"
		if !isCancelled {
			a.state = "error"
		}
		a.cancel = nil
		a.tun = nil
		a.prot = nil
		a.mu.Unlock()
		cancel()
		tunDev.Close()
		if isCancelled {
			a.emitState("disconnected", "")
			return fmt.Errorf("подключение отменено")
		}
		a.emitState("error", fmt.Sprintf("Ошибка подключения: %v", err))
		a.emitLog(fmt.Sprintf("Ошибка подключения: %v", err), "error")
		return err
	}

	a.mu.Lock()
	a.handle = handle
	a.mu.Unlock()

	// Получить ifIndex Wintun
	ifIndex, err := tunDev.InterfaceIndex()
	if err != nil {
		handle.Stop()
		tunDev.Close()
		_ = route.Cleanup()
		a.mu.Lock()
		a.handle = nil
		a.tun = nil
		a.prot = nil
		a.cancel = nil
		a.state = "error"
		a.mu.Unlock()
		cancel()
		a.emitState("error", fmt.Sprintf("Интерфейс Wintun не найден: %v", err))
		return err
	}

	// Получить IP/gateway из handle
	info := handle.Info()
	a.emitLog(fmt.Sprintf("Tunnel: ip=%s prefix=%d gateway=%s mtu=%d",
		info.IP, info.PrefixLen, info.Gateway, info.MTU), "info")

	// Настроить IP и MTU на Wintun (netsh)
	if err := configureTunAddress("Sirin", info.IP, info.PrefixLen, info.Gateway, int(info.MTU)); err != nil {
		handle.Stop()
		tunDev.Close()
		_ = route.Cleanup()
		a.mu.Lock()
		a.handle = nil
		a.tun = nil
		a.prot = nil
		a.cancel = nil
		a.state = "error"
		a.mu.Unlock()
		cancel()
		a.emitState("error", fmt.Sprintf("Ошибка настройки адреса Wintun: %v", err))
		return err
	}

	// Загружаем локальную конфигурацию маршрутизации
	localCfg, _ = LoadConfig()
	if localCfg == nil {
		localCfg = &LocalConfig{KillSwitch: true, RuDirect: true, SplitMode: "bypass"}
	}
	a.mu.Lock()
	a.config = localCfg
	a.mu.Unlock()

	// Настройка маршрутизации (Full tunnel / RuDirect / Split tunneling)
	routeCfg := route.Config{
		Gateway:       info.Gateway,
		IfIndex:       ifIndex,
		RuDirect:      localCfg.RuDirect,
		Mode:          localCfg.SplitMode,
		CustomCIDRs:   localCfg.SplitCIDRs,
		CustomDomains: localCfg.SplitDomains,
	}

	if err := route.Setup(routeCfg); err != nil {
		handle.Stop()
		tunDev.Close()
		_ = route.Cleanup()
		a.mu.Lock()
		a.handle = nil
		a.tun = nil
		a.prot = nil
		a.cancel = nil
		a.state = "error"
		a.mu.Unlock()
		cancel()
		msg := fmt.Sprintf("Ошибка настройки маршрутов (запустите от имени администратора): %v", err)
		a.emitState("error", msg)
		a.emitLog(msg, "error")
		return err
	}

	cnt := route.ActiveRouteCount()
	a.emitLog(fmt.Sprintf("Маршрутизация применена: режим=%s, RuDirect=%v, активных маршрутов=%d",
		routeCfg.Mode, routeCfg.RuDirect, cnt), "info")

	// Настроить DNS
	if err := route.SetupDNS("Sirin", []string{"1.1.1.1", "8.8.8.8"}); err != nil {
		a.emitLog(fmt.Sprintf("WARN: SetupDNS: %v", err), "error")
	}

	a.mu.Lock()
	if ctx.Err() != nil {
		a.mu.Unlock()
		_ = a.Disconnect()
		return fmt.Errorf("подключение отменено")
	}
	a.state = "connected"
	a.mu.Unlock()

	a.emitState("connected", "")
	go a.handleEvents(events)
	go a.watchNetworkAndSleep(ctx, winProt)

	return nil
}

// watchNetworkAndSleep отслеживает выход Windows из режима сна/гибернации (S3 / Modern Standby)
// и смену активного физического сетевого адаптера, идемпотентно восстанавливая маршруты Split Tunneling без обрыва туннеля.
func (a *App) watchNetworkAndSleep(ctx context.Context, prot *protector.WindowsProtector) {
	const pollInterval = 5 * time.Second
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	lastMono := time.Now()
	lastWall := lastMono.Round(0)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			nowMono := time.Now()
			nowWall := nowMono.Round(0)
			monoDelta := nowMono.Sub(lastMono)
			wallDelta := nowWall.Sub(lastWall)
			lastMono = nowMono
			lastWall = nowWall

			wokeUp := route.HasSleepGap(wallDelta, monoDelta, 4*time.Second)
			if wokeUp {
				a.emitLog("Обнаружен выход из спящего режима — синхронизация маршрутов и сетевого адаптера...", "info")
				select {
				case <-ctx.Done():
					return
				case <-time.After(1500 * time.Millisecond):
				}
				lastMono = time.Now()
				lastWall = lastMono.Round(0)
			}

			added, removed, physIf, err := route.Reconcile()
			if err != nil {
				continue
			}
			if physIf > 0 && prot != nil && prot.InterfaceIndex() != physIf {
				oldIf := prot.InterfaceIndex()
				prot.SetInterfaceIndex(physIf)
				a.emitLog(fmt.Sprintf("Физический сетевой интерфейс обновлён: ifIndex %d -> %d", oldIf, physIf), "info")
			}
			if added > 0 || removed > 0 {
				a.emitLog(fmt.Sprintf("Маршрутизация восстановлена без разрыва: добавлено=%d, удалено устаревших=%d", added, removed), "info")
			}
		}
	}
}

// Disconnect обрывает соединение
func (a *App) Disconnect() error {
	// 1. Забрать ресурсы под lock, БЫСТРО
	a.mu.Lock()
	h := a.handle
	c := a.cancel
	t := a.tun
	a.handle = nil
	a.cancel = nil
	a.tun = nil
	a.prot = nil
	a.wantConnected = false
	a.reconnecting = false
	a.state = "disconnected"
	a.mu.Unlock() // ← ЯВНЫЙ Unlock, без defer

	// 2. Освободить ресурсы ВНЕ lock
	if c != nil {
		c()
	}
	if h != nil {
		h.Stop()
	}
	if t != nil {
		t.Close()
	}

	// 3. Cleanup маршрутов ВНЕ lock
	a.cleanupRoutes()

	// 4. События ВНЕ lock (emitLog/emitState берут mu сами)
	a.emitState("disconnected", "")
	a.emitLog("Отключено", "info")
	return nil
}

// GetStatus возвращает текущий статус туннеля
func (a *App) GetStatus() map[string]interface{} {
	a.mu.Lock()
	defer a.mu.Unlock()

	st := desktop.CurrentStatus()
	res := map[string]interface{}{
		"state":        a.state,
		"winner":       st.Winner,
		"active":       st.Active,
		"lastTx":       st.LastTx,
		"lastRx":       st.LastRx,
		"mtu":          st.MTU,
		"speedState":   st.SpeedState,
		"speedKbps":    st.SpeedKbps,
		"speedLossPct": st.SpeedLossPct,
		"speedRttMs":   st.SpeedRttMs,
	}
	if a.handle != nil {
		info := a.handle.Info()
		res["ip"] = info.IP
		res["prefixLen"] = info.PrefixLen
		res["gateway"] = info.Gateway
	}
	return res
}

// TriggerSpeedProbe запускает повторный замер скорости в текущей активной сессии.
func (a *App) TriggerSpeedProbe() bool {
	return desktop.TriggerSpeedProbe()
}

// GetKey возвращает сохранённый ключ из конфигурации
func (a *App) GetKey() string {
	cfg, err := LoadConfig()
	if err != nil {
		return ""
	}
	return cfg.Key
}

// SaveKey сохраняет ключ в локальную конфигурацию
func (a *App) SaveKey(key string) error {
	cfg, err := LoadConfig()
	if err != nil {
		cfg = &LocalConfig{}
	}
	cfg.Key = strings.TrimSpace(key)
	return SaveConfig(cfg)
}

// ClearKey удаляет сохранённый ключ доступа из конфигурации.
func (a *App) ClearKey() error {
	cfg, err := LoadConfig()
	if err != nil {
		cfg = &LocalConfig{KillSwitch: true, RuDirect: true, SplitMode: "bypass"}
	}
	cfg.Key = ""
	return SaveConfig(cfg)
}

// GetRoutingConfig возвращает настройки раздельного туннелирования и поведения
func (a *App) GetRoutingConfig() map[string]interface{} {
	cfg, err := LoadConfig()
	if err != nil {
		cfg = &LocalConfig{KillSwitch: true, RuDirect: true, SplitMode: "bypass"}
	}
	res := map[string]interface{}{
		"auto_connect":   cfg.AutoConnect,
		"kill_switch":    cfg.KillSwitch,
		"ru_direct":      cfg.RuDirect,
		"split_mode":     cfg.SplitMode,
		"split_cidrs":    cfg.SplitCIDRs,
		"split_domains":  cfg.SplitDomains,
		"dead_drop_urls": cfg.DeadDropURLs,
	}
	if cfg.WhitelistFallback != nil {
		res["whitelist_enabled"] = cfg.WhitelistFallback.Enabled
		res["whitelist_mode"] = cfg.WhitelistFallback.Mode
		res["vk_hashes"] = cfg.WhitelistFallback.VKHashes
		res["dion_slugs"] = cfg.WhitelistFallback.DionSlugs
	}
	return res
}

// SaveBehaviorConfig сохраняет флаги автоподключения и Kill Switch
func (a *App) SaveBehaviorConfig(autoConnect, killSwitch bool) error {
	cfg, err := LoadConfig()
	if err != nil {
		cfg = &LocalConfig{RuDirect: true, SplitMode: "bypass"}
	}
	cfg.AutoConnect = autoConnect
	cfg.KillSwitch = killSwitch
	if err := SaveConfig(cfg); err != nil {
		return err
	}
	a.mu.Lock()
	a.config = cfg
	a.mu.Unlock()
	return nil
}

// SaveRoutingConfig сохраняет настройки раздельного туннелирования
func (a *App) SaveRoutingConfig(ruDirect bool, mode string, cidrs []string, domains []string) error {
	cfg, err := LoadConfig()
	if err != nil {
		cfg = &LocalConfig{}
	}
	cfg.RuDirect = ruDirect
	if mode == "only" {
		cfg.SplitMode = "only"
	} else {
		cfg.SplitMode = "bypass"
	}
	cfg.SplitCIDRs = cidrs
	cfg.SplitDomains = domains
	return SaveConfig(cfg)
}

// SaveAdvancedConfig сохраняет настройки Dead Drop и Whitelist Fallback
func (a *App) SaveAdvancedConfig(deadDropURLs []string, wlEnabled bool, wlMode string, vkHashes []string, dionSlugs []string) error {
	cfg, err := LoadConfig()
	if err != nil {
		cfg = &LocalConfig{}
	}
	cfg.DeadDropURLs = deadDropURLs
	if cfg.WhitelistFallback == nil {
		cfg.WhitelistFallback = &WhitelistFallbackConfig{
			GatewayPort: 56005,
			TurnBackup:  "193.203.43.1:19302",
			TurnRealm:   "vkcalls",
		}
	}
	cfg.WhitelistFallback.Enabled = wlEnabled
	if wlMode == "always" {
		cfg.WhitelistFallback.Mode = "always"
	} else {
		cfg.WhitelistFallback.Mode = "auto"
	}
	cfg.WhitelistFallback.VKHashes = vkHashes
	cfg.WhitelistFallback.DionSlugs = dionSlugs
	return SaveConfig(cfg)
}

// CheckForUpdate проверяет наличие обновлений на GitHub Releases
func (a *App) CheckForUpdate() (*UpdateInfo, error) {
	a.emitLog("Проверка наличия обновлений на GitHub...", "info")
	info, err := CheckDesktopUpdate(DesktopVersion)
	if err != nil {
		a.emitLog("Ошибка проверки обновлений: "+err.Error(), "error")
		return nil, err
	}
	if info.Available {
		a.emitLog(fmt.Sprintf("Найдена новая версия: %s (текущая: %s)", info.LatestVersion, info.CurrentVersion), "info")
	} else {
		a.emitLog("У вас установлена последняя версия: "+info.CurrentVersion, "info")
	}
	return info, nil
}

// InstallUpdate скачивает и применяет обновление
func (a *App) InstallUpdate(downloadURL string) error {
	a.emitLog("Инициализация установки обновления...", "info")
	return ApplyDesktopUpdate(downloadURL, a.emitLog, func() { _ = a.Disconnect() })
}

// GetAppVersion возвращает текущую версию десктопного приложения
func (a *App) GetAppVersion() string {
	return DesktopVersion
}

// GetLogs возвращает накопленный журнал сообщений
func (a *App) GetLogs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	res := make([]string, len(a.logs))
	copy(res, a.logs)
	return res
}

func (a *App) handleEvents(events <-chan desktop.Event) {
	for ev := range events {
		switch ev.Kind {
		case "ready":
			a.mu.Lock()
			a.state = "connected"
			a.mu.Unlock()
			a.emitState("connected", "")
			a.emitLog(fmt.Sprintf("Туннель готов: %s", ev.Reason), "info")
		case "log":
			a.emitLog(ev.Reason, "info")
		case "stopping":
			a.emitLog("Остановка туннеля: "+ev.Reason, "info")
		case "stopped":
			a.mu.Lock()
			isExpected := (a.state == "disconnected") || !a.wantConnected
			wantReconn := a.wantConnected && !a.reconnecting && a.lastKey != ""
			key := a.lastKey
			killSwitch := a.isKillSwitchEnabledLocked()
			keepKillSwitchRoutes := !isExpected && a.wantConnected && killSwitch && (wantReconn || a.reconnecting)
			if wantReconn {
				a.reconnecting = true
			}
			a.state = "disconnected"
			tun := a.tun
			cancel := a.cancel
			a.tun = nil
			a.cancel = nil
			a.handle = nil
			a.mu.Unlock()
			if !isExpected {
				if cancel != nil {
					cancel()
				}
				if tun != nil {
					tun.Close()
				}
				if !keepKillSwitchRoutes {
					a.cleanupRoutes()
				} else {
					a.emitLog("Kill Switch активен: маршруты блокировки сохранены на время переподключения", "info")
				}
				if wantReconn {
					a.emitLog("Нештатный обрыв туннеля ("+ev.Reason+") — запускаю авто-переподключение...", "info")
					go a.startReconnect(key)
				} else {
					a.emitState("disconnected", ev.Reason)
				}
			}
			a.emitLog("Туннель остановлен: "+ev.Reason, "info")
		}
	}
}

func (a *App) reconnectLoop(key string) {
	defer func() {
		a.mu.Lock()
		a.reconnecting = false
		a.mu.Unlock()
	}()

	delays := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		15 * time.Second,
		15 * time.Second,
		30 * time.Second,
	}
	for i, d := range delays {
		time.Sleep(d)
		a.mu.Lock()
		stillWant := a.wantConnected
		st := a.state
		a.mu.Unlock()
		if !stillWant || st == "connected" || st == "connecting" {
			return
		}
		a.emitLog(fmt.Sprintf("Авто-переподключение (попытка %d/%d)...", i+1, len(delays)), "info")
		if err := a.Connect(key); err == nil {
			a.emitLog("Авто-переподключение успешно выполнено", "info")
			return
		} else {
			a.emitLog(fmt.Sprintf("Попытка переподключения %d не удалась: %v", i+1, err), "error")
		}
	}
	a.mu.Lock()
	stillWant := a.wantConnected
	a.wantConnected = false
	a.mu.Unlock()
	if stillWant {
		a.cleanupRoutes()
		a.emitState("error", "Не удалось автоматически восстановить соединение")
	}
}

func (a *App) emitState(state string, errStr string) {
	payload := map[string]interface{}{
		"state": state,
	}
	if errStr != "" {
		payload["error"] = errStr
	}
	wailsApp := application.Get()
	if wailsApp != nil {
		wailsApp.Event.Emit("vpn:state", payload)
	}
}

func (a *App) emitLog(msg string, level string) {
	a.mu.Lock()
	line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
	a.logs = append(a.logs, line)
	if len(a.logs) > 500 {
		a.logs = a.logs[len(a.logs)-500:]
	}
	a.mu.Unlock()

	payload := map[string]interface{}{
		"message": msg,
		"level":   level,
	}
	wailsApp := application.Get()
	if wailsApp != nil {
		wailsApp.Event.Emit("vpn:log", payload)
	}
}

func redactURLQuery(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if u.RawQuery != "" {
		u.RawQuery = "redacted"
	}
	return u.String()
}

func parseDeadDropPublicKey(raw string) ed25519.PublicKey {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if b, err := hex.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return ed25519.PublicKey(b)
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return ed25519.PublicKey(b)
	}
	if b, err := base64.RawStdEncoding.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return ed25519.PublicKey(b)
	}
	return nil
}

func resolveDesktopVLESSUUID(entryUUID string) string {
	if u := strings.TrimSpace(entryUUID); u != "" {
		return u
	}
	if u := strings.TrimSpace(os.Getenv("SIRIN_VLESS_UUID")); u != "" {
		return u
	}
	return ""
}

func fetchParams(ctx context.Context, key string, deadDropURLs []string, deadDropPubKey string, logFn func(string, string)) (*ParamsResponse, string, error) {
	client := &http.Client{
		Timeout: 10 * time.Second,
	}

	cachePath := filepath.Join(filepath.Dir(configPath), "params_cache.json")
	fetcher := NewDeadDropFetcher(cachePath)
	if pub := parseDeadDropPublicKey(deadDropPubKey); pub != nil {
		fetcher.PublicKey = pub
	} else if pub := parseDeadDropPublicKey(os.Getenv("SIRIN_DEAD_DROP_PUBKEY")); pub != nil {
		fetcher.PublicKey = pub
	}

	urls := []string{
		fmt.Sprintf("https://crp.guseynovia.ru/v1/params?key=%s&transports=udp,tcp,tls,vless,xhttp", url.QueryEscape(key)),
		fmt.Sprintf("https://api.guseynovia.ru/v1/params?key=%s&transports=udp,tcp,tls,vless,xhttp", url.QueryEscape(key)),
	}

	var lastErr error
	for _, u := range urls {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		req, rerr := http.NewRequestWithContext(ctx, "GET", u, nil)
		if rerr != nil {
			lastErr = fmt.Errorf("request %s: %w", redactURLQuery(u), rerr)
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", redactURLQuery(u), err)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("status %d from %s", resp.StatusCode, redactURLQuery(u))
			continue
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		_ = resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}

		var paramsResp ParamsResponse
		if err := json.Unmarshal(body, &paramsResp); err != nil {
			lastErr = err
			continue
		}

		if paramsResp.Status != "answered" && len(paramsResp.Entries) == 0 {
			lastErr = fmt.Errorf("сервер вернул статус: %s", paramsResp.Status)
			continue
		}

		_ = fetcher.SaveCache(&paramsResp)
		return &paramsResp, "api", nil
	}

	// 2. Резервный канал Dead Drop (Яндекс Диск / VK Cloud / S3)
	if len(deadDropURLs) > 0 && ctx.Err() == nil {
		if logFn != nil {
			logFn(fmt.Sprintf("Основной API недоступен (%v), опрос Dead Drop (%d адресов)...", lastErr, len(deadDropURLs)), "warning")
		}
		ddResp, ddSource, ddErr := fetcher.Fetch(ctx, deadDropURLs)
		if ddErr == nil && ddResp != nil && len(ddResp.Entries) > 0 {
			_ = fetcher.SaveCache(ddResp)
			return ddResp, "deaddrop:" + ddSource, nil
		}
		if logFn != nil {
			logFn(fmt.Sprintf("Dead Drop не ответил: %v", ddErr), "warning")
		}
	}

	// 3. Локальный кеш предыдущей успешной сессии
	if ctx.Err() == nil {
		if cachedResp, cacheErr := fetcher.LoadCache(); cacheErr == nil && cachedResp != nil && len(cachedResp.Entries) > 0 {
			if logFn != nil {
				logFn("Использование параметров из сохранённого локального кеша", "warning")
			}
			return cachedResp, "cache", nil
		}
	}

	return nil, "", fmt.Errorf("не удалось получить параметры (API: %v)", lastErr)
}

func cleanVKHash(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		const marker = "/call/join/"
		at := strings.Index(low, marker)
		if at < 0 {
			return ""
		}
		s = s[at+len(marker):]
	}
	for _, stop := range []string{"?", "#", "/"} {
		if at := strings.Index(s, stop); at >= 0 {
			s = s[:at]
		}
	}
	return strings.TrimSpace(s)
}

func cleanDionSlug(raw string) string {
	s := strings.TrimSpace(raw)
	for _, p := range []string{"https://dion.vc/event/", "http://dion.vc/event/", "dion.vc/event/"} {
		s = strings.TrimPrefix(s, p)
	}
	if i := strings.IndexAny(s, "?#/"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func buildLadder(resp *ParamsResponse, key string, wlCfg *WhitelistFallbackConfig) (*engine.Ladder, string, error) {
	if wlCfg != nil && wlCfg.Enabled && strings.ToLower(wlCfg.Mode) == "always" {
		ladder := engine.NewLadder()
		ladder.SetSecondRoundMs(3000)
		turn := wlCfg.TurnBackup
		if turn == "" {
			turn = "193.203.43.1:19302"
		}
		realm := wlCfg.TurnRealm
		if realm == "" {
			realm = "vkcalls"
		}
		port := int32(wlCfg.GatewayPort)
		if port <= 0 {
			port = 56005
		}
		ladder.AddRelay("R_WHITELIST", turn, realm, port, wlCfg.UseDTLS)
		hasCreds := false
		for _, h := range wlCfg.VKHashes {
			if ch := cleanVKHash(h); ch != "" {
				ladder.AddRelayHash(ch)
				hasCreds = true
			}
		}
		for _, s := range wlCfg.DionSlugs {
			if cs := cleanDionSlug(s); cs != "" {
				ladder.AddRelayDion(cs)
				hasCreds = true
			}
		}
		if wlCfg.RelayTarget != "" {
			ladder.SetRelayTarget(wlCfg.RelayTarget)
		}
		if !hasCreds {
			return nil, "", fmt.Errorf("whitelist fallback режим active='always', но не указаны ссылки/хеши VK Calls или DION")
		}
		gw := "crp.guseynovia.ru"
		if len(resp.Entries) > 0 && resp.Entries[0].Host != "" {
			gw = resp.Entries[0].Host
		}
		return ladder, gw, nil
	}

	ladder := engine.NewLadder()
	if resp.Ladder.SecondRoundMs > 0 {
		ladder.SetSecondRoundMs(int32(resp.Ladder.SecondRoundMs))
	} else {
		ladder.SetSecondRoundMs(3000)
	}

	gateway := "crp.guseynovia.ru"
	if len(resp.Entries) > 0 && resp.Entries[0].Host != "" {
		gateway = resp.Entries[0].Host
	}

	hasEntries := false
	for _, entry := range resp.Entries {
		switch strings.ToLower(entry.Transport) {
		case "udp", "":
			ladder.AddDirect(entry.ID, entry.Host, int32(entry.Port), entry.DTLS)
			hasEntries = true
		case "tcp":
			ladder.AddTCP(entry.ID, entry.Host, int32(entry.Port))
			hasEntries = true
		case "tls":
			ladder.AddTLS(entry.ID, entry.Host, int32(entry.Port), entry.SNI)
			hasEntries = true
		case "vless":
			sniCSV := strings.Join(entry.SNIs, ",")
			if sniCSV == "" {
				sniCSV = entry.SNI
			}
			target := "127.0.0.1:56006"
			err := ladder.AddVLESS(
				entry.ID,
				entry.Host,
				int32(entry.Port),
				resolveDesktopVLESSUUID(entry.UUID),
				entry.PBK,
				entry.SID,
				entry.SNI,
				target,
				sniCSV,
			)
			if err != nil {
				return nil, "", fmt.Errorf("AddVLESS %s: %w", entry.ID, err)
			}
			hasEntries = true
		case "xhttp":
			sniCSV := strings.Join(entry.SNIs, ",")
			if sniCSV == "" {
				sniCSV = entry.SNI
			}
			target := "127.0.0.1:56006"
			path := entry.Path
			if path == "" {
				path = "/s1r1nxhttp2026k"
			}
			mode := entry.Mode
			if mode == "" {
				mode = "stream-one"
			}
			err := ladder.AddXHTTP(
				entry.ID,
				entry.Host,
				int32(entry.Port),
				resolveDesktopVLESSUUID(entry.UUID),
				entry.PBK,
				entry.SID,
				entry.SNI,
				target,
				sniCSV,
				path,
				mode,
			)
			if err != nil {
				return nil, "", fmt.Errorf("AddXHTTP %s: %w", entry.ID, err)
			}
			hasEntries = true
		case "relay":
			turn := entry.TurnBackup
			realm := entry.TurnRealm
			port := int32(entry.Port)
			if wlCfg != nil {
				if turn == "" {
					turn = wlCfg.TurnBackup
				}
				if realm == "" {
					realm = wlCfg.TurnRealm
				}
				if port <= 0 {
					port = int32(wlCfg.GatewayPort)
				}
			}
			if port <= 0 {
				port = 56005
			}
			ladder.AddRelay(entry.ID, turn, realm, port, entry.DTLS)
			for _, h := range entry.VKHashes {
				if ch := cleanVKHash(h); ch != "" {
					ladder.AddRelayHash(ch)
				}
			}
			for _, s := range entry.DionSlugs {
				if cs := cleanDionSlug(s); cs != "" {
					ladder.AddRelayDion(cs)
				}
			}
			hasEntries = true
		}
	}

	// Если настроен Whitelist Fallback, добавляем аварийный релей в конец
	if wlCfg != nil && wlCfg.Enabled && (len(wlCfg.VKHashes) > 0 || len(wlCfg.DionSlugs) > 0 || resp.Relay.Enabled) {
		turn := wlCfg.TurnBackup
		if turn == "" {
			turn = resp.Relay.TURNBackup
		}
		if turn == "" {
			turn = "193.203.43.1:19302"
		}
		realm := wlCfg.TurnRealm
		if realm == "" {
			realm = resp.Relay.TURNRealm
		}
		if realm == "" {
			realm = "vkcalls"
		}
		port := int32(wlCfg.GatewayPort)
		if port <= 0 {
			port = int32(resp.Relay.Port)
		}
		if port <= 0 {
			port = 56005
		}
		dtls := wlCfg.UseDTLS || resp.Relay.DTLS

		ladder.AddRelay("R_WHITELIST", turn, realm, port, dtls)
		for _, h := range wlCfg.VKHashes {
			if ch := cleanVKHash(h); ch != "" {
				ladder.AddRelayHash(ch)
			}
		}
		for _, s := range wlCfg.DionSlugs {
			if cs := cleanDionSlug(s); cs != "" {
				ladder.AddRelayDion(cs)
			}
		}
		for _, h := range resp.Relay.VKHashes {
			if ch := cleanVKHash(h); ch != "" {
				ladder.AddRelayHash(ch)
			}
		}
		for _, s := range resp.Relay.DionSlugs {
			if cs := cleanDionSlug(s); cs != "" {
				ladder.AddRelayDion(cs)
			}
		}
		if resp.Relay.Target != "" {
			ladder.SetRelayTarget(resp.Relay.Target)
		}
		if wlCfg.RelayTarget != "" {
			ladder.SetRelayTarget(wlCfg.RelayTarget)
		}
		hasEntries = true
	}

	if !hasEntries {
		return nil, "", fmt.Errorf("в ответе /v1/params нет поддерживаемых узлов")
	}

	return ladder, gateway, nil
}

func physicalIfaceIndex() uint32 {
	if _, ifIdx, err := route.GetPhysicalDefaultGateway(); err == nil && ifIdx > 0 {
		return ifIdx
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, ifi := range ifaces {
			if ifi.Flags&net.FlagLoopback == 0 && ifi.Flags&net.FlagUp != 0 {
				name := strings.ToLower(ifi.Name)
				if !strings.Contains(name, "sirin") && !strings.Contains(name, "wintun") {
					return uint32(ifi.Index)
				}
			}
		}
	}
	return 1
}

func deviceID() string {
	host, _ := os.Hostname()
	return "desktop-" + host
}

func configureTunAddress(ifaceName, ip string, prefixLen int, gateway string, mtu int) error {
	mask := prefixToMask(prefixLen)
	args := []string{"interface", "ip", "set", "address", "name=" + ifaceName,
		"static", ip, mask, gateway, "store=active"}
	cmd := exec.Command("netsh", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("netsh set address: %w (%s)", err, out)
	}
	if mtu > 0 {
		mtuCmd := exec.Command("netsh", "interface", "ipv4", "set", "subinterface", ifaceName,
			fmt.Sprintf("mtu=%d", mtu), "store=active")
		mtuCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if out, err := mtuCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("netsh set mtu: %w (%s)", err, out)
		}
	}
	return nil
}

func prefixToMask(prefix int) string {
	mask := (0xFFFFFFFF << (32 - prefix)) & 0xFFFFFFFF
	return fmt.Sprintf("%d.%d.%d.%d", byte(mask>>24), byte(mask>>16), byte(mask>>8), byte(mask))
}
