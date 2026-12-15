# Changelog

## [v2.3.10 / router-v2.3.10 / desktop-v2.3.10] - 2026-12-15

### Added & Improved
- **VLESS Reality (`core/engine/vless/reality.go`)**: sticky-кэш последнего рабочего SNI с перемешиванием (shuffle) остальных доменов пула и ротацией `uTLS` fingerprint (`chrome`, `firefox`, `edge`, `safari`, `random`).
- **VLESS XHTTP (`core/engine/vless/xhttp.go`)**: динамический рандомизированный `x_padding` вместо статической сигнатуры и опциональный режим `packet-up` для CDN/TurboFlare (`MaxConcurrency`, `MaxEachPostBytes`, `MinPostsIntervalMs`).
- **Анти-таймауты CDN, DNS-гонка и GeoGuard (`core/engine/tun_zapret.go`)**: быстрый SYN-таймаут `2.0s` против «чёрных дыр» CDN (Fastly/`pypi.org`), синхронное ожидание подъёма VPN до `3s` при DNS-запросах для `GeoBlockedDomains` и узкий фильтр `geoguard` (`NXDOMAIN` при активном VPN без затрагивания `googleapis.com` и `msftconnecttest.com`).
- **YouTube Ad-Free (`apps/router/psnproxy.go`)**: добавлен пресет `"youtube"` в `ServiceProxy` (`youtube.com`, `googlevideo.com`, `ytimg.com`, `youtu.be`, `ggpht.com`, `youtubei.googleapis.com` без широкого `googleapis.com`) с безопасным `fallback = "vpn"`.

## [v2.3.2 / android-v2.3.2] - 2026-12-04

### Fixed
- **Мобильное приложение Android и обход белых списков (`apps/android`, `server`)**:
  - `server/internal/api`: `/v1/params` теперь возвращает `relay.enabled = true`, чтобы мобильные клиенты сохраняли резервную ступень обхода белых списков (`R_WHITELIST`: VK Calls / DION) при отказе прямых/VLESS ступеней.
  - `SirinVpnService.kt`: при наличии пользовательских ссылок VK/DION ступень `R_WHITELIST` добавляется в лестницу независимо от `Params.relayEnabled()`; при отказе резолва `EDGE_HOST` используется реальный адрес из `EdgeCache` / `Params.nodes()` (исключая плейсхолдер `198.51.100.*`); фильтруются VLESS/XHTTP записи без `pbk`.
  - `Params.kt`: `DEFAULT_NODES` переведён на `Config.EDGE_HOST:56005` при сборке из шаблона без зашитого IP.

## [v2.3.1 / router-v2.3.1 / desktop-v2.3.1 / android-v2.3.1] - 2026-12-02

### Added & Fixed
- **Zapret 2026 (`core/engine/zapret`, `core/engine/tun_zapret.go`)**:
  - Многоступенчатая ядерная инъекция фейковых TCP-пакетов с `TCP MD5 Signature` (RFC 2385, Option 19) + `badseq` (`seq - 10000`) + `badsum` (`TTL=4` / `TTL=6`).
  - Ненулевые QUIC v1 Initial пакеты-приманки (`buildFakeQUICInitialPacket`), `SendUDPWithFakeBurstRepeats` (`repeats=6` для голосовых портов Discord/WebRTC `19294–19344`, `50000–50100`) и восстановление нативного TTL ОС (`defaultNativeTTL()`).
  - Детекция HTTP 302/307 редиректов на страницы блокировки ТСПУ и расширение каскада `CandidateStrategies` до 3 стратегий.
- **Race Fix & CI/Release**:
  - Устранена гонка данных `session.cancel` между `climb()` и `stop()` (`core/engine/session.go`), выявленная `go test -race ./desktop`.
  - Исправлены workflow сборки релизов: `build-apk.yml` (fallback на `Config.kt.template` при отсутствии `SIRIN_CONFIG_KT`) и `build-desktop.yml` (подпись `checksums.txt` через `shell: bash` + `printf '%s'`).

## [v2.3.0 / router-v2.3.0 / desktop-v2.3.0 / android-v2.3.0] - 2026-12-01

### Security & Stability (Cross-Platform Audit Fix)
- **`core/engine` & `server`**:
  - Исправлен счётчик nonce `nknoise.CipherState`, добавлено 128-пакетное скользящее окно anti-replay и Forward Secrecy rekey после завершения сеанса.
  - Включена Ed25519-верификация leaf-сертификата Reality (`vless/reality.go`), исправлены гонки и закрытие `XHTTPConn`, исправлен пустой check в `PinMatches`.
  - В `sirind` добавлена валидация исходного TUN IP пакета от спуфинга, а `sirinbot` диагностика использует Bearer `AdminToken` при проверке `/v1/admin/health`.
- **OpenWrt Router (`apps/router` & `luci-app-sirin`)**:
  - Устранён дедлок `AntiDPIServer.Stop()`, добавлен `AntiDPIDNSServer` (`127.0.0.1:56256`) + `Warm`, ограничена параллельность `SplitDomainDNSServer`/`DirectWANDNSServer`, убран безусловный слив `dl.playstation.net`.
  - Исправлен порядок приоритетов `nftables` (`prerouting -90`, `forward` rule order), добавлен персистентный `sirin_killswitch` (IPv4+IPv6) и `sirin_opsec` для IPv6 DNS/DoT.
  - В `rpcd/sirin` и LuCI UI убраны XSS-векторы (замена `innerHTML` на DOM-операции), инъекции `awk -v` (`ENVIRON`), прямой ACL доступ к `client.toml`, введён атомарный `set_all_config`, строгий fail-closed SHA-256 при обновлении и корректная архитектура `.ipk`.
- **Windows Desktop (`apps/desktop`)**:
  - Принудительная проверка SHA-256 (+ опциональная GPG-верификация) для обновлений, встроенный `sirin_pubkey.asc`, Ed25519-подпись Dead Drop, удаление захардкоженных ключей/путей, очистка `?key=` из логов, IPv6 blackhole + `metric=1` DNS-lock, системный трей Wails v3.
  - Обновлён интерфейс: кнопка «Очистить ключ», отмена подключения во время `connecting`, Cyber-Neon status pill, переключатели Автоподключения / Kill Switch / Whitelist Fallback / Dead Drop и встроенная панель журнала.
- **Android (`apps/android`)**:
  - Убран обход ввода ключа через `Config.PASSWORD` в release-сборках; убраны захардкоженные IP-адреса серверов и пути из `Params.DEFAULT_NODES` и `Config.kt.template`.
  - Строго fail-closed GPG + SHA-256 + APK-подпись в `UpdateChecker`, добавлена отмена скачивания APK; полная изоляция самообновления и `@sirin_crp_bot` в `direct`-флейвор (удалено из `play`).
  - Закрыто окно утечки Kill Switch на `ACTION_RECONNECT`, исправлен `startForegroundService` в `SirinTileService`, усилена защита `TrustedWifi`, исправлен 2x счётчик скорости (`getUidRxBytes`/`getUidTxBytes`), TalkBack-описания и `BackHandler`.
