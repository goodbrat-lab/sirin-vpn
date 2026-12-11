package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"sirin/engine/desktop"
)

var Version = "2.3.4"

func main() {
	configPath := flag.String("config", "/etc/sirin/client.toml", "путь к конфигурационному файлу TOML")
	showVersion := flag.Bool("version", false, "показать версию и выйти")
	checkConfig := flag.Bool("check-config", false, "проверить корректность конфигурационного файла и выйти")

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

	log.Printf("Запуск Sirin VPN Client v%s...", Version)

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("Ошибка загрузки конфигурации %s: %v", *configPath, err)
	}

	if cfg.Password == "" {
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

	// 3. Подготовка контекста и сетевого протектора
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	protector := newProtector(wan.iface, wan.gw)

	// 4. Перехват системных сигналов для корректного отключения и hotplug-восстановления маршрутов (SIGHUP)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)

	var routeMu sync.Mutex
	var handleMu sync.Mutex
	var curHandle *desktop.Handle
	var serverHosts []string
	var tunnelReady atomic.Bool
	var dnsExtensionsStarted atomic.Bool
	curWan := wan

	runReconcile := func() {
		if !tunnelReady.Load() {
			return
		}
		handleMu.Lock()
		h := curHandle
		hosts := serverHosts
		handleMu.Unlock()
		if h == nil {
			return
		}
		routeMu.Lock()
		defer routeMu.Unlock()
		if !tunnelReady.Load() {
			return
		}
		nextWan, changed, rerr := reconcileRouting(cfg, tun, h.Info(), hosts, curWan)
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
				log.Printf("[net] Получен сигнал SIGHUP (hotplug/reconcile) — проверка таблиц PBR и WAN...")
				runReconcile()
			case <-ticker.C:
				runReconcile()
			}
		}
	}()

	doneCh := make(chan struct{})
	var extMu sync.Mutex
	var antiDPIServer *AntiDPIServer
	var antiDPIDNS *AntiDPIDNSServer
	var psnProxyServer *PSNProxyServer
	var directWANDNS *DirectWANDNSServer
	var splitDomainDNS *SplitDomainDNSServer
	var forceVPNActive bool
	var directWANActive bool
	var dohCanaryActive bool

	stopDnsExtensions := func() {
		extMu.Lock()
		defer extMu.Unlock()
		changed := false
		if antiDPIDNS != nil {
			antiDPIDNS.Stop()
			antiDPIDNS = nil
		}
		if directWANDNS != nil {
			directWANDNS.Stop()
			directWANDNS = nil
		}
		if directWANActive {
			removeDnsmasqDropIn(directWANDnsmasqFilename)
			directWANActive = false
			changed = true
		}
		if splitDomainDNS != nil {
			removeDnsmasqDropIn(splitDomainDnsmasqFile)
			splitDomainDNS.Stop()
			splitDomainDNS = nil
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
		if forceVPNActive {
			removeDnsmasqDropIn(forceVPNDnsmasqFilename)
			forceVPNActive = false
			changed = true
		}
		if dohCanaryActive {
			removeDnsmasqDropIn(dohCanaryDnsmasqFilename)
			dohCanaryActive = false
			changed = true
		}
		if cfg.IsDNSFilterEnabled() {
			removeDnsmasqDropIn(dnsFilterDnsmasqFilename)
			changed = true
		}
		if changed {
			restartDnsmasq()
		}
	}

	go func() {
		defer close(doneCh)
		backoff := 2 * time.Second
		const maxBackoff = 15 * time.Second

		for {
			if ctx.Err() != nil {
				return
			}

			// Обновляем WAN перед каждой попыткой (актуально после старта роутера или смены PPPoE/DHCP)
			routeMu.Lock()
			curWan = resolveEffectiveWan(cfg)
			protector.UpdateWAN(curWan.iface, curWan.gw)
			routeMu.Unlock()

			ladder, gateway, hosts, lerr := buildLadder(cfg)
			if lerr != nil {
				log.Printf("[ladder] Ошибка сборки лестницы: %v (повтор через %s)", lerr, backoff)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < maxBackoff {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
				continue
			}
			// На роутере прямой обход DPI уже выполняется через нативный kernel-socket прокси (antidpi.go) и nftables.
			ladder.SetLazyZapret(false)
			handleMu.Lock()
			serverHosts = hosts
			handleMu.Unlock()
			log.Printf("[ladder] Подключение к шлюзу: %s (хостов для исключения: %d)", gateway, len(hosts))
			checkTproxyConflict(hosts)

			desktopCfg := desktop.Config{
				Gateway:   gateway,
				Password:  cfg.Password,
				DeviceID:  cfg.DeviceID,
				Ladder:    ladder,
				Protector: protector,
				TunnelDNS: desktop.DefaultTunnelDNS,
				ClampMSS:  true,
				LogFunc: func(line string) {
					log.Printf("[engine] %s", line)
				},
			}

			handle, events, serr := desktop.Start(ctx, desktopCfg, tun)
			if serr != nil {
				log.Printf("[engine] Ошибка запуска сессии: %v (повтор через %s)", serr, backoff)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < maxBackoff {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
				continue
			}

			handleMu.Lock()
			curHandle = handle
			handleMu.Unlock()

			for ev := range events {
				switch ev.Kind {
				case "ready":
					backoff = 2 * time.Second
					log.Printf("[engine] Туннель готов: %s", ev.Reason)
					routeMu.Lock()
					curWan = resolveEffectiveWan(cfg)
					protector.UpdateWAN(curWan.iface, curWan.gw)
					if err := setupRouting(cfg, tun, handle.Info(), hosts, curWan); err != nil {
						log.Printf("[route] Ошибка настройки маршрутов: %v", err)
					}
					tunnelReady.Store(true)
					routeMu.Unlock()

					// При переподключении туннеля НЕ перезапускаем dnsmasq и DNS-расширения повторно,
					// чтобы не прерывать разрешение имён в домашней сети.
					if dnsExtensionsStarted.CompareAndSwap(false, true) {
						extMu.Lock()
						needDnsmasqRestart := false
						var warmDomains []string
						var warmADDomains []string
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
						removeDnsmasqDropIn(psnProxyDnsmasqFilename)
						removeDnsmasqDropIn(directWANDnsmasqFilename)
						removeDnsmasqDropIn(dnsFilterDnsmasqFilename)
						removeDnsmasqDropIn(splitDomainDnsmasqFile)
						removeDnsmasqDropIn(dohCanaryDnsmasqFilename)
						removeDnsmasqDropIn(antiDPIDnsmasqFilename)
						removeDnsmasqDropIn(forceVPNDnsmasqFilename)
						needDnsmasqRestart = true

						if wantDirectDL {
							directWANDNS = NewDirectWANDNSServer(DefaultDirectWANDNSPort)
							if err := directWANDNS.Start(ctx); err != nil {
								log.Printf("[directwan] Внимание: не удалось запустить DNS-форвардер загрузок: %v", err)
								directWANDNS = nil
							} else if hasPlayStationInFV && psnCfg == nil {
								_ = WriteDnsmasqDirectWANDL()
								directWANActive = true
							}
						}
						if cfg.GetOpSecOptions().BlockDoH {
							_ = writeDnsmasqDropIn(dohCanaryDnsmasqFilename, BuildDnsmasqDoHCanaryContent())
							dohCanaryActive = true
							log.Printf("[opsec] Активировано подавление браузерного DoH (use-application-dns.net -> NXDOMAIN + reject DoH :443)")
						}
						if cfg.GetSplitDomainOptions().Enabled && cfg.SplitTunnel != nil {
							splitDomainDNS = NewSplitDomainDNSServer(DefaultSplitDomainDNSPort, cfg.SplitTunnel.Mode, cfg.SplitTunnel.Domains)
							if err := splitDomainDNS.Start(ctx); err != nil {
								log.Printf("[splitdns] Внимание: не удалось запустить Split DNS: %v", err)
								splitDomainDNS = nil
							} else if content := BuildDnsmasqSplitDomainsContent(cfg.SplitTunnel.Domains, DefaultSplitDomainDNSPort); content != "" {
								_ = writeDnsmasqDropIn(splitDomainDnsmasqFile, content)
								needDnsmasqRestart = true
							}
						}
						if cfg.IsDNSFilterEnabled() {
							_ = writeDnsmasqDropIn(dnsFilterDnsmasqFilename, BuildDnsmasqBlocklistContent(cfg.DNSFilter))
							log.Printf("[dnsfilter] Активирован DNS-фильтр (заблокировано доменов: %d)", len(cfg.DNSFilter.ResolveBlockedDomains()))
						}
						if psnCfg != nil {
							psnProxyServer = NewPSNProxyServer(*psnCfg, currentDirectMatcher)
							if err := psnProxyServer.Start(ctx); err != nil {
								log.Printf("[psnproxy] Внимание: не удалось запустить PSN-прокси: %v", err)
								psnProxyServer = nil
							} else {
								_ = writeDnsmasqDropIn(psnProxyDnsmasqFilename, BuildDnsmasqPSNProxyContent(psnCfg))
								needDnsmasqRestart = true
								go psnProxyServer.SelfCheck(ctx)
							}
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
								rawAD := adCfg.GetTargetDomains()
								var adDomains []string
								for _, d := range rawAD {
									if fvSet[d] || (psnCfg != nil && psnCfg.IsPSNHost(d)) {
										continue
									}
									adDomains = append(adDomains, d)
								}
								if len(adDomains) > 0 {
									antiDPIDNS = NewAntiDPIDNSServer(DefaultAntiDPIDNSPort)
									if err := antiDPIDNS.Start(ctx); err != nil {
										log.Printf("[antidpi] Внимание: не удалось запустить DNS-форвардер Anti-DPI: %v", err)
										antiDPIDNS = nil
									} else {
										_ = WriteDnsmasqAntiDPI(adDomains)
										warmADDomains = append(warmADDomains, adDomains...)
										needDnsmasqRestart = true
									}
								}
							}
						}
						if cfg.IsForceVPNEnabled() {
							fvOpts := cfg.GetForceVPNOptions()
							if psnProxyServer != nil && psnCfg != nil {
								fvDomains = psnCfg.FilterOutPSNDomains(fvDomains)
							}
							if len(fvDomains) > 0 {
								_ = SetupDnsmasqForceVPN(fvDomains, fvOpts.DNSServer, false)
								warmDomains = append(warmDomains, fvDomains...)
								forceVPNActive = true
								needDnsmasqRestart = true
							}
							log.Printf("[forcevpn] Активирован принудительный VPN (доменов: %d, статических CIDR: %d, DNS: %s)",
								len(fvDomains), len(fvOpts.StaticCIDRs), fvOpts.DNSServer)
						}
						if needDnsmasqRestart {
							restartDnsmasq()
						}
						curDirectWANDNS := directWANDNS
						curSplitDomainDNS := splitDomainDNS
						curPSNProxy := psnProxyServer
						curAntiDPIDNS := antiDPIDNS
						extMu.Unlock()

						if len(warmDomains) > 0 {
							go warmForceVPNDomains(ctx, warmDomains)
						}
						if curAntiDPIDNS != nil && len(warmADDomains) > 0 {
							go curAntiDPIDNS.Warm(ctx, warmADDomains)
						}
						if curPSNProxy != nil {
							go curPSNProxy.Warm(ctx)
						}
						if curDirectWANDNS != nil {
							go curDirectWANDNS.Warm(ctx)
						}
						if curSplitDomainDNS != nil {
							go curSplitDomainDNS.Warm(ctx)
						}
					}
					// Подтверждаем успешное OTA-обновление (снимаем 90s watchdog отката)
					ConfirmPendingUpdate()
				case "log":
					// Логи выводятся в реальном времени через desktopCfg.LogFunc
				case "stopping":
					log.Printf("[engine] Остановка: %s", ev.Reason)
				case "stopped":
					tunnelReady.Store(false)
					log.Printf("[engine] Сессия завершена: %s", ev.Reason)
				}
			}

			handle.Stop()
			handleMu.Lock()
			if curHandle == handle {
				curHandle = nil
			}
			handleMu.Unlock()

			if ctx.Err() != nil {
				return
			}
			log.Printf("[engine] Переподключение туннеля через %s (dnsmasq и PBR сохраняются)...", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
		}
	}()

	go RunAutoUpdateLoop(ctx, cfg, *configPath)

	select {
	case sig := <-sigCh:
		tunnelReady.Store(false)
		log.Printf("Получен сигнал %s, завершение работы...", sig)
		cancel()
		handleMu.Lock()
		h := curHandle
		hosts := serverHosts
		handleMu.Unlock()
		if h != nil {
			h.Stop()
		}
		stopDnsExtensions()
		routeMu.Lock()
		cleanupRouting(cfg, tun, hosts, curWan)
		cleanupKillSwitch()
		routeMu.Unlock()
		tun.Close()
	case <-doneCh:
		log.Println("Сессия туннеля завершена.")
	}
}
