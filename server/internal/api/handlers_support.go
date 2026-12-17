package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	supportSessionMaxTTL    = 30 * time.Minute
	supportPollReadWait     = 15 * time.Second
	supportMaxChunkBytes    = 256 * 1024
	supportMaxDiagBytes     = 256 * 1024
	supportQueueChanSize    = 64
	supportRouterOnlineTTL  = 90 * time.Second
)

// SupportRouterInfo описывает онлайн-статус роутера, подключённого к Remote Assist.
type SupportRouterInfo struct {
	UUID        string    `json:"uuid"`
	Name        string    `json:"name"`
	DeviceID    string    `json:"device_id,omitempty"`
	Hostname    string    `json:"hostname,omitempty"`
	Model       string    `json:"model,omitempty"`
	MAC         string    `json:"mac,omitempty"`
	Version     string    `json:"version,omitempty"`
	Transport   string    `json:"transport,omitempty"`
	VPNUp       bool      `json:"vpn_up"`
	WANIP       string    `json:"wan_ip,omitempty"`
	LastSeen    time.Time `json:"last_seen"`
	LastSeenSec int64     `json:"last_seen_sec"`
	Online      bool      `json:"online"`
}

// SupportTask описывает команду, которую админ поставил роутеру.
type SupportTask struct {
	SessionID string `json:"session_id"`
	Action    string `json:"action"` // "none", "diag", "tunnel"
	Target    string `json:"target,omitempty"`
	Timestamp int64  `json:"ts,omitempty"`
	Signature string `json:"sig,omitempty"`
}

type supportSession struct {
	id         string
	routerUUID string
	action     string // "diag" или "tunnel"
	target     string // "127.0.0.1:22" или "127.0.0.1:80"
	ts         int64
	sig        string
	createdAt  time.Time
	expiresAt  time.Time

	// Полнодуплексные каналы байтовых чанков для режима "tunnel"
	adminToRouter chan []byte
	routerToAdmin chan []byte

	// Результат для режима "diag"
	diagMu     sync.Mutex
	diagDone   chan struct{}
	diagReport string
	diagFile   string

	closeOnce sync.Once
	closedCh  chan struct{}
}

func newSupportSession(routerUUID, action, target string, ts int64, sig string) *supportSession {
	var b [16]byte
	_, _ = rand.Read(b[:])
	now := time.Now()
	return &supportSession{
		id:            hex.EncodeToString(b[:]),
		routerUUID:    routerUUID,
		action:        action,
		target:        target,
		ts:            ts,
		sig:           sig,
		createdAt:     now,
		expiresAt:     now.Add(supportSessionMaxTTL),
		adminToRouter: make(chan []byte, supportQueueChanSize),
		routerToAdmin: make(chan []byte, supportQueueChanSize),
		diagDone:      make(chan struct{}),
		closedCh:      make(chan struct{}),
	}
}

func (sess *supportSession) Close() {
	sess.closeOnce.Do(func() {
		close(sess.closedCh)
	})
}

func (sess *supportSession) IsClosed() bool {
	select {
	case <-sess.closedCh:
		return true
	default:
		return time.Now().After(sess.expiresAt)
	}
}

// SupportHub координирует Always-Ready Remote Assist сессии между админом и роутерами за NAT/динамическим IP.
type SupportHub struct {
	mu       sync.Mutex
	routers  map[string]*SupportRouterInfo
	pending  map[string]*supportSession // routerUUID -> ожидающая задача для следующего poll
	sessions map[string]*supportSession // sessionID -> активная сессия
	waiters  map[string]chan struct{}   // routerUUID -> канал немедленного пробуждения long-poll
}

func NewSupportHub() *SupportHub {
	return &SupportHub{
		routers:  make(map[string]*SupportRouterInfo),
		pending:  make(map[string]*supportSession),
		sessions: make(map[string]*supportSession),
		waiters:  make(map[string]chan struct{}),
	}
}

func (h *SupportHub) cleanupLocked(now time.Time) {
	for id, sess := range h.sessions {
		if now.After(sess.expiresAt) || sess.IsClosed() {
			sess.Close()
			delete(h.sessions, id)
			if cur, ok := h.pending[sess.routerUUID]; ok && cur == sess {
				delete(h.pending, sess.routerUUID)
			}
		}
	}
}

func (h *SupportHub) RecordPoll(uuid, name, deviceID, hostname, model, mac, version, transport, wanIP string, vpnUp bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	h.cleanupLocked(now)
	h.routers[uuid] = &SupportRouterInfo{
		UUID:      uuid,
		Name:      name,
		DeviceID:  deviceID,
		Hostname:  hostname,
		Model:     model,
		MAC:       mac,
		Version:   version,
		Transport: transport,
		VPNUp:     vpnUp,
		WANIP:     wanIP,
		LastSeen:  now,
	}
}

