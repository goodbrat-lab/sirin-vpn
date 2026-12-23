package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultSmartDNSPort     = 56353
	smartDNSDnsmasqFilename = "sirin-smartdns.conf"
	smartDNSCacheMaxEntries = 4096
	smartDNSCacheTTL        = 120 * time.Second
	smartDNSNftBatchTick    = 50 * time.Millisecond
	smartDNSNftSweepTick    = 2 * time.Minute
	smartDNSNftSyncTimeout  = 500 * time.Millisecond
	smartDNSMaxConcurrency  = 64
)

var activeSmartDNS atomic.Pointer[SmartDNSServer]

type smartDNSRouteKind int

const (
	dnsRouteDefault smartDNSRouteKind = iota
	dnsRouteBlock
	dnsRoutePSNProxy
	dnsRouteDirectWAN
	dnsRouteForceVPN
	dnsRouteAntiDPI
	dnsRouteSplit
)

// SmartDNSConfig объединяет все доменные политики роутера в единый встроенный DNS-движок
// (заменяет 4 отдельных локальных DNS-сервера и 7 файлов dnsmasq).
type SmartDNSConfig struct {
	Port            int
	BlockDoH        bool
	BlockDomains    []string
	PSNProxyDomains []string
	DirectWANDomains []string
	ForceVPNDomains []string
	AntiDPIDomains  []string
	SplitDomains    []string
	SplitMode       string // "bypass" | "only"
	ForceVPNDNS     string // по умолчанию "1.1.1.1"
	DirectWANDNS    string // по умолчанию "77.88.8.8"
}

type SmartDNSStats struct {
	Queries    int64
	CacheHits  int64
	Blocked    int64
	NftBatches int64
}

type dnsCacheEntry struct {
	reply     []byte
	expiresAt time.Time
}

type nftBatchItem struct {
	setName string
	ip      string
	timeout string
}

// SmartDNSServer — единый высокопроизводительный DNS-резолвер Sirin с in-memory кэшем,
// фильтрацией AAAA/DoH/рекламы и асинхронным батчевым обновлением nftables (nft -f -).
type SmartDNSServer struct {
	cfg       SmartDNSConfig
	ispWANDNS string // родной IPv4 DNS провайдера из resolv.conf.auto (для оптимальной геолокации Akamai/PSN CDN)
	conn      *net.UDPConn
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	sem      chan struct{}

	blockSet    map[string]bool
	psnSet      map[string]bool
	directSet   map[string]bool
	forceVPNSet map[string]bool
	antiDPISet  map[string]bool
	splitSet    map[string]bool
	setsMu      sync.RWMutex

	cacheMu sync.RWMutex
	cache   map[string]dnsCacheEntry

	nftExecMu    sync.Mutex
	nftMu        sync.Mutex
	nftKnown     map[string]time.Time // "setName|ip" -> expires
	nftPending   []nftBatchItem
	nftApplyFunc func(script string) error

	statQueries    atomic.Int64
	statCacheHits  atomic.Int64
	statBlocked    atomic.Int64
	statNftBatches atomic.Int64
}

func normalizeDomainSet(list []string) map[string]bool {
	m := make(map[string]bool, len(list))
	for _, d := range list {
		d = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), "."))
		d = strings.TrimPrefix(d, "*.")
		if d != "" {
			m[d] = true
		}
	}
	return m
}

func matchDomainSet(qname string, set map[string]bool) bool {
	if len(set) == 0 || qname == "" {
		return false
	}
	cur := qname
	for {
		if set[cur] {
			return true
		}
		dot := strings.IndexByte(cur, '.')
		if dot < 0 || dot+1 >= len(cur) {
			return false
		}
		cur = cur[dot+1:]
	}
}

// parseISPWANDNSFromResolv извлекает первый валидный внешний IPv4 nameserver из resolv.conf.auto.
func parseISPWANDNSFromResolv(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			ip := net.ParseIP(strings.TrimSpace(fields[1]))
			if ip == nil {
				continue
			}
			v4 := ip.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsUnspecified() {
				continue
			}
			return v4.String()
		}
	}
	return ""
}