- **CI/CD & Ops (`scripts/`, `.github/workflows/`)**:
  - Синхронизация версий всех платформ (`VERSION = 2.3.0` + `scripts/check-versions.sh`), fail-fast проверка секретов и SHA-256 `wintun.dll`, `set -euo pipefail`, удаление `""` shortIds и `-k` в мониторинге, усиление `.githooks/pre-commit`.

## [v2.2.1 / router-v2.2.1 / desktop-v2.2.1] - 2026-12-01

### Added
- **Защита от 16KB TCP Freeze (DPI Stall) и усиление Anti-Leak / `JA4T` (`core/engine`, `apps/router`)**:
  - **Детектор пост-хендшейк зависания (`tun_stream_monitor.go`, `tun_zapret.go`)**: при прохождении TLS-хендшейка и получении `1–64 КБ` с последующим падением скорости до `0 B/s` на 3 секунды при активном ожидании ответа от сервера соединение эскалируется в VPN.
  - **Роутер Anti-DPI (`apps/router/antidpi.go`)**: `pipeConnWithStallDetect` с 3-секундным таймаутом на пост-хендшейк зависание — при срабатывании помечает домен/IP (`recordFailure`, `promoteIPToVPN`) и сбрасывает клиентский сокет (`SetLinger(0)` RST) для мгновенного переподключения через VPN.
  - **Расширенный `JA4T` и STUN-маршрутизация (`tun_zapret.go`)**: `buildActiveSynTCPOptions` формирует 24-байтные TCP SYN-опции с `TCP Timestamps` (`MSS=1200`, `SACK Permitted`, `Timestamps`, `NOP`, `WScale=0`); WebRTC STUN (`isSTUNBindingRequest`) направляется в VPN также во время `escalating`.
- **Опциональное разделение входного и выходного IP на VPS-шлюзе (`scripts/deploy-gateway.sh`, `server/configs/xray/config.json.example`)**:
  - Добавлен флаг `--exit-ip <ipv4>`: генерирует `/opt/sirin/scripts/set-exit-ip.sh` и юнит `sirin-exit-ip.service` (SNAT для `10.77.77.0/24` поверх Docker `MASQUERADE` со сбросом `conntrack`), а также настраивает `"sendThrough"` в `freedom` outbound Xray.

## [v2.2.0 / router-v2.2.0 / desktop-v2.2.0] - 2026-11-24

### Added
- **Анти-утечки и выравнивание сетевых отпечатков (`core/engine`)**:
  - Защита от утечки реального IP через WebRTC STUN (`tun_zapret.go`): при активном VPN-туннеле STUN-запросы RFC 5389/3489 автоматически маршрутизируются через L3 VPN (не затрагивая Discord IP Discovery и прямой обход при спящем VPS).
  - Согласованный Geo-DNS (`handleOutboundDNS`): для `GeoBlockedDomains` и `ForceVPNDomains` туннель пробуждается до DNS-запроса, исключая гео-рассинхрон CDN.
  - Легитимный `JA4T`/TCP-отпечаток при фоллбэке `dialUpstreamTCP`: добавлены стандартные TCP SYN-опции (`MSS=1200, NOP, WScale=0, NOP, NOP, SACK Permitted`) и нативный `TTL` ОС (`128` на Windows, `64` на Linux/Android).
  - Платформо-согласованные заголовки `User-Agent` / `Sec-CH-UA-Platform` / `Sec-CH-UA-Mobile` в `XHTTP` (`vless/xhttp.go`).
- **Персистентность маршрутов после сна и смены сети без разрыва связи**:
  - **Windows Desktop (`apps/desktop`)**: фоновый сторож `watchNetworkAndSleep` и идемпотентный `route.Reconcile()` восстанавливают сброшенные после сна/гибернации маршруты Wintun и `RuDirect` и атомарно обновляют физический интерфейс в `WindowsProtector`.
  - **OpenWrt Router (`apps/router`)**: атомарный `reconcileRouting` по `SIGHUP`, RPC `reconcile`, hotplug-хуку `/etc/hotplug.d/iface/99-sirin` и 15-секундному сторожу; добавлены `100.64.0.0/10` (Tailscale/CGNAT) и `169.254.0.0/16` в `@local_cidrs`.
- **Динамический доменный Split Tunneling и расширенные OpSec-опции роутера (`apps/router`)**:
  - Встроенный Split DNS-форвардер `SplitDomainDNSServer` (`127.0.0.1:56255`) и динамический сет `@split_domain_cidrs` (`timeout 1h`), работающий даже без `dnsmasq-full`.
  - Опциональные параметры `block_doh` (`use-application-dns.net` NXDOMAIN + reject публичных DoH `:443`), `stun_via_vpn` и `ttl_mode = "preserve"` (сохранение нативного TTL клиентов LAN при активном MSS clamping).

## [router-v1.8.0] - 2026-11-15

### Added
- **Полный редизайн веб-интерфейса для роутеров OpenWrt (`luci-app-sirin` v1.8.0)**:
  - **Навигация по 4 вкладкам вместо бесконечной прокрутки**:
    1. **«🏠 1. Главная и Сценарии»** — ввод ключа UUID и выбор одного из **4 готовых сценариев работы в 1 клик** (*«🌟 Умный режим (Рекомендуется)»*, *«🎮 Игры и Стриминг без задержек»*, *«🔒 Максимальная приватность»*, *«🚨 Экстренная связь (Белые списки)»*).
    2. **«🌍 2. Сайты и Приложения»** — понятное управление ускорением без VPN (**Zapret 2**: YouTube, Instagram/Meta/X, Discord), автоматическим обходом гео-блокировок (**Авто-VPN**: ChatGPT/OpenAI, Claude, Gemini, Grok, Spotify, Autodesk/Adobe/JetBrains), прямым доступом к банкам РФ и двумя простыми колонками **«Всегда открывать ЧЕРЕЗ VPN»** / **«Всегда открывать НАПРЯМУЮ»**.
    3. **«🛡️ 3. Связь и Защита»** — три понятных переключателя защиты (Kill Switch, скрытие роутера и защита DNS по методике Vektor T13, автопереход на резервный канал через звонки ВКонтакте / DION).
    4. **«📊 4. Проверка и Журнал»** — наглядный **«Светофор направлений»** (одновременная проверка прямого маршрута по РФ, активности Zapret 2 и доступности зарубежного VPN), кнопка **«📋 Скопировать отчёт для техподдержки»** (с автоматическим скрытием секретного ключа) и встроенный просмотр `logread`.
  - **Переключатель «👤 Простой режим / 🛠 Экспертный режим»**: скрывает сложные сетевые параметры (`MTU`, `CIDR`, `Split Ports`, `TTL`, `QUIC Reject`, `Split Pos`, `Dead Drop URLs`, `TURN`) от обычных пользователей и мгновенно открывает их для продвинутых администраторов.
  - **Единая панель «💾 Сохранить и применить настройки»**: заменяет 4 разрозненные кнопки сохранения — одним нажатием проверяет и записывает все секции `/etc/sirin/client.toml` и автоматически перезапускает службу.
  - **Расширение RPC-методов в `/usr/libexec/rpcd/sirin`**: добавлены `get_force_vpn_config` и `set_force_vpn_config`, а также расширен ответ `test_connection` для светофора диагностики.