func (h *SupportHub) TakePendingOrWait(ctx context.Context, uuid string, wait time.Duration) SupportTask {
	h.mu.Lock()
	if sess, ok := h.pending[uuid]; ok && !sess.IsClosed() {
		delete(h.pending, uuid)
		h.mu.Unlock()
		return SupportTask{
			SessionID: sess.id,
			Action:    sess.action,
			Target:    sess.target,
			Timestamp: sess.ts,
			Signature: sess.sig,
		}
	}
	if wait <= 0 {
		h.mu.Unlock()
		return SupportTask{Action: "none"}
	}
	ch := make(chan struct{}, 1)
	h.waiters[uuid] = ch
	h.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ch:
		h.mu.Lock()
		defer h.mu.Unlock()
		if sess, ok := h.pending[uuid]; ok && !sess.IsClosed() {
			delete(h.pending, uuid)
			return SupportTask{
				SessionID: sess.id,
				Action:    sess.action,
				Target:    sess.target,
				Timestamp: sess.ts,
				Signature: sess.sig,
			}
		}
		return SupportTask{Action: "none"}
	case <-ctx.Done():
		h.mu.Lock()
		if cur, ok := h.waiters[uuid]; ok && cur == ch {
			delete(h.waiters, uuid)
		}
		h.mu.Unlock()
		return SupportTask{Action: "none"}
	case <-timer.C:
		h.mu.Lock()
		if cur, ok := h.waiters[uuid]; ok && cur == ch {
			delete(h.waiters, uuid)
		}
		h.mu.Unlock()
		return SupportTask{Action: "none"}
	}
}

func (h *SupportHub) CreateSession(routerUUID, action, target string, ts int64, sig string) *supportSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cleanupLocked(time.Now())
	if prev, ok := h.pending[routerUUID]; ok && prev != nil {
		prev.Close()
		delete(h.sessions, prev.id)
		delete(h.pending, routerUUID)
	}
	sess := newSupportSession(routerUUID, action, target, ts, sig)
	h.sessions[sess.id] = sess
	h.pending[routerUUID] = sess
	if ch, ok := h.waiters[routerUUID]; ok {
		delete(h.waiters, routerUUID)
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return sess
}

func (h *SupportHub) GetSession(id string) (*supportSession, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.sessions[id]
	if !ok || sess.IsClosed() {
		return nil, false
	}
	return sess, true
}

func (h *SupportHub) CloseSession(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.sessions[id]
	if !ok {
		return false
	}
	sess.Close()
	delete(h.sessions, id)
	if cur, ok := h.pending[sess.routerUUID]; ok && cur == sess {
		delete(h.pending, sess.routerUUID)
	}
	return true
}

func (h *SupportHub) ListRouters() []SupportRouterInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	h.cleanupLocked(now)
	out := make([]SupportRouterInfo, 0, len(h.routers))
	for _, r := range h.routers {
		cp := *r
		age := now.Sub(r.LastSeen)
		cp.LastSeenSec = int64(age.Seconds())
		cp.Online = age <= supportRouterOnlineTTL
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastSeen.After(out[j].LastSeen)
	})
	return out
}

// sanitizeDiagFilename очищает имя файла от путей (path traversal) и управляющих символов.
func sanitizeDiagFilename(name string) string {
	s := strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if s == "" {
		return "sirin-diag.txt"
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "sirin-diag.txt"
		}
	}
	base := filepath.Base(s)
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return "sirin-diag.txt"
	}
	return base
}

// isSupportAdminIPAllowed проверяет опциональный whitelist статических IP админа (env SIRIN_SUPPORT_ADMIN_IPS).
func isSupportAdminIPAllowed(r *http.Request) bool {
	allow := strings.TrimSpace(os.Getenv("SIRIN_SUPPORT_ADMIN_IPS"))
	if allow == "" {
		return true
	}
	ip := clientIP(r)
	for _, item := range strings.Split(allow, ",") {
		if strings.TrimSpace(item) == ip {
			return true
		}
	}
	return false
}

