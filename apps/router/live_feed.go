package main

import (
	"strings"
	"sync"
	"time"
)

const liveFeedMaxEvents = 200

// LiveEvent описывает одно живое событие маршрутизации/DNS для монитора соединений в Web UI.
type LiveEvent struct {
	ID         int64  `json:"id"`
	TS         int64  `json:"ts"`
	TimeStr    string `json:"time"`
	ClientIP   string `json:"client_ip,omitempty"`
	ClientName string `json:"client_name,omitempty"`
	Domain     string `json:"domain"`
	Route      string `json:"route"` // "vpn" | "zapret2" | "direct" | "blocked" | "psn_proxy"
	Detail     string `json:"detail,omitempty"`
}

type LiveFeed struct {
	mu     sync.RWMutex
	events []LiveEvent
	nextID int64
}

var GlobalLiveFeed = &LiveFeed{
	events: make([]LiveEvent, 0, liveFeedMaxEvents),
}

func (f *LiveFeed) Record(clientIP, domain, route, detail string) {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if domain == "" {
		return
	}
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()

	// Дедупликация: не спамим одинаковыми событиями (domain + route) чаще раза в 2 секунды
	if n := len(f.events); n > 0 {
		last := f.events[n-1]
		if last.Domain == domain && last.Route == route && now.Unix()-last.TS <= 2 {
			return
		}
	}

	f.nextID++
	ev := LiveEvent{
		ID:       f.nextID,
		TS:       now.Unix(),
		TimeStr:  now.Format("15:04:05"),
		ClientIP: clientIP,
		Domain:   domain,
		Route:    route,
		Detail:   detail,
	}
	if len(f.events) >= liveFeedMaxEvents {
		copy(f.events, f.events[1:])
		f.events[len(f.events)-1] = ev
	} else {
		f.events = append(f.events, ev)
	}
}

// Snapshot возвращает последние события в обратном порядке (новые сверху).
func (f *LiveFeed) Snapshot(limit int) []LiveEvent {
	f.mu.RLock()
	defer f.mu.RUnlock()
	total := len(f.events)
	if limit <= 0 || limit > total {
		limit = total
	}
	out := make([]LiveEvent, 0, limit)
	for i := total - 1; i >= total-limit; i-- {
		out = append(out, f.events[i])
	}
	return out
}