## [v1.7.0 / router-v1.7.0 / desktop-v1.7.0 / android-v1.7.0] - 2026-11-15

### Added
- **Гибридный движок Zapret 2 + Спящий по требованию VPS VPN-туннель (Zero-Idle-Traffic Architecture)**:
  - **Нативный кроссплатформенный пакет `core/engine/zapret` (Android, Windows Desktop, OpenWrt Router)**:
    - Реализована многоступенчатая адаптивная десинхронизация ТСПУ РКН в стиле `zapret2 / nfqws2` (`zapret-auto`) с автообучением и кешированием рабочей фазы для каждого домена на 6 часов (`WinnerStrategyTTL`):
      1. `StrategyTLSRecSplit` (`tlsrec_sni_split`) — разрезание TLS Record `ClientHello` на две легитимные записи точно посередине имени домена `SNI`.
      2. `StrategyOOBSplit` (`oob_tlsrec_split`) — инъекция TCP Urgent (`MSG_OOB`) байта между фрагментированными TLS-записями (ТСПУ включает его в буфер реассемблирования и теряет сигнатуру `SNI`, а целевой веб-сервер отбрасывает внеполосный байт по стандарту TCP).
      3. `StrategyFakeLowTTLSplit` (`fake_lowttl_multisplit`) — отправка фейкового пакета `ClientHello` (`www.microsoft.com`) с заведомо битой контрольной суммой TCP (`0xDEAD`) и малым `TTL=4` через `AF_INET, SOCK_RAW, IPPROTO_RAW` (пакет доходит до ТСПУ провайдера, отравляет его конечный автомат и умирает по TTL до целевого сервера) + 3-частная нарезка реального `ClientHello` с `MSG_OOB`.
      4. `StrategyMultiSplit` (`tlsrec_multisplit`) — 3-частная нарезка `ClientHello` на отдельные TLS-записи.
    - Десинхронизация HTTP (`:80`) за счёт перемешивания регистра заголовка `hOsT:` и разбиения имени хоста на два TCP-сегмента.
    - Обход блокировок UDP/QUIC и голосовых каналов Discord (`SendUDPWithFakeBurst` — отправка серии фейковых UDP-пакетов с `IP_TTL=3` перед реальным датаграммом).
  - **Перехватчик `tunZapretInterceptor` в ядре `core/engine` (`tun_zapret.go`)**:
    - Встроенный пользовательский стек TCP/UDP поверх TUN-интерфейса для прямого обхода блокировок на Android и Windows Desktop без прогона гигабайтов видеопотока YouTube/Instagram/Discord через зарубежный VPS.
    - Автоматическое распознавание гео-заблокированных сервисов (`IsGeoBlockedSNI` — ChatGPT/OpenAI, Claude/Anthropic, Gemini, Grok, Copilot, Spotify, Autodesk, Canva, Notion, JetBrains) и мгновенное направление их в защищённый VPN-туннель с зарубежным IP (исключает ошибку `HTTP 403 Region Not Supported` при прямом российском IP).
  - **Спящий (Lazy On-Demand) VPS VPN-туннель (`session.go`, `engine.go`, `candidate.go`)**:
    - При старте клиент мгновенно переходит в режим `zapret2-direct` (`Z2`), не открывая постоянную сессию к VPS (`0 Байт` трафика на VPS в покое и при просмотре YouTube/Instagram/Discord/Рунета — полная защита VPS от обнаружения и блокировки со стороны ТСПУ РКН).
    - При обнаружении недоступного напрямую ресурса (отказ всех 4 стратегий Zapret 2 или запрос к гео-заблокированному ИИ-сервису) клиент автоматически и бесшовно за миллисекунды поднимает зашифрованный туннель (`VLESS Reality` / `XHTTP` / `Noise UDP` / `VK Calls TURN`) со встроенным stateless 1:1 NAT (`10.77.77.2 <-> upstreamTunIP`).
    - Автоматическая парковка (перевод обратно в спящий режим) VPS-туннеля после 10 минут отсутствия трафика (`upstreamIdleTimeout = 10m`).
- **OpenWrt Router (`apps/router` & `luci-app-sirin`)**:
  - Прозрачный прокси `antidpi.go` переведён на многоступенчатый движок `zapret.GlobalEngine.DialAndDesync`.
  - Добавлена встроенная категория доменов **Instagram / Meta / X (Twitter)** (`instagram = true` по умолчанию в `[antidpi]`) как в демоне, так и в веб-интерфейсе LuCI.
- **Документация и визуальные материалы**:
  - Полностью обновлены логотип (Cyber-Neon Sirin), скриншоты всех платформ (Android, Windows Desktop, OpenWrt LuCI `v1.7.0`), описания архитектуры и дорожные карты (`README.md`, `docs/index.md`, `docs/ROUTER.md`, `docs/ROADMAP.md`, `docs/ROADMAP_INVISIBLE_VEIL.md`).

## [v1.6.2 / android-v1.6.2] - 2026-11-08

### Fixed
- **Android (`apps/android`)**:
  - **Обход блокировок ТСПУ и мобильных операторов (Fallback на VLESS Reality)**:
    - Добавлены встроенные кандидаты узлов `DEFAULT_NODES` (`Params.kt`) со ступенями VLESS Reality (`<GATEWAY_IP>:443`, SNI `sun8-21.userapi.com`) и Noise NK UDP (`:56005`).
    - Исправлена логика построения лестницы подключений в `SirinVpnService`: при недоступности API (`/v1/params`) или Dead Drop сервис автоматически берет зашитые резервные ступени с поддержкой VLESS, предотвращая падение с ошибкой `Engine.FailBlocked` («Сервер недоступен из этой сети»).
    - Включена поддержка фильтрации стриминговых транспортов `vless` и `xhttp` в лестнице ступеней.
    - `Access.password()`: добавлен fallback на `Config.PASSWORD` при отсутствии введенного пользователем ключа, предотвращающий ошибку аутентификации на свежей установке.
    - `TunnelLog`: запись логов подключения включена в релизных сборках для возможности инспектирования в «Настройки → Логи».
    - Версия приложения обновлена до `1.6.2` (`versionCode = 14`).

## [v1.6.1 / router-v1.6.1 / desktop-v1.6.1 / android-v1.6.1] - 2026-11-08

