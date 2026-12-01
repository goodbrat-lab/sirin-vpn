package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamMonitorNoEscalateOnIdle(t *testing.T) {
	var escalated atomic.Bool
	m := newStreamMonitor(func() {
		escalated.Store(true)
	})
	defer m.Close()

	// Соединение открылось, но данных нет (idle)
	time.Sleep(1500 * time.Millisecond)

	if escalated.Load() {
		t.Fatalf("монитор не должен эскалировать при отсутствии данных")
	}
}

func TestStreamMonitorNoEscalateOnFastStream(t *testing.T) {
	var escalated atomic.Bool
	m := newStreamMonitor(func() {
		escalated.Store(true)
	})
	defer m.Close()

	// Шлём 1 МБайт в секунду (8 Мбит/с > 5 Мбит/с)
	for i := 0; i < 3; i++ {
		m.AddClientBytes(100)
		m.AddServerBytes(1_000_000)
		time.Sleep(500 * time.Millisecond)
	}

	if escalated.Load() {
		t.Fatalf("монитор не должен эскалировать при быстрой скорости (8 Мбит/с)")
	}
}

func TestStreamMonitorEscalatesOnThrottledStream(t *testing.T) {
	var escalated atomic.Bool
	m := newStreamMonitor(func() {
		escalated.Store(true)
	})
	defer m.Close()

	// Имитируем троттлинг ТСПУ: клиент шлёт запрос, сервер отдаёт всего 100 КБ/с (800 кбит/с < 5 Мбит/с)
	// непрерывно в течение 3.5 секунд.
	start := time.Now()
	for time.Since(start) < 3500*time.Millisecond {
		m.AddClientBytes(50)
		m.AddServerBytes(25_000)
		time.Sleep(250 * time.Millisecond)
		if escalated.Load() {
			break
		}
	}

	if !escalated.Load() {
		t.Fatalf("монитор обязан был эскалировать на задушенном потоке!")
	}
}

func TestStreamMonitorEscalatesOn16KBStall(t *testing.T) {
	var escalated atomic.Bool
	m := newStreamMonitorWithMin(16*1024, func() {
		escalated.Store(true)
	})
	defer m.Close()

	// Имитируем успешный TLS-хэндшейк + 16 КБ данных от сервера, после чего ТСПУ делает silent drop
	m.AddServerBytes(16 * 1024)
	time.Sleep(50 * time.Millisecond)
	m.AddClientBytes(512) // клиент шлёт HTTP/TLS запрос и ждёт ответа

	deadline := time.Now().Add(5500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if escalated.Load() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("монитор обязан был детектировать заморозку потока после 16 КБ (0 Б/с)!")
}

func TestStreamMonitorNoStallAfterLargeTransfer(t *testing.T) {
	var escalated atomic.Bool
	m := newStreamMonitorWithMin(16*1024, func() {
		escalated.Store(true)
	})
	defer m.Close()

	// Уже передано > 64 КБ (зона риска 16 КБ пройдена)
	m.AddServerBytes(128 * 1024)
	time.Sleep(50 * time.Millisecond)
	m.AddClientBytes(128)
	time.Sleep(3500 * time.Millisecond)

	if escalated.Load() {
		t.Fatalf("монитор не должен срабатывать как 16KB stall после передачи > 64 КБ")
	}
}

func TestStreamMonitorEscalatesOnMidResponse16KBStall(t *testing.T) {
	var escalated atomic.Bool
	m := newStreamMonitorWithMin(16*1024, func() {
		escalated.Store(true)
	})
	defer m.Close()

	// Реальный сценарий ТСПУ: клиент шлёт HTTP GET, сервер отдаёт первые ~16 КБ ответа,
	// и затем поток замирает на 0 Б/с (без повторных запросов от клиента).
	m.AddClientBytes(512)
	time.Sleep(30 * time.Millisecond)
	m.AddServerBytes(16 * 1024)

	deadline := time.Now().Add(5500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if escalated.Load() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("монитор обязан был детектировать заморозку посередине ответа после 16 КБ!")
}
