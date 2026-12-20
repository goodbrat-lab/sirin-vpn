package main

import (
	_ "embed"
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"sirin/engine/desktop"
)

//go:embed configs/ru-ranges.txt
var ruRangesData string

type wanInfo struct {
	iface string
	gw    string
}

// isPointToPoint проверяет, является ли интерфейс точкой-точкой (PPPoE, ppp*).
// Для таких интерфейсов маршрут в Linux должен создаваться без шлюза via (dev pppoe-wan).
func isPointToPoint(ifaceName string) bool {
	if strings.HasPrefix(ifaceName, "ppp") {
		return true
	}
	if iface, err := net.InterfaceByName(ifaceName); err == nil {
		if iface.Flags&net.FlagPointToPoint != 0 {
			return true
		}
	}
	return false
}

// formatRouteArgs формирует аргументы команды `ip route replace <dst> ...`
// с учётом типа интерфейса (PPPoE / Point-to-Point требует dev без via).
func formatRouteArgs(dst string, wan wanInfo) []string {
	return formatRouteArgsTable(dst, wan, "")
}

// formatRouteArgsTable формирует аргументы команды `ip route replace <dst> ... table <tbl>`
func formatRouteArgsTable(dst string, wan wanInfo, table string) []string {
	dst = strings.TrimSpace(dst)
	if dst == "" {
		return nil
	}
	var args []string
	if isPointToPoint(wan.iface) && wan.iface != "" {
		args = []string{"route", "replace", dst, "dev", wan.iface}
	} else if wan.gw != "" && wan.iface != "" {
		args = []string{"route", "replace", dst, "via", wan.gw, "dev", wan.iface}
	} else if wan.iface != "" {
		args = []string{"route", "replace", dst, "dev", wan.iface}
	} else if wan.gw != "" {
		args = []string{"route", "replace", dst, "via", wan.gw}
	}
	if len(args) > 0 && table != "" {
		args = append(args, "table", table)
	}
	return args
}

// checkTproxyConflict проверяет наличие правил TPROXY (sing-box, xray, passwall)
// в файрволе роутера и выдаёт предупреждение в лог, если они могут перехватывать трафик.
func checkTproxyConflict(serverHosts []string) {
	hasTproxy := false
	source := ""

	// 1. Проверяем nftables (OpenWrt 22+)
	if out, err := exec.Command("nft", "list", "ruleset").Output(); err == nil && len(out) > 0 {
		if strings.Contains(strings.ToLower(string(out)), "tproxy") {
			hasTproxy = true
			source = "nftables"
		}
	}

	// 2. Проверяем iptables (OpenWrt 21 и старые/legacy таблицы)
	if !hasTproxy {
		if out, err := exec.Command("iptables-save").Output(); err == nil && len(out) > 0 {
			if strings.Contains(strings.ToUpper(string(out)), "TPROXY") {
				hasTproxy = true
				source = "iptables"
			}
		}
	}

	if hasTproxy {
		log.Printf("[tproxy] ВНИМАНИЕ: Обнаружен TPROXY (%s, активен sing-box/xray/passwall)!", source)
		log.Printf("[tproxy] Исходящие UDP-пакеты могут перехватываться sing-box и приводить к зависанию туннеля.")
		log.Printf("[tproxy] Решение: перед запуском Sirin остановите sing-box:")
		log.Printf("[tproxy]   /etc/init.d/sing-box stop")
		if len(serverHosts) > 0 {
			log.Printf("[tproxy] Либо добавьте исключение в sing-box для адреса сервера: %s", strings.Join(serverHosts, ", "))
		}
	}
}

// parseDefaultRoute разбирает вывод команды `ip route show default`.
func parseDefaultRoute(output []byte) wanInfo {
	scanner := bufio.NewScanner(bytes.NewReader(output))
	var bestWan wanInfo
	bestMetric := -1

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "default") && !strings.HasPrefix(line, "0.0.0.0/0") {
			continue
		}

		fields := strings.Fields(line)
		var gw, dev string
		metric := 0
		hasMetric := false

		for i := 0; i < len(fields); i++ {
			if fields[i] == "via" && i+1 < len(fields) {
				gw = fields[i+1]
			}
			if fields[i] == "dev" && i+1 < len(fields) {
				dev = fields[i+1]
			}
			if fields[i] == "metric" && i+1 < len(fields) {
				if m, err := strconv.Atoi(fields[i+1]); err == nil {
					metric = m
					hasMetric = true
				}
			}
		}

		if dev != "" {
			if !hasMetric {
				metric = 0
			}
			if bestMetric == -1 || metric < bestMetric {
				bestMetric = metric
				bestWan = wanInfo{iface: dev, gw: gw}
			}
		}
	}
	return bestWan
}

// parseProcNetRoute разбирает текстовый формат /proc/net/route на Linux.
func parseProcNetRoute(data []byte) wanInfo {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	if scanner.Scan() {
		_ = scanner.Text()
	}

	var bestWan wanInfo
	bestMetric := -1

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		iface := fields[0]
		dest := fields[1]
		gwHex := fields[2]
		metric := 0
		if len(fields) >= 7 {
			if m, err := strconv.Atoi(fields[6]); err == nil {
				metric = m
			}
		}

		if dest == "00000000" {
			var gw string
			if len(gwHex) == 8 && gwHex != "00000000" {
				if b, err := strconv.ParseUint(gwHex, 16, 32); err == nil {
					gw = fmt.Sprintf("%d.%d.%d.%d", byte(b), byte(b>>8), byte(b>>16), byte(b>>24))
				}
			}
			if bestMetric == -1 || metric < bestMetric {
				bestMetric = metric
				bestWan = wanInfo{iface: iface, gw: gw}
			}
		}
	}
	return bestWan
}

// detectWan определяет физический WAN-интерфейс и шлюз по умолчанию.
func detectWan() wanInfo {
	out, err := exec.Command("ip", "-4", "route", "show", "default").Output()
	if err != nil || len(out) == 0 {
		out, _ = exec.Command("ip", "route", "show", "default").Output()
	}
	if len(out) > 0 {
		wan := parseDefaultRoute(out)
		if wan.iface != "" {
			return wan
		}
	}

	if data, err := os.ReadFile("/proc/net/route"); err == nil && len(data) > 0 {
		wan := parseProcNetRoute(data)
		if wan.iface != "" {
			return wan
		}
	}

	return wanInfo{}
}

// resolveEffectiveWan определяет актуальный физический WAN-интерфейс и шлюз с учётом переопределений в Config.
func resolveEffectiveWan(cfg *Config) wanInfo {
	wan := detectWan()
	if cfg != nil {
		if cfg.WanInterface != "" && cfg.WanInterface != "wan" && cfg.WanInterface != "auto" {
			wan.iface = cfg.WanInterface
		} else if wan.iface == "" && cfg.WanInterface != "" {
			wan.iface = cfg.WanInterface
		}
		if cfg.WanGateway != "" {
			wan.gw = cfg.WanGateway
		}
	}
	return wan
}

type cidrRange struct {
	start uint32
	end   uint32
	cidr  string
}

// ipToUint32 преобразует IPv4 в uint32 для вычисления диапазонов.
func ipToUint32(ip net.IP) uint32 {
	ip4 := ip.To4()
	if ip4 == nil {
		return 0
	}
	return binary.BigEndian.Uint32(ip4)
}

// mergeCIDRs объединяет и дедуплицирует список CIDR, исключая дубликаты
// и подсети, полностью перекрываемые более крупными диапазонами.
// Это критично для nftables sets с флагом interval.
func mergeCIDRs(rawCIDRs []string) []string {
	var ranges []cidrRange
	for _, raw := range rawCIDRs {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		if !strings.Contains(raw, "/") {
			raw = raw + "/32"
		}
		ip, ipNet, err := net.ParseCIDR(raw)
		if err != nil || ip.To4() == nil {
			continue
		}

		ones, bits := ipNet.Mask.Size()
		if bits != 32 {
			continue
		}
		start := ipToUint32(ipNet.IP)
		var mask uint32 = 0xFFFFFFFF
		if ones < 32 {
			mask = ^(uint32(1)<<(32-ones) - 1)
		}
		end := start | (^mask)

		ranges = append(ranges, cidrRange{
			start: start,
			end:   end,
			cidr:  ipNet.String(),
		})
	}

	if len(ranges) == 0 {
		return nil
	}

	// Сортировка: по start ASC, а при равном start — по end DESC (более крупная сеть первой)
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].start != ranges[j].start {
			return ranges[i].start < ranges[j].start
		}
		return ranges[i].end > ranges[j].end
	})

	var merged []cidrRange
	for _, r := range ranges {
		if len(merged) == 0 {
			merged = append(merged, r)
			continue
		}
		curr := merged[len(merged)-1]
		// Если r лежит полностью внутри текущей сети, пропускаем (уже покрыто)
		if r.start >= curr.start && r.end <= curr.end {
			continue
		}
		merged = append(merged, r)
	}

	result := make([]string, len(merged))
	for i, m := range merged {
		result[i] = m.cidr
	}
	return result
}