### Fixed
- **OpenWrt Router (`apps/router` & `luci-app-sirin`)**:
  - **Модуль Anti-DPI**: исправлен адрес прослушивания прозрачного прокси с `127.0.0.1:56100` на `0.0.0.0:56100` (так как `nftables redirect` на интерфейсе `br-lan` переписывает адрес назначения на IP роутера в LAN `192.168.1.1`) с защитой порта `56100` от доступа из WAN через `chain input`.
  - **Разбиение TLS Record + авто-откат в VPN (`SplitTLSRecordAndSend`)**: реализовано корректное разделение TLS Record `ClientHello` на две валидные TLS-записи прямо посреди поля `SNI` с отправкой отдельными TCP-сегментами (`TCP_NODELAY`) и автоматическим fallback в защищенный VPN-туннель (`SO_MARK = 0x1`) с 10-минутным кэшем по SNI при блокировке IP кэш-серверов Google/YouTube провайдером.
  - **Интеграция с `dnsmasq-full` (`nftset`)**: исправлен формат директив `nftset` на `4#ip#sirin#antidpi_cidrs` (с явным указанием семейства таблицы `ip`), добавлено автоопределение активных UCI-каталогов `/tmp/dnsmasq.cfg*.d` на OpenWrt 24.x/25.x и перезапуск `dnsmasq` для немедленного применения правил.
  - **Таблица маршрутизации и Kill Switch в `nftables`**: добавлено правило `meta mark 0x00000001 return` в `chain output`, добавлен `gc-interval 1m` и `timeout 5m` для `@antidpi_cidrs`, скорректирован приоритет `sirin_killswitch` (`filter + 10`).
  - **Обновление через LuCI (`rpcd/sirin`)**: исправлен парсер ответа GitHub Releases API для однострочного минифицированного JSON и добавлен автоматический fallback прямой распаковки (`tar -xzf`) для OpenWrt 25.x (`apk-tools v3`).
- **Android (`apps/android`)**:
  - Синхронизировано поле `DEAD_DROP_URLS` в `Config.kt.template` и CI-воркфлоу `build-apk.yml`.
  - Версия приложения обновлена до `1.6.1` (`versionCode = 13`).
- **Windows Desktop (`apps/desktop`)**:
  - Версия клиента и инсталлятора Inno Setup синхронизирована до `1.6.1`.
  - В релиз публикуются как установщик `Sirin-VPN-1.6.1-Setup.exe`, так и портативный бинарник `sirin.exe` для бесшовного автообновления из интерфейса.
- **iOS Spike (`apps/ios-spike`)**:
  - Обновлены зависимости `go.mod`/`go.sum` и установка `gobind` в CI-воркфлоу `build-ios-spike.yml`.

## [router-v1.6.0 / desktop-v1.6.0] - 2026-11-07

### Added
- **Встроенное обновление прямо из интерфейса (In-App Updater для Роутера и Windows Desktop)**:
  - **OpenWrt Router (`luci-app-sirin` / `rpcd/sirin`)**:
    - Интеграция с GitHub Releases API (`goodbrat-lab/sirin-vpn/releases` и `/releases/latest`).
    - Автоматическое определение пакетного менеджера (`apk` для OpenWrt 25.x/Snapshot; `opkg` для OpenWrt 21.x-24.x).
    - Автоматическое определение архитектуры роутера (`mips`, `mipsle`, `armv7`, `arm64`, `x86_64`) с проверкой endianness в `/proc/cpuinfo`.
    - RPC методы `check_update` (проверка версии и доступных пакетов) и `upgrade` (безопасное скачивание в `/tmp`, проверка целостности и размера, установка через `opkg install --force-reinstall` или `apk add --allow-untrusted`, автоматический перезапуск службы).
    - Разрешения в rpcd ACL (`/usr/share/rpcd/acl.d/luci-app-sirin.json`).
    - Интерактивный UI в веб-интерфейсе LuCI (`overview.js`): кнопка «Проверить обновления», динамический бейдж статуса («У вас последняя версия» / «Доступно обновление»), модальное окно с деталями релиза и примечаниями к выпуску, безопасный запуск обновления с индикатором прогресса и автоматической перезагрузкой страницы.
  - **Windows Desktop Client (`apps/desktop`)**:
    - Модуль обновления `updater.go`: функция `CheckDesktopUpdate` для запроса GitHub Releases API, фильтрации черновиков, семантического сравнения версий и сопоставления исполняемых файлов `.exe`.
    - Механизм безопасной самозамены исполняемого файла на Windows (`ApplyDesktopUpdate`): загрузка в `%APPDATA%\Sirin\updates\sirin_update.exe`, валидация PE-заголовка (`MZ`), генерация изолированного batch-хелпера `apply_update.cmd`, который ожидает завершения текущего процесса по PID, атомарно заменяет `.exe`, перезапускает обновленное приложение и удаляет временные файлы.
    - Методы Go-бэкенда Wails: `CheckForUpdate()`, `InstallUpdate()`, `GetAppVersion()`.
    - Обновленный UI диалога настроек (`index.html`, `style.css`, `main.ts`): отображение текущей версии, кнопка «Проверить», блок информации о новом релизе, показ changelog и кнопка «Обновить сейчас».
    - Модульные тесты `TestIsNewerVersion` в `updater_test.go`.

- **Аварийный резервный канал Whitelist Fallback (WebRTC TURN VK Calls / DION / S3)**:
  - **Обход тотальных блокировок и изоляции внешнего интернета (Чебурнет / Белые списки)**:
    - При блокировке всех зарубежных IP и протоколов (UDP Noise, VLESS, XHTTP) клиент автоматически переключается на последнюю ступень лестницы — отечественные WebRTC TURN серверы (VKontakte / Mail.ru / Odnoklassniki / DION).
    - Трафик туннеля маскируется под легитимный медиа-поток отечественных видеозвонков и направляется на доверенные российские IP-адреса из официального белого списка (Минцифры / Роскомнадзор).
  - **Анонимная добыча WebRTC TURN токенов (Zero-Account Harvesting)**:
    - Клиент на лету анонимно обменивает ссылки или хеши групповых звонков VK (`vk.com/call/join/...`) на одноразовые TURN-токены через цепочку API VK Calls (`api.vk.me`, `calls.okcdn.ru`) без авторизации в учетной записи.
    - Поддержка комнат корпоративных видеоконференций DION (`dion.vc/event/...` / ВТБ) с удержанием WebSocket heartbeat в качестве второго независимого источника TURN-релеев.
  - **Режимы работы лестницы**:
    - `auto` (по умолчанию): автоматический fallback — ступень WebRTC релея добавляется в конец списка ступеней и активируется только при отказе прямого UDP/VLESS/XHTTP.
    - `always`: принудительный режим работы исключительно через разрешенные отечественные WebRTC релеи для тестирования и работы в изолированных сетях.
  - **Интеграция в LuCI Web UI (`luci-app-sirin`) и RPC (`rpcd/sirin`)**:
    - Новый раздел «5. Аварийный обход (Whitelist Fallback: WebRTC TURN VK / DION)»: переключатели активации, выбора режима Auto/Always, ввод ссылок/хешей VK Calls и комнат DION, настройка резервного TURN-сервера.
    - RPC методы `get_whitelist_config` и `set_whitelist_config`.
  - **Интеграция в Windows Desktop Client (`apps/desktop`)**:
    - Поддержка `WhitelistFallback` в локальной конфигурации `%APPDATA%/Sirin/config.json` и в `buildLadder`.
  - **Тесты**:
    - `TestCleanVKHash`, `TestCleanDionSlug`, `TestBuildFromParams_WhitelistAuto`, `TestBuildFromParams_WhitelistAlways`, `TestBuildFromStatic_RelayEntry`, `TestDesktop_BuildLadder_WhitelistFallback`.
