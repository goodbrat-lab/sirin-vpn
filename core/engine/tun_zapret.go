package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sirin/engine/zapret"
)

const (
	// Диапазон эфемерных портов для внутренних активных TCP-соединений через VPN-фоллбэк (dialUpstreamTCP),
	// чтобы netToTun безошибочно отличал их от обычных сокетов ОС.
	upstreamProxyPortMin = 61000
	upstreamProxyPortMax = 64999

	tunTCPMaxSeg     = 1200
	tunTCPWindowSize = 65535
)

// recomputeIPv4Checksums пересчитывает контрольные суммы заголовка IPv4 и вложенного TCP/UDP сегмента.
func recomputeIPv4Checksums(pkt []byte) {
	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl {
		return
	}
	totalLen := int(binary.BigEndian.Uint16(pkt[2:4]))
	if totalLen > len(pkt) || totalLen < ihl {
		totalLen = len(pkt)
	}

	// 1. IPv4 Header Checksum
	pkt[10] = 0
	pkt[11] = 0
	var ipSum uint32
	for i := 0; i+1 < ihl; i += 2 {
		ipSum += uint32(binary.BigEndian.Uint16(pkt[i : i+2]))
	}
	for (ipSum >> 16) > 0 {
		ipSum = (ipSum & 0xffff) + (ipSum >> 16)
	}
	binary.BigEndian.PutUint16(pkt[10:12], ^uint16(ipSum))

	proto := pkt[9]
	l4 := pkt[ihl:totalLen]
	l4Len := len(l4)

	if proto == 6 && l4Len >= 20 { // TCP
		l4[16] = 0
		l4[17] = 0
		sum := pseudoHeaderSum(pkt[12:16], pkt[16:20], 6, l4Len)
		sum += checksumBytes(l4)
		for (sum >> 16) > 0 {
			sum = (sum & 0xffff) + (sum >> 16)
		}
		binary.BigEndian.PutUint16(l4[16:18], ^uint16(sum))
	} else if proto == 17 && l4Len >= 8 { // UDP
		l4[6] = 0
		l4[7] = 0
		sum := pseudoHeaderSum(pkt[12:16], pkt[16:20], 17, l4Len)
		sum += checksumBytes(l4)
		for (sum >> 16) > 0 {
			sum = (sum & 0xffff) + (sum >> 16)
		}
		cs := ^uint16(sum)
		if cs == 0 {
			cs = 0xffff
		}
		binary.BigEndian.PutUint16(l4[6:8], cs)
	}
}

func pseudoHeaderSum(srcIP, dstIP []byte, proto byte, length int) uint32 {
	var sum uint32
	sum += uint32(binary.BigEndian.Uint16(srcIP[0:2]))
	sum += uint32(binary.BigEndian.Uint16(srcIP[2:4]))
	sum += uint32(binary.BigEndian.Uint16(dstIP[0:2]))
	sum += uint32(binary.BigEndian.Uint16(dstIP[2:4]))
	sum += uint32(proto)
	sum += uint32(length)
	return sum
}

func checksumBytes(b []byte) uint32 {
	var sum uint32
	n := len(b)
	for i := 0; i+1 < n; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if n%2 == 1 {
		sum += uint32(b[n-1]) << 8
	}
	return sum
}

// buildIPv4TCPReset строит IPv4 TCP RST в ответ на входящий IPv4 TCP пакет (без SYN),
// когда соответствующее соединение отсутствует, а VPS находится в спящем режиме.
func buildIPv4TCPReset(origPkt []byte) []byte {
	if len(origPkt) < 40 || origPkt[0]>>4 != 4 || origPkt[9] != 6 {
		return nil
	}
	ihl := int(origPkt[0]&0x0f) * 4
	if ihl < 20 || len(origPkt) < ihl+20 {
		return nil
	}
	l4 := origPkt[ihl:]
	flags := l4[13]
	if flags&0x04 != 0 { // не отвечаем RST на RST
		return nil
	}
	srcPort := binary.BigEndian.Uint16(l4[0:2])
	dstPort := binary.BigEndian.Uint16(l4[2:4])
	seqNum := binary.BigEndian.Uint32(l4[4:8])
	ackNum := binary.BigEndian.Uint32(l4[8:12])
	dataOff := int(l4[12]>>4) * 4
	payloadLen := 0
	if len(l4) > dataOff && dataOff >= 20 {
		payloadLen = len(l4) - dataOff
	}

	out := make([]byte, 40)
	out[0] = 0x45
	binary.BigEndian.PutUint16(out[2:4], 40)
	out[8] = 64
	out[9] = 6
	copy(out[12:16], origPkt[16:20]) // src = orig dst
	copy(out[16:20], origPkt[12:16]) // dst = orig src

	tcp := out[20:40]
	binary.BigEndian.PutUint16(tcp[0:2], dstPort)
	binary.BigEndian.PutUint16(tcp[2:4], srcPort)
	tcp[12] = 5 << 4
	if flags&0x10 != 0 {
		binary.BigEndian.PutUint32(tcp[4:8], ackNum)
		tcp[13] = 0x04 // RST
	} else {
		binary.BigEndian.PutUint32(tcp[8:12], seqNum+uint32(payloadLen)+1)
		tcp[13] = 0x14 // RST | ACK
	}
	recomputeIPv4Checksums(out)
	return out
}

// buildIPv6TCPReset строит IPv6 TCP RST в ответ на входящий IPv6 TCP пакет.
// Используется для мгновенного отклонения IPv6-соединений: движок не поддерживает IPv6 на VPS,
// поэтому вместо тихого дропа (→ таймаут Happy Eyeballs 2–5 сек) шлём RST,
// и приложения моментально переходят на IPv4.
func buildIPv6TCPReset(origPkt []byte) []byte {
	// IPv6 header = 40 bytes, TCP header min = 20 bytes
	if len(origPkt) < 60 || origPkt[0]>>4 != 6 || origPkt[6] != 6 {
		return nil
	}
	srcIP := origPkt[8:24]
	dstIP := origPkt[24:40]
	l4 := origPkt[40:]
	if len(l4) < 20 {
		return nil
	}
	srcPort := l4[0:2]
	dstPort := l4[2:4]
	seqNum := binary.BigEndian.Uint32(l4[4:8])
	ackNum := binary.BigEndian.Uint32(l4[8:12])
	flags := l4[13]
	if flags&0x04 != 0 { // Не отвечаем RST на входящий RST (исключаем петлю)
		return nil
	}

	// RST ответ: меняем src/dst местами
	const totalLen = 40 + 20
	pkt := make([]byte, totalLen)

	// IPv6 header
	pkt[0] = 0x60 // version=6, traffic class=0
	// payload length = 20 (TCP header)
	binary.BigEndian.PutUint16(pkt[4:6], 20)
	pkt[6] = 6  // next header = TCP
	pkt[7] = 64 // hop limit
	copy(pkt[8:24], dstIP)
	copy(pkt[24:40], srcIP)

	// TCP header
	tcp := pkt[40:]
	copy(tcp[0:2], dstPort)
	copy(tcp[2:4], srcPort)

	// seq/ack для RST
	var rstSeq, rstAck uint32
	if flags&0x10 != 0 { // ACK set → seq = peer's ack
		rstSeq = ackNum
	} else {
		rstSeq = 0
		rstAck = seqNum + 1
		tcp[13] = 0x14 // RST|ACK
	}
	binary.BigEndian.PutUint32(tcp[4:8], rstSeq)
	binary.BigEndian.PutUint32(tcp[8:12], rstAck)
	tcp[12] = 5 << 4 // data offset = 5 (20 bytes)
	if tcp[13] == 0 {
		tcp[13] = 0x04 // RST
	}

	// TCP checksum (pseudo-header IPv6)
	var cs uint32
	for i := 0; i < 16; i += 2 {
		cs += uint32(binary.BigEndian.Uint16(pkt[8+i : 10+i]))
		cs += uint32(binary.BigEndian.Uint16(pkt[24+i : 26+i]))
	}
	cs += 6  // next header = TCP
	cs += 20 // TCP length
	for i := 0; i < 20; i += 2 {
		cs += uint32(binary.BigEndian.Uint16(tcp[i : i+2]))
	}
	for cs>>16 > 0 {
		cs = (cs & 0xffff) + (cs >> 16)
	}
	binary.BigEndian.PutUint16(tcp[16:18], ^uint16(cs))

	return pkt
}