func detectISPWANDNS(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return parseISPWANDNSFromResolv(string(data))
}

func NewSmartDNSServer(cfg SmartDNSConfig) *SmartDNSServer {
	if cfg.Port <= 0 {
		cfg.Port = DefaultSmartDNSPort
	}
	if strings.TrimSpace(cfg.ForceVPNDNS) == "" {
		cfg.ForceVPNDNS = "1.1.1.1"
	}
	if strings.TrimSpace(cfg.DirectWANDNS) == "" {
		cfg.DirectWANDNS = "77.88.8.8"
	}
	ispDNS := detectISPWANDNS("/tmp/resolv.conf.d/resolv.conf.auto")

	blockList := append([]string(nil), cfg.BlockDomains...)
	if cfg.BlockDoH {
		blockList = append(blockList, "use-application-dns.net", "mask.icloud.com", "mask-h2.icloud.com")
	}

	s := &SmartDNSServer{
		cfg:         cfg,
		ispWANDNS:   ispDNS,
		sem:         make(chan struct{}, smartDNSMaxConcurrency),
		blockSet:    normalizeDomainSet(blockList),
		psnSet:      normalizeDomainSet(cfg.PSNProxyDomains),
		directSet:   normalizeDomainSet(cfg.DirectWANDomains),
		forceVPNSet: normalizeDomainSet(cfg.ForceVPNDomains),
		antiDPISet:  normalizeDomainSet(cfg.AntiDPIDomains),
		splitSet:    normalizeDomainSet(cfg.SplitDomains),
		cache:       make(map[string]dnsCacheEntry, 256),
		nftKnown:    make(map[string]time.Time, 512),
	}
	s.nftApplyFunc = func(script string) error {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, "nft", "-f", "-")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	return s
}

func (s *SmartDNSServer) SnapshotStats() SmartDNSStats {
	if s == nil {
		return SmartDNSStats{}
	}
	return SmartDNSStats{
		Queries:    s.statQueries.Load(),
		CacheHits:  s.statCacheHits.Load(),
		Blocked:    s.statBlocked.Load(),
		NftBatches: s.statNftBatches.Load(),
	}
}

func (s *SmartDNSServer) classifyDomain(qname string) smartDNSRouteKind {
	q := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(qname), "."))
	s.setsMu.RLock()
	defer s.setsMu.RUnlock()
	if matchDomainSet(q, s.blockSet) {
		return dnsRouteBlock
	}
	if matchDomainSet(q, s.psnSet) {
		return dnsRoutePSNProxy
	}
	if matchDomainSet(q, s.directSet) {
		return dnsRouteDirectWAN
	}
	if matchDomainSet(q, s.forceVPNSet) {
		return dnsRouteForceVPN
	}
	if matchDomainSet(q, s.antiDPISet) {
		return dnsRouteAntiDPI
	}
	if matchDomainSet(q, s.splitSet) {
		return dnsRouteSplit
	}
	return dnsRouteDefault
}

// AddDynamicRule мгновенно применяет правило для домена из Web UI (vpn | direct | block)
// и сбрасывает его запись из кэша, не требуя перезапуска VPN.
func (s *SmartDNSServer) AddDynamicRule(domain, action string) {
	if s == nil {
		return
	}
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	d = strings.TrimPrefix(d, "*.")
	if d == "" {
		return
	}
	s.setsMu.Lock()
	delete(s.blockSet, d)
	delete(s.forceVPNSet, d)
	delete(s.directSet, d)
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "vpn":
		s.forceVPNSet[d] = true
	case "direct":
		s.directSet[d] = true
	case "block":
		s.blockSet[d] = true
	}
	s.setsMu.Unlock()

	s.cacheMu.Lock()
	suffix := "." + d
	for k := range s.cache {
		if idx := strings.IndexByte(k, '|'); idx >= 0 {
			host := k[idx+1:]
			if host == d || strings.HasSuffix(host, suffix) {
				delete(s.cache, k)
			}
		}
	}
	s.cacheMu.Unlock()
}