- **Встроенный модуль Anti-DPI (обход замедления YouTube и Discord без VPN)**:
  - **Прямой просмотр YouTube 4K/8K и Discord Voice/Gateway на скорости WAN**:
    - Трафик целевых CDN-нод (`*.googlevideo.com`, `*.ytimg.com`, `discord.com`, `*.discord.gg`) не заворачивается в заграничный VPN-туннель, а идет напрямую через провайдера с минимальным пингом и 0 расходом серверного трафика.
  - **Прозрачный локальный прокси с фрагментацией TLS ClientHello**:
    - Встроенный чистый Go-сервер (`apps/router/antidpi.go`), слушающий на порту `127.0.0.1:56100` через nftables `redirect`.
    - Парсер ClientHello по спецификациям TLS 1.2/1.3 (RFC 5246 / RFC 8446) с извлечением Server Name Indication (SNI).
    - Фрагментация первого пакета TLS ClientHello на два TCP-сегмента (по умолчанию на позиции byte 2) с включенным `TCP_NODELAY` и микрозадержкой между сегментами, что разрушает сигнатуру в фильтрах ТСПУ/DPI без возможности потоковой склейки на лету.
    - Определение оригинального адреса назначения через `getsockopt(SO_ORIGINAL_DST)` (`linux`), с архитектурной изоляцией других ОС через build tags.
  - **Принудительный откат с QUIC на TCP (QUIC Reject)**:
    - Блокировка пакетов UDP 443 для доменов YouTube (`ip daddr @antidpi_cidrs udp dport 443 reject`), что мгновенно форсирует переключение браузеров и мобильных устройств на защищаемый TCP HTTP/2 в течение 5-10 мс.
  - **Интеграция с dnsmasq и динамическими nftables ipsets**:
    - Автоматическая генерация `/tmp/dnsmasq.d/sirin-antidpi.conf` с директивами `nftset=/domain/4#sirin#antidpi_cidrs`.
    - По мере DNS-резолвинга IP-адреса YouTube и Discord автоматически попадают в ядерный сет `antidpi_cidrs` с таймаутом жизни.
  - **Интеграция в LuCI Web UI (`luci-app-sirin`) и RPC (`rpcd/sirin`)**:
    - Новый раздел «4. Обход замедления без VPN (Anti-DPI: YouTube / Discord)»: чекбоксы YouTube/Discord/QUIC Reject, настройка позиции сплита, пользовательские домены, локальный порт прокси.
    - RPC методы `get_antidpi_config` и `set_antidpi_config`.
  - **Тесты**:
    - `TestExtractSNI`, `TestExtractSNI_InvalidData`, `TestAntiDPIConfig_GetTargetDomains`, `TestFragmentAndSend`, `TestGenerateNftablesRules_AntiDPI`, `TestConfig_AntiDPIToml`.
- **Резервный канал Dead Drop (Яндекс Диск / S3-совместимые хранилища)**:
  - **Обход блокировок центрального API**:
    - При недоступности основного сервера конфигурации (`/v1/params`) или блокировке его домена/IP по ТСПУ клиент автоматически опрашивает резервные источники Dead Drop (`dead_drop_urls`).
    - Полная поддержка публичных ссылок Яндекс Диска (`https://disk.yandex.ru/d/...`, `https://yadi.sk/d/...`): автоматический двухшаговый резолвинг прямой ссылки через официальный открытый REST API `cloud-api.yandex.net` без авторизации.
    - Поддержка прямых ссылок на S3-совместимые хранилища (VK Cloud Object Storage, Yandex Cloud Object Storage, Hotbox).
  - **Локальное энергонезависимое кеширование (Zero-Downtime Resilience)**:
    - При любом успешном получении конфигурации (от API или Dead Drop) актуальный список узлов сохраняется в локальный кеш (`/tmp/sirin_params_cache.json` в ramfs на роутере; `%APPDATA%/Sirin/params_cache.json` на Windows Desktop).
    - При повторных перезагрузках или полном отключении интернета клиент способен мгновенно подняться из кеша до попытки статического fallback.
  - **Интеграция в LuCI Web UI и RPC**:
    - Новое многострочное поле ввода резервных ссылок Dead Drop в веб-интерфейсе LuCI (`overview.js`), валидация и сохранение в `/etc/sirin/client.toml` через `rpcd/sirin`.
  - **Тесты**:
    - Модульные тесты `TestIsYandexDiskLink`, `TestFetchDeadDrop_DirectS3`, `TestFetchDeadDrop_CachePersistence`, `TestBuildLadder_DeadDropFallback`.
- **OpSec & Network Stack Hardening (по методике Vektor T13)**:
  - **Нормализация TTL (TTL Normalization)**:
    - Маскировка маршрутизатора и раздачи интернета клиентами LAN. Для всех исходящих пакетов через туннель `sirin0` в цепочке `postrouting_mangle` устанавливается фиксированный TTL (по умолчанию 64 для Linux/Android/iOS/macOS; 128 для Windows).
    - Предотвращает обнаружение промежуточных транзитных хопов и анализ p0f/OS fingerprinting на стороне ТСПУ и целевых серверов.
  - **TCP MSS Clamping (выравнивание MTU/MSS)**:
    - Автоматическая подгонка MSS под MTU туннеля (`tcp flags syn tcp option maxseg size set rt mtu` в nftables и `--clamp-mss-to-pmtu` в iptables). Исключает фрагментацию и застревание пакетов ("черные дыры" MTU).
  - **Anti-DNS-Leak (принудительный перехват DNS на роутере)**:
    - Цепочка `chain dstnat` перехватывает все клиентские DNS-запросы на порту 53 UDP/TCP (`iifname "br-lan" redirect to :53`) и направляет их в локальный защищенный dnsmasq, блокируя нежелательные прямые запросы к 8.8.8.8, 1.1.1.1 и умным IoT-устройствам.
  - **Блокировка DNS-over-TLS (DoT Port 853)**:
    - Запрет трафика на порт 853 (`reject`) в цепочке `forward`, предотвращающий скрытый обход локального DNS мобильными ОС (Android Private DNS / DoT).
  - **Поддержка iptables fallback**:
    - Зеркальная поддержка OpSec-правил при fallback на устаревшие прошивки без nftables.
  - **Интеграция в LuCI Web UI (`luci-app-sirin`)**:
    - Переключатели нормализации TTL, целевого TTL, перехвата DNS и блокировки DoT в секции настроек с валидацией, сохранением и перезапуском через `rpcd/sirin`.
  - **Тесты**:
    - `TestConfig_OpSecDefaults`, `TestConfig_OpSecToml`, `TestGenerateNftablesRules_OpSec`.