// buildSplitCidrs формирует итоговый список CIDR для split tunneling.
func buildSplitCidrs(cfg *Config) []string {
	var raw []string

	// 1. RuDirect диапазоны (если включены)
	if cfg.IsRuDirectActive() {
		scanner := bufio.NewScanner(strings.NewReader(ruRangesData))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line != "" && !strings.HasPrefix(line, "#") {
				raw = append(raw, line)
			}
		}
		log.Printf("[split] RuDirect: добавлено %d диапазонов РФ", len(raw))
	} else if cfg.SplitTunnel != nil && cfg.SplitTunnel.Mode == "only" {
		if cfg.SplitTunnel.UseRuDirect != nil && *cfg.SplitTunnel.UseRuDirect {
			log.Printf("[split] ПРЕДУПРЕЖДЕНИЕ: Опция use_ru_direct игнорируется в режиме 'only'")
		}
	}

	// 2. Дополнительные CIDR из конфигурации
	if cfg.SplitTunnel != nil && len(cfg.SplitTunnel.CIDRs) > 0 {
		raw = append(raw, cfg.SplitTunnel.CIDRs...)
		log.Printf("[split] Дополнительные CIDR: %d адресов", len(cfg.SplitTunnel.CIDRs))
	}

	// 3. Домены (резолвятся в IPv4)
	if cfg.SplitTunnel != nil && len(cfg.SplitTunnel.Domains) > 0 {
		resolvedCount := 0
		for _, dom := range cfg.SplitTunnel.Domains {
			dom = strings.TrimSpace(dom)
			if dom == "" {
				continue
			}
			ips, err := net.LookupIP(dom)
			if err != nil {
				log.Printf("[split] Не удалось зарезолвить домен %s: %v", dom, err)
				continue
			}
			var domIPs []string
			for _, ip := range ips {
				if ip4 := ip.To4(); ip4 != nil {
					raw = append(raw, ip4.String()+"/32")
					domIPs = append(domIPs, ip4.String())
					resolvedCount++
				}
			}
			log.Printf("[split] Домен %s зарезолвлен в IP: %v", dom, domIPs)
		}
		log.Printf("[split] Домены: зарезолвлено %d IPv4-адресов", resolvedCount)
	}

	merged := mergeCIDRs(raw)
	log.Printf("[split] Итоговый split-список: %d непересекающихся диапазонов", len(merged))
	return merged
}

// buildLocalCidrs формирует список локальных сетей и адресов серверов,
// которые никогда не должны туннелироваться через VPN.
func buildLocalCidrs(serverHosts []string) []string {
	locals := []string{
		"127.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"169.254.0.0/16",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"224.0.0.0/4",
		"255.255.255.255/32",
	}

	for _, host := range serverHosts {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		ips, err := net.LookupHost(host)
		if err != nil {
			ips = []string{host}
		}
		for _, ip := range ips {
			if ipObj := net.ParseIP(ip); ipObj != nil && ipObj.To4() != nil {
				locals = append(locals, ipObj.To4().String()+"/32")
			}
		}
	}

	return mergeCIDRs(locals)
}

// parseTunIPv4Addrs извлекает список IPv4 CIDR-адресов из вывода `ip -4 -o addr show dev <tun>`.
func parseTunIPv4Addrs(out string) []string {
	var addrs []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i := 0; i < len(fields)-1; i++ {
			if fields[i] == "inet" {
				addrs = append(addrs, fields[i+1])
				break
			}
		}
	}
	return addrs
}

// syncTunIPv4 гарантирует, что wantCIDR является ЕДИНСТВЕННЫМ (primary) IPv4-адресом на TUN-интерфейсе.
// При hot-swap сервер может выдать новый IP в той же /24 подсети: простой `ip addr replace`
// добавляет его как `secondary`, из-за чего masquerade и локальные сокеты продолжают слать пакеты
// со старого (мёртвого) primary IP. Возвращает true, если адреса на интерфейсе были пересозданы.
func syncTunIPv4(dev, wantCIDR string) bool {
	out, err := exec.Command("ip", "-4", "-o", "addr", "show", "dev", dev).Output()
	if err == nil {
		cur := parseTunIPv4Addrs(string(out))
		if len(cur) == 1 && cur[0] == wantCIDR {
			return false
		}
		if len(cur) > 0 {
			log.Printf("[route] Смена IP на %s: %v -> %s (удаляем устаревший primary IP)", dev, cur, wantCIDR)
			runCmd("ip", "-4", "addr", "flush", "dev", dev)
		}
	}
	runCmd("ip", "addr", "replace", wantCIDR, "dev", dev)
	return true
}

// setupRouting настраивает виртуальный интерфейс TUN, маршруты в обход к серверу,
// правила маркировки split tunneling через nftables и policy routing (таблицы 100 и 200).
func setupRouting(cfg *Config, tun *tunDevice, info desktop.TunnelInfo, serverHosts []string, wan wanInfo) error {
	tunIP := cfg.TunIP
	prefix := 24
	if info.IP != "" {
		tunIP = info.IP
		if info.PrefixLen > 0 {
			prefix = info.PrefixLen
		}
	}
	if tunIP == "" {
		tunIP = "10.77.77.2"
	}

	mtu := cfg.TunMTU
	if info.MTU > 0 {
		mtu = int(info.MTU)
	}

	log.Printf("[route] Настройка интерфейса %s: IP=%s/%d, MTU=%d", tun.name, tunIP, prefix, mtu)

	// 1. Идемпотентный сброс предыдущих правил
	cleanupRouting(cfg, tun, serverHosts, wan)

	// 2. Поднять TUN-интерфейс и задать IP (удалив устаревший primary IP, если он остался)
	runCmd("ip", "link", "set", tun.name, "up", "mtu", fmt.Sprintf("%d", mtu))
	syncTunIPv4(tun.name, fmt.Sprintf("%s/%d", tunIP, prefix))

	// 3. Прямые host-маршруты к серверу через WAN (в таблице main)
	for _, host := range serverHosts {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		ips, err := net.LookupHost(host)
		if err != nil {
			ips = []string{host}
		}
		for _, ipStr := range ips {
			args := formatRouteArgs(ipStr+"/32", wan)
			if len(args) > 0 {
				runCmd("ip", args...)
			}
		}
	}

	// 4. Policy routing:
	// Таблица 100: маршрут по умолчанию через VPN TUN (mark 0x1)
	runCmd("ip", "route", "replace", "default", "dev", tun.name, "table", "100")

	// Таблица 200: маршрут по умолчанию через физический WAN (mark 0x2)
	wanArgs := formatRouteArgsTable("default", wan, "200")
	if len(wanArgs) > 0 {
		runCmd("ip", wanArgs...)
	}

	// 5. Правила ip rule:
	runCmd("ip", "rule", "add", "fwmark", "0x1", "table", "100", "pref", "10100")
	runCmd("ip", "rule", "add", "fwmark", "0x2", "table", "200", "pref", "10200")

	// 6. Включить IPv4 forwarding в ядре и увеличить максимальные буферы UDP-сокетов (без изменения rmem_default/wmem_default ради экономии RAM)
	_ = os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0644)
	_ = os.WriteFile("/proc/sys/net/core/rmem_max", []byte("4194304"), 0644)
	_ = os.WriteFile("/proc/sys/net/core/wmem_max", []byte("4194304"), 0644)

	// 7. Сборка split и локальных списков CIDR
	splitCIDRs := buildSplitCidrs(cfg)
	localCIDRs := buildLocalCidrs(serverHosts)

	lanIface := cfg.LanInterface
	if lanIface == "" {
		lanIface = "br-lan"
	}

	mode := "bypass"
	var tcpPorts, udpPorts []string
	portMode := ""
	if cfg.SplitTunnel != nil {
		if cfg.SplitTunnel.Mode != "" {
			mode = cfg.SplitTunnel.Mode
		}
		tcpPorts, udpPorts = cfg.SplitTunnel.GetSplitPorts()
		portMode = cfg.SplitTunnel.PortMode
	}

	opsec := cfg.GetOpSecOptions()
	antidpi := cfg.GetAntiDPIConfig()
	if !cfg.IsAntiDPIEnabled() {
		antidpi.Enabled = false
	}
	forceVPN := cfg.GetForceVPNOptions()
	psnProxy := cfg.GetPSNProxyOptions()
	splitDom := cfg.GetSplitDomainOptions()

	// Матчер «адрес идёт мимо VPN» для PSN-прокси (чужие домены на общих IP CDN)
	if mode == "only" {
		inSplit := newCIDRMatcher(splitCIDRs)
		currentDirectMatcher = func(ip net.IP) bool { return !inSplit(ip) }
	} else {
		currentDirectMatcher = newCIDRMatcher(splitCIDRs)
	}

	// 8. Настройка nftables правил маркировки и NAT
	if err := applySplitTunnelNftables(tun.name, lanIface, mode, localCIDRs, splitCIDRs, portMode, tcpPorts, udpPorts, opsec, antidpi, forceVPN, psnProxy, splitDom, cfg.DeviceRules); err != nil {
		log.Printf("[route] nftables ошибка: %v. Пробуем iptables fallback...", err)
		setupIptables(tun.name, lanIface, opsec)
	} else {
		if sd := activeSmartDNS.Load(); sd != nil {
			sd.ClearNftKnown()
		}
		if wan.iface != "" {
			// 8b. Аппаратный/программный nftables Flow Offload для прямого WAN/RuDirect трафика (AX3000T / AX3600)
			applyFlowOffloadNftables(lanIface, wan.iface, tun.name)
		}
	}

	// 9. Настройка Kill Switch (inet sirin_killswitch)
	if cfg.IsKillSwitchEnabled() {
		var allowedDest []string
		allowedDest = append(allowedDest, serverHosts...)
		allowedDest = append(allowedDest, cfg.KillSwitchExceptions...)
		allowedDest = append(allowedDest, getWanHostRoutes(wan.iface)...)
		if err := applyKillSwitchNftables(lanIface, wan.iface, mode, allowedDest); err != nil {
			log.Printf("[route] Ошибка настройки Kill Switch: %v", err)
		} else {
			log.Printf("[route] Kill Switch активирован (LAN: %s, WAN: %s, исключений: %d)", lanIface, wan.iface, len(mergeCIDRs(allowedDest)))
		}
	} else {
		log.Println("[route] Kill Switch отключен (kill_switch = false)")
		cleanupKillSwitch()
	}

	log.Printf("[route] Маршрутизация активирована (режим: %s, split_cidrs: %d, port_mode: %s, ports_tcp: %d, ports_udp: %d)",
		mode, len(splitCIDRs), portMode, len(tcpPorts), len(udpPorts))
	return nil
}