// buildICMPv6PortUnreachable строит ICMPv6 Destination Unreachable (Type 1, Code 4 — Port Unreachable)
// в ответ на входящий IPv6 UDP-пакет (например, IPv6 QUIC :443 или IPv6 DNS :53).
func buildICMPv6PortUnreachable(origPkt []byte) []byte {
	if len(origPkt) < 48 || origPkt[0]>>4 != 6 {
		return nil
	}
	quotedLen := len(origPkt)
	if quotedLen > 512 {
		quotedLen = 512
	}
	icmpLen := 8 + quotedLen
	totalLen := 40 + icmpLen
	pkt := make([]byte, totalLen)

	// IPv6 header
	pkt[0] = 0x60
	binary.BigEndian.PutUint16(pkt[4:6], uint16(icmpLen))
	pkt[6] = 58 // ICMPv6
	pkt[7] = 64
	copy(pkt[8:24], origPkt[24:40]) // src = orig dst
	copy(pkt[24:40], origPkt[8:24]) // dst = orig src

	// ICMPv6 header: Type 1 (Destination Unreachable), Code 4 (Port Unreachable)
	icmp := pkt[40:]
	icmp[0] = 1
	icmp[1] = 4
	copy(icmp[8:], origPkt[:quotedLen])

	// ICMPv6 checksum (с псевдозаголовком IPv6)
	var cs uint32
	for i := 0; i < 16; i += 2 {
		cs += uint32(binary.BigEndian.Uint16(pkt[8+i : 10+i]))
		cs += uint32(binary.BigEndian.Uint16(pkt[24+i : 26+i]))
	}
	cs += uint32(icmpLen) >> 16
	cs += uint32(icmpLen) & 0xffff
	cs += 58 // next header = ICMPv6
	cs += checksumBytes(icmp)
	for cs>>16 > 0 {
		cs = (cs & 0xffff) + (cs >> 16)
	}
	binary.BigEndian.PutUint16(icmp[2:4], ^uint16(cs))
	return pkt
}

// buildDNSEmptyAAAAResponse строит RFC-совместимый DNS-ответ NOERROR с 0 записями для AAAA-запроса.
// Обрезает секцию Additional (например, EDNS0 OPT), чтобы не оставлять висящих байтов при ARCOUNT=0.
func buildDNSEmptyAAAAResponse(query []byte) []byte {
	if len(query) < 12 {
		return nil
	}
	// Находим точную границу секции Questions (чтобы корректно отбросить EDNS0 OPT при ARCOUNT=0)
	qdcount := int(binary.BigEndian.Uint16(query[4:6]))
	pos := 12
	for i := 0; i < qdcount && pos < len(query); i++ {
		for pos < len(query) {
			l := int(query[pos])
			if l == 0 {
				pos++
				break
			}
			if l&0xC0 == 0xC0 {
				pos += 2
				break
			}
			pos += 1 + l
		}
		pos += 4 // QTYPE + QCLASS
	}
	if pos > len(query) {
		pos = len(query)
	}

	resp := make([]byte, pos)
	copy(resp, query[:pos])
	// QR=1 (response), RD=copy, RA=1, RCODE=0 (NOERROR)
	resp[2] = (query[2] & 0x01) | 0x80
	resp[3] = 0x80
	// ANCOUNT=0, NSCOUNT=0, ARCOUNT=0
	binary.BigEndian.PutUint16(resp[6:8], 0)
	binary.BigEndian.PutUint16(resp[8:10], 0)
	binary.BigEndian.PutUint16(resp[10:12], 0)
	return resp
}

// buildDNSRCodeResponse строит RFC-совместимый DNS-ответ с заданным RCODE (например, 3=NXDOMAIN, 2=SERVFAIL)
// и пустой секцией ответов, корректно обрезая EDNS0 OPT при ARCOUNT=0.
func buildDNSRCodeResponse(query []byte, rcode byte) []byte {
	resp := buildDNSEmptyAAAAResponse(query)
	if len(resp) < 12 {
		return nil
	}
	resp[3] = (resp[3] & 0xF0) | (rcode & 0x0F)
	return resp
}

// isGeoTelemetryDomain определяет узкий список доменов локационных гео-зондов и телеметрии ОС (GeoGuard).
// Никогда не затрагивает googleapis.com, gstatic.com, msftconnecttest.com и рабочие/локальные домены.
func isGeoTelemetryDomain(qname string) bool {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(qname), "."))
	if d == "" {
		return false
	}
	switch d {
	case "inference.location.live.net",
		"geo-prod.do.dsp.mp.microsoft.com",
		"location.services.mozilla.com",
		"vortex.data.microsoft.com",
		"settings-win.data.microsoft.com",
		"watson.telemetry.microsoft.com":
		return true
	}
	return false
}

// dnsQueryType извлекает тип запроса (QTYPE) из DNS-пакета (первый вопрос).
func dnsQueryType(query []byte) uint16 {
	if len(query) < 12 {
		return 0
	}
	pos := 12
	for pos < len(query) {
		l := int(query[pos])
		if l == 0 {
			pos++
			break
		}
		if l&0xC0 == 0xC0 {
			pos += 2
			break
		}
		pos += 1 + l
	}
	if pos+4 > len(query) {
		return 0
	}
	return binary.BigEndian.Uint16(query[pos : pos+2])
}

// dnsQueryName извлекает первое имя запроса из DNS-пакета.
func dnsQueryName(query []byte) string {
	if len(query) < 12 {
		return ""
	}
	var name []byte
	pos := 12
	for pos < len(query) {
		l := int(query[pos])
		if l == 0 {
			break
		}
		if l&0xC0 == 0xC0 {
			break
		}
		if len(name) > 0 {
			name = append(name, '.')
		}
		end := pos + 1 + l
		if end > len(query) {
			break
		}
		name = append(name, query[pos+1:end]...)
		pos = end
	}
	return string(name)
}

// dnsParseARecords извлекает все A-записи из DNS-ответа.
func dnsParseARecords(resp []byte) []net.IP {
	if len(resp) < 12 {
		return nil
	}
	ancount := int(binary.BigEndian.Uint16(resp[6:8]))
	if ancount == 0 {
		return nil
	}
	// Пропускаем секцию вопросов
	pos := 12
	qdcount := int(binary.BigEndian.Uint16(resp[4:6]))
	for i := 0; i < qdcount; i++ {
		for pos < len(resp) {
			l := int(resp[pos])
			if l == 0 {
				pos++
				break
			}
			if l&0xC0 == 0xC0 {
				pos += 2
				break
			}
			pos += 1 + l
		}
		pos += 4 // QTYPE + QCLASS
	}

	var ips []net.IP
	for i := 0; i < ancount && pos < len(resp); i++ {
		// Имя (может быть pointer или labels)
		for pos < len(resp) {
			l := int(resp[pos])
			if l == 0 {
				pos++
				break
			}
			if l&0xC0 == 0xC0 {
				pos += 2
				break
			}
			pos += 1 + l
		}
		if pos+10 > len(resp) {
			break
		}
		rtype := binary.BigEndian.Uint16(resp[pos : pos+2])
		rdlen := int(binary.BigEndian.Uint16(resp[pos+8 : pos+10]))
		pos += 10
		if pos+rdlen > len(resp) {
			break
		}
		if rtype == 1 && rdlen == 4 { // A record
			ip := make(net.IP, 4)
			copy(ip, resp[pos:pos+4])
			ips = append(ips, ip)
		}
		pos += rdlen
	}
	return ips
}

// buildICMPPortUnreachable конструирует IPv4 ICMP Type 3 Code 3 (Port Unreachable) в ответ на UDP-пакет (например, QUIC :443).
// Мгновенно переключает браузеры/приложения с QUIC на TCP :443 без ожидания таймаута.
func buildICMPPortUnreachable(origPkt []byte) []byte {
	if len(origPkt) < 28 || origPkt[0]>>4 != 4 {
		return nil
	}
	ihl := int(origPkt[0]&0x0f) * 4
	if len(origPkt) < ihl+8 {
		return nil
	}
	quotedLen := ihl + 8
	totalLen := 20 + 8 + quotedLen
	pkt := make([]byte, totalLen)

	// IPv4 header
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	binary.BigEndian.PutUint16(pkt[4:6], 0)
	pkt[6] = 0x40
	pkt[8] = 64
	pkt[9] = 1 // ICMP
	copy(pkt[12:16], origPkt[16:20]) // src = orig dst
	copy(pkt[16:20], origPkt[12:16]) // dst = orig src

	var ipSum uint32
	for i := 0; i < 20; i += 2 {
		ipSum += uint32(binary.BigEndian.Uint16(pkt[i : i+2]))
	}
	for (ipSum >> 16) > 0 {
		ipSum = (ipSum & 0xffff) + (ipSum >> 16)
	}
	binary.BigEndian.PutUint16(pkt[10:12], ^uint16(ipSum))

	// ICMP header (Type 3 = Destination Unreachable, Code 3 = Port Unreachable)
	icmp := pkt[20:]
	icmp[0] = 3
	icmp[1] = 3
	copy(icmp[8:], origPkt[:quotedLen])

	cs := checksumBytes(icmp)
	for (cs >> 16) > 0 {
		cs = (cs & 0xffff) + (cs >> 16)
	}
	binary.BigEndian.PutUint16(icmp[2:4], ^uint16(cs))
	return pkt
}