## [desktop-v1.1.0] - 2026-11-06

### Added
- **RuDirect (8641 CIDR из реестра RIPE NCC)**:
  - Прямой доступ к российским сайтам и сервисам (Госуслуги, банковские приложения, сервисы Яндекса, VK) на максимальной скорости домашнего провайдера без VPN-задержек и блокировок по геолокации.
  - Высокопроизводительная установка маршрутов через Win32 IP Helper API (`CreateIpForwardEntry2` / `DeleteIpForwardEntry2` из `iphlpapi.dll`) за < 150 мс для всех 8641 диапазонов вместо минутного перебора через `route.exe`.
  - База подсетей `ru-ranges.txt` встроена непосредственно в исполняемый файл через `//go:embed`.
- **Раздельное туннелирование по доменам и IP-диапазонам (Split Tunneling)**:
  - Режим `Bypass` (по умолчанию): весь трафик защищен Wintun VPN, а трафик RuDirect и указанные пользователем домены и CIDR идут напрямую через физический шлюз.
  - Режим `Only`: в VPN-туннель направляются исключительно указанные домены и IP-диапазоны, остальной трафик не затрагивается.
  - Резолвинг доменов в IPv4-адреса и динамическая установка `/32` маршрутов.
  - Автоопределение физического интерфейса и шлюза по умолчанию (`GetPhysicalDefaultGateway`).
  - Чистый откат и удаление установленных маршрутов при отключении туннеля (`route.Cleanup()`).
- **Интерфейс настроек Desktop (Wails v3 UI)**:
  - Переключатель RuDirect с пояснением.
  - Выбор режима туннелирования (`Bypass` vs `Only`).
  - Многострочные поля ввода пользовательских доменов и CIDR с валидацией.
  - Интеграция с локальной конфигурацией `%APPDATA%/Sirin/config.json` и Wails v3 API (`GetRoutingConfig`, `SaveRoutingConfig`).
- **Тесты**:
  - Модульные тесты `TestParseCIDR`, `TestGetRuCIDRs`, `TestResolveDomains`, `TestFindPhysicalGateway`.


## [router-v1.5.0] - 2026-11-06

### Added
- **Сборка и упаковка в форматы OpenWrt `.ipk` (opkg) и `.apk` (OpenWrt 25.x)**:
  - Автономный сборщик пакетов на чистом Go (`apps/router/packager/main.go`), не требующий установки OpenWrt SDK: генерирует валидные архивы со строгими правами файлов (0755/0644) и владельцем `root:root`.
  - Отдельные пакеты `sirin-client` и универсальный архитектурно-независимый пакет `luci-app-sirin` (`all`/`noarch`).
  - Комплексные All-in-one пакеты `sirin-full` (демон + LuCI в одном файле), устанавливаемые одной командой `opkg install` или `apk add`.
  - Пакеты собраны под все 5 поддерживаемых процессорных архитектур роутеров: `mips`, `mipsle`, `armv7`, `arm64`, `x86_64`.
  - Добавлены Makefiles для сборки через официальный OpenWrt SDK (`openwrt/sirin-client/Makefile` и `openwrt/luci-app-sirin/Makefile`).
  - Добавлена подробная документация [`docs/OPENWRT_PACKAGES.md`](docs/OPENWRT_PACKAGES.md) с пошаговыми инструкциями для OpenWrt 21–24.x (`opkg`) и OpenWrt 25.x (`apk`).
  - Unit-тесты верификации целостности архивов `TestVerifyIPK` и `TestVerifyAPK`.

## [router-v1.4.0] - 2026-11-05

### Added
- **Раздельное туннелирование по портам (Port-Based Split Tunneling)**:
  - Поддержка одиночных портов (`80`, `443`), диапазонов (`8080-8090`, `27000-27050`) и явного указания протокола (`tcp:80`, `udp:53`, `udp:27000-27050`).
  - Режим `port_mode = "only"`: через VPN направляется только трафик на указанные порты (например, веб-порты 80 и 443), а все остальные порты (игры, торренты) направляются напрямую в WAN через физический шлюз провайдера.
  - Режим `port_mode = "bypass"` (Gaming Bypass): указанные порты (например, порты Steam, Valorant, Riot, EA) принудительно направляются напрямую в WAN с минимальным нативным пингом, а весь остальной трафик идет через защищенный туннель.
  - Атомарная генерация наборов nftables (`set split_ports_tcp` и `set split_ports_udp` с типом `inet_service` и флагом `interval`).
  - Полная поддержка в веб-интерфейсе LuCI (`luci-app-sirin`): радиокнопки режима, многострочный ввод портов с клиентской валидацией, сохранение и перезапуск демона через `rpcd/sirin`.
  - Модульные тесты `TestValidatePort`, `TestNormalizePortMode`, `TestGetSplitPorts`, `TestGenerateNftablesRules_WithPorts_WebOnly`, `TestGenerateNftablesRules_WithPorts_GamingBypass`, `TestSplitTunnelConfig_PortsFromTOML`.

## [server-v1.5.0] - 2026-10-27

### Added
- **Диагностический движок соединения (`server/internal/bot/diagnostics/`)**:
  - Комплексные проверки: статус ключа, доступность API `/health` (с изоляцией счетчиков для клиентов, S-06), получение параметров `/v1/params`, TCP probe до релея с замером RTT, проверка прохождения туннеля через `ip.me` и динамическая сверка версии приложения с GitHub API.
  - Безопасные авто-фиксы: сброс на Direct NL при сбое/перегрузке релея, привязка аккаунта Telegram, ссылка на обновление клиента.
  - Каскадная защита: при временных таймаутах пробы авто-фикс не сбрасывает клиентов каскадно, предлагая ручной выбор.
- **Архитектура Multi-Device (`bot_users.json`)**:
  - Поддержка произвольного числа устройств (`devices[]`) на одного пользователя: UUID, метка, платформа, транспорт, версия, даты добавления и диагностики.
  - Бесшовная автомиграция одиночных UUID из старого формата `bot_users.json`.
  - Выбор устройства в диагностике и раздельное хранение ключей в `/mykey` с возможностью добавления новых устройств.
  - Отображение списка устройств в админ-карточке клиента.
- **Система тикетов технической поддержки (`server/internal/bot/tickets/`)**:
  - Хранение в `/etc/sirin/tickets.json` с правами `0600`, исключением из git и автоматической очисткой закрытых обращений старше 90 дней.
  - Защита OpSec: тексты тикетов не выводятся в stdout (только метаданные), маскирование UUID и IP в интерфейсе.
  - Защита от спама: лимит не более 3 открытых тикетов, не более 1 тикета в час, не более 5 сообщений за 10 минут.
  - Эскалация из диагностики: автозаполнение контекста устройства, категории и снимка проверок.
  - Панель тикетов у администратора: карточка обращения, двусторонняя переписка, смена статусов, уведомления в Telegram.
  - Раздел «📋 Мои обращения» у клиента.