type pbrHealth struct {
	table100OK bool
	table200OK bool
	rule100OK  bool
	rule200OK  bool
	nftSirinOK bool
	nftKSOK    bool
}

func (h pbrHealth) allOK() bool {
	return h.table100OK && h.table200OK && h.rule100OK && h.rule200OK && h.nftSirinOK && h.nftKSOK
}

// evaluatePBRHealth проверяет целостность таблиц PBR (100/200), ip rule (10100/10200) и nftables по их выводам.
func evaluatePBRHealth(tunName string, curWan, prevWan wanInfo, table100Out, table200Out, rulesOut []byte, nftSirinOK, killSwitch, nftKSOK bool) pbrHealth {
	t100 := string(table100Out)
	t200 := string(table200Out)
	rules := string(rulesOut)

	h := pbrHealth{
		table100OK: strings.Contains(t100, "default") && (tunName == "" || strings.Contains(t100, tunName)),
		nftSirinOK: nftSirinOK,
		nftKSOK:    !killSwitch || (nftKSOK && (prevWan.iface == "" || curWan.iface == prevWan.iface)),
	}

	if curWan.iface != "" {
		hasDef := strings.Contains(t200, "default") && strings.Contains(t200, curWan.iface)
		if !isPointToPoint(curWan.iface) && curWan.gw != "" {
			hasDef = hasDef && strings.Contains(t200, curWan.gw)
		}
		h.table200OK = hasDef
	} else if curWan.gw != "" {
		h.table200OK = strings.Contains(t200, "default") && strings.Contains(t200, curWan.gw)
	} else {
		h.table200OK = true
	}

	for _, line := range strings.Split(rules, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "10100:") && strings.Contains(line, "100") {
			h.rule100OK = true
		}
		if strings.HasPrefix(line, "10200:") && strings.Contains(line, "200") {
			h.rule200OK = true
		}
	}
	return h
}

