package main

import (
	"sync"
	"sync/atomic"
)

// packetFlow повторяет engine.PacketFlow, позволяя оборачивать как реальный TUN,
// так и тестовые моки в HotSwapTun.
type packetFlow interface {
	ReadBatch() []byte
	WriteBatch(b []byte) bool
}

// HotSwapTun — обёртка поверх физического TUN-интерфейса (sirin0), обеспечивающая
// бесшовное переключение VPN-сессий (Make-Before-Break / Hot-Swap) внутри одного процесса:
//   - реальный TUN остаётся открытым и настроенным (nftables / RuDirect / dnsmasq не трогаются);
//   - при смене сервера старая сессия отсоединяется через SessionFlow.Detach(), мгновенно завершая свой ReadBatch();
//   - входящие из LAN пакеты буферизуются в кольцевом канале (256 пакетов) на время переключения (~300 мс)
//     и сразу подхватываются новой сессией.
type HotSwapTun struct {
	inner     packetFlow
	rxCh      chan []byte
	closeCh   chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
}

func NewHotSwapTun(inner packetFlow, bufSize int) *HotSwapTun {
	if bufSize <= 0 {
		bufSize = 256
	}
	h := &HotSwapTun{
		inner:   inner,
		rxCh:    make(chan []byte, bufSize),
		closeCh: make(chan struct{}),
	}
	go h.readLoop()
	return h
}

func (h *HotSwapTun) readLoop() {
	for {
		pkt := h.inner.ReadBatch()
		if len(pkt) == 0 {
			h.Close()
			return
		}
		if h.closed.Load() {
			return
		}
		// Неблокирующая запись: если буфер заполнился во время переключения,
		// вытесняем самый старый пакет, чтобы не тормозить чтение из TUN.
		select {
		case h.rxCh <- pkt:
		default:
			select {
			case <-h.rxCh:
			default:
			}
			select {
			case h.rxCh <- pkt:
			default:
			}
		}
	}
}

func (h *HotSwapTun) NewSessionFlow() *HotSwapSessionFlow {
	return &HotSwapSessionFlow{
		parent:   h,
		detachCh: make(chan struct{}),
	}
}

func (h *HotSwapTun) Close() {
	h.closeOnce.Do(func() {
		h.closed.Store(true)
		close(h.closeCh)
	})
}

// HotSwapSessionFlow — виртуальный PacketFlow одной конкретной VPN-сессии поверх HotSwapTun.
type HotSwapSessionFlow struct {
	parent     *HotSwapTun
	detachCh   chan struct{}
	detachOnce sync.Once
	detached   atomic.Bool
}

func (f *HotSwapSessionFlow) ReadBatch() []byte {
	select {
	case <-f.detachCh:
		return nil
	case <-f.parent.closeCh:
		return nil
	case pkt := <-f.parent.rxCh:
		if f.detached.Load() {
			// Возвращаем пакет обратно в буфер для следующей сессии, если успели отсоединиться
			select {
			case f.parent.rxCh <- pkt:
			default:
			}
			return nil
		}
		return pkt
	}
}

func (f *HotSwapSessionFlow) WriteBatch(b []byte) bool {
	if f.detached.Load() || f.parent.closed.Load() {
		return false
	}
	return f.parent.inner.WriteBatch(b)
}

func (f *HotSwapSessionFlow) Detach() {
	f.detachOnce.Do(func() {
		f.detached.Store(true)
		close(f.detachCh)
	})
}

// Close реализует engine.PacketFlow: отсоединяет сессию, НЕ закрывая базовый TUN (sirin0).
func (f *HotSwapSessionFlow) Close() {
	f.Detach()
}