- **База знаний (FAQ) (`server/cmd/sirinbot/menu/faq.go`)**:
  - 6 категорий: не подключается, сайты не открываются, низкая скорость, проблемы с ключом, раздельное туннелирование, OpenWrt-роутер.
  - Кнопки «Помогло» и «Не помогло → Запустить диагностику» со сквозной передачей темы.
- **Проактивный Lazy-мониторинг (`server/cmd/sirinbot/menu/monitoring.go`)**:
  - Проверка при `/start`: предупреждения об окончании ключа (< 3 дней) и перегрузке релеев с защитой от дублей (не чаще 1 раза в сутки на устройство).
  - Дайджест мониторинга для администратора в `/menu`.

### Security
- Добавление `*tickets.json*` и `*bot_users.json*` в `.gitignore`.
- Строгие права `0600` на файл тикетов и бэкапы.
- Фиксация отсутствия сетевого ограничения `device_id` в ядре `sirind` в `docs/KNOWN_ISSUES.md`.

## [android-v1.3.5] - 2026-10-24

### Security
- Переход на production keystore (новый сертификат RSA 4096-bit)
- CI: fail-fast при отсутствии keystore secrets
- Production keystore вместо debug.keystore

### Breaking
- Требуется однократное удаление старой версии (1.3.4 и ранее) и установка 1.3.5 начисто — из-за смены сертификата подписи.

### Fixed
- versionCode = 11, versionName = "1.3.5"

## [server-v1.4.0] - 2026-10-24

### Added
- **Единое хранилище релеев (`relays.json`)**:
  - Динамическая конфигурация произвольного числа релеев (`0..N`) без перезапуска сервисов.
  - Атомарное сохранение с автоматическим созданием резервных копий (`.bak.<ts>`).
  - Потокобезопасное кэширование и подсчёт активных клиентов.
- **Интерактивный раздел «📡 Релеи» в Telegram-боте (`sirinbot`)**:
  - Экран списка релеев с отображением загрузки (`👥 X / Y`, остаток мест).
  - Карточка релея: изменение лимита, смена хоста, включение/отключение и удаление (при 0 клиентов).
  - Защищённое отключение узла с подтверждением и автопереводом клиентов на Direct NL с уведомлениями в Telegram.
  - Пошаговый FSM-мастер добавления нового релея с автогенерацией ID.
  - Выбор узла из карточки клиента с контролем емкости (`max_clients`).
- **Расширение API `/v1/params` (`sirinapi`)**:
  - Динамическая отдача адреса и портов релея по `relay_id` клиента.
  - Передача HTTP-заголовка `X-Relay-Load: <занято>/<лимит>`.
  - Безопасный fallback на Direct NL при отсутствии узла или отключённом статусе.

## [router-v1.3.1] - 2026-10-22

### Fixed
- XHTTP: transXHTTP теперь обрабатывается как стриминговый транспорт (не UDP), устранён fallback на VLESS
- XHTTP: путь без trailing slash (совместимость с Xray)

## [router-v1.3.0] - 2026-10-22

### Added
- XHTTP+Reality транспорт (P1): полнодуплексный HTTP/2 поверх Reality, маскировка под Chrome
- Path и Mode в ladder, поддержка из /v1/params и статического client.toml

### Verified
- E2E: клиент → :8443 → sirind:56006

## [android-v1.3.4] - 2026-10-22

### Fixed
- **Исправлена инициализация криптопровайдера Bouncy Castle на Android**:
  - Устранена коллизия со встроенным системным урезанным провайдером Android `com.android.org.bouncycastle`.
  - Явная передача экземпляра `BouncyCastleProvider` в `JcaPGPContentVerifierBuilderProvider` и `JcaKeyFingerprintCalculator`.
  - Устранена ошибка ложного отклонения GPG-подписи в `UpdateChecker`.

## [android-v1.3.3] - 2026-10-22

### Changed
- **Повышение версии до 1.3.3 (versionCode 9)**:
  - Позволяет установленным клиентам `1.3.2-direct` автоматически обнаружить и применить обновление через встроенный `UpdateChecker`.
  - Пакет подписан и проверен через трёхуровневую цепочку доверия (GPG `checksums.txt.asc` -> SHA-256 -> Android Keystore).

## [android-v1.3.2] - 2026-10-22

### Security
- **GPG-подпись checksums.txt (защита от подмены релизов на GitHub)**:
  - CI генерирует отсоединённую цифровую подпись `checksums.txt.asc` с использованием RSA 4096-bit GPG ключа автора.
  - В APK вшит открытый ключ `sirin_pubkey.asc`.
- **Трёхуровневая эшелонированная верификация обновлений**:
  - `UpdateChecker` проверяет подлинность `checksums.txt` через OpenPGP (BouncyCastle).
  - Сверка SHA-256 хэша скачанного APK.
  - Сверка сертификата подписи APK с текущим установленным приложением через Android `PackageManager`.
  - При любом несоответствии скачанный файл немедленно удаляется из файловой системы.
- **Kill Switch совместим со split tunneling (BYPASS)**:
  - Проверено и подтверждено: заглушка «чёрной дыры» Kill Switch сохраняет исключение пакетов (`addDisallowedApplication`), позволяя bypass-трафику безопасно продолжать идти напрямую через WAN.

### Documentation
- `docs/ACCEPTANCE_ANDROID.md`: детальный пошаговый чек-лист ручной приёмки на реальном устройстве (Kill Switch, GPG, IPv6, Split Tunneling).
- `docs/SECURITY.md`: архитектура цепочки доверия и модель угроз автообновления.

## [router-v1.2.0] - 2026-10-21

### Added
- **Configurable Split Tunneling (Bypass / Only)**:
  - Режим `bypass`: весь интернет направляется через VPN, за исключением адресов из split-списка (направляются через WAN).
  - Режим `only`: через VPN направляются ТОЛЬКО адреса и домены из split-списка, весь остальной трафик идёт напрямую через WAN.
  - Поддержка произвольных IPv4 CIDR и доменных имен в секции `[split_tunnel]` конфигурационного файла `client.toml`.
  - Встроенный список RuDirect (8641 CIDR РФ) как часть bypass-списка по умолчанию.
  - В режиме `only` параметр `use_ru_direct` безопасно игнорируется с предупреждением в системном логе.
- **Маршрутизация на базе nftables sets и policy routing**:
  - Таблицы маршрутизации 100 (VPN) и 200 (WAN) с fwmark `0x1` и `0x2`.
  - Атомарная загрузка интервальных множеств `local_cidrs` и `split_cidrs` через nftables (`flags interval`).
  - Быстрый алгоритм дедупликации и слияния подсетей `mergeCIDRs` для исключения коллизий интервалов в ядре Linux.
  - Обновлён сетевой протектор Linux: марка `0x2` и правило `meta mark 0x2 return` в цепочке output исключают зацикливание сокетов VPN-движка.
  - Полный идемпотентный сброс всех правил nftables, ip rule и таблиц при остановке (`cleanupRouting`).