type tcpFlowKey struct {
	clientIP   [4]byte
	clientPort uint16
	targetIP   [4]byte
	targetPort uint16
}

type udpFlowKey struct {
	clientIP   [4]byte
	clientPort uint16
	targetIP   [4]byte
	targetPort uint16
}

type tunUDPFlow struct {
	key        udpFlowKey
	pc         net.PacketConn
	lastActive atomic.Int64
	pktsSent   atomic.Uint32
	pktsRecv   atomic.Uint32
	firstSent  time.Time
}

// tunZapret перехватывает трафик из TUN на всех платформах (Android, Windows, Linux),
// применяет техники десинхронизации Zapret 2 напрямую через защищённый WAN-сокет,
// а при блокировке домена/IP бесшовно будит ленивый VPN-туннель до VPS и переключает поток в него.
type tunZapret struct {
	s          *session
	tunWriteMu sync.Mutex

	tcpMu    sync.Mutex
	tcpConns map[tcpFlowKey]*tunTCPConn

	upMu      sync.Mutex
	upConns   map[uint16]*tunTCPConn
	nextUpPrt uint16

	udpMu    sync.Mutex
	udpFlows map[udpFlowKey]*tunUDPFlow

	dohMu      sync.Mutex
	dohOnce    sync.Once
	dohClients []*tunDoHClient
}

type tunDoHClient struct {
	url    string
	client *http.Client
}

func newTunZapret(s *session) *tunZapret {
	tz := &tunZapret{
		s:         s,
		tcpConns:  make(map[tcpFlowKey]*tunTCPConn),
		upConns:   make(map[uint16]*tunTCPConn),
		nextUpPrt: upstreamProxyPortMin,
		udpFlows:  make(map[udpFlowKey]*tunUDPFlow),
	}
	if zapret.GlobalEngine.Logf == nil {
		zapret.GlobalEngine.Logf = s.logf
	}
	return tz
}

func (tz *tunZapret) writeTun(pkt []byte) error {
	tz.tunWriteMu.Lock()
	defer tz.tunWriteMu.Unlock()
	if tz.s.tun == nil {
		return errors.New("tun closed")
	}
	_, err := tz.s.tun.Write(pkt)
	return err
}

func (tz *tunZapret) isBypassedDest(dstIP [4]byte) bool {
	// Внутренняя подсеть туннеля 10.77.0.0/16 или loopback
	if (dstIP[0] == 10 && dstIP[1] == 77) || dstIP[0] == 127 {
		return true
	}
	// Частные локальные сети (RFC 1918)
	if dstIP[0] == 10 || (dstIP[0] == 192 && dstIP[1] == 168) || (dstIP[0] == 172 && dstIP[1] >= 16 && dstIP[1] <= 31) {
		return true
	}
	return false
}

// handleOutboundIPv6 мгновенно отклоняет исходящие IPv6-пакеты (TCP → RST, UDP → ICMPv6 Port Unreachable),
// чтобы приложения (YouTube/Cronet/ExoPlayer) не висли 2–5 секунд на таймауте Happy Eyeballs,
// а сразу переключались на IPv4.
func (tz *tunZapret) handleOutboundIPv6(pkt []byte) {
	if len(pkt) < 40 || pkt[0]>>4 != 6 {
		return
	}
	switch pkt[6] {
	case 6: // TCP
		if len(pkt) >= 60 {
			if rst := buildIPv6TCPReset(pkt); rst != nil {
				_ = tz.writeTun(rst)
			}
		}
	case 17: // UDP (QUIC :443, IPv6 DNS :53 и др.)
		if len(pkt) >= 48 {
			if icmp6 := buildICMPv6PortUnreachable(pkt); icmp6 != nil {
				_ = tz.writeTun(icmp6)
			}
		}
	}
}

// handleOutbound обрабатывает пакет, прочитанный из TUN в tunToNet.
// Возвращает true, если пакет обработан движком Zapret 2 локально (не нужно слать в VPS).
// Возвращает false, если пакет должен идти через VPN-туннель на VPS.
func (tz *tunZapret) handleOutbound(pkt []byte) bool {
	if len(pkt) >= 40 && pkt[0]>>4 == 6 {
		tz.handleOutboundIPv6(pkt)
		return true
	}

	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return false
	}
	ihl := int(pkt[0]&0x0f) * 4
	totalLen := int(binary.BigEndian.Uint16(pkt[2:4]))
	if ihl < 20 || totalLen < ihl || totalLen > len(pkt) {
		return false
	}
	// Фрагментированные IP-пакеты пропускаем в обычный путь
	if binary.BigEndian.Uint16(pkt[6:8])&0x3fff != 0 {
		return false
	}

	var srcIP, dstIP [4]byte
	copy(srcIP[:], pkt[12:16])
	copy(dstIP[:], pkt[16:20])

	if tz.isBypassedDest(dstIP) {
		return false
	}

	proto := pkt[9]
	l4 := pkt[ihl:totalLen]

	// 1. Обработка TCP
	if proto == 6 {
		if len(l4) < 20 {
			return false
		}
		srcPort := binary.BigEndian.Uint16(l4[0:2])
		dstPort := binary.BigEndian.Uint16(l4[2:4])
		key := tcpFlowKey{
			clientIP:   srcIP,
			clientPort: srcPort,
			targetIP:   dstIP,
			targetPort: dstPort,
		}

		// Если соединение УЖЕ открыто в tunZapret — отдаём пакет ему
		tz.tcpMu.Lock()
		existing, ok := tz.tcpConns[key]
		tz.tcpMu.Unlock()
		if ok {
			existing.onPeerPacket(l4)
			return true
		}

		// Если IP уже помечен в кэше VPN-фоллбэка — НЕ перехватываем новые соединения,
		// пусть идут напрямую через L3 VPN-туннель до VPS!
		if zapret.GlobalEngine.IsIPFallbackActive(net.IP(dstIP[:])) {
			return false
		}

		// Перехватываем новые исходящие TCP-соединения на порты 80 и 443 (и любые другие порты, пока VPS в спящем режиме)
		flags := l4[13]
		isSYN := (flags&0x02 != 0) && (flags&0x10 == 0)
		if !isSYN {
			// Если VPS уже поднят — пробрасываем пакет в него; иначе отвечаем RST, чтобы ОС переоткрыла соединение
			if tz.s.hasActiveUpstream() {
				return false
			}
			if rst := buildIPv4TCPReset(pkt[:totalLen]); rst != nil {
				_ = tz.writeTun(rst)
			}
			return true
		}

		if dstPort != 80 && dstPort != 443 && tz.s.hasActiveUpstream() {
			return false
		}

		seq := binary.BigEndian.Uint32(l4[4:8])
		conn := newPassiveTunTCPConn(tz, key, seq)
		tz.tcpMu.Lock()
		tz.tcpConns[key] = conn
		tz.tcpMu.Unlock()

		conn.sendSynAck()
		go tz.serveInterceptedTCP(conn)
		return true
	}

	// 2. Обработка UDP
	if proto == 17 {
		if len(l4) < 8 {
			return false
		}
		srcPort := binary.BigEndian.Uint16(l4[0:2])
		dstPort := binary.BigEndian.Uint16(l4[2:4])

		// QUIC (UDP :443): отправляем мгновенный локальный ICMP Port Unreachable
		// (даже для VPN-целей, т.к. VPS также отклоняет udp dport 443 и HTTP/2 TCP :443
		// надёжнее проходит через TUN без фрагментации QUIC).
		if dstPort == 443 {
			if icmp := buildICMPPortUnreachable(pkt[:totalLen]); icmp != nil {
				_ = tz.writeTun(icmp)
			}
			return true
		}

		// DNS (UDP :53):
		// 1) AAAA-запросы (Type 28) ВСЕГДА глушим локально пустым NOERROR-ответом (даже при активном VPS),
		//    поскольку VPS не поддерживает IPv6 — это полностью устраняет таймауты Happy Eyeballs.
		// 2) Если VPS-туннель поднят — пропускаем A-запросы через него (ответ перехватит handleInboundFromUpstream
		//    для DNS IP Snooping).
		// 3) Если VPS спит (lazyMode) — проксируем через DoH (1.1.1.1 / 8.8.8.8) с DNS IP Snooping.
		if dstPort == 53 {
			dnsPayload := l4[8:]
			if len(dnsPayload) >= 12 && dnsQueryType(dnsPayload) == 28 { // AAAA
				if empty := buildDNSEmptyAAAAResponse(dnsPayload); empty != nil {
					if respPkt := buildUDPIPv4Packet(dstIP, dstPort, srcIP, srcPort, empty); respPkt != nil {
						_ = tz.writeTun(respPkt)
					}
				}
				return true
			}
			if tz.s != nil && tz.s.hasActiveUpstream() {
				return false
			}
			dnsReq := append([]byte(nil), dnsPayload...)
			if len(dnsReq) > 0 {
				origPkt := append([]byte(nil), pkt[:totalLen]...)
				go tz.handleOutboundDNS(srcIP, srcPort, dstIP, dstPort, dnsReq, origPkt)
				return true
			}
			return false
		}

		// Если целевой IP уже в VPN-фоллбэке — отправляем через VPS (fail-closed, без утечки в прямой WAN)
		if zapret.GlobalEngine.IsIPFallbackActive(net.IP(dstIP[:])) {
			tz.purgeUDPFlowsByTargetIP(dstIP)
			if tz.s != nil && !tz.s.hasActiveUpstream() {
				go func() {
					_ = tz.s.ensureUpstream()
				}()
				return true
			}
			return false
		}

		payload := l4[8:]
		// Защита от утечки реального IP через WebRTC STUN при активном VPN-туннеле:
		// если VPS уже пробуждён (или находится в процессе пробуждения),
		// закрываем старый WAN-сокет этого потока (fail-closed) и отправляем STUN через L3 VPN.
		if tz.s != nil && (tz.s.hasActiveUpstream() || tz.s.escalating.Load()) && isSTUNBindingRequest(payload, dstPort) {
			tz.purgeUDPFlow(udpFlowKey{
				clientIP:   srcIP,
				clientPort: srcPort,
				targetIP:   dstIP,
				targetPort: dstPort,
			})
			if !tz.s.hasActiveUpstream() {
				return true
			}
			return false
		}

		// Остальной UDP (NTP :123, Discord Voice и т.д.) при спящем VPS
		// отправляем напрямую через защищённый WAN UDP-сокет с техникой Zapret 2 UDP Fake Burst!
		if tz.handleOutboundUDP(srcIP, srcPort, dstIP, dstPort, payload) {
			return true
		}
		return false
	}

	return false
}