// HandleSupportPoll — GET /v1/support/poll?key=<UUID>&version=...&device_id=...&vpn_up=true&transport=...
// Вызывается роутером в фоне (long-poll до 15 сек). Возвращает SupportTask.
func (s *Server) HandleSupportPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Contract: "v1", Status: "error", Error: "method not allowed"})
		return
	}
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		writeJSON(w, http.StatusUnauthorized, ErrorResponse{Contract: "v1", Status: "refused", Error: "key required"})
		return
	}
	client, ok := s.storage.Get(key)
	if !ok || client.Revoked || (client.ExpiresAt != nil && client.ExpiresAt.Unix() < time.Now().Unix()) {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Contract: "v1", Status: "refused", Error: "invalid key"})
		return
	}

	version := strings.TrimSpace(r.URL.Query().Get("version"))
	deviceID := strings.TrimSpace(r.URL.Query().Get("device_id"))
	hostname := strings.TrimSpace(r.URL.Query().Get("hostname"))
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	mac := strings.TrimSpace(r.URL.Query().Get("mac"))
	transport := strings.TrimSpace(r.URL.Query().Get("transport"))
	vpnUp := r.URL.Query().Get("vpn_up") == "true" || r.URL.Query().Get("vpn_up") == "1"
	wanIP := clientIP(r)

	s.support.RecordPoll(client.UUID, client.Name, deviceID, hostname, model, mac, version, transport, wanIP, vpnUp)

	wait := 10 * time.Second
	if r.URL.Query().Get("nowait") == "1" {
		wait = 0
	}
	task := s.support.TakePendingOrWait(r.Context(), client.UUID, wait)
	writeJSON(w, http.StatusOK, task)
}

// HandleSupportDiag — POST /v1/support/diag?key=<UUID>&session=<ID>
// Роутер загружает готовый диагностический отчёт по запросу админа.
func (s *Server) HandleSupportDiag(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Contract: "v1", Status: "error", Error: "method not allowed"})
		return
	}
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	sessID := strings.TrimSpace(r.URL.Query().Get("session"))
	client, clientOK := s.storage.Get(key)
	if !clientOK || client.Revoked {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Contract: "v1", Status: "refused", Error: "invalid key"})
		return
	}
	sess, ok := s.support.GetSession(sessID)
	if !ok || sess.routerUUID != key || (sess.action != "diag" && sess.action != "upgrade") {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Contract: "v1", Status: "refused", Error: "invalid session"})
		return
	}
	var payload struct {
		Filename string `json:"filename"`
		Report   string `json:"report"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, supportMaxDiagBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Contract: "v1", Status: "error", Error: "read body failed"})
		return
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		payload.Report = string(body)
		payload.Filename = "sirin-diag.txt"
	}

	sess.diagMu.Lock()
	sess.diagReport = payload.Report
	sess.diagFile = sanitizeDiagFilename(payload.Filename)
	select {
	case <-sess.diagDone:
	default:
		close(sess.diagDone)
	}
	sess.diagMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleSupportRouterIO — GET (читать от админа) / POST (писать админу) / DELETE (закрыть)
// /v1/support/io?key=<UUID>&session=<ID>
func (s *Server) HandleSupportRouterIO(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	sessID := strings.TrimSpace(r.URL.Query().Get("session"))
	client, clientOK := s.storage.Get(key)
	if !clientOK || client.Revoked {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Contract: "v1", Status: "refused", Error: "invalid key"})
		return
	}
	sess, ok := s.support.GetSession(sessID)
	if !ok || sess.routerUUID != key || sess.action != "tunnel" {
		w.WriteHeader(http.StatusGone)
		return
	}
	if r.Method == http.MethodDelete {
		s.support.CloseSession(sessID)
		w.WriteHeader(http.StatusOK)
		return
	}
	serveSupportIO(w, r, sess, true)
}

// HandleAdminSupportRouters — GET /v1/admin/support/routers
func (s *Server) HandleAdminSupportRouters(w http.ResponseWriter, r *http.Request) {
	if !isSupportAdminIPAllowed(r) {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Contract: "v1", Status: "refused", Error: "admin ip not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"routers": s.support.ListRouters(),
	})
}

// HandleAdminSupportConnect — POST /v1/admin/support/connect
// Body: {"uuid":"...", "action":"diag"|"tunnel", "target":"127.0.0.1:22"|"127.0.0.1:80"}
func (s *Server) HandleAdminSupportConnect(w http.ResponseWriter, r *http.Request) {
	if !isSupportAdminIPAllowed(r) {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Contract: "v1", Status: "refused", Error: "admin ip not allowed"})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Contract: "v1", Status: "error", Error: "method not allowed"})
		return
	}
	var req struct {
		UUID      string `json:"uuid"`
		Action    string `json:"action"`
		Target    string `json:"target"`
		Timestamp int64  `json:"ts"`
		Signature string `json:"sig"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Contract: "v1", Status: "error", Error: "invalid json"})
		return
	}
	req.UUID = strings.TrimSpace(req.UUID)
	if req.UUID == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Contract: "v1", Status: "error", Error: "uuid required"})
		return
	}
	if req.Action != "diag" && req.Action != "tunnel" && req.Action != "upgrade" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Contract: "v1", Status: "error", Error: "action must be diag, tunnel, or upgrade"})
		return
	}
	if req.Action == "tunnel" {
		if req.Target == "" {
			req.Target = "127.0.0.1:22"
		}
		if req.Target != "127.0.0.1:22" && req.Target != "127.0.0.1:80" {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Contract: "v1", Status: "error", Error: "target must be 127.0.0.1:22 or 127.0.0.1:80"})
			return
		}
	}

	sess := s.support.CreateSession(req.UUID, req.Action, req.Target, req.Timestamp, strings.TrimSpace(req.Signature))
	log.Printf("[SirinSupport] Создана сессия %s (action=%s, target=%s, admin_ip=%s)",
		sess.id[:8], req.Action, req.Target, clientIP(r))

	if req.Action == "diag" || req.Action == "upgrade" {
		waitDur := 22 * time.Second
		if req.Action == "upgrade" {
			waitDur = 90 * time.Second
			// Продлеваем WriteTimeout HTTP-сервера (30s), чтобы 90s upgrade не обрывался по таймауту записи.
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(100 * time.Second))
		}
		timer := time.NewTimer(waitDur)
		defer timer.Stop()
		select {
		case <-sess.diagDone:
			sess.diagMu.Lock()
			report := sess.diagReport
			filename := sess.diagFile
			sess.diagMu.Unlock()
			s.support.CloseSession(sess.id)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":         true,
				"session_id": sess.id,
				"filename":   filename,
				"report":     report,
			})
			return
		case <-timer.C:
			s.support.CloseSession(sess.id)
			writeJSON(w, http.StatusGatewayTimeout, ErrorResponse{Contract: "v1", Status: "error", Error: "router did not respond in time"})
			return
		case <-r.Context().Done():
			s.support.CloseSession(sess.id)
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": sess.id,
		"target":     sess.target,
		"expires_at": sess.expiresAt.Unix(),
	})
}