- **Управление в веб-интерфейсе LuCI**:
  - Карточка «3. Раздельное туннелирование» с переключателями режимов Bypass/Only, чекбоксом RuDirect, текстовыми областями для CIDR и доменов.
  - Строгая валидация форматов CIDR и доменных имен на клиенте (JS) и сервере (`rpcd/sirin`).
  - Методы ubus `get_split_config`, `set_split_config`, `get_ru_direct_info` с разграничением прав в ACL.
  - Обновлена карточка диагностики с отображением активного режима split tunneling.

### Compatibility
- Полная обратная совместимость со старыми конфигурациями: при отсутствии секции `[split_tunnel]` клиент работает в режиме `bypass` со встроенным RuDirect.
- Статический резолв доменов при старте клиента (IPv6 не туннелируется, только IPv4).

## [router-v1.1.1] - 2026-10-18

### Fixed
- **Критический баг маскирования пароля в LuCI Web UI**: исправлено извлечение существующего ключа в RPCD `match($0, /"[^"]*"/)`, предотвращающее перезапись пароля маской `69c8e325…` при сохранении формы
- Исправлено создание родительской директории конфига в `rpcd/sirin` через `dirname "$CONFIG_FILE"`

### Added
- Строгая валидация формата пароля (UUID v4) на бэкенде RPCD и динамическое предупреждение в JS-интерфейсе LuCI
- Полная адаптивная верстка (responsive) для мобильных экранов (до 375px) с поддержкой тем LuCI (`bootstrap`, `openwrt-2020`, `argon`)

## [router-v1.1.0] - 2026-10-18

### Added
- LuCI-приложение luci-app-sirin (веб-UI): статус, настройки, диагностика, логи
- install.sh: флаги --with-ui / --no-ui, авто-детект LuCI
- RPCD-бэкенд /usr/libexec/rpcd/sirin (ubus object «sirin»)

## [router-v1.0.1] - 2026-10-18

### Fixed
- install.sh: корректная обработка отсутствующего client.toml.example
- Синхронизирован состав архива с install.sh (шаблон конфигурации добавлен как в корень архива, так и в configs/)

## [1.3.0] - 2026-10-21

### Added
- **UI/UX Redesign — Стиль «Крипто-защита» (Dark Material & Cyber-Neon)**:
  - Палитра: глубокий темный фон `#0B0C10`, карточки `#151623`, акцент Cyber Blue (`#00FFFF`) → Neon Purple (`#8A2BE2`), ошибки `#FF3366`, рукопожатие `#FFB300`
  - Интерактивный центральный логотип Сирин с кокошником, крыльями, цифровым замком, цепями и кибер-кубами
  - 4-позиционная машина состояний (State Machine): Отключено, Подключение, Подключено, Ошибка
  - Анимация поднимающихся пакетов данных из-под кнопки питания к логотипу
  - Круглая интерактивная кнопка питания (Power Button) с breathing-пульсацией и неоновым сине-пурпурным свечением
  - Плашки настроек со скруглением 14dp и 1px градиентной обводкой при активных свитчах
  - Тонкие контурные иконки меню (Line Art) с градиентным штрихом
  - Минималистичное строго вертикальное монохромное перо в статус-баре (`ic_sirin_notify.xml`)
  - Material Design уведомление с бирюзовым акцентом и нативной кнопкой «ОТКЛЮЧИТЬ»

## [router-v1.0.0] - 2026-10-18

### Added
- Router-клиент для OpenWrt 24.x/25.x (MIPS, MIPSLE, ARMv7, ARM64, x86_64)
- Split tunneling (RuDirect: 4945 CIDR через WAN)
- Full tunnel через TUN sirin0 (0.0.0.0/1, 128.0.0.0/1)
- Автоматический скрипт установки `install.sh` и init-скрипт procd

## [1.2.0] - 2026-10-18

### Added
- SNI rotation: 4 domains (sun8-21.userapi.com, kinopoisk.ru, wildberries.ru, ikea.com). Auto-fallback if one blocked.
- Testbench scenario: exact SNI blocking via NFQUEUE

### Resilience
- Before: 1 SNI (sun8-21) + UDP = 2 points of failure
- After: 4 SNI + UDP = 5 points of failure
- Verified: block sun8-21 -> switch to kinopoisk in 4.5s

### Infrastructure
- Xray serverNames: 4 domains
- API /v1/params: SNIs[] array
- Android client: parses snis, passes to engine

## [1.1.1] - 2026-10-17

### Added
- Deep-link support: https://crp.guseynovia.ru/key?uuid=... opens app
- "Change key" button in Settings with immediate reconnect
- Telegram bot: HTTPS link + inline button "Open in Sirin"
- KeyIcon in brand style

### Fixed
- APK v1.1.0 was missing deep-link and change-key features (not committed)
- v1.1.1 includes all previous features + new ones

## [1.1.0] - 2026-10-17

Automatic client key synchronization between clients.json and sirind.

### Added
- Auto-sync: `sirind` reads allowed UUIDs directly from `/etc/sirin/clients.json` with fallback to `sirind.toml`
- Background sync loop: checks `clients.json` mtime every 30 seconds
- Thread-safe key handling via `sync.RWMutex`
- Key caching: avoids re-deriving X25519 wrap keys for unchanged UUIDs
- Unit test suite for client synchronization (`sync_test.go`)
- Support for generating and using keys from Telegram bot without restarting `sirind`

### Changed
- `sirind` container mounts `/etc/sirin` directory as read-only (`ro`)
- Configuration accepts optional `clients_path` parameter

## [1.0.1] - 2026-10-17

Working release with production configuration via GitHub Secrets.

### Changed
- CI: use `SIRIN_CONFIG_KT` secret for release builds to produce production-ready APK
- Fixed `version.properties` formatting (versionCode: 2, versionName: 1.0.1)

## [1.0.0] - 2026-10-17

First public release of Sirin VPN.

### Features
- Android client with Sirin Feather visual element
- Own server: UDP Noise NK + TCP VLESS Reality (XTLS Vision)
- Automatic fallback if UDP is blocked (392ms)
- Split tunneling (RU direct, rest via VPN)
- IPv6 leak protection (fd00::1/128 on tun)
- API with HTTPS (Let's Encrypt)
- Telegram bot for key management (@sirin_crp_bot)
- SNI masking via VK CDN (sun8-21.userapi.com)
- Docker deployment (docker-compose.yml)

### Fixed
- IPv6 leak (critical: was leaking through Wi-Fi)
- MTU mismatch (1280 vs 1100, caused crashes)
- Split tunneling trap (ONLY mode with 1 app blocked everything)

### Tech Stack
- Go 1.27 (engine, server, API, bot)
- Kotlin 2.x + Jetpack Compose (Android)
- Docker + docker-compose (deployment)
- Xray-core (VLESS Reality)

### Based on
- Meridian VPN (JinComputers) - MIT License
- See NOTICE for full credits