const (
	maxUDPFlows       = 256
	udpIdleShort      = 20 * time.Second
	udpIdleVoiceMedia = 60 * time.Second
)

// isDiscordOrVoiceUDPPort определяет диапазоны UDP-портов голосовых каналов Discord / WebRTC,
// для которых в Zapret 2026 требуется усиленная серия фейк-пакетов (--dpi-desync=fake --dpi-desync-repeats=6).
func isDiscordOrVoiceUDPPort(dstPort uint16) bool {
	return (dstPort >= 19294 && dstPort <= 19344) || (dstPort >= 50000 && dstPort <= 50100)
}

func (tz *tunZapret) purgeUDPFlow(key udpFlowKey) {
	tz.udpMu.Lock()
	flow, ok := tz.udpFlows[key]
	if ok {
		delete(tz.udpFlows, key)
	}
	tz.udpMu.Unlock()
	if ok && flow != nil && flow.pc != nil {
		_ = flow.pc.Close()
	}
}

func (tz *tunZapret) purgeUDPFlowsByTargetIP(targetIP [4]byte) {
	var toClose []*tunUDPFlow
	tz.udpMu.Lock()
	for k, f := range tz.udpFlows {
		if k.targetIP == targetIP {
			delete(tz.udpFlows, k)
			toClose = append(toClose, f)
		}
	}
	tz.udpMu.Unlock()
	for _, f := range toClose {
		if f != nil && f.pc != nil {
			_ = f.pc.Close()
		}
	}
}

// evictOldestUDPFlowLocked вытесняет самый давно неактивный UDP-поток при достижении maxUDPFlows.
// Вызывается под tz.udpMu.Lock(); возвращает вытесненный поток для закрытия вне блокировки.
func (tz *tunZapret) evictOldestUDPFlowLocked() *tunUDPFlow {
	if len(tz.udpFlows) < maxUDPFlows {
		return nil
	}
	var oldestKey udpFlowKey
	var oldestFlow *tunUDPFlow
	var oldestTS int64 = 1<<63 - 1
	for k, f := range tz.udpFlows {
		ts := f.lastActive.Load()
		if ts < oldestTS {
			oldestTS = ts
			oldestKey = k
			oldestFlow = f
		}
	}
	if oldestFlow != nil {
		delete(tz.udpFlows, oldestKey)
	}
	return oldestFlow
}

func (tz *tunZapret) handleOutboundUDP(srcIP [4]byte, srcPort uint16, dstIP [4]byte, dstPort uint16, payload []byte) bool {
	key := udpFlowKey{
		clientIP:   srcIP,
		clientPort: srcPort,
		targetIP:   dstIP,
		targetPort: dstPort,
	}

	var evicted *tunUDPFlow
	tz.udpMu.Lock()
	flow, ok := tz.udpFlows[key]
	if !ok {
		pc, err := tz.s.listenProtected(tz.s.ctx, tz.s.prot, "", "zapret-udp")
		if err != nil {
			tz.udpMu.Unlock()
			return false
		}
		evicted = tz.evictOldestUDPFlowLocked()
		flow = &tunUDPFlow{
			key:       key,
			pc:        pc,
			firstSent: time.Now(),
		}
		flow.lastActive.Store(time.Now().UnixNano())
		tz.udpFlows[key] = flow
		tz.udpMu.Unlock()
		if evicted != nil && evicted.pc != nil {
			_ = evicted.pc.Close()
		}
		go tz.readLoopUDP(flow)
	} else {
		tz.udpMu.Unlock()
		flow.lastActive.Store(time.Now().UnixNano())
	}

	dstAddr := &net.UDPAddr{IP: net.IP(dstIP[:]), Port: int(dstPort)}
	sent := flow.pktsSent.Add(1)

	// Если по не-DNS UDP потоку ушло >= 4 пакетов за > 1.5с, а ответов 0 — закрываем WAN-сокет и переключаем IP на VPN
	if dstPort != 53 && dstPort != 123 && sent >= 4 && flow.pktsRecv.Load() == 0 && time.Since(flow.firstSent) > 1500*time.Millisecond {
		tz.udpMu.Lock()
		delete(tz.udpFlows, key)
		tz.udpMu.Unlock()
		_ = flow.pc.Close()

		ipStr := net.IP(dstIP[:]).String()
		zapret.GlobalEngine.RecordFailure("", ipStr, "")
		go func() {
			_ = tz.s.ensureUpstream()
		}()
		return false
	}

	// Zapret 2026 UDP Fake Burst:
	// - Для голосовых каналов Discord / WebRTC (19294-19344, 50000-50100): 6 фейк-пакетов на первых 2 пакетах потока.
	// - Для остальных не-DNS/не-NTP UDP потоков (STUN и др.): 4 фейк-пакета на первом пакете потока.
	if dstPort != 53 && dstPort != 123 {
		if isDiscordOrVoiceUDPPort(dstPort) && sent <= 2 {
			_, _ = zapret.SendUDPWithFakeBurstRepeats(flow.pc, dstAddr, payload, 6)
			return true
		}
		if sent == 1 {
			_, _ = zapret.SendUDPWithFakeBurst(flow.pc, dstAddr, payload)
			return true
		}
	}
	_, _ = flow.pc.WriteTo(payload, dstAddr)
	return true
}

func (tz *tunZapret) readLoopUDP(flow *tunUDPFlow) {
	defer func() {
		_ = flow.pc.Close()
		tz.udpMu.Lock()
		delete(tz.udpFlows, flow.key)
		tz.udpMu.Unlock()
	}()

	idleTimeout := udpIdleShort
	if isDiscordOrVoiceUDPPort(flow.key.targetPort) {
		idleTimeout = udpIdleVoiceMedia
	}

	buf := make([]byte, 2048)
	for {
		_ = flow.pc.SetReadDeadline(time.Now().Add(idleTimeout))
		n, _, err := flow.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		flow.pktsRecv.Add(1)
		flow.lastActive.Store(time.Now().UnixNano())

		pkt := buildUDPIPv4Packet(flow.key.targetIP, flow.key.targetPort, flow.key.clientIP, flow.key.clientPort, buf[:n])
		if pkt == nil {
			continue
		}
		_ = tz.writeTun(pkt)
	}
}

func buildUDPIPv4Packet(srcIP [4]byte, srcPort uint16, dstIP [4]byte, dstPort uint16, payload []byte) []byte {
	totalLen := 20 + 8 + len(payload)
	if totalLen > tunMTU+80 {
		return nil
	}
	pkt := make([]byte, totalLen)
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[6] = 0x40
	pkt[8] = 64
	pkt[9] = 17 // UDP
	copy(pkt[12:16], srcIP[:])
	copy(pkt[16:20], dstIP[:])

	udp := pkt[20:]
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	binary.BigEndian.PutUint16(udp[4:6], uint16(8+len(payload)))
	copy(udp[8:], payload)

	recomputeIPv4Checksums(pkt)
	return pkt
}