// reconcileRouting проверяет сохранность маршрутов PBR, правил ip rule и таблиц nftables
// (например, после переподключения PPPoE/DHCP WAN или перезагрузки fw4) и восстанавливает
// только потерянные элементы атомарно (ip route replace / транзакция nft -f -), НЕ вызывая cleanupRouting
// и не обрывая активные соединения LAN и туннеля.
func reconcileRouting(cfg *Config, tun *tunDevice, info desktop.TunnelInfo, serverHosts []string, prevWan wanInfo, forceHostUpdate ...bool) (wanInfo, bool, error) {
	force := len(forceHostUpdate) > 0 && forceHostUpdate[0]
	curWan := resolveEffectiveWan(cfg)
	if curWan.iface == "" && curWan.gw == "" {
		// Физический линк временно лежит (например, идёт переподключение PPPoE) — ничего не ломаем, ждём подъёма
		return prevWan, false, nil
	}

	t100Out, _ := exec.Command("ip", "-4", "route", "show", "table", "100").Output()
	t200Out, _ := exec.Command("ip", "-4", "route", "show", "table", "200").Output()
	rulesOut, _ := exec.Command("ip", "-4", "rule", "show").Output()
	nftSirinOK := exec.Command("nft", "list", "table", "ip", "sirin").Run() == nil
	ksEnabled := cfg.IsKillSwitchEnabled()
	nftKSOK := true
	if ksEnabled {
		nftKSOK = exec.Command("nft", "list", "table", "inet", "sirin_killswitch").Run() == nil
	}

	h := evaluatePBRHealth(tun.name, curWan, prevWan, t100Out, t200Out, rulesOut, nftSirinOK, ksEnabled, nftKSOK)
	if curWan == prevWan && h.allOK() && !force {
		return curWan, false, nil
	}

	tunIP := cfg.TunIP
	prefix := 24
	if info.IP != "" {
		tunIP = info.IP
		if info.PrefixLen > 0 {
			prefix = info.PrefixLen
		}
	}
	if tunIP == "" {
		tunIP = "10.77.77.2"
	}
	mtu := cfg.TunMTU
	if info.MTU > 0 {
		mtu = int(info.MTU)
	}

	runCmd("ip", "link", "set", tun.name, "up", "mtu", fmt.Sprintf("%d", mtu))
	ipChanged := syncTunIPv4(tun.name, fmt.Sprintf("%s/%d", tunIP, prefix))

	// Обновляем прямые /32 маршруты к серверам через актуальный WAN (ip route replace не рвёт сокеты)
	for _, host := range serverHosts {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		ips, err := net.LookupHost(host)
		if err != nil {
			ips = []string{host}
		}
		for _, ipStr := range ips {
			if args := formatRouteArgs(ipStr+"/32", curWan); len(args) > 0 {
				runCmd("ip", args...)
			}
		}
	}

	if !h.table100OK || ipChanged {
		runCmd("ip", "route", "replace", "default", "dev", tun.name, "table", "100")
	}
	if !h.table200OK || curWan != prevWan {
		if wanArgs := formatRouteArgsTable("default", curWan, "200"); len(wanArgs) > 0 {
			runCmd("ip", wanArgs...)
		}
	}
	if !h.rule100OK {
		runCmd("ip", "rule", "add", "fwmark", "0x1", "table", "100", "pref", "10100")
	}
	if !h.rule200OK {
		runCmd("ip", "rule", "add", "fwmark", "0x2", "table", "200", "pref", "10200")
	}

	lanIface := cfg.LanInterface
	if lanIface == "" {
		lanIface = "br-lan"
	}
	mode := "bypass"
	var tcpPorts, udpPorts []string
	portMode := ""
	if cfg.SplitTunnel != nil {
		if cfg.SplitTunnel.Mode != "" {
			mode = cfg.SplitTunnel.Mode
		}
		tcpPorts, udpPorts = cfg.SplitTunnel.GetSplitPorts()
		portMode = cfg.SplitTunnel.PortMode
	}

	if !h.nftSirinOK || force {
		splitCIDRs := buildSplitCidrs(cfg)
		localCIDRs := buildLocalCidrs(serverHosts)
		opsec := cfg.GetOpSecOptions()
		antidpi := cfg.GetAntiDPIConfig()
		if !cfg.IsAntiDPIEnabled() {
			antidpi.Enabled = false
		}
		forceVPN := cfg.GetForceVPNOptions()
		psnProxy := cfg.GetPSNProxyOptions()
		splitDom := cfg.GetSplitDomainOptions()

		atomicRules := "table ip sirin {}\nflush table ip sirin\n" +
			generateNftablesRules(tun.name, lanIface, mode, localCIDRs, splitCIDRs, portMode, tcpPorts, udpPorts, opsec, antidpi, forceVPN, psnProxy, splitDom, cfg.DeviceRules)
		cmd := exec.Command("nft", "-f", "-")
		cmd.Stdin = strings.NewReader(atomicRules)
		if out, err := cmd.CombinedOutput(); err != nil {
			log.Printf("[route] Ошибка атомарного восстановления таблицы ip sirin: %v (%s)", err, strings.TrimSpace(string(out)))
		} else if sd := activeSmartDNS.Load(); sd != nil {
			sd.ClearNftKnown()
		}
	}

	if curWan.iface != "" && (curWan.iface != prevWan.iface || !h.nftSirinOK) {
		applyFlowOffloadNftables(lanIface, curWan.iface, tun.name)
	}

	if ksEnabled && (!h.nftKSOK || curWan.iface != prevWan.iface || force) {
		var allowedDest []string
		allowedDest = append(allowedDest, serverHosts...)
		allowedDest = append(allowedDest, cfg.KillSwitchExceptions...)
		allowedDest = append(allowedDest, getWanHostRoutes(curWan.iface)...)
		atomicKS := "table inet sirin_killswitch {}\nflush table inet sirin_killswitch\n" +
			generateKillSwitchNftablesRules(lanIface, curWan.iface, mode, allowedDest)
		cmd := exec.Command("nft", "-f", "-")
		cmd.Stdin = strings.NewReader(atomicKS)
		if out, err := cmd.CombinedOutput(); err != nil {
			log.Printf("[route] Ошибка атомарного восстановления Kill Switch: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}

	log.Printf("[route] PBR-маршруты синхронизированы без разрыва сессии (WAN: iface=%s, gw=%s)", curWan.iface, curWan.gw)
	return curWan, true, nil
}

// applySplitTunnelNftables создаёт таблицу ip sirin с наборами local_cidrs, split_cidrs, antidpi_cidrs,
// split_ports_tcp/udp (при наличии), цепочками маркировки prerouting (для LAN) и output (для роутера),
// а также цепочками NAT, Forward, Anti-DPI и OpSec-маскировки (нормализация TTL, перехват DNS).
func applySplitTunnelNftables(tunName, lanIface, mode string, localCIDRs, splitCIDRs []string, portMode string, tcpPorts, udpPorts []string, options ...interface{}) error {
	rules := generateNftablesRules(tunName, lanIface, mode, localCIDRs, splitCIDRs, portMode, tcpPorts, udpPorts, options...)

	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("nft apply: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// generateNftablesRules генерирует конфигурацию nftables для split tunneling по IP и портам,
// а также правила Anti-DPI (YouTube/Discord) и OpSec (нормализация TTL, TCP MSS clamping, перехват DNS, блокировка DoT).
func generateNftablesRules(tunName, lanIface, mode string, localCIDRs, splitCIDRs []string, portMode string, tcpPorts, udpPorts []string, options ...interface{}) string {
	opsecOpts := DefaultOpSecOptions()
	antidpiOpts := DefaultAntiDPIConfig()
	var forceVPNOpts ForceVPNOptions
	var psnOpts PSNProxyOptions
	var splitDomOpts SplitDomainOptions
	var deviceRules []DeviceRule

	for _, opt := range options {
		switch v := opt.(type) {
		case []DeviceRule:
			deviceRules = v
		case PSNProxyOptions:
			psnOpts = v
		case SplitDomainOptions:
			splitDomOpts = v
		case OpSecOptions:
			opsecOpts = v
		case []OpSecOptions:
			if len(v) > 0 {
				opsecOpts = v[0]
			}
		case AntiDPIConfig:
			antidpiOpts = v
		case []AntiDPIConfig:
			if len(v) > 0 {
				antidpiOpts = v[0]
			}
		case ForceVPNOptions:
			forceVPNOpts = v
		case []ForceVPNOptions:
			if len(v) > 0 {
				forceVPNOpts = v[0]
			}
		}
	}

	var b strings.Builder

	b.WriteString("table ip sirin {\n")

	// Set local_cidrs
	b.WriteString("    set local_cidrs {\n")
	b.WriteString("        type ipv4_addr\n")
	b.WriteString("        flags interval\n")
	if len(localCIDRs) > 0 {
		b.WriteString(fmt.Sprintf("        elements = { %s }\n", strings.Join(localCIDRs, ", ")))
	}
	b.WriteString("    }\n")

	// Set direct_wan_static (статические IPv4 для прямого выхода в WAN: AI Unlocker и др.)
	if len(AIUnlockerDirectWANStaticCIDRs) > 0 {
		b.WriteString("    set direct_wan_static {\n")
		b.WriteString("        type ipv4_addr\n")
		b.WriteString("        flags interval\n")
		b.WriteString(fmt.Sprintf("        elements = { %s }\n", strings.Join(AIUnlockerDirectWANStaticCIDRs, ", ")))
		b.WriteString("    }\n")
	}

	// Set direct_wan_cidrs (AI Unlocker *.nova-app.eu / *.nova.gratis, CDN загрузок PS5 dl.playstation.net — всегда напрямую через WAN 0x2)
	b.WriteString("    set direct_wan_cidrs {\n")
	b.WriteString("        type ipv4_addr\n")
	b.WriteString("        flags interval, timeout\n")
	b.WriteString("        timeout 12h\n")
	b.WriteString("        gc-interval 5m\n")
	b.WriteString("    }\n")

	// Set split_cidrs
	b.WriteString("    set split_cidrs {\n")
	b.WriteString("        type ipv4_addr\n")
	b.WriteString("        flags interval\n")
	if len(splitCIDRs) > 0 {
		b.WriteString(fmt.Sprintf("        elements = { %s }\n", strings.Join(splitCIDRs, ", ")))
	}
	b.WriteString("    }\n")

	// Set split_domain_cidrs (всегда объявляется пустым, чтобы атомарные батчи nft -f - не падали при динамическом переключении)
	b.WriteString("    set split_domain_cidrs {\n")
	b.WriteString("        type ipv4_addr\n")
	b.WriteString("        flags interval, timeout\n")
	b.WriteString("        timeout 1h\n")
	b.WriteString("        gc-interval 5m\n")
	b.WriteString("    }\n")

	// Set doh_resolvers (блокировка обхода локального DNS через браузерный DoH на 443)
	if opsecOpts.BlockDoH {
		b.WriteString("    set doh_resolvers {\n")
		b.WriteString("        type ipv4_addr\n")
		b.WriteString("        flags interval\n")
		b.WriteString(fmt.Sprintf("        elements = { %s }\n", strings.Join(KnownPublicDoHResolvers, ", ")))
		b.WriteString("    }\n")
	}

	// Set antidpi_cidrs (всегда объявляется, чтобы атомарные батчи nft -f - не падали при динамическом переключении)
	// timeout 5m + gc-interval 1m — элементы автоматически устаревают,
	// это предотвращает накопление устаревших CDN-адресов YouTube/Discord.
	b.WriteString("    set antidpi_cidrs {\n")
	b.WriteString("        type ipv4_addr\n")
	b.WriteString("        flags interval, timeout\n")
	b.WriteString("        timeout 5m\n")
	b.WriteString("        gc-interval 1m\n")
	b.WriteString("    }\n")

	if forceVPNOpts.Enabled && len(forceVPNOpts.StaticCIDRs) > 0 {
		b.WriteString("    set force_vpn_static {\n")
		b.WriteString("        type ipv4_addr\n")
		b.WriteString("        flags interval\n")
		b.WriteString(fmt.Sprintf("        elements = { %s }\n", strings.Join(forceVPNOpts.StaticCIDRs, ", ")))
		b.WriteString("    }\n")
	}

	// Set force_vpn_cidrs (всегда объявляется, чтобы динамические правила SmartDNS/Web UI и батчи nft -f - всегда применялись)
	b.WriteString("    set force_vpn_cidrs {\n")
	b.WriteString("        type ipv4_addr\n")
	b.WriteString("        flags interval, timeout\n")
	b.WriteString("        timeout 1h\n")
	b.WriteString("        gc-interval 5m\n")
	b.WriteString("    }\n")

	// Set psn_proxy_cidrs (наполняется DNS-форвардером PSN-прокси)
	if psnOpts.Enabled {
		b.WriteString("    set psn_proxy_cidrs {\n")
		b.WriteString("        type ipv4_addr\n")
		b.WriteString("        flags interval, timeout\n")
		b.WriteString("        timeout 12h\n")
		b.WriteString("        gc-interval 5m\n")
		b.WriteString("    }\n")
	}

	// Set split_ports_tcp (если заданы TCP порты)
	if len(tcpPorts) > 0 {
		b.WriteString("    set split_ports_tcp {\n")
		b.WriteString("        type inet_service\n")
		b.WriteString("        flags interval\n")
		b.WriteString(fmt.Sprintf("        elements = { %s }\n", strings.Join(tcpPorts, ", ")))
		b.WriteString("    }\n")
	}

	// Set split_ports_udp (если заданы UDP порты)
	if len(udpPorts) > 0 {
		b.WriteString("    set split_ports_udp {\n")
		b.WriteString("        type inet_service\n")
		b.WriteString("        flags interval\n")
		b.WriteString(fmt.Sprintf("        elements = { %s }\n", strings.Join(udpPorts, ", ")))
		b.WriteString("    }\n")
	}

	modeRules := generateNftablesModeRulesExt(mode, portMode, tcpPorts, udpPorts, splitDomOpts.Enabled)

	// Chain dstnat (Anti-DNS-Leak и Anti-DPI Transparent Proxy)
	hasDstnat := opsecOpts.InterceptDNS || antidpiOpts.Enabled || psnOpts.Enabled
	if hasDstnat {
		b.WriteString("    chain dstnat {\n")
		b.WriteString("        type nat hook prerouting priority dstnat; policy accept;\n")
		if len(AIUnlockerDirectWANStaticCIDRs) > 0 {
			b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @direct_wan_static return\n", lanIface))
		}
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @direct_wan_cidrs return\n", lanIface))
		if psnOpts.Enabled {
			// PSN-прокси имеет наивысший приоритет: раньше force_vpn и Anti-DPI
			b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @psn_proxy_cidrs tcp dport { 80, 443 } redirect to :%d\n", lanIface, psnOpts.ListenPort))
		}
		if antidpiOpts.Enabled {
			for _, dr := range deviceRules {
				if mac, err := normalizeMAC(dr.MAC); err == nil && (dr.Policy == "vpn" || dr.Policy == "direct") {
					b.WriteString(fmt.Sprintf("        iifname \"%s\" ether saddr %s return\n", lanIface, mac))
				}
			}
			if forceVPNOpts.Enabled && len(forceVPNOpts.StaticCIDRs) > 0 {
				b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @force_vpn_static return\n", lanIface))
			}
			if forceVPNOpts.Enabled && forceVPNOpts.HasDomains {
				b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @force_vpn_cidrs return\n", lanIface))
			}
			b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @antidpi_cidrs tcp dport { 80, 443 } redirect to :%d\n", lanIface, antidpiOpts.Port))
		}
		if opsecOpts.InterceptDNS {
			b.WriteString(fmt.Sprintf("        iifname \"%s\" udp dport 53 redirect to :53\n", lanIface))
			b.WriteString(fmt.Sprintf("        iifname \"%s\" tcp dport 53 redirect to :53\n", lanIface))
		}
		b.WriteString("    }\n")
	}

	// Chain input (защита встроенного Web UI :8090 и портов transparent proxy от внешних подключений из WAN)
	b.WriteString("    chain input {\n")
	b.WriteString("        type filter hook input priority 0; policy accept;\n")
	ports := []int{DefaultWebUIPort}
	if antidpiOpts.Enabled {
		ports = append(ports, antidpiOpts.Port)
	}
	if psnOpts.Enabled {
		ports = append(ports, psnOpts.ListenPort)
	}
	for _, p := range ports {
		b.WriteString(fmt.Sprintf("        iifname \"%s\" tcp dport %d accept\n", lanIface, p))
		b.WriteString(fmt.Sprintf("        iifname \"lo\" tcp dport %d accept\n", p))
		b.WriteString(fmt.Sprintf("        tcp dport %d drop\n", p))
	}
	b.WriteString("    }\n")

	// Chain prerouting (только для клиентов локальной сети lanIface!)
	// Входящие пакеты из WAN/PPPoE не должны маркироваться, чтобы ответный трафик
	// возвращался в LAN через таблицу main, а не отправлялся обратно в WAN/TUN.
	// priority -90 (после dstnat -100, до filter 0): чтобы ct status dnat уже сработал для перенаправленного трафика.
	b.WriteString("    chain prerouting {\n")
	b.WriteString("        type filter hook prerouting priority -90; policy accept;\n")
	b.WriteString(fmt.Sprintf("        iifname != \"%s\" return\n", lanIface))
	b.WriteString("        ip daddr @local_cidrs return\n")
	// Зарубежный STUN (PlayStation NAT check 3478-3480 / WebRTC) направляем через VPN (0x1),
	// чтобы ТСПУ не блокировал AWS UDP-ответы и не вызывал «Тип NAT: сбой» на PS4/PS5 даже при прямом WAN.
	if mode != "only" && len(splitCIDRs) > 0 {
		b.WriteString("        ip daddr != @split_cidrs udp dport { 3478, 3479, 3480 } meta mark set 0x00000001 return\n")
	} else {
		b.WriteString("        udp dport { 3478, 3479, 3480 } meta mark set 0x00000001 return\n")
	}
	for _, dr := range deviceRules {
		mac, err := normalizeMAC(dr.MAC)
		if err != nil {
			continue
		}
		switch dr.Policy {
		case "vpn":
			b.WriteString(fmt.Sprintf("        ether saddr %s meta mark set 0x00000001 return\n", mac))
		case "direct":
			b.WriteString(fmt.Sprintf("        ether saddr %s meta mark set 0x00000002 return\n", mac))
		}
	}
	b.WriteString("        ct status dnat meta mark set 0x00000002 return\n")
	if len(AIUnlockerDirectWANStaticCIDRs) > 0 {
		b.WriteString("        ip daddr @direct_wan_static meta mark set 0x00000002 return\n")
	}
	b.WriteString("        ip daddr @direct_wan_cidrs meta mark set 0x00000002 return\n")
	if forceVPNOpts.Enabled && len(forceVPNOpts.StaticCIDRs) > 0 {
		b.WriteString("        ip daddr @force_vpn_static meta mark set 0x00000001 return\n")
	}
	if forceVPNOpts.Enabled && forceVPNOpts.HasDomains {
		b.WriteString("        ip daddr @force_vpn_cidrs meta mark set 0x00000001 return\n")
	}
	if antidpiOpts.Enabled {
		// Голосовые UDP-каналы Discord / WebRTC (19294-19344, 50000-50100) направляем через VPN (0x1),
		// чтобы они не зависали в «RTC Connecting» при попадании IP в @antidpi_cidrs.
		b.WriteString("        ip daddr @antidpi_cidrs udp dport { 19294-19344, 50000-50100 } meta mark set 0x00000001 return\n")
		b.WriteString("        ip daddr @antidpi_cidrs meta mark set 0x00000002 return\n")
	}
	if opsecOpts.StunViaVPN {
		if mode != "only" && len(splitCIDRs) > 0 {
			b.WriteString("        ip daddr != @split_cidrs udp dport { 3478, 5349, 19302 } meta mark set 0x00000001 return\n")
		} else {
			b.WriteString("        udp dport { 3478, 5349, 19302 } meta mark set 0x00000001 return\n")
		}
	}
	b.WriteString(modeRules)
	b.WriteString("    }\n")

	// Chain output (для локальных процессов роутера: dnsmasq, curl и т.д.)
	b.WriteString("    chain output {\n")
	b.WriteString("        type route hook output priority mangle; policy accept;\n")
	b.WriteString("        meta mark 0x00000002 return\n") // Protector VPN-сокета и прямой WAN-сокет уже имеют mark 0x2
	b.WriteString("        meta mark 0x00000001 return\n") // Явный VPN-сокет (fallback) уже имеет mark 0x1
	b.WriteString("        ip daddr @local_cidrs return\n")
	if len(AIUnlockerDirectWANStaticCIDRs) > 0 {
		b.WriteString("        ip daddr @direct_wan_static meta mark set 0x00000002 return\n")
	}
	b.WriteString("        ip daddr @direct_wan_cidrs meta mark set 0x00000002 return\n")
	if forceVPNOpts.Enabled && len(forceVPNOpts.StaticCIDRs) > 0 {
		b.WriteString("        ip daddr @force_vpn_static meta mark set 0x00000001 return\n")
	}
	if forceVPNOpts.Enabled && forceVPNOpts.HasDomains {
		b.WriteString("        ip daddr @force_vpn_cidrs meta mark set 0x00000001 return\n")
	}
	if antidpiOpts.Enabled {
		// Голосовые UDP-каналы Discord / WebRTC (19294-19344, 50000-50100) направляем через VPN (0x1),
		// чтобы они не зависали в «RTC Connecting» при попадании IP в @antidpi_cidrs.
		b.WriteString("        ip daddr @antidpi_cidrs udp dport { 19294-19344, 50000-50100 } meta mark set 0x00000001 return\n")
		b.WriteString("        ip daddr @antidpi_cidrs meta mark set 0x00000002 return\n")
	}
	if opsecOpts.StunViaVPN {
		if mode != "only" && len(splitCIDRs) > 0 {
			b.WriteString("        ip daddr != @split_cidrs udp dport { 3478, 5349, 19302 } meta mark set 0x00000001 return\n")
		} else {
			b.WriteString("        udp dport { 3478, 5349, 19302 } meta mark set 0x00000001 return\n")
		}
	}
	b.WriteString(modeRules)
	b.WriteString("    }\n")

	// Chain postrouting_mangle (OpSec по Vektor T13: нормализация TTL и TCP MSS clamping на выходе из туннеля)
	if opsecOpts.NormalizeTTL {
		targetTTL := opsecOpts.TargetTTL
		if targetTTL <= 0 || targetTTL > 255 {
			targetTTL = 64
		}
		b.WriteString("    chain postrouting_mangle {\n")
		b.WriteString("        type filter hook postrouting priority mangle; policy accept;\n")
		if !strings.EqualFold(opsecOpts.TTLMode, "preserve") {
			b.WriteString(fmt.Sprintf("        oifname \"%s\" ip ttl set %d\n", tunName, targetTTL))
		}
		b.WriteString(fmt.Sprintf("        oifname \"%s\" tcp flags syn tcp option maxseg size set rt mtu\n", tunName))
		b.WriteString("    }\n")
	}

	// Chain postrouting (NAT masquerade на tun0)
	b.WriteString("    chain postrouting {\n")
	b.WriteString("        type nat hook postrouting priority 100; policy accept;\n")
	b.WriteString(fmt.Sprintf("        oifname \"%s\" masquerade\n", tunName))
	b.WriteString("    }\n")

	// Chain forward (фильтрация LAN -> TUN + блокировка DoT + локальный отказ QUIC)
	b.WriteString("    chain forward {\n")
	b.WriteString("        type filter hook forward priority 0; policy accept;\n")
	if psnOpts.Enabled {
		// QUIC к адресам PSN режем, чтобы клиент перешёл на TCP и попал в прокси
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @psn_proxy_cidrs udp dport 443 reject\n", lanIface))
	}
	if forceVPNOpts.Enabled && len(forceVPNOpts.StaticCIDRs) > 0 {
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @force_vpn_static oifname \"%s\" accept\n", lanIface, tunName))
	}
	if forceVPNOpts.Enabled && forceVPNOpts.HasDomains {
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @force_vpn_cidrs oifname \"%s\" accept\n", lanIface, tunName))
	}
	if antidpiOpts.Enabled && antidpiOpts.QUICReject {
		// Шлюз на VPS также отклоняет udp dport 443 на sirin0; локальный reject на роутере
		// мгновенно возвращает LAN-клиентам (Android TV / YouTube / Cronet) ICMP Port Unreachable
		// вместо зависания [UNREPLIED] QUIC-сессий и ошибки «нет подключения».
		b.WriteString(fmt.Sprintf("        iifname \"%s\" oifname \"%s\" udp dport 443 reject\n", lanIface, tunName))
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @antidpi_cidrs udp dport 443 reject\n", lanIface))
	}
	if opsecOpts.BlockDoT {
		b.WriteString(fmt.Sprintf("        iifname \"%s\" tcp dport 853 reject\n", lanIface))
		b.WriteString(fmt.Sprintf("        iifname \"%s\" udp dport 853 reject\n", lanIface))
	}
	if opsecOpts.BlockDoH {
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @doh_resolvers tcp dport 443 reject with tcp reset\n", lanIface))
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip daddr @doh_resolvers udp dport 443 reject\n", lanIface))
	}
	b.WriteString(fmt.Sprintf("        iifname \"%s\" oifname \"%s\" accept\n", lanIface, tunName))
	b.WriteString(fmt.Sprintf("        iifname \"%s\" oifname \"%s\" ct state established,related accept\n", tunName, lanIface))
	b.WriteString("    }\n")

	b.WriteString("}\n")
	b.WriteString("table inet sirin_opsec {\n")
	// Защита от CVE-2026-139281 (усечение смещения IPv6 Extension Headers в nf_conntrack):
	// сбрасываем фрагментированный IPv6 (Next Header 44 = Fragment Header) на priority -300 (raw),
	// строго внутри dual-stack таблицы table inet (никогда в table ip sirin!).
	b.WriteString("    chain raw_ipv6_guard {\n")
	b.WriteString("        type filter hook prerouting priority -300; policy accept;\n")
	b.WriteString("        ip6 nexthdr 44 drop\n")
	b.WriteString("    }\n")
	b.WriteString("    chain forward {\n")
	b.WriteString("        type filter hook forward priority 0; policy accept;\n")
	if opsecOpts.BlockDoT {
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip6 daddr ::/0 tcp dport 853 reject\n", lanIface))
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip6 daddr ::/0 udp dport 853 reject\n", lanIface))
	}
	if opsecOpts.InterceptDNS {
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip6 daddr ::/0 tcp dport 53 reject\n", lanIface))
		b.WriteString(fmt.Sprintf("        iifname \"%s\" ip6 daddr ::/0 udp dport 53 reject\n", lanIface))
	}
	// VPN-туннель sirin0 работает только по IPv4: мгновенно отклоняем внешний IPv6 из LAN,
	// чтобы YouTube, Instagram и Google/Antigravity не утекали в WAN по IPv6 (под ТСПУ),
	// а за <1 мс переключались на IPv4 внутри туннеля.
	b.WriteString(fmt.Sprintf("        iifname \"%s\" ip6 daddr != { fe80::/10, fc00::/7, ff00::/8 } meta l4proto tcp reject with tcp reset\n", lanIface))
	b.WriteString(fmt.Sprintf("        iifname \"%s\" ip6 daddr != { fe80::/10, fc00::/7, ff00::/8 } reject\n", lanIface))
	b.WriteString("    }\n")
	b.WriteString("}\n")
	return b.String()
}

// generateNftablesModeRules формирует правила маркировки с учетом IP split tunneling и портов.
func generateNftablesModeRules(mode, portMode string, tcpPorts, udpPorts []string) string {
	return generateNftablesModeRulesExt(mode, portMode, tcpPorts, udpPorts, false)
}

// generateNftablesModeRulesExt формирует правила маркировки с учетом статического (@split_cidrs)
// и динамического (@split_domain_cidrs) split tunneling и портов.
func generateNftablesModeRulesExt(mode, portMode string, tcpPorts, udpPorts []string, hasSplitDomains bool) string {
	hasPorts := len(tcpPorts) > 0 || len(udpPorts) > 0
	hasTCP := len(tcpPorts) > 0
	hasUDP := len(udpPorts) > 0

	var b strings.Builder

	writeSplitIPMark := func(markHex string) {
		b.WriteString(fmt.Sprintf("        ip daddr @split_cidrs meta mark set %s return\n", markHex))
		if hasSplitDomains {
			b.WriteString(fmt.Sprintf("        ip daddr @split_domain_cidrs meta mark set %s return\n", markHex))
		}
	}

	if !hasPorts {
		// Классический режим по IP/доменам (обратная совместимость)
		if mode == "only" {
			writeSplitIPMark("0x00000001")
			b.WriteString("        meta mark set 0x00000002\n")
		} else {
			writeSplitIPMark("0x00000002")
			b.WriteString("        meta mark set 0x00000001\n")
		}
		return b.String()
	}

	// Разделение по портам активно
	if portMode == "bypass" {
		// Режим исключения портов из VPN (например, Gaming Bypass):
		// 1. Указанные порты направляются напрямую в WAN (0x2)
		if hasTCP {
			b.WriteString("        tcp dport @split_ports_tcp meta mark set 0x00000002 return\n")
		}
		if hasUDP {
			b.WriteString("        udp dport @split_ports_udp meta mark set 0x00000002 return\n")
		}
		// 2. Для остальных портов применяются правила IP-режима:
		if mode == "only" {
			writeSplitIPMark("0x00000001")
			b.WriteString("        meta mark set 0x00000002\n")
		} else {
			writeSplitIPMark("0x00000002")
			b.WriteString("        meta mark set 0x00000001\n")
		}
	} else {
		// Режим "only": только указанные порты могут направляться в VPN,
		// всё остальное (другие порты, не-TCP/UDP) идёт напрямую в WAN (0x2).
		if mode == "only" {
			// В режиме only: трафик должен соответствовать split_cidrs/split_domain_cidrs И split_ports
			if hasTCP {
				b.WriteString("        ip daddr @split_cidrs tcp dport @split_ports_tcp meta mark set 0x00000001 return\n")
				if hasSplitDomains {
					b.WriteString("        ip daddr @split_domain_cidrs tcp dport @split_ports_tcp meta mark set 0x00000001 return\n")
				}
			}
			if hasUDP {
				b.WriteString("        ip daddr @split_cidrs udp dport @split_ports_udp meta mark set 0x00000001 return\n")
				if hasSplitDomains {
					b.WriteString("        ip daddr @split_domain_cidrs udp dport @split_ports_udp meta mark set 0x00000001 return\n")
				}
			}
			b.WriteString("        meta mark set 0x00000002\n")
		} else {
			// В режиме bypass: RuDirect/split_cidrs/split_domain_cidrs идут в WAN (0x2),
			// а для остальных адресов в VPN идут ТОЛЬКО указанные порты
			writeSplitIPMark("0x00000002")
			if hasTCP {
				b.WriteString("        tcp dport @split_ports_tcp meta mark set 0x00000001 return\n")
			}
			if hasUDP {
				b.WriteString("        udp dport @split_ports_udp meta mark set 0x00000001 return\n")
			}
			b.WriteString("        meta mark set 0x00000002\n")
		}
	}

	return b.String()
}

func cleanupRouting(cfg *Config, tun *tunDevice, serverHosts []string, wan wanInfo) {
	log.Println("[route] Сброс маршрутов, ip rule и nftables...")

	// 1. Удалить nftables таблицы (ip sirin и inet sirin_opsec)
	_ = exec.Command("nft", "delete", "table", "ip", "sirin").Run()
	_ = exec.Command("nft", "delete", "table", "ip", "sirin_offload").Run()
	_ = exec.Command("nft", "delete", "table", "inet", "sirin_opsec").Run()

	// 2. Удалить ip rule для таблиц 100 и 200
	_ = exec.Command("ip", "rule", "del", "pref", "10100").Run()
	_ = exec.Command("ip", "rule", "del", "pref", "10200").Run()

	// 3. Очистить таблицы маршрутизации 100 и 200
	_ = exec.Command("ip", "route", "flush", "table", "100").Run()
	_ = exec.Command("ip", "route", "flush", "table", "200").Run()

	// 4. Очистить legacy маршруты в table main
	runCmd("ip", "route", "del", "0.0.0.0/1")
	runCmd("ip", "route", "del", "128.0.0.0/1")

	// 5. Удалить host-маршруты к серверам в table main
	for _, host := range serverHosts {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		ips, err := net.LookupHost(host)
		if err != nil {
			ips = []string{host}
		}
		for _, ipStr := range ips {
			runCmd("ip", "route", "del", ipStr+"/32")
		}
	}

	// 6. Удалить iptables fallback правила (если использовались)
	lanIface := cfg.LanInterface
	if lanIface == "" {
		lanIface = "br-lan"
	}
	_ = exec.Command("iptables", "-t", "nat", "-D", "POSTROUTING", "-o", tun.name, "-j", "MASQUERADE").Run()
	_ = exec.Command("iptables", "-D", "FORWARD", "-i", lanIface, "-o", tun.name, "-j", "ACCEPT").Run()
	_ = exec.Command("iptables", "-D", "FORWARD", "-i", tun.name, "-o", lanIface, "-m", "state", "--state", "ESTABLISHED,RELATED", "-j", "ACCEPT").Run()
	_ = exec.Command("iptables", "-t", "nat", "-D", "PREROUTING", "-i", lanIface, "-p", "udp", "--dport", "53", "-j", "REDIRECT", "--to-ports", "53").Run()
	_ = exec.Command("iptables", "-t", "nat", "-D", "PREROUTING", "-i", lanIface, "-p", "tcp", "--dport", "53", "-j", "REDIRECT", "--to-ports", "53").Run()
	_ = exec.Command("iptables", "-D", "FORWARD", "-i", lanIface, "-p", "tcp", "--dport", "853", "-j", "REJECT").Run()
	_ = exec.Command("iptables", "-D", "FORWARD", "-i", lanIface, "-p", "udp", "--dport", "853", "-j", "REJECT").Run()
	_ = exec.Command("ip6tables", "-D", "FORWARD", "-i", lanIface, "-p", "tcp", "--dport", "853", "-j", "REJECT").Run()
	_ = exec.Command("ip6tables", "-D", "FORWARD", "-i", lanIface, "-p", "udp", "--dport", "853", "-j", "REJECT").Run()
	_ = exec.Command("iptables", "-t", "mangle", "-D", "POSTROUTING", "-o", tun.name, "-j", "TTL", "--ttl-set", "64").Run()
	_ = exec.Command("iptables", "-t", "mangle", "-D", "POSTROUTING", "-o", tun.name, "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--clamp-mss-to-pmtu").Run()
	// Примечание: inet sirin_killswitch НЕ удаляется при cleanupRouting() (переподключении),
	// а снимается только явно при выключении Kill Switch или остановке сервиса (SIGINT/SIGTERM).
}

// getWanHostRoutes возвращает список IPv4 хост-маршрутов (/32), привязанных к WAN-интерфейсу.
func getWanHostRoutes(wanIface string) []string {
	if wanIface == "" {
		return nil
	}
	out, err := exec.Command("ip", "route", "show", "dev", wanIface).Output()
	if err != nil {
		return nil
	}
	var hosts []string
	lines := strings.Split(string(out), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "default") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 0 {
			target := fields[0]
			ipStr := strings.TrimSuffix(target, "/32")
			if ip := net.ParseIP(ipStr); ip != nil && ip.To4() != nil {
				hosts = append(hosts, ip.To4().String())
			}
		}
	}
	return hosts
}

