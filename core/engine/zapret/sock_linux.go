//go:build linux

package zapret

import (
	"net"
	"syscall"
	"unsafe"
)

// sendOOB отправляет data через обычный write, затем 1 байт TCP Urgent (MSG_OOB).
// Анализаторы ТСПУ (stateful DPI) склеивают OOB-байт с TLS-потоком (ломая SNI),
// тогда как целевой TLS-сервер (SO_OOBINLINE=0 по умолчанию) отбрасывает его.
//
// ИСПРАВЛЕНИЕ: старая реализация копировала data+oobByte в один buf и отправляла
// всё с флагом MSG_OOB — это некорректно. MSG_OOB должен содержать ровно 1 байт
// срочных данных, отправляемый отдельным syscall. Результат: TLS-запись на сервере
// получалась повреждённой (лишний байт в конце), соединение падало с TLS Alert.
func sendOOB(conn net.Conn, data []byte, oobByte byte) error {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		_, err := conn.Write(data)
		return err
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		_, werr := conn.Write(data)
		return werr
	}

	// Шаг 1: отправляем data обычным write (без MSG_OOB).
	if _, err := tc.Write(data); err != nil {
		return err
	}

	// Шаг 2: отправляем ровно 1 байт с флагом MSG_OOB (best-effort).
	// Шаг 1 (tc.Write) уже успешно записал data в TCP-поток: если ядро/платформа
	// отклонит MSG_OOB, ошибку возвращать нельзя, иначе вызывающий код повторно
	// запишет rec1 и повредит TLS-поток.
	oobBuf := [1]byte{oobByte}
	_ = rc.Write(func(fd uintptr) bool {
		_, _, errno := syscall.Syscall6(
			syscall.SYS_SENDTO,
			fd,
			uintptr(unsafe.Pointer(&oobBuf[0])),
			1,
			uintptr(syscall.MSG_OOB),
			0,
			0,
		)
		if errno == syscall.EAGAIN || errno == syscall.EWOULDBLOCK {
			return false
		}
		return true
	})
	return nil
}

// setConnTTL временно меняет IP_TTL на TCP-сокете.
func setConnTTL(conn net.Conn, ttl int) error {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return nil
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	_ = rc.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TTL, ttl)
	})
	return sockErr
}

// setPacketConnTTL временно меняет IP_TTL на UDP-сокете (для QUIC/UDP Fake Burst).
func setPacketConnTTL(pc net.PacketConn, ttl int) error {
	sc, ok := pc.(interface {
		SyscallConn() (syscall.RawConn, error)
	})
	if !ok {
		return nil
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	_ = rc.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TTL, ttl)
	})
	return sockErr
}

// trySendRawFakeTCP пытается отправить инъекцию фейковых TCP-пакетов (Fake ClientHello)
// в стиле Zapret 2026 (nfqws2 --dpi-desync=fake --dpi-desync-fooling=badsum,md5sig,badseq)
// через raw-сокет (доступно при запуске от root / CAP_NET_RAW на роутере OpenWrt/Linux):
//   1) Пакет с точным SEQ + TCP MD5 Signature (Option 19) + badsum + low TTL (ttl)
//   2) Пакет со сдвинутым SEQ (badseq = seq-10000) + badsum + повышенным TTL (ttl+2)
// Это защищает от пересчёта контрольных сумм на CGNAT и пробивает DPI на разной глубине хопов.
func trySendRawFakeTCP(conn net.Conn, fakePayload []byte, ttl int) bool {
	tc, ok := conn.(*net.TCPConn)
	if !ok || len(fakePayload) == 0 {
		return false
	}
	laddr, ok1 := tc.LocalAddr().(*net.TCPAddr)
	raddr, ok2 := tc.RemoteAddr().(*net.TCPAddr)
	if !ok1 || !ok2 {
		return false
	}
	srcIP := laddr.IP.To4()
	dstIP := raddr.IP.To4()
	if srcIP == nil || dstIP == nil {
		return false
	}

	// Читаем текущий snd_nxt и rcv_nxt через TCP_REPAIR (если есть CAP_NET_ADMIN)
	var seqNum, ackNum uint32
	rc, err := tc.SyscallConn()
	if err != nil {
		return false
	}

	const (
		TCP_REPAIR       = 19
		TCP_REPAIR_QUEUE = 20
		TCP_QUEUE_SEQ    = 21
		TCP_SEND_QUEUE   = 1
		TCP_RECV_QUEUE   = 2
	)

	gotSeq := false
	_ = rc.Control(func(fd uintptr) {
		if syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, TCP_REPAIR, 1) == nil {
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, TCP_REPAIR_QUEUE, TCP_SEND_QUEUE)
			var sq uint32
			slen := uint32(4)
			_, _, e1 := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.IPPROTO_TCP, TCP_QUEUE_SEQ, uintptr(unsafe.Pointer(&sq)), uintptr(unsafe.Pointer(&slen)), 0)
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, TCP_REPAIR_QUEUE, TCP_RECV_QUEUE)
			var rq uint32
			rlen := uint32(4)
			_, _, e2 := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.IPPROTO_TCP, TCP_QUEUE_SEQ, uintptr(unsafe.Pointer(&rq)), uintptr(unsafe.Pointer(&rlen)), 0)
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, TCP_REPAIR, 0)
			if e1 == 0 && e2 == 0 {
				seqNum = sq
				ackNum = rq
				gotSeq = true
			}
		}
	})
	if !gotSeq {
		return false
	}

	rawFd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_RAW, syscall.IPPROTO_RAW)
	if err != nil {
		return false
	}
	defer syscall.Close(rawFd)

	_ = syscall.SetsockoptInt(rawFd, syscall.IPPROTO_IP, syscall.IP_HDRINCL, 1)
	// Маркируем сокет 0x2, чтобы на роутере он гарантированно шёл через физический WAN
	_ = syscall.SetsockoptInt(rawFd, syscall.SOL_SOCKET, syscall.SO_MARK, 0x2)

	if ttl <= 0 {
		ttl = 4
	}
	var src4, dst4 [4]byte
	copy(src4[:], srcIP)
	copy(dst4[:], dstIP)

	var sa syscall.SockaddrInet4
	// sa.Port намеренно остаётся 0: Linux raw(7) возвращает EINVAL при ненулевом sin_port на SOCK_RAW + IPPROTO_RAW + IP_HDRINCL.
	copy(sa.Addr[:], dstIP)

	// Фейк 1: точный SEQ + TCP MD5 Signature (Option 19) + badsum + low TTL
	pkt1 := buildRawFakeTCPv4Packet(src4, dst4, uint16(laddr.Port), uint16(raddr.Port), seqNum, ackNum, ttl, fakePayload, false, true)
	sentAny := false
	if len(pkt1) > 0 {
		if err := syscall.Sendto(rawFd, pkt1, 0, &sa); err == nil {
			sentAny = true
		}
	}

	// Фейк 2: badseq (seq - 10000) + badsum + ttl+2 (пробивает более глубокий ТСПУ и переживает CGNAT)
	pkt2 := buildRawFakeTCPv4Packet(src4, dst4, uint16(laddr.Port), uint16(raddr.Port), seqNum, ackNum, ttl+2, fakePayload, true, false)
	if len(pkt2) > 0 {
		if err := syscall.Sendto(rawFd, pkt2, 0, &sa); err == nil {
			sentAny = true
		}
	}

	return sentAny
}