func (tz *tunZapret) initDoHClients() {
	tz.dohOnce.Do(func() {
		providers := []dohProvider{
			{"1.1.1.1", "cloudflare-dns.com"},
			{"8.8.8.8", "dns.google"},
		}
		var prot Protector
		var logf func(string, ...interface{})
		if tz.s != nil {
			prot = tz.s.prot
			logf = tz.s.logf
		}
		if logf == nil {
			logf = func(string, ...interface{}) {}
		}
		var clients []*tunDoHClient
		for _, p := range providers {
			tr := &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   2 * time.Second,
					KeepAlive: 30 * time.Second,
					Control:   protectDialControl(prot, logf, "zapret-doh"),
				}).DialContext,
				TLSClientConfig:     &tls.Config{ServerName: p.sni},
				ForceAttemptHTTP2:   true,
				MaxIdleConns:        4,
				IdleConnTimeout:     60 * time.Second,
				TLSHandshakeTimeout: 2 * time.Second,
			}
			clients = append(clients, &tunDoHClient{
				url:    "https://" + p.ip + "/dns-query",
				client: &http.Client{Timeout: 3 * time.Second, Transport: tr},
			})
		}
		tz.dohMu.Lock()
		tz.dohClients = clients
		tz.dohMu.Unlock()
	})
}

// isSTUNBindingRequest распознаёт STUN/TURN-пакеты WebRTC (RFC 5389 / RFC 8489 с magic cookie 0x2112A442,
// а также классический RFC 3489 Binding Request на стандартных портах STUN).
// Пакеты IP Discovery Discord (длина 70 байт, не кратна 4, без magic cookie) сюда не попадают.
func isSTUNBindingRequest(payload []byte, dstPort uint16) bool {
	if len(payload) < 20 || payload[0]&0xC0 != 0 {
		return false
	}
	msgType := binary.BigEndian.Uint16(payload[0:2])
	msgLen := int(binary.BigEndian.Uint16(payload[2:4]))
	if msgLen%4 != 0 || 20+msgLen > len(payload) {
		return false
	}
	if binary.BigEndian.Uint32(payload[4:8]) == 0x2112A442 {
		return true
	}
	if msgType == 0x0001 && 20+msgLen == len(payload) && (dstPort == 3478 || dstPort == 5349 || dstPort == 19302) {
		return true
	}
	return false
}

func (tz *tunZapret) handleOutboundDNS(srcIP [4]byte, srcPort uint16, dstIP [4]byte, dstPort uint16, query []byte, origPkt []byte) {
	if tz.s == nil {
		return
	}

	// ФИЛЬТР AAAA: если запрос — Type AAAA (28) для CDN-домена (или вообще для любого домена
	// из DefaultBaseDomains), немедленно возвращаем пустой NOERROR-ответ.
	// Это устраняет 2–5 сек задержки Happy Eyeballs без отключения IPv6 в системе.
	if dnsQueryType(query) == 28 { // AAAA
		if empty := buildDNSEmptyAAAAResponse(query); empty != nil {
			if pkt := buildUDPIPv4Packet(dstIP, dstPort, srcIP, srcPort, empty); pkt != nil {
				_ = tz.writeTun(pkt)
			}
		}
		return
	}

	// СОГЛАСОВАННЫЙ GEO-DNS + GEOGUARD:
	// 1) При активном VPN отсекаем узкий список гео-телеметрии ОС (GeoGuard -> NXDOMAIN).
	// 2) Для гео-заблокированных доменов (ChatGPT, Claude, PSN и др.), которым критичен зарубежный Geo-DNS,
	//    дожидаемся подъёма VPN (до 3с) и отправляем запрос через туннель без гонки DNS.
	//    Для ForceVPN-доменов (YouTube / GoogleVideo) по-прежнему используем локальный DoH + DNS IP Snooping.
	if qname := dnsQueryName(query); qname != "" {
		if tz.s.hasActiveUpstream() && isGeoTelemetryDomain(qname) {
			if nx := buildDNSRCodeResponse(query, 3); nx != nil { // NXDOMAIN
				if pkt := buildUDPIPv4Packet(dstIP, dstPort, srcIP, srcPort, nx); pkt != nil {
					_ = tz.writeTun(pkt)
				}
			}
			return
		}
		if zapret.IsGeoBlockedSNI(qname) && !zapret.IsForceVPNDomain(qname) && len(origPkt) >= 28 && tz.s.lazyMode && tz.s.lazyLadder != nil {
			if !tz.s.hasActiveUpstream() {
				// Ждём подъёма туннеля до 3с, чтобы избежать гонки DNS и утечки локального GeoDNS
				doneCh := make(chan struct{})
				go func() {
					_ = tz.s.ensureUpstream()
					close(doneCh)
				}()
				select {
				case <-doneCh:
				case <-time.After(3 * time.Second):
				case <-tz.s.ctx.Done():
					return
				}
			}
			if tz.s.hasActiveUpstream() {
				if werr := tz.s.writeRawToUpstream(origPkt); werr == nil {
					return
				}
			}
		}
	}

	tz.initDoHClients()

	var respBytes []byte
	for _, dc := range tz.dohClients {
		ctx, cancel := context.WithTimeout(tz.s.ctx, 2500*time.Millisecond)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, dc.url, bytes.NewReader(query))
		if err != nil {
			cancel()
			continue
		}
		req.Header.Set("Content-Type", "application/dns-message")
		req.Header.Set("Accept", "application/dns-message")

		resp, err := dc.client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1400))
		_ = resp.Body.Close()
		cancel()
		if rerr == nil && resp.StatusCode == http.StatusOK && len(body) >= 12 {
			respBytes = body
			break
		}
	}

	// Запасной путь: защищённый UDP :53 на 1.1.1.1, если DoH не ответил.
	if len(respBytes) == 0 {
		pc, err := tz.s.listenProtected(tz.s.ctx, tz.s.prot, "", "zapret-dns-udp")
		if err == nil {
			defer pc.Close()
			_ = pc.SetDeadline(time.Now().Add(1500 * time.Millisecond))
			if _, werr := pc.WriteTo(query, &net.UDPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 53}); werr == nil {
				buf := make([]byte, 1400)
				if n, _, rerr := pc.ReadFrom(buf); rerr == nil && n >= 12 {
					respBytes = buf[:n]
				}
			}
		}
	}

	if len(respBytes) == 0 {
		return
	}

	// DNS IP SNOOPING: регистрируем все разрезолвленные IPv4-адреса для VPN-доменов
	// (YouTube / GoogleVideo, GeoBlocked, активный кэш) до того, как приложение откроет TCP SYN.
	// При необходимости проактивно пробуждаем VPS-туннель в фоне, чтобы первый SYN пошёл сразу по L3 fast-path.
	if qname := dnsQueryName(query); qname != "" {
		if ips := dnsParseARecords(respBytes); len(ips) > 0 {
			zapret.GlobalEngine.RecordDNSResolvedIPs(qname, ips)
			if (zapret.IsForceVPNDomain(qname) || zapret.IsGeoBlockedSNI(qname)) && !tz.s.hasActiveUpstream() {
				go func() { _ = tz.s.ensureUpstream() }()
			}
		}
	}

	if pkt := buildUDPIPv4Packet(dstIP, dstPort, srcIP, srcPort, respBytes); pkt != nil {
		_ = tz.writeTun(pkt)
	}
}

// readInitialClientPayload читает первый прикладной пакет клиента (TLS ClientHello или HTTP).
// Для Post-Quantum TLS ClientHello (X25519MLKEM768 > MTU), приходящего в нескольких TCP-сегментах,
// дочитывает оставшиеся байты TLS-записи до полного размера 5 + recordLen (не более len(buf))
// в пределах короткого assembleTimeout (250 мс), чтобы SNI и запись были собраны целиком до DialAndDesync.
func readInitialClientPayload(conn net.Conn, buf []byte, firstTimeout, assembleTimeout time.Duration) (int, error) {
	_ = conn.SetReadDeadline(time.Now().Add(firstTimeout))
	n, err := conn.Read(buf)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil && n == 0 {
		return 0, err
	}
	if n > 0 && buf[0] == 0x16 {
		assembleDeadline := time.Now().Add(assembleTimeout)
		if n < 5 {
			_ = conn.SetReadDeadline(assembleDeadline)
			for n < 5 {
				m, rerr := conn.Read(buf[n:5])
				if m > 0 {
					n += m
				}
				if rerr != nil {
					break
				}
			}
			_ = conn.SetReadDeadline(time.Time{})
		}
		if n >= 5 {
			want := 5 + int(binary.BigEndian.Uint16(buf[3:5]))
			if want > len(buf) {
				want = len(buf)
			}
			if n < want {
				_ = conn.SetReadDeadline(assembleDeadline)
				for n < want {
					m, rerr := conn.Read(buf[n:want])
					if m > 0 {
						n += m
					}
					if rerr != nil {
						break
					}
				}
				_ = conn.SetReadDeadline(time.Time{})
			}
		}
	}
	return n, nil
}