// applyKillSwitchNftables создаёт таблицу inet sirin_killswitch для блокировки утечек в WAN.
func applyKillSwitchNftables(lanIface, wanIface, mode string, allowedDest []string) error {
	rules := "table inet sirin_killswitch {}\nflush table inet sirin_killswitch\n" +
		generateKillSwitchNftablesRules(lanIface, wanIface, mode, allowedDest)

	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("nft apply killswitch: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// cleanupKillSwitch удаляет таблицу inet sirin_killswitch.
func cleanupKillSwitch() {
	_ = exec.Command("nft", "delete", "table", "inet", "sirin_killswitch").Run()
}

// generateKillSwitchNftablesRules генерирует конфигурацию nftables для Kill Switch.
// ВАЖНО: priority 10 (выше чем 0 у sirin/forward) гарантирует что kill switch
// проверяет mark ПОСЛЕ того, как цепочка sirin/prerouting (mangle, priority -150)
// уже выставила mark 0x1 или 0x2. Без этого возможен race condition между
// таблицами с одинаковым priority.
func generateKillSwitchNftablesRules(lanIface, wanIface, mode string, allowedDest []string) string {
	if lanIface == "" {
		lanIface = "br-lan"
	}
	if wanIface == "" {
		wanIface = "pppoe-wan"
	}

	var b strings.Builder
	b.WriteString("table inet sirin_killswitch {\n")

	validDest := mergeCIDRs(allowedDest)
	if len(validDest) > 0 {
		b.WriteString("    set allowed_dest {\n")
		b.WriteString("        type ipv4_addr\n")
		b.WriteString("        flags interval\n")
		b.WriteString(fmt.Sprintf("        elements = { %s }\n", strings.Join(validDest, ", ")))
		b.WriteString("    }\n")
	}

	b.WriteString("    chain forward {\n")
	// priority 10: выше чем sirin/forward (priority 0), чтобы mark уже был выставлен
	b.WriteString("        type filter hook forward priority 10; policy accept;\n")
	b.WriteString(fmt.Sprintf("        iifname != \"%s\" accept\n", lanIface))
	b.WriteString(fmt.Sprintf("        oifname != \"%s\" accept\n", wanIface))
	// Блокируем IPv6-утечки LAN -> WAN, так как туннель sirin0 работает только по IPv4.
	// ВАЖНО: в nftables (Linux 6.12 / OpenWrt 25.12) правило "meta nfproto ipv6 meta l4proto tcp reject with tcp reset"
	// оптимизируется ядром с потерей "meta nfproto ipv6", что убивает весь IPv4 TCP в WAN (RuDirect/AntiDPI)!
	// TCP RST для IPv6 уже отправляет таблица inet sirin_opsec (priority 0) через явный "ip6 daddr != ...",
	// поэтому в Kill Switch (priority 10) достаточно чистого "meta nfproto ipv6 drop".
	b.WriteString("        meta nfproto ipv6 drop\n")
	if len(validDest) > 0 {
		b.WriteString("        ip daddr @allowed_dest accept\n")
	}
	// Трафик, явно направленный в обход VPN через таблицу 200 (марка 0x2), разрешён в WAN:
	// в режиме bypass это RuDirect/исключения, в режиме only — весь трафик вне split-списка
	b.WriteString("        meta mark 0x00000002 accept\n")
	b.WriteString("        meta l4proto tcp reject with tcp reset\n")
	b.WriteString("        drop\n")
	b.WriteString("    }\n")
	b.WriteString("}\n")

	return b.String()
}

func setupIptables(tunName, lanIface string, opsec ...OpSecOptions) {
	opts := DefaultOpSecOptions()
	if len(opsec) > 0 {
		opts = opsec[0]
	}

	// NAT Masquerade
	runCmd("iptables", "-t", "nat", "-I", "POSTROUTING", "1", "-o", tunName, "-j", "MASQUERADE")
	runCmd("iptables", "-I", "FORWARD", "1", "-i", lanIface, "-o", tunName, "-j", "ACCEPT")
	runCmd("iptables", "-I", "FORWARD", "2", "-i", tunName, "-o", lanIface, "-m", "state", "--state", "ESTABLISHED,RELATED", "-j", "ACCEPT")

	// OpSec: Anti-DNS-Leak
	if opts.InterceptDNS {
		runCmd("iptables", "-t", "nat", "-I", "PREROUTING", "1", "-i", lanIface, "-p", "udp", "--dport", "53", "-j", "REDIRECT", "--to-ports", "53")
		runCmd("iptables", "-t", "nat", "-I", "PREROUTING", "2", "-i", lanIface, "-p", "tcp", "--dport", "53", "-j", "REDIRECT", "--to-ports", "53")
	}

	// OpSec: DoT Block
	if opts.BlockDoT {
		runCmd("iptables", "-I", "FORWARD", "1", "-i", lanIface, "-p", "tcp", "--dport", "853", "-j", "REJECT")
		runCmd("iptables", "-I", "FORWARD", "2", "-i", lanIface, "-p", "udp", "--dport", "853", "-j", "REJECT")
	}

	// OpSec: TTL Normalization & TCP MSS Clamping
	if opts.NormalizeTTL {
		targetTTL := opts.TargetTTL
		if targetTTL <= 0 || targetTTL > 255 {
			targetTTL = 64
		}
		if !strings.EqualFold(opts.TTLMode, "preserve") {
			runCmd("iptables", "-t", "mangle", "-I", "POSTROUTING", "1", "-o", tunName, "-j", "TTL", "--ttl-set", strconv.Itoa(targetTTL))
		}
		runCmd("iptables", "-t", "mangle", "-I", "POSTROUTING", "2", "-o", tunName, "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--clamp-mss-to-pmtu")
	}
	// Минимальный IPv6 DoT / forwarding block на ip6tables при fallback
	if opts.BlockDoT {
		runCmd("ip6tables", "-I", "FORWARD", "1", "-i", lanIface, "-p", "tcp", "--dport", "853", "-j", "REJECT")
		runCmd("ip6tables", "-I", "FORWARD", "2", "-i", lanIface, "-p", "udp", "--dport", "853", "-j", "REJECT")
	}
}

func runCmd(name string, args ...string) {
	cmd := exec.Command(name, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		// Игнорируем ошибки отсутствия правил при удалении
		msg := strings.TrimSpace(string(out))
		if !strings.Contains(msg, "No such process") && !strings.Contains(msg, "does not exist") && !strings.Contains(msg, "No such file") {
			log.Printf("[cmd] %s %s: %v (%s)", name, strings.Join(args, " "), err, msg)
		}
	}
}

// generateFlowOffloadRules строит таблицу ip sirin_offload для ускорения прямого трафика (RuDirect / WAN)
// на роутерах класса Xiaomi AX3000T / AX3600 (не затрагивая VPN-туннель sirin0 и mark 0x1).
func generateFlowOffloadRules(lanIface, wanIface, tunName string, hwOffload bool) string {
	var b strings.Builder
	b.WriteString("table ip sirin_offload {}\n")
	b.WriteString("flush table ip sirin_offload\n")
	b.WriteString("table ip sirin_offload {\n")
	b.WriteString("    flowtable ft {\n")
	b.WriteString("        hook ingress priority 0\n")
	b.WriteString(fmt.Sprintf("        devices = { \"%s\", \"%s\" }\n", lanIface, wanIface))
	if hwOffload {
		b.WriteString("        flags offload\n")
	}
	b.WriteString("    }\n")
	b.WriteString("    chain forward {\n")
	b.WriteString("        type filter hook forward priority 15; policy accept;\n")
	b.WriteString(fmt.Sprintf("        iifname \"%s\" oifname \"%s\" oifname != \"%s\" ct state established meta mark 0x00000002 ip protocol { tcp, udp } flow add @ft\n", lanIface, wanIface, tunName))
	b.WriteString("    }\n")
	b.WriteString("}\n")
	return b.String()
}

func isPPPoEOrTunnelWAN(wanIface string) bool {
	w := strings.ToLower(strings.TrimSpace(wanIface))
	return strings.HasPrefix(w, "pppoe-") || strings.HasPrefix(w, "pptp-") || strings.HasPrefix(w, "l2tp-")
}

func applyFlowOffloadNftables(lanIface, wanIface, tunName string) {
	if lanIface == "" || wanIface == "" || lanIface == wanIface {
		return
	}
	if isPPPoEOrTunnelWAN(wanIface) {
		_ = exec.Command("nft", "delete", "table", "ip", "sirin_offload").Run()
		log.Printf("[route] Flow Offload пропущен для %s (защита PPPoE MTU 1492 и исходящего TCP upload)", wanIface)
		return
	}
	for _, hw := range []bool{true, false} {
		rules := generateFlowOffloadRules(lanIface, wanIface, tunName, hw)
		cmd := exec.Command("nft", "-f", "-")
		cmd.Stdin = strings.NewReader(rules)
		if err := cmd.Run(); err == nil {
			mode := "software"
			if hw {
				mode = "hardware"
			}
			log.Printf("[route] Активирован nftables Flow Offload (%s) для прямого WAN-трафика (%s <-> %s)", mode, lanIface, wanIface)
			return
		}
	}
	_ = exec.Command("nft", "delete", "table", "ip", "sirin_offload").Run()
}
