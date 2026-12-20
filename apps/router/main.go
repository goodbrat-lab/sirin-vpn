package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"sirin/engine"
	"sirin/engine/desktop"
)

var Version = "2.3.21"

func main() {
	configPath := flag.String("config", "/etc/sirin/client.toml", "путь к конфигурационному файлу TOML")
	showVersion := flag.Bool("version", false, "показать версию и выйти")
	checkConfig := flag.Bool("check-config", false, "проверить корректность конфигурационного файла и выйти")
	assistDaemon := flag.Bool("assist-daemon", false, "запустить независимый Out-of-Band демон удалённой поддержки")

	// Проверяем вызов RPC в формате: sirin-client rpc <method> [input]
	if len(os.Args) > 1 && os.Args[1] == "rpc" {
		method := ""
		if len(os.Args) > 2 {
			method = os.Args[2]
		}
		input := ""
		if len(os.Args) > 3 {
			input = os.Args[3]
		} else {
			input = ReadStdinOrArg("")
		}
		out, code := ExecuteRPC(method, input, *configPath)
		fmt.Println(out)
		os.Exit(code)
	}

	flag.Parse()

	if *showVersion {
		fmt.Printf("sirin-client v%s (OpenWrt/Linux router client)\n", Version)
		return
	}

	if *checkConfig {
		if _, err := LoadConfig(*configPath); err != nil {
			fmt.Fprintf(os.Stderr, "config check failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("OK")
		return
	}

	if *assistDaemon {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// Игнорируем SIGHUP (hotplug/reconcile для VPN), чтобы не прерывать Out-of-Band удалёнку.
		signal.Ignore(syscall.SIGHUP)
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigCh
			cancel()
		}()
		RunRemoteAssistDaemon(ctx, *configPath)
		return
	}

	// Проверяем вызов RPC в формате: sirin-client --config /path rpc <method> [input]
	args := flag.Args()
	if len(args) > 0 && args[0] == "rpc" {
		method := ""
		if len(args) > 1 {
			method = args[1]
		}
		input := ""
		if len(args) > 2 {
			input = args[2]
		} else {
			input = ReadStdinOrArg("")
		}
		out, code := ExecuteRPC(method, input, *configPath)
		fmt.Println(out)
		os.Exit(code)
	}

	// Перехват системных сигналов регистрируем ДО сетевых запросов buildLadder(),
	// чтобы SIGHUP от hotplug.d/99-sirin во время загрузки не убил процесс по дефолтному действию ОС.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)

	log.Printf("Запуск Sirin VPN Client v%s...", Version)
	desktop.SetSpeedProbe(true)
	writeRuntimeState(RuntimeState{State: "connecting", Transport: "Подключение..."})
	defer removeRuntimeState()

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("Ошибка загрузки конфигурации %s: %v", *configPath, err)
	}

	if strings.TrimSpace(cfg.Password) == "" || strings.TrimSpace(cfg.Password) == "REPLACE_WITH_YOUR_UUID" {
		log.Fatalf("Ключ доступа (password / UUID) не указан в %s", *configPath)
	}

	// 1. Определение WAN интерфейса и шлюза
	wan := resolveEffectiveWan(cfg)
	if wan.iface == "" {
		log.Printf("[net] ВНИМАНИЕ: WAN-интерфейс не обнаружен автоматически (default route отсутствует)")
	} else {
		log.Printf("[net] Обнаружен WAN: iface=%s, gw=%s", wan.iface, wan.gw)
	}

	// 2. Создание виртуального TUN интерфейса
	tun, err := openTun(cfg.TunName, cfg.TunMTU)
	if err != nil {
		log.Fatalf("Ошибка создания TUN (%s): %v", cfg.TunName, err)
	}
	defer tun.Close()
	log.Printf("[tun] Создан интерфейс %s (MTU=%d)", tun.name, cfg.TunMTU)

	// 3. Сборка лестницы подключений (API или Static Fallback)
	ladder, gateway, serverHosts, err := buildLadder(cfg)
	if err != nil {
		log.Fatalf("Ошибка сборки лестницы подключений: %v", err)
	}
	// На роутере прямой обход DPI уже выполняется через нативный kernel-socket прокси (antidpi.go) и nftables.
	// Отключаем userspace tun_zapret поверх TUN, чтобы не резать пропускную способность (4K YouTube и т.д.).
	ladder.SetLazyZapret(false)
	log.Printf("[ladder] Подключение к шлюзу: %s (хостов для исключения: %d)", gateway, len(serverHosts))

	// Проверка на потенциальный конфликт с sing-box / xray TPROXY
	checkTproxyConflict(serverHosts)

	// 4. Подготовка контекста, HotSwapTun (Make-Before-Break) и сетевого протектора
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hotTun := NewHotSwapTun(tun, 256)
	defer hotTun.Close()

	protector := newProtector(wan.iface, wan.gw)

	var usedStream atomic.Bool
	makeDesktopCfg := func(gw string, lad *engine.Ladder) desktop.Config {
		return desktop.Config{
			Gateway:   gw,
			Password:  cfg.Password,
			DeviceID:  cfg.DeviceID,
			Ladder:    lad,
			Protector: protector,
			TunnelDNS: desktop.DefaultTunnelDNS,
			ClampMSS:  true,
			LogFunc: func(line string) {
				low := strings.ToLower(line)
				if strings.Contains(low, "vless+reality поднят") || (strings.Contains(low, "xhttp") && strings.Contains(low, "поднят")) {
					usedStream.Store(true)
				}
				log.Printf("[engine] %s", line)
			},
		}
	}

	// 5. Запуск первой сессии движка поверх HotSwapTun
	initialFlow := hotTun.NewSessionFlow()
	handle, events, err := desktop.Start(ctx, makeDesktopCfg(gateway, ladder), initialFlow)
	if err != nil {
		log.Fatalf("Ошибка запуска сессии движка: %v", err)
	}

	var sessMu sync.Mutex
	activeHandle := handle
	activeFlow := initialFlow
	activeLadder := ladder
	activeGateway := gateway
	activeServerHosts := serverHosts
	activeSuperseded := &atomic.Bool{}
	var swapping atomic.Bool
	var dnsExtInitialized atomic.Bool
	var doneOnce sync.Once

	defer func() {
		sessMu.Lock()
		h := activeHandle
		f := activeFlow
		sessMu.Unlock()
		if f != nil {
			f.Detach()
		}
		if h != nil {
			h.Stop()
		}
	}()

	var routeMu sync.Mutex
	var tunnelReady atomic.Bool
	curWan := wan

	runReconcile := func() {
		if !tunnelReady.Load() || swapping.Load() {
			return
		}
		routeMu.Lock()
		defer routeMu.Unlock()
		if !tunnelReady.Load() || swapping.Load() {
			return
		}
		sessMu.Lock()
		curH := activeHandle
		curHosts := activeServerHosts
		sessMu.Unlock()
		if curH == nil {
			return
		}
		nextWan, changed, rerr := reconcileRouting(cfg, tun, curH.Info(), curHosts, curWan)
		if rerr != nil {
			log.Printf("[route] Предупреждение сверки маршрутов: %v", rerr)
			return
		}
		if nextWan != curWan {
			curWan = nextWan
			protector.UpdateWAN(curWan.iface, curWan.gw)
			log.Printf("[net] Обновлён активный WAN в протекторе: iface=%s, gw=%s", curWan.iface, curWan.gw)
		} else if changed {
			protector.UpdateWAN(curWan.iface, curWan.gw)
		}
	}

	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-hupCh:
				log.Printf("[net] Получен сигнал SIGHUP (hotplug/reconcile/device_rules) — проверка таблиц PBR, WAN и правил устройств...")
				if freshCfg, ferr := LoadConfig(*configPath); ferr == nil && freshCfg != nil {
					oldJ, _ := json.Marshal(cfg.DeviceRules)
					newJ, _ := json.Marshal(freshCfg.DeviceRules)
					if string(oldJ) != string(newJ) {
						routeMu.Lock()
						cfg.DeviceRules = freshCfg.DeviceRules
						sessMu.Lock()
						curH := activeHandle
						curHosts := activeServerHosts
						sessMu.Unlock()
						if tunnelReady.Load() && curH != nil {
							_ = setupRouting(cfg, tun, curH.Info(), curHosts, curWan)
						}
						routeMu.Unlock()
					}
				}
				runReconcile()
			case <-ticker.C:
				runReconcile()
			}
		}
	}()

	doneCh := make(chan struct{})
	var extMu sync.Mutex
	var antiDPIServer *AntiDPIServer
	var smartDNSServer *SmartDNSServer
	var psnProxyServer *PSNProxyServer

	var startEventLoop func(curH *desktop.Handle, curEv <-chan desktop.Event, curHosts []string, superseded *atomic.Bool, pendingEscalated *ParamsResponse)

	performHotSwap := func(reason string, nextParams *ParamsResponse) {
		if !swapping.CompareAndSwap(false, true) {
			log.Printf("[hot-swap] Переключение уже выполняется — пропуск")
			return
		}
		defer swapping.Store(false)

		sessMu.Lock()
		oldH := activeHandle
		oldF := activeFlow
		oldSuperseded := activeSuperseded
		prevLadder := activeLadder
		prevGw := activeGateway
		prevHosts := activeServerHosts
		sessMu.Unlock()

		// 1. MAKE: собираем новую лестницу ДО остановки текущего туннеля.
		// Если nextParams == nil — выполняем Make-Before-Break реконнект на текущую лестницу
		// (например, возврат с резервного XHTTP/VLESS обратно на быстрый UDP 56005).
		prevMeta := getCurrentLadderMeta()
		newLadder := prevLadder
		newGw := prevGw
		newHosts := prevHosts
		if nextParams != nil && len(nextParams.Entries) > 0 {
			wlCfg := cfg.GetWhitelistFallbackConfig()
			var err error
			newLadder, newGw, newHosts, err = buildFromParams(nextParams, cfg.Gateway, wlCfg)
			if err != nil {
				setCurrentLadderMeta(prevMeta)
				log.Printf("[hot-swap] Ошибка сборки новой лестницы (%v) — остаёмся на текущем сервере без разрыва", err)
				return
			}
			newLadder.SetLazyZapret(false)
		} else if newLadder == nil {
			log.Printf("[hot-swap] Нет активной лестницы для реконнекта — отмена переключения")
			return
		}

		// 2. HOT-SWAP: помечаем старую сессию как superseded ДО остановки, чтобы её event-loop
		// завершился тихо без сноса DNS/маршрутов и без конкурирующего чтения oldEv.
		swapStart := time.Now()
		log.Printf("[hot-swap] Начинаем бесшовный переход на %s (%s)...", newGw, reason)
		if oldSuperseded != nil {
			oldSuperseded.Store(true)
		}
		if oldF != nil {
			oldF.Detach()
		}
		if oldH != nil {
			oldH.Stop()
		}

		// 3. Поднимаем новую сессию поверх того же живого HotSwapTun.
		// engine.Stop() освобождает глобальную сессию асинхронно (reap goroutine, обычно 5-50ms),
		// поэтому при ошибке "сессия уже поднята" коротко ждём освобождения слота (до 2s).
		usedStream.Store(false)
		var newFlow *HotSwapSessionFlow
		var newH *desktop.Handle
		var newEv <-chan desktop.Event
		var serr error
		for attempt := 0; attempt < 20; attempt++ {
			newFlow = hotTun.NewSessionFlow()
			newH, newEv, serr = desktop.Start(ctx, makeDesktopCfg(newGw, newLadder), newFlow)
			if serr == nil {
				break
			}
			newFlow.Detach()
			if !strings.Contains(serr.Error(), "уже поднята") || ctx.Err() != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if serr != nil {
			log.Printf("[hot-swap] Ошибка старта новой сессии (%v) — автоматический откат на прежний сервер %s!", serr, prevGw)
			setCurrentLadderMeta(prevMeta)
			clearEscalatedParams()
			rbFlow := hotTun.NewSessionFlow()
			rbH, rbEv, rerr := desktop.Start(ctx, makeDesktopCfg(prevGw, prevLadder), rbFlow)
			if rerr != nil {
				log.Printf("[hot-swap] КРИТИЧНО: откат не удался (%v) — завершение процесса для рестарта procd", rerr)
				doneOnce.Do(func() { close(doneCh) })
				return
			}
			rbSuperseded := &atomic.Bool{}
			sessMu.Lock()
			activeHandle = rbH
			activeFlow = rbFlow
			activeSuperseded = rbSuperseded
			activeLadder = prevLadder
			activeGateway = prevGw
			activeServerHosts = prevHosts
			sessMu.Unlock()
			go startEventLoop(rbH, rbEv, prevHosts, rbSuperseded, nil)
			return
		}

		newSuperseded := &atomic.Bool{}
		sessMu.Lock()
		activeHandle = newH
		activeFlow = newFlow
		activeSuperseded = newSuperseded
		activeLadder = newLadder
		activeGateway = newGw
		activeServerHosts = newHosts
		sessMu.Unlock()

		log.Printf("[hot-swap] Бесшовный переход на %s выполнен за %v (sirin0/nftables/dnsmasq не перезапускались)",
			newGw, time.Since(swapStart).Round(time.Millisecond))
		go startEventLoop(newH, newEv, newHosts, newSuperseded, nextParams)
	}

	watchdog := NewHealthWatchdog(
		cfg,
		&tunnelReady,
		func() *AntiDPIServer {
			extMu.Lock()
			defer extMu.Unlock()
			return antiDPIServer
		},
		func(reason string, nextParams *ParamsResponse) {
			go performHotSwap(reason, nextParams)
		},
	)
	watchdog.getSmartDNS = func() *SmartDNSServer {
		extMu.Lock()
		defer extMu.Unlock()
		return smartDNSServer
	}
	watchdog.onRetryUDP = func(reason string) {
		go performHotSwap(reason, nil)
	}

	stopDnsExtensions := func() {
		extMu.Lock()
		defer extMu.Unlock()
		changed := false
		if smartDNSServer != nil {
			smartDNSServer.Stop()
			smartDNSServer = nil
			removeDnsmasqDropIn(smartDNSDnsmasqFilename)
			changed = true
		}
		if psnProxyServer != nil {
			removeDnsmasqDropIn(psnProxyDnsmasqFilename)
			psnProxyServer.Stop()
			psnProxyServer = nil
			changed = true
		}
		if antiDPIServer != nil {
			antiDPIServer.Stop()
			removeDnsmasqDropIn(antiDPIDnsmasqFilename)
			antiDPIServer = nil
			changed = true
		}
		removeDnsmasqDropIn(directWANDnsmasqFilename)
		removeDnsmasqDropIn(splitDomainDnsmasqFile)
		removeDnsmasqDropIn(forceVPNDnsmasqFilename)
		removeDnsmasqDropIn(dohCanaryDnsmasqFilename)
		removeDnsmasqDropIn(dnsFilterDnsmasqFilename)
		if changed {
			restartDnsmasq()
		}
	}

	startEventLoop = func(curH *desktop.Handle, curEv <-chan desktop.Event, curHosts []string, superseded *atomic.Bool, pendingEscalated *ParamsResponse) {
		reachedReady := false
		for ev := range curEv {
			switch ev.Kind {
			case "ready":
				if superseded != nil && superseded.Load() {
					return
				}
				reachedReady = true
				if pendingEscalated != nil {
					// Сохраняем escalated-параметры ТОЛЬКО после подтверждённого "ready" новой сессии,
					// чтобы нерабочий сервер не вызывал 30-минутный crash loop.
					saveEscalatedParams(pendingEscalated)
					pendingEscalated = nil
				}
				log.Printf("[engine] Туннель готов: %s", ev.Reason)
				routeMu.Lock()
				curWan = resolveEffectiveWan(cfg)
				protector.UpdateWAN(curWan.iface, curWan.gw)
				if dnsExtInitialized.Load() {
					// После Hot-Swap: принудительно обновляем /32 host-маршруты, @local_cidrs и sirin_killswitch/@allowed_dest для новых хостов.
					if _, _, rerr := reconcileRouting(cfg, tun, curH.Info(), curHosts, curWan, true); rerr != nil {
						log.Printf("[hot-swap] Предупреждение сверки маршрутов после переключения: %v", rerr)
					}
					tunnelReady.Store(true)
					routeMu.Unlock()
					ConfirmPendingUpdate()
					writeRuntimeState(watchdog.BuildRuntimeSnapshot("connected"))
					continue
				}
				if err := setupRouting(cfg, tun, curH.Info(), curHosts, curWan); err != nil {
					log.Printf("[route] Ошибка настройки маршрутов: %v", err)
				}
				tunnelReady.Store(true)
				routeMu.Unlock()
				dnsExtInitialized.Store(true)

				extMu.Lock()
				needDnsmasqRestart := false
				if psnProxyServer != nil {
					psnProxyServer.Stop()
					psnProxyServer = nil
				}
				if smartDNSServer != nil {
					smartDNSServer.Stop()
					smartDNSServer = nil
				}
				if antiDPIServer != nil {
					antiDPIServer.Stop()
					antiDPIServer = nil
				}
				var psnCfg *PSNProxyConfig
				if cfg.IsServiceProxyEnabled() {
					psnCfg = cfg.GetServiceProxyConfig().ToPSNProxyConfig()
				}
				hasPlayStationInFV := false
				var fvDomains []string
				if cfg.IsForceVPNEnabled() {
					fvDomains = cfg.ForceVPN.ResolveTargetDomains()
					for _, svc := range cfg.ForceVPN.Services {
						if svc == "playstation" || svc == "all" {
							hasPlayStationInFV = true
							break
						}
					}
				}
				wantDirectDL := cfg.SplitTunnel != nil && cfg.SplitTunnel.UseRuDirect != nil && *cfg.SplitTunnel.UseRuDirect &&
					((psnCfg != nil && !psnCfg.IncludeDownloads && len(psnCfg.Excludes()) > 0) || hasPlayStationInFV)

				// Убираем все устаревшие разрозненные drop-in файлы (теперь используется единый sirin-smartdns.conf)
				removeDnsmasqDropIn(psnProxyDnsmasqFilename)
				removeDnsmasqDropIn(directWANDnsmasqFilename)
				removeDnsmasqDropIn(dnsFilterDnsmasqFilename)
				removeDnsmasqDropIn(splitDomainDnsmasqFile)
				removeDnsmasqDropIn(dohCanaryDnsmasqFilename)
				removeDnsmasqDropIn(antiDPIDnsmasqFilename)
				removeDnsmasqDropIn(forceVPNDnsmasqFilename)
				removeDnsmasqDropIn(smartDNSDnsmasqFilename)

				smartCfg := SmartDNSConfig{
					Port:        DefaultSmartDNSPort,
					BlockDoH:    cfg.GetOpSecOptions().BlockDoH,
					ForceVPNDNS: cfg.GetForceVPNOptions().DNSServer,
				}
				if cfg.IsDNSFilterEnabled() {
					smartCfg.BlockDomains = cfg.DNSFilter.ResolveBlockedDomains()
				}
				if psnCfg != nil {
					psnProxyServer = NewPSNProxyServer(*psnCfg, currentDirectMatcher)
					if err := psnProxyServer.Start(ctx); err != nil {
						log.Printf("[psnproxy] Внимание: не удалось запустить PSN-прокси: %v", err)
						psnProxyServer = nil
					} else {
						smartCfg.PSNProxyDomains = psnCfg.TargetDomains()
						go psnProxyServer.SelfCheck(ctx)
					}
				}
				if wantDirectDL {
					if psnCfg != nil && len(psnCfg.Excludes()) > 0 {
						smartCfg.DirectWANDomains = psnCfg.Excludes()
					} else {
						smartCfg.DirectWANDomains = append([]string(nil), PSNProxyDefaultExcludes...)
					}
				} else if psnCfg == nil && !hasPlayStationInFV && cfg.SplitTunnel != nil && cfg.SplitTunnel.UseRuDirect != nil && *cfg.SplitTunnel.UseRuDirect {
					// По умолчанию весь PSN идёт единым прямым маршрутом через WAN (без прописывания MAC консолей),
					// а зарубежный STUN (UDP 3478-3480) автоматически уходит через VPN для Тип NAT 2.
					smartCfg.DirectWANDomains = append([]string(nil), PlayStationDirectWANDomains...)
				}
				smartCfg.DirectWANDomains = mergeDirectWANDomains(smartCfg.DirectWANDomains, AIUnlockerDirectWANDomains)
				if cfg.GetSplitDomainOptions().Enabled && cfg.SplitTunnel != nil {
					smartCfg.SplitDomains = cfg.SplitTunnel.Domains
					smartCfg.SplitMode = cfg.SplitTunnel.Mode
				}
				fvSet := make(map[string]bool, len(fvDomains))
				for _, d := range fvDomains {
					fvSet[d] = true
				}
				if cfg.IsAntiDPIEnabled() {
					adCfg := cfg.GetAntiDPIConfig()
					antiDPIServer = NewAntiDPIServer(adCfg)
					if err := antiDPIServer.Start(ctx); err != nil {
						log.Printf("[antidpi] Внимание: не удалось запустить Anti-DPI сервер: %v", err)
						antiDPIServer = nil
					} else {
						for _, d := range adCfg.GetTargetDomains() {
							if fvSet[d] || (psnCfg != nil && psnCfg.IsPSNHost(d)) {
								continue
							}
							smartCfg.AntiDPIDomains = append(smartCfg.AntiDPIDomains, d)
						}
					}
				}
				if cfg.IsForceVPNEnabled() {
					if psnProxyServer != nil && psnCfg != nil {
						fvDomains = psnCfg.FilterOutPSNDomains(fvDomains)
					}
					smartCfg.ForceVPNDomains = fvDomains
				}

				smartDNSServer = NewSmartDNSServer(smartCfg)
				if err := smartDNSServer.Start(ctx); err != nil {
					log.Printf("[smartdns] Внимание: не удалось запустить SmartDNS: %v", err)
					smartDNSServer = nil
				} else if content := smartDNSServer.BuildDnsmasqConfig(); content != "" {
					_ = writeDnsmasqDropIn(smartDNSDnsmasqFilename, content)
					needDnsmasqRestart = true
				}
				if needDnsmasqRestart {
					restartDnsmasq()
				}
				curPSNProxy := psnProxyServer
				curSmartDNS := smartDNSServer
				extMu.Unlock()

				if curPSNProxy != nil {
					go curPSNProxy.Warm(ctx)
				}
				if curSmartDNS != nil {
					go curSmartDNS.StartDirectWANWarmLoop(ctx, AIUnlockerWarmHosts())
				}
				// Подтверждаем успешное OTA-обновление (снимаем 90s watchdog отката)
				ConfirmPendingUpdate()
				writeRuntimeState(watchdog.BuildRuntimeSnapshot("connected"))
			case "log":
				// Логи выводятся в реальном времени через desktopCfg.LogFunc
			case "stopping":
				log.Printf("[engine] Остановка: %s", ev.Reason)
			case "stopped":
				if superseded != nil && superseded.Load() {
					// Штатное завершение вытесненной сессии при Hot-Swap — тихо выходим без сноса DNS/маршрутов.
					return
				}
				tunnelReady.Store(false)
				log.Printf("[engine] Завершено: %s", ev.Reason)
				if !reachedReady {
					clearEscalatedParams()
				}
				lowReason := strings.ToLower(ev.Reason)
				if !usedStream.Load() && (strings.Contains(lowReason, "канал молчит") || strings.Contains(lowReason, "silence")) {
					markUDPDemoted(ev.Reason)
				}
				stopDnsExtensions()
				routeMu.Lock()
				cleanupRouting(cfg, tun, curHosts, curWan)
				routeMu.Unlock()
				doneOnce.Do(func() { close(doneCh) })
				return
			}
		}
		if (superseded == nil || !superseded.Load()) && !reachedReady {
			clearEscalatedParams()
		}
	}
	go startEventLoop(handle, events, serverHosts, activeSuperseded, nil)

	go RunAutoUpdateLoop(ctx, cfg, *configPath)
	go watchdog.Run(ctx)
	if cfg.IsAntiDPIEnabled() {
		go RunZapretAutoTuneLoop(ctx, cfg.GetAntiDPIConfig().SplitPos)
	}
	webUI := NewWebUIServer(*configPath, DefaultWebUIPort, func() *SmartDNSServer {
		extMu.Lock()
		defer extMu.Unlock()
		return smartDNSServer
	})
	webUI.onReload = func() {
		select {
		case hupCh <- syscall.SIGHUP:
		default:
		}
	}
	if err := webUI.Start(ctx); err != nil {
		log.Printf("[webui] Внимание: не удалось запустить встроенный Web UI (:%d): %v", DefaultWebUIPort, err)
	}
	// Если работает отдельный Out-of-Band сервис /etc/init.d/sirin-assist, не дублируем поллинг внутри VPN-демона.
	// Встроенный цикл запускается только как страховка на старых/нестандартных установках без sirin-assist.
	if !isAssistDaemonRunning() {
		go RunRemoteAssistLoop(ctx, cfg, *configPath, &tunnelReady)
	} else {
		log.Printf("[assist] Обнаружен независимый сервис sirin-assist — встроенный цикл отключён (Out-of-Band активен)")
	}

	select {
	case sig := <-sigCh:
		tunnelReady.Store(false)
		log.Printf("Получен сигнал %s, завершение работы...", sig)
		stopDnsExtensions()
		sessMu.Lock()
		curH := activeHandle
		curF := activeFlow
		curHosts := activeServerHosts
		sessMu.Unlock()
		routeMu.Lock()
		cleanupRouting(cfg, tun, curHosts, curWan)
		cleanupKillSwitch()
		routeMu.Unlock()
		if curF != nil {
			curF.Detach()
		}
		if curH != nil {
			curH.Stop()
		}
		cancel()
		hotTun.Close()
		tun.Close()
	case <-doneCh:
		log.Println("Сессия туннеля завершена.")
	}
}