// HandleAdminSupportIO — GET/POST/DELETE /v1/admin/support/io?session=<ID>
func (s *Server) HandleAdminSupportIO(w http.ResponseWriter, r *http.Request) {
	if !isSupportAdminIPAllowed(r) {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Contract: "v1", Status: "refused", Error: "admin ip not allowed"})
		return
	}
	sessID := strings.TrimSpace(r.URL.Query().Get("session"))
	if r.Method == http.MethodDelete {
		s.support.CloseSession(sessID)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	sess, ok := s.support.GetSession(sessID)
	if !ok || sess.action != "tunnel" {
		w.WriteHeader(http.StatusGone)
		return
	}
	serveSupportIO(w, r, sess, false)
}

func serveSupportIO(w http.ResponseWriter, r *http.Request, sess *supportSession, isRouter bool) {
	var readCh, writeCh chan []byte
	if isRouter {
		readCh = sess.adminToRouter
		writeCh = sess.routerToAdmin
	} else {
		readCh = sess.routerToAdmin
		writeCh = sess.adminToRouter
	}

	switch r.Method {
	case http.MethodDelete:
		sess.Close()
		w.WriteHeader(http.StatusOK)
		return

	case http.MethodPost:
		data, err := io.ReadAll(io.LimitReader(r.Body, supportMaxChunkBytes))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(data) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case writeCh <- data:
			w.WriteHeader(http.StatusNoContent)
		case <-sess.closedCh:
			w.WriteHeader(http.StatusGone)
		case <-r.Context().Done():
			return
		case <-timer.C:
			w.WriteHeader(http.StatusGatewayTimeout)
		}

	case http.MethodGet:
		timer := time.NewTimer(supportPollReadWait)
		defer timer.Stop()
		select {
		case chunk := <-readCh:
			// Сливаем дополнительные готовые чанки без блокировки для снижения числа HTTP-запросов
			buf := make([]byte, 0, len(chunk))
			buf = append(buf, chunk...)
		drain:
			for len(buf) < supportMaxChunkBytes {
				select {
				case more := <-readCh:
					buf = append(buf, more...)
				default:
					break drain
				}
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(buf)
		case <-sess.closedCh:
			w.WriteHeader(http.StatusGone)
		case <-r.Context().Done():
			return
		case <-timer.C:
			w.WriteHeader(http.StatusNoContent)
		}

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