func (tz *tunZapret) serveInterceptedTCP(clientConn *tunTCPConn) {
	defer func() {
		_ = clientConn.Close()
		tz.tcpMu.Lock()
		delete(tz.tcpConns, clientConn.key)
		tz.tcpMu.Unlock()
	}()

	targetIPStr := net.IP(clientConn.key.targetIP[:]).String()
	targetAddr := net.JoinHostPort(targetIPStr, strconv.Itoa(int(clientConn.key.targetPort)))

	// Ждём первый пакет данных от приложения (TLS ClientHello, включая многосегментный PQ, или HTTP запрос)
	initBuf := make([]byte, 16*1024)
	n, err := readInitialClientPayload(clientConn, initBuf, 5*time.Second, 250*time.Millisecond)
	if err != nil && n == 0 {
		return
	}
	clientHello := initBuf[:n]

	// Быстрый SYN-таймаут 2.0с (RedAtlas / Fastly blackhole-IP защита):
	// достаточно для мобильного LTE без ложных срабатываний, но устраняет 15–60с зависания на мёртвых CDN IP (pypi.org).
	const fastSynTimeout = 2000 * time.Millisecond
	wanDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := &net.Dialer{
			Timeout:   fastSynTimeout,
			KeepAlive: 30 * time.Second,
			Control:   protectControl(tz.s.prot, tz.s.logf, "zapret2-wan"),
		}
		return d.DialContext(ctx, "tcp4", addr)
	}

	// 1. Пробуем прямой обход ТСПУ через WAN с каскадом стратегий Zapret 2
	remoteConn, firstReply, desyncErr := zapret.GlobalEngine.DialAndDesync(
		tz.s.ctx,
		wanDial,
		targetAddr,
		clientHello,
		2,
		zapret.DefaultWanProbeTimeout,
	)

	sni, _ := zapret.ExtractSNI(clientHello)
	if sni == "" {
		sni, _ = zapret.ExtractHTTPHost(clientHello)
	}
	baseDomain := zapret.MatchBaseDomain(sni)
	isStreaming := zapret.IsForceVPNDomain(sni) || baseDomain == "googlevideo.com" || baseDomain == "youtube.com"

	if desyncErr == nil && remoteConn != nil {
		defer remoteConn.Close()
		if len(firstReply) > 0 {
			if _, werr := clientConn.Write(firstReply); werr != nil {
				return
			}
		}

		var monitor *streamMonitor
		if isStreaming || clientConn.key.targetPort == 443 {
			minActive := int64(16 * 1024) // 16 КБ/с для обычных HTTPS-потоков (игнорируем push/keepalive)
			if isStreaming {
				minActive = 1 // для видеосервисов ловим даже жёсткий троттлинг 112 Б/с
			}
			monitor = newStreamMonitorWithMin(minActive, func() {
				tz.s.logf("[stream] прямая скорость WAN для %q (%s) упала или поток заморожен ТСПУ — эскалация на VPN",
					sni, targetAddr)
				zapret.GlobalEngine.MarkIPFallback(targetIPStr, sni)
				go func() { _ = tz.s.ensureUpstream() }()
				_ = remoteConn.Close()
				clientConn.sendRST()
			})
			if len(firstReply) > 0 {
				monitor.AddServerBytes(len(firstReply))
			}
		}
		bridgeMonitored(clientConn, remoteConn, monitor)
		return
	}

	// 2. Прямой обход Zapret 2 не сработал (IP заблокирован ТСПУ или геоблок сервиса).
	// Бесшовно поднимаем ленивый VPN-туннель до VPS и проводим текущее соединение через него!
	tz.s.logf("[zapret2] прямой обход не прошёл для %q (%s: %v) -> бесшовное переключение на VPS VPN",
		sni, targetAddr, desyncErr)

	if err := tz.s.ensureUpstream(); err != nil {
		tz.s.logf("[zapret2] не удалось поднять резервный VPN-туннель до VPS: %v", err)
		clientConn.sendRST()
		return
	}

	// Для потоковых CDN-доменов (YouTube / GoogleVideo) НЕ используем userspace TCP-прокси
	// dialUpstreamTCP — вместо этого сразу шлём быстрый RST. IP и подсеть уже внесены в кэш
	// VPN-фоллбэка, поэтому мгновенный повторный SYN от ExoPlayer/Cronet пройдёт напрямую через
	// ядерный L3 VPN-туннель на полной скорости (с BBR/CUBIC и SACK).
	if zapret.IsForceVPNDomain(sni) {
		clientConn.sendRST()
		return
	}

	upConn, err := tz.dialUpstreamTCP(tz.s.ctx, clientConn.key.targetIP, clientConn.key.targetPort)
	if err != nil {
		// Если активный L3-прокси не успел, отправляем быстрый RST: IP уже в кэше VPN-фоллбэка,
		// и мгновенный повтор со стороны ОС/браузера пойдёт напрямую через L3 VPN-туннель!
		clientConn.sendRST()
		return
	}
	defer upConn.Close()

	if len(clientHello) > 0 {
		if _, err := upConn.Write(clientHello); err != nil {
			clientConn.sendRST()
			return
		}
	}

	var upMonitor *streamMonitor
	if isStreaming {
		upMonitor = newStreamMonitor(func() {
			tz.s.logf("[stream] VPN скорость для %q ниже %d кбит/с — переключение на более быстрый сервер",
				sni, streamMinKbps)
			maybeEscalate(tz.s.escalateVPN)
		})
	}
	bridgeMonitored(clientConn, upConn, upMonitor)
}