func (s *SmartDNSServer) Start(ctx context.Context) error {
	addr, err := net.ResolveUDPAddr("udp4", fmt.Sprintf("127.0.0.1:%d", s.cfg.Port))
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return err
	}
	s.conn = conn
	if s.sem == nil {
		s.sem = make(chan struct{}, smartDNSMaxConcurrency)
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	activeSmartDNS.Store(s)

	s.wg.Add(2)
	go s.serveLoop(runCtx)
	go s.nftBatchLoop(runCtx)

	log.Printf("[smartdns] Запущен единый DNS-движок 127.0.0.1:%d (block=%d, psn=%d, direct=%d, force_vpn=%d, antidpi=%d, split=%d, isp_dns=%q)",
		s.cfg.Port, len(s.blockSet), len(s.psnSet), len(s.directSet), len(s.forceVPNSet), len(s.antiDPISet), len(s.splitSet), s.ispWANDNS)
	return nil
}

func (s *SmartDNSServer) Stop() {
	activeSmartDNS.CompareAndSwap(s, nil)
	if s.cancel != nil {
		s.cancel()
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.wg.Wait()
}

func (s *SmartDNSServer) serveLoop(ctx context.Context) {
	defer s.wg.Done()
	if s.sem == nil {
		s.sem = make(chan struct{}, smartDNSMaxConcurrency)
	}
	buf := make([]byte, 4096)
	for {
		if ctx.Err() != nil {
			return
		}
		n, clientAddr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		req := make([]byte, n)
		copy(req, buf[:n])
		select {
		case s.sem <- struct{}{}:
			s.wg.Add(1)
			go func(r []byte, addr *net.UDPAddr) {
				defer func() {
					<-s.sem
					s.wg.Done()
				}()
				s.handleQuery(ctx, r, addr)
			}(req, clientAddr)
		default:
			if sf := buildDNSReplyHeader(req, 2); len(sf) > 0 {
				_, _ = s.conn.WriteToUDP(sf, clientAddr)
			}
		}
	}
}

func (s *SmartDNSServer) handleQuery(ctx context.Context, req []byte, clientAddr *net.UDPAddr) {
	s.statQueries.Add(1)
	qname, qtype, ok := parseDNSQuestion(req)
	if !ok {
		return
	}

	route := s.classifyDomain(qname)
	// 1. Мгновенная блокировка рекламы / DoH Canary (NXDOMAIN)
	if route == dnsRouteBlock {
		s.statBlocked.Add(1)
		GlobalLiveFeed.Record("", qname, "blocked", "DNS-фильтр / DoH")
		if resp := buildDNSReplyHeader(req, 3); len(resp) > 0 {
			_, _ = s.conn.WriteToUDP(resp, clientAddr)
		}
		return
	}

	// 2. Подавление AAAA (IPv6, type=28) для защиты от утечек IPv6
	if qtype == 28 {
		if resp := buildDNSReplyHeader(req, 0); len(resp) > 0 {
			_, _ = s.conn.WriteToUDP(resp, clientAddr)
		}
		return
	}

	// 3. Проверка in-memory кэша (O(1), <0.2ms)
	cacheKey := fmt.Sprintf("%d|%s", qtype, qname)
	if cached := s.cacheGet(cacheKey, req); len(cached) > 0 {
		s.statCacheHits.Add(1)
		_, _ = s.conn.WriteToUDP(cached, clientAddr)
		return
	}

	// 4. Определяем апстрим (WAN 0x2 или VPN 0x1) и целевой nftset
	upstream := s.cfg.ForceVPNDNS + ":53"
	useWAN := false
	targetSet := ""
	timeoutStr := "15m"

	switch route {
	case dnsRoutePSNProxy:
		targetSet = "psn_proxy_cidrs"
		timeoutStr = "30m"
		GlobalLiveFeed.Record("", qname, "psn_proxy", "Региональный прокси")
	case dnsRouteDirectWAN:
		if s.ispWANDNS != "" {
			upstream = s.ispWANDNS + ":53"
		} else {
			upstream = s.cfg.DirectWANDNS + ":53"
		}
		useWAN = true
		targetSet = "direct_wan_cidrs"
		timeoutStr = "12h"
		GlobalLiveFeed.Record("", qname, "direct", "Прямой WAN")
	case dnsRouteForceVPN:
		targetSet = "force_vpn_cidrs"
		timeoutStr = "30m"
		GlobalLiveFeed.Record("", qname, "vpn", "Force VPN")
	case dnsRouteAntiDPI:
		upstream = s.cfg.DirectWANDNS + ":53"
		useWAN = true
		targetSet = "antidpi_cidrs"
		timeoutStr = "5m"
		GlobalLiveFeed.Record("", qname, "zapret2", "Zapret 2 / Anti-DPI")
	case dnsRouteSplit:
		targetSet = "split_domain_cidrs"
		timeoutStr = "30m"
		if strings.ToLower(s.cfg.SplitMode) == "bypass" {
			if s.ispWANDNS != "" {
				upstream = s.ispWANDNS + ":53"
			} else {
				upstream = s.cfg.DirectWANDNS + ":53"
			}
			useWAN = true
			GlobalLiveFeed.Record("", qname, "direct", "Split bypass")
		} else {
			GlobalLiveFeed.Record("", qname, "vpn", "Split VPN")
		}
	}

	reply, err := s.forwardWithFallback(ctx, req, upstream, useWAN)
	if err != nil || len(reply) < 12 {
		if sf := buildDNSReplyHeader(req, 2); len(sf) > 0 {
			_, _ = s.conn.WriteToUDP(sf, clientAddr)
		}
		return
	}

	s.cachePut(cacheKey, reply)
	if targetSet != "" && qtype == 1 {
		if ips := ParseDNSAnswerIPv4(reply); len(ips) > 0 {
			if s.enqueueNftIPs(targetSet, ips, timeoutStr) {
				s.flushNftBatchSync(smartDNSNftSyncTimeout)
			}
		}
	}
	_, _ = s.conn.WriteToUDP(reply, clientAddr)
}

func ensurePort53(addr string) string {
	addr = strings.TrimSpace(addr)
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(addr, "53")
}

func (s *SmartDNSServer) forwardWithFallback(ctx context.Context, req []byte, primary string, useWAN bool) ([]byte, error) {
	p := ensurePort53(primary)
	var fallback string
	if useWAN {
		if p != "77.88.8.1:53" {
			fallback = "77.88.8.1:53"
		} else {
			fallback = "77.88.8.8:53"
		}
	} else {
		if p != "8.8.8.8:53" {
			fallback = "8.8.8.8:53"
		} else {
			fallback = "1.1.1.1:53"
		}
	}

	var lastReply []byte
	var lastErr error
	for _, up := range []string{p, fallback} {
		if up == "" {
			continue
		}
		reply, err := s.forwardUDP(ctx, req, up, useWAN)
		if err == nil && len(reply) >= 12 {
			if reply[3]&0x0f != 2 {
				return reply, nil
			}
			lastReply = reply
			lastErr = nil
			continue
		}
		lastErr = err
	}
	if len(lastReply) >= 12 {
		return lastReply, nil
	}
	return nil, lastErr
}

func (s *SmartDNSServer) forwardUDP(ctx context.Context, req []byte, upstream string, useWAN bool) ([]byte, error) {
	d := &net.Dialer{Timeout: 3 * time.Second}
	if useWAN {
		d.Control = markWanSocket
	} else {
		d.Control = markVpnSocket
	}
	conn, err := d.DialContext(ctx, "udp4", upstream)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(req); err != nil {
		return nil, err
	}
	resp := make([]byte, 4096)
	n, err := conn.Read(resp)
	if err != nil {
		return nil, err
	}
	return resp[:n], nil
}

func (s *SmartDNSServer) cacheGet(key string, req []byte) []byte {
	now := time.Now()
	s.cacheMu.RLock()
	ent, ok := s.cache[key]
	s.cacheMu.RUnlock()
	if !ok || now.After(ent.expiresAt) || len(ent.reply) < 2 || len(req) < 2 {
		return nil
	}
	out := make([]byte, len(ent.reply))
	copy(out, ent.reply)
	out[0] = req[0]
	out[1] = req[1]
	return out
}

func (s *SmartDNSServer) cachePut(key string, reply []byte) {
	if len(reply) < 12 {
		return
	}
	// Не кэшируем SERVFAIL (rcode=2)
	if reply[3]&0x0f == 2 {
		return
	}
	cp := make([]byte, len(reply))
	copy(cp, reply)

	s.cacheMu.Lock()
	if len(s.cache) >= smartDNSCacheMaxEntries {
		// Простая и быстрая очистка истёкших записей; если всё ещё полно — сброс половины
		now := time.Now()
		for k, v := range s.cache {
			if now.After(v.expiresAt) {
				delete(s.cache, k)
			}
		}
		if len(s.cache) >= smartDNSCacheMaxEntries {
			s.cache = make(map[string]dnsCacheEntry, 256)
		}
	}
	s.cache[key] = dnsCacheEntry{reply: cp, expiresAt: time.Now().Add(smartDNSCacheTTL)}
	s.cacheMu.Unlock()
}

// ClearNftKnown сбрасывает кэш известных IP в nftables (вызывается после пересборки table ip sirin).
func (s *SmartDNSServer) ClearNftKnown() {
	if s == nil {
		return
	}
	s.nftMu.Lock()
	clear(s.nftKnown)
	s.nftMu.Unlock()
}

func (s *SmartDNSServer) sweepNftKnown() {
	now := time.Now()
	s.nftMu.Lock()
	for k, exp := range s.nftKnown {
		if now.After(exp) {
			delete(s.nftKnown, k)
		}
	}
	s.nftMu.Unlock()
}

func (s *SmartDNSServer) enqueueNftIPs(setName string, ips []net.IP, timeoutStr string) bool {
	now := time.Now()
	added := false
	s.nftMu.Lock()
	for _, ip := range ips {
		ip4 := ip.To4()
		if ip4 == nil {
			continue
		}
		ipStr := ip4.String()
		k := setName + "|" + ipStr
		if exp, ok := s.nftKnown[k]; ok && exp.Sub(now) > time.Minute {
			continue
		}
		s.nftPending = append(s.nftPending, nftBatchItem{setName: setName, ip: ipStr, timeout: timeoutStr})
		added = true
	}
	s.nftMu.Unlock()
	return added
}

func (s *SmartDNSServer) flushNftBatchSync(timeout time.Duration) {
	if timeout <= 0 {
		s.flushNftBatch()
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.flushNftBatch()
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (s *SmartDNSServer) flushNftBatch() {
	s.nftExecMu.Lock()
	defer s.nftExecMu.Unlock()

	s.nftMu.Lock()
	if len(s.nftPending) == 0 {
		s.nftMu.Unlock()
		return
	}
	items := s.nftPending
	s.nftPending = nil
	s.nftMu.Unlock()

	grouped := make(map[string][]string)
	seen := make(map[string]bool, len(items))
	appliedKeys := make([]string, 0, len(items))
	for _, it := range items {
		k := it.setName + "|" + it.ip
		if seen[k] {
			continue
		}
		seen[k] = true
		appliedKeys = append(appliedKeys, k)
		elem := it.ip
		if it.timeout != "" {
			elem += " timeout " + it.timeout
		}
		grouped[it.setName] = append(grouped[it.setName], elem)
	}

	var b strings.Builder
	setNames := make([]string, 0, len(grouped))
	for name := range grouped {
		setNames = append(setNames, name)
	}
	sort.Strings(setNames)
	for _, name := range setNames {
		elems := grouped[name]
		sort.Strings(elems)
		b.WriteString(fmt.Sprintf("add element ip sirin %s { %s }\n", name, strings.Join(elems, ", ")))
	}
	if b.Len() == 0 {
		return
	}
	if s.nftApplyFunc != nil {
		if err := s.nftApplyFunc(b.String()); err != nil {
			log.Printf("[smartdns] Ошибка применения nft batch: %v", err)
			return
		}
		exp := time.Now().Add(5 * time.Minute)
		s.nftMu.Lock()
		for _, k := range appliedKeys {
			s.nftKnown[k] = exp
		}
		s.nftMu.Unlock()
		s.statNftBatches.Add(1)
	}
}

func (s *SmartDNSServer) nftBatchLoop(ctx context.Context) {
	defer s.wg.Done()
	t := time.NewTicker(smartDNSNftBatchTick)
	defer t.Stop()
	sweep := time.NewTicker(smartDNSNftSweepTick)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			s.flushNftBatch()
			return
		case <-t.C:
			s.flushNftBatch()
		case <-sweep.C:
			s.sweepNftKnown()
		}
	}
}

// BuildDnsmasqConfig генерирует ЕДИНЫЙ компактный drop-in /tmp/dnsmasq.d/sirin-smartdns.conf,
// направляющий все управляемые домены на 127.0.0.1#56353 (вместо 7 разрозненных файлов).
func (s *SmartDNSServer) BuildDnsmasqConfig() string {
	all := make(map[string]bool)
	for _, m := range []map[string]bool{s.blockSet, s.psnSet, s.directSet, s.forceVPNSet, s.antiDPISet, s.splitSet} {
		for d := range m {
			all[d] = true
		}
	}
	if len(all) == 0 {
		return ""
	}
	list := make([]string, 0, len(all))
	for d := range all {
		list = append(list, d)
	}
	sort.Strings(list)

	var b strings.Builder
	b.WriteString("# Sirin SmartDNS unified drop-in (single local resolver)\n")
	for i := 0; i < len(list); i += dnsmasqDomainsPerLineMax {
		end := i + dnsmasqDomainsPerLineMax
		if end > len(list) {
			end = len(list)
		}
		b.WriteString(fmt.Sprintf("server=/%s/127.0.0.1#%d\n", strings.Join(list[i:end], "/"), s.cfg.Port))
	}
	return b.String()
}

// parseDNSQuestion извлекает имя (qname) и тип (qtype) первого вопроса из сырого DNS-пакета.
func parseDNSQuestion(msg []byte) (string, uint16, bool) {
	if len(msg) < 17 {
		return "", 0, false
	}
	qdCount := binary.BigEndian.Uint16(msg[4:6])
	if qdCount == 0 {
		return "", 0, false
	}
	pos := 12
	var labels []string
	for pos < len(msg) {
		l := int(msg[pos])
		if l == 0 {
			pos++
			break
		}
		if l&0xc0 != 0 || pos+1+l > len(msg) {
			return "", 0, false
		}
		labels = append(labels, string(msg[pos+1:pos+1+l]))
		pos += 1 + l
	}
	if pos+4 > len(msg) || len(labels) == 0 {
		return "", 0, false
	}
	qtype := binary.BigEndian.Uint16(msg[pos : pos+2])
	return strings.ToLower(strings.Join(labels, ".")), qtype, true
}

// buildDNSReplyHeader строит корректный DNS-ответ с заданным RCODE (0=NOERROR, 3=NXDOMAIN) и 0 записей.
func buildDNSReplyHeader(req []byte, rcode byte) []byte {
	if len(req) < 12 {
		return nil
	}
	// Находим конец секции вопроса
	pos := 12
	for pos < len(req) {
		l := int(req[pos])
		if l == 0 {
			pos++
			break
		}
		if l&0xc0 != 0 || pos+1+l > len(req) {
			return nil
		}
		pos += 1 + l
	}
	if pos+4 > len(req) {
		return nil
	}
	qEnd := pos + 4
	resp := make([]byte, qEnd)
	copy(resp, req[:qEnd])
	// QR=1 (ответ), RD копируем из запроса, RA=1, RCODE=rcode
	resp[2] = 0x81 | (req[2] & 0x01)
	resp[3] = 0x80 | (rcode & 0x0f)
	// QDCOUNT=1, ANCOUNT=0, NSCOUNT=0, ARCOUNT=0
	binary.BigEndian.PutUint16(resp[4:6], 1)
	binary.BigEndian.PutUint16(resp[6:8], 0)
	binary.BigEndian.PutUint16(resp[8:10], 0)
	binary.BigEndian.PutUint16(resp[10:12], 0)
	return bytes.Clone(resp)
}