func bridgeMonitored(c1, c2 net.Conn, monitor *streamMonitor) {
	done := make(chan struct{}, 2)
	// c2 (remote) -> c1 (client): incoming data
	go func() {
		buf := make([]byte, 32*1024)
		for {
			nr, rerr := c2.Read(buf)
			if nr > 0 {
				if monitor != nil {
					monitor.AddServerBytes(nr)
				}
				if _, werr := c1.Write(buf[:nr]); werr != nil {
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	// c1 (client) -> c2 (remote): outgoing data
	go func() {
		buf := make([]byte, 32*1024)
		for {
			nr, rerr := c1.Read(buf)
			if nr > 0 {
				if monitor != nil {
					monitor.AddClientBytes(nr)
				}
				if _, werr := c2.Write(buf[:nr]); werr != nil {
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	<-done
	_ = c1.Close()
	_ = c2.Close()
	if monitor != nil {
		monitor.Close()
	}
	<-done
}

func bridgeConns(c1, c2 net.Conn) {
	bridgeMonitored(c1, c2, nil)
}

// dialUpstreamTCP открывает исходящее TCP-соединение внутри L3 VPN-туннеля (r.link)
// для бесшовного завершения первой попытки подключения, обнаружившей блокировку WAN.
func (tz *tunZapret) dialUpstreamTCP(ctx context.Context, dstIP [4]byte, dstPort uint16) (net.Conn, error) {
	tz.upMu.Lock()
	var localPort uint16
	for i := 0; i < (upstreamProxyPortMax - upstreamProxyPortMin); i++ {
		p := tz.nextUpPrt
		tz.nextUpPrt++
		if tz.nextUpPrt > upstreamProxyPortMax {
			tz.nextUpPrt = upstreamProxyPortMin
		}
		if _, busy := tz.upConns[p]; !busy {
			localPort = p
			break
		}
	}
	if localPort == 0 {
		tz.upMu.Unlock()
		return nil, errors.New("нет свободных портов для VPN-фоллбэка")
	}

	localIP := tz.s.localTunIPBytes()
	key := tcpFlowKey{
		clientIP:   dstIP,
		clientPort: dstPort,
		targetIP:   localIP,
		targetPort: localPort,
	}
	conn := newActiveTunTCPConn(tz, key, localPort)
	tz.upConns[localPort] = conn
	tz.upMu.Unlock()

	conn.sendSyn()

	synTicker := time.NewTicker(500 * time.Millisecond)
	defer synTicker.Stop()
	timeout := time.NewTimer(4 * time.Second)
	defer timeout.Stop()

	for {
		select {
		case <-conn.establishedCh:
			return conn, nil
		case <-conn.closedCh:
			tz.removeUpstreamConn(localPort)
			return nil, errors.New("соединение через VPN сброшено")
		case <-ctx.Done():
			_ = conn.Close()
			tz.removeUpstreamConn(localPort)
			return nil, ctx.Err()
		case <-synTicker.C:
			conn.retransmitSyn()
		case <-timeout.C:
			_ = conn.Close()
			tz.removeUpstreamConn(localPort)
			return nil, errors.New("таймаут подключения через VPN")
		}
	}
}

func (tz *tunZapret) removeUpstreamConn(localPort uint16) {
	tz.upMu.Lock()
	delete(tz.upConns, localPort)
	tz.upMu.Unlock()
}

// handleInboundFromUpstream проверяет входящий из VPS-туннеля (netToTun) пакет:
// 1) Для UDP ответов DNS (srcPort == 53) выполняет read-only DNS IP Snooping,
//    регистрируя разрезолвленные IPv4-адреса VPN-доменов (YouTube, GoogleVideo, GeoBlocked)
//    в кэше fast-path (сам DNS-ответ продолжает идти в TUN обычным путём).
// 2) Если TCP-пакет адресован активному соединению dialUpstreamTCP (порт 61000..64999),
//    передаёт его в tunTCPConn.
func (tz *tunZapret) handleInboundFromUpstream(pkt []byte) bool {
	if len(pkt) < 28 || pkt[0]>>4 != 4 {
		return false
	}
	ihl := int(pkt[0]&0x0f) * 4
	totalLen := int(binary.BigEndian.Uint16(pkt[2:4]))
	if ihl < 20 || totalLen < ihl+8 || totalLen > len(pkt) {
		return false
	}

	// 1. DNS IP Snooping для входящих DNS-ответов через активный VPS (UDP srcPort == 53)
	if pkt[9] == 17 {
		l4 := pkt[ihl:totalLen]
		srcPort := binary.BigEndian.Uint16(l4[0:2])
		if srcPort == 53 && len(l4) > 8+12 {
			dnsResp := l4[8:]
			if qname := dnsQueryName(dnsResp); qname != "" {
				if ips := dnsParseARecords(dnsResp); len(ips) > 0 {
					zapret.GlobalEngine.RecordDNSResolvedIPs(qname, ips)
				}
			}
		}
		return false
	}

	// 2. TCP-сегменты для активного dialUpstreamTCP
	if pkt[9] != 6 || totalLen < ihl+20 {
		return false
	}
	l4 := pkt[ihl:totalLen]
	dstPort := binary.BigEndian.Uint16(l4[2:4])
	if dstPort < upstreamProxyPortMin || dstPort > upstreamProxyPortMax {
		return false
	}
	tz.upMu.Lock()
	conn, ok := tz.upConns[dstPort]
	tz.upMu.Unlock()
	if !ok {
		return false
	}
	conn.onPeerPacket(l4)
	return true
}

func (tz *tunZapret) closeAll() {
	tz.tcpMu.Lock()
	tcpConns := make([]*tunTCPConn, 0, len(tz.tcpConns))
	for _, c := range tz.tcpConns {
		tcpConns = append(tcpConns, c)
	}
	tz.tcpConns = make(map[tcpFlowKey]*tunTCPConn)
	tz.tcpMu.Unlock()
	for _, c := range tcpConns {
		_ = c.Close()
	}

	tz.upMu.Lock()
	upConns := make([]*tunTCPConn, 0, len(tz.upConns))
	for _, c := range tz.upConns {
		upConns = append(upConns, c)
	}
	tz.upConns = make(map[uint16]*tunTCPConn)
	tz.upMu.Unlock()
	for _, c := range upConns {
		_ = c.Close()
	}

	tz.udpMu.Lock()
	udpFlows := make([]*tunUDPFlow, 0, len(tz.udpFlows))
	for _, f := range tz.udpFlows {
		udpFlows = append(udpFlows, f)
	}
	tz.udpFlows = make(map[udpFlowKey]*tunUDPFlow)
	tz.udpMu.Unlock()
	for _, f := range udpFlows {
		_ = f.pc.Close()
	}

	tz.dohMu.Lock()
	dohCopy := append([]*tunDoHClient(nil), tz.dohClients...)
	tz.dohMu.Unlock()
	for _, dc := range dohCopy {
		if dc != nil && dc.client != nil {
			dc.client.CloseIdleConnections()
		}
	}
}

// tunTCPConn реализует легковесный L4 TCP-эндпоинт поверх сырых IPv4-пакетов (net.Conn).
// Работает как в пассивном режиме (принимая соединение от ОС из TUN), так и в активном
// (открывая соединение внутрь L3 VPN-туннеля при бесшовном фоллбэке).
type tunTCPConn struct {
	tz         *tunZapret
	key        tcpFlowKey
	activeMode bool
	upPort     uint16

	mu            sync.Mutex
	mySeq         uint32
	peerAck       uint32
	peerWin       uint32
	peerNext      uint32
	outOfOrder    map[uint32][]byte
	rxBuf         bytes.Buffer
	rxNotify      chan struct{}
	ackNotify     chan struct{}
	established   bool
	establishedCh chan struct{}
	peerEOF       bool
	closed        bool
	closedCh      chan struct{}
	readDeadline  time.Time
}

func newPassiveTunTCPConn(tz *tunZapret, key tcpFlowKey, clientISN uint32) *tunTCPConn {
	isn := rand.Uint32()
	return &tunTCPConn{
		tz:            tz,
		key:           key,
		mySeq:         isn,
		peerAck:       isn,
		peerWin:       32768,
		peerNext:      clientISN + 1,
		outOfOrder:    make(map[uint32][]byte),
		rxNotify:      make(chan struct{}, 1),
		ackNotify:     make(chan struct{}, 1),
		established:   true,
		establishedCh: make(chan struct{}),
		closedCh:      make(chan struct{}),
	}
}

func newActiveTunTCPConn(tz *tunZapret, key tcpFlowKey, upPort uint16) *tunTCPConn {
	isn := rand.Uint32()
	return &tunTCPConn{
		tz:            tz,
		key:           key,
		activeMode:    true,
		upPort:        upPort,
		mySeq:         isn,
		peerAck:       isn,
		peerWin:       32768,
		outOfOrder:    make(map[uint32][]byte),
		rxNotify:      make(chan struct{}, 1),
		ackNotify:     make(chan struct{}, 1),
		establishedCh: make(chan struct{}),
		closedCh:      make(chan struct{}),
	}
}

func (c *tunTCPConn) notifyRx() {
	select {
	case c.rxNotify <- struct{}{}:
	default:
	}
}

func (c *tunTCPConn) notifyAck() {
	select {
	case c.ackNotify <- struct{}{}:
	default:
	}
}

// buildActiveSynTCPOptions формирует стандартный 24-байтовый блок TCP-опций для активного SYN в VPN-фоллбэке:
// MSS=1200 (0x04b0), SACK Permitted, TCP Timestamps (актуальный монотонный тик), NOP, WScale=0.
// Полностью имитирует нативный стек ОС (JA4T) и исключает детектирование голого user-space заголовка.
func buildActiveSynTCPOptions(now time.Time) [24]byte {
	ts := uint32(now.UnixMilli() & 0x7fffffff)
	if ts == 0 {
		ts = 1
	}
	return [24]byte{
		0x02, 0x04, byte(tunTCPMaxSeg >> 8), byte(tunTCPMaxSeg & 0xff), // MSS (4)
		0x04, 0x02, // SACK Permitted (2)
		0x08, 0x0a, byte(ts >> 24), byte(ts >> 16), byte(ts >> 8), byte(ts), 0x00, 0x00, 0x00, 0x00, // Timestamps (10)
		0x01, 0x01, // NOP, NOP (2)
		0x01, 0x03, 0x03, 0x00, // NOP, WScale=0 (4)
		0x01, 0x01, // Padding NOP, NOP (2) -> 24 bytes
	}
}

func activeInitialTTL(goos string) byte {
	if goos == "windows" {
		return 128
	}
	return 64
}

func (c *tunTCPConn) buildPacket(flags byte, tcpOpts []byte, payload []byte, seq, ack uint32) []byte {
	optLen := len(tcpOpts)
	if optLen%4 != 0 {
		optLen += 4 - (optLen % 4)
	}
	if optLen > 40 {
		optLen = 40
		tcpOpts = tcpOpts[:40]
	}
	tcpHdrLen := 20 + optLen
	totalLen := 20 + tcpHdrLen + len(payload)
	pkt := make([]byte, totalLen)

	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[6] = 0x40
	if c.activeMode {
		pkt[8] = activeInitialTTL(runtime.GOOS)
	} else {
		pkt[8] = 64
	}
	pkt[9] = 6 // TCP
	copy(pkt[12:16], c.key.targetIP[:])
	copy(pkt[16:20], c.key.clientIP[:])

	tcp := pkt[20:]
	binary.BigEndian.PutUint16(tcp[0:2], c.key.targetPort)
	binary.BigEndian.PutUint16(tcp[2:4], c.key.clientPort)
	binary.BigEndian.PutUint32(tcp[4:8], seq)
	binary.BigEndian.PutUint32(tcp[8:12], ack)
	tcp[12] = byte(tcpHdrLen/4) << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], tunTCPWindowSize)
	if len(tcpOpts) > 0 {
		copy(tcp[20:20+optLen], tcpOpts)
	}
	if len(payload) > 0 {
		copy(tcp[tcpHdrLen:], payload)
	}

	recomputeIPv4Checksums(pkt)
	return pkt
}

func (c *tunTCPConn) writePacketWithOpts(flags byte, tcpOpts []byte, payload []byte, seq, ack uint32) error {
	pkt := c.buildPacket(flags, tcpOpts, payload, seq, ack)
	if c.activeMode {
		return c.tz.s.writeRawToUpstream(pkt)
	}
	return c.tz.writeTun(pkt)
}

func (c *tunTCPConn) writePacket(flags byte, payload []byte, seq, ack uint32) error {
	return c.writePacketWithOpts(flags, nil, payload, seq, ack)
}

func (c *tunTCPConn) sendSynAck() {
	c.mu.Lock()
	seq := c.mySeq
	c.mySeq++
	ack := c.peerNext
	c.mu.Unlock()
	_ = c.writePacket(0x12, nil, seq, ack) // SYN | ACK
}

func (c *tunTCPConn) sendSyn() {
	c.mu.Lock()
	seq := c.mySeq
	c.mySeq++
	c.mu.Unlock()
	opts := buildActiveSynTCPOptions(time.Now())
	_ = c.writePacketWithOpts(0x02, opts[:], nil, seq, 0) // SYN
}

func (c *tunTCPConn) retransmitSyn() {
	c.mu.Lock()
	seq := c.mySeq - 1
	c.mu.Unlock()
	opts := buildActiveSynTCPOptions(time.Now())
	_ = c.writePacketWithOpts(0x02, opts[:], nil, seq, 0) // SYN retransmit
}

func (c *tunTCPConn) sendRST() {
	c.mu.Lock()
	seq := c.mySeq
	ack := c.peerNext
	c.mu.Unlock()
	_ = c.writePacket(0x14, nil, seq, ack) // RST | ACK
}

func (c *tunTCPConn) onPeerPacket(l4 []byte) {
	if len(l4) < 20 {
		return
	}
	dataOff := int(l4[12]>>4) * 4
	if dataOff < 20 || dataOff > len(l4) {
		return
	}
	seq := binary.BigEndian.Uint32(l4[4:8])
	ackNum := binary.BigEndian.Uint32(l4[8:12])
	flags := l4[13]
	win := uint32(binary.BigEndian.Uint16(l4[14:16]))
	payload := l4[dataOff:]

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}

	if flags&0x04 != 0 { // RST
		c.closed = true
		select {
		case <-c.closedCh:
		default:
			close(c.closedCh)
		}
		c.notifyRx()
		c.notifyAck()
		c.mu.Unlock()
		return
	}

	// Обновляем подтверждённый ACK и размер окна приёма собеседника (flow control).
	if flags&0x10 != 0 { // ACK
		if int32(ackNum-c.peerAck) > 0 {
			c.peerAck = ackNum
		}
		c.peerWin = win
		c.notifyAck()
	}

	// В активном режиме ждём SYN+ACK от сервера
	if c.activeMode && !c.established {
		if flags&0x12 == 0x12 { // SYN | ACK
			c.peerNext = seq + 1
			c.established = true
			mySeq := c.mySeq
			peerNext := c.peerNext
			select {
			case <-c.establishedCh:
			default:
				close(c.establishedCh)
			}
			c.mu.Unlock()
			_ = c.writePacket(0x10, nil, mySeq, peerNext) // ACK
			return
		}
		c.mu.Unlock()
		return
	}

	needAck := false
	if len(payload) > 0 {
		if seq == c.peerNext {
			c.rxBuf.Write(payload)
			c.peerNext += uint32(len(payload))
			for {
				if nextChunk, ok := c.outOfOrder[c.peerNext]; ok {
					delete(c.outOfOrder, c.peerNext)
					c.rxBuf.Write(nextChunk)
					c.peerNext += uint32(len(nextChunk))
				} else {
					break
				}
			}
			needAck = true
			c.notifyRx()
		} else if int32(seq-c.peerNext) > 0 && len(c.outOfOrder) < 32 {
			cp := make([]byte, len(payload))
			copy(cp, payload)
			c.outOfOrder[seq] = cp
			needAck = true
		} else if int32(seq-c.peerNext) < 0 {
			needAck = true
		}
	}

	if flags&0x01 != 0 { // FIN
		if seq+uint32(len(payload)) == c.peerNext {
			c.peerNext++
			c.peerEOF = true
			c.notifyRx()
		}
		needAck = true
	}

	mySeq := c.mySeq
	peerNext := c.peerNext
	c.mu.Unlock()

	if needAck {
		_ = c.writePacket(0x10, nil, mySeq, peerNext) // ACK
	}
}

func (c *tunTCPConn) Read(b []byte) (int, error) {
	for {
		c.mu.Lock()
		if c.rxBuf.Len() > 0 {
			n, err := c.rxBuf.Read(b)
			c.mu.Unlock()
			return n, err
		}
		if c.peerEOF || c.closed {
			c.mu.Unlock()
			return 0, io.EOF
		}
		dl := c.readDeadline
		c.mu.Unlock()

		var timer <-chan time.Time
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, context.DeadlineExceeded
			}
			t := time.NewTimer(rem)
			defer t.Stop()
			timer = t.C
		}

		select {
		case <-c.rxNotify:
		case <-c.closedCh:
			return 0, io.EOF
		case <-timer:
			return 0, context.DeadlineExceeded
		}
	}
}

func (c *tunTCPConn) Write(b []byte) (int, error) {
	total := 0
	const maxInFlight = 48 * 1024 // Безопасный лимит ниже 64 КБ немасштабируемого окна TCP на TUN

	for len(b) > 0 {
		chunk := b
		if len(chunk) > tunTCPMaxSeg {
			chunk = b[:tunTCPMaxSeg]
		}

		// Flow control: ждём, пока в полёте меньше окна приёма собеседника,
		// чтобы не переполнять буфер TUN/TCP-сокета ОС и не терять пакеты.
		for {
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return total, io.ErrClosedPipe
			}
			inFlight := int32(c.mySeq - c.peerAck)
			effWin := int32(c.peerWin)
			if effWin > maxInFlight {
				effWin = maxInFlight
			}
			if inFlight < 0 || inFlight < effWin {
				seq := c.mySeq
				c.mySeq += uint32(len(chunk))
				ack := c.peerNext
				c.mu.Unlock()

				if err := c.writePacket(0x18, chunk, seq, ack); err != nil { // PSH | ACK
					return total, err
				}
				b = b[len(chunk):]
				total += len(chunk)
				break
			}
			c.mu.Unlock()

			t := time.NewTimer(50 * time.Millisecond)
			select {
			case <-c.ackNotify:
				t.Stop()
			case <-c.closedCh:
				t.Stop()
				return total, io.ErrClosedPipe
			case <-t.C:
				// Защита от дедлока при потере ACK на TUN: отправляем 0-байтовый ACK-зонд без сдвига mySeq,
				// чтобы собеседник прислал актуальный ACK и размер окна.
				c.mu.Lock()
				if c.closed {
					c.mu.Unlock()
					return total, io.ErrClosedPipe
				}
				seq := c.mySeq
				ack := c.peerNext
				c.mu.Unlock()

				_ = c.writePacket(0x10, nil, seq, ack)
			}
		}
	}
	return total, nil
}

func (c *tunTCPConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	seq := c.mySeq
	c.mySeq++
	ack := c.peerNext
	select {
	case <-c.closedCh:
	default:
		close(c.closedCh)
	}
	c.notifyRx()
	c.notifyAck()
	c.mu.Unlock()

	if c.activeMode && c.upPort != 0 {
		c.tz.removeUpstreamConn(c.upPort)
	}
	_ = c.writePacket(0x11, nil, seq, ack) // FIN | ACK
	return nil
}

func (c *tunTCPConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IP(c.key.targetIP[:]), Port: int(c.key.targetPort)}
}

func (c *tunTCPConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IP(c.key.clientIP[:]), Port: int(c.key.clientPort)}
}

func (c *tunTCPConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.mu.Unlock()
	c.notifyRx()
	return nil
}

func (c *tunTCPConn) SetReadDeadline(t time.Time) error {
	return c.SetDeadline(t)
}

func (c *tunTCPConn) SetWriteDeadline(t time.Time) error {
	return nil
}
