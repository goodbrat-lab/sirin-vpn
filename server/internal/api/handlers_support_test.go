package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestSupportHub_DiagAndTunnelFlow(t *testing.T) {
	stPath := filepath.Join(t.TempDir(), "clients.json")
	st, err := NewStorage(stPath)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	c, err := st.Add("FriendRouter", 30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	srv := New(&Config{AdminToken: "secret-admin"}, st)

	// 1. Router polls and registers online with full router identity
	req := httptest.NewRequest(http.MethodGet, "/v1/support/poll?key="+c.UUID+"&version=2.3.6&hostname=OpenWrt-Ivan&model=Xiaomi+AX3600&mac=aa:bb:cc:dd:ee:ff&vpn_up=true&nowait=1", nil)
	rec := httptest.NewRecorder()
	srv.HandleSupportPoll(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("poll status = %d, want 200", rec.Code)
	}

	routers := srv.support.ListRouters()
	if len(routers) != 1 || !routers[0].Online || routers[0].Name != "FriendRouter" || routers[0].Model != "Xiaomi AX3600" || routers[0].MAC != "aa:bb:cc:dd:ee:ff" || routers[0].Hostname != "OpenWrt-Ivan" {
		t.Fatalf("unexpected routers list: %+v", routers)
	}

	// 2. Admin creates tunnel session -> Router picks it up -> full-duplex IO works
	createBody := `{"uuid":"` + c.UUID + `","action":"tunnel","target":"127.0.0.1:22"}`
	reqC := httptest.NewRequest(http.MethodPost, "/v1/admin/support/connect", bytes.NewBufferString(createBody))
	recC := httptest.NewRecorder()
	srv.HandleAdminSupportConnect(recC, reqC)
	if recC.Code != http.StatusOK {
		t.Fatalf("connect status = %d, body=%s", recC.Code, recC.Body.String())
	}
	var cResp struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(recC.Body.Bytes(), &cResp); err != nil || cResp.SessionID == "" {
		t.Fatalf("bad connect response: %s", recC.Body.String())
	}

	// Router polls and receives tunnel task
	reqP2 := httptest.NewRequest(http.MethodGet, "/v1/support/poll?key="+c.UUID+"&nowait=1", nil)
	recP2 := httptest.NewRecorder()
	srv.HandleSupportPoll(recP2, reqP2)
	var task SupportTask
	_ = json.Unmarshal(recP2.Body.Bytes(), &task)
	if task.Action != "tunnel" || task.SessionID != cResp.SessionID || task.Target != "127.0.0.1:22" {
		t.Fatalf("unexpected task: %+v", task)
	}

	// Admin writes "SSH-HELLO" -> Router reads it
	reqW := httptest.NewRequest(http.MethodPost, "/v1/admin/support/io?session="+cResp.SessionID, bytes.NewBufferString("SSH-HELLO"))
	recW := httptest.NewRecorder()
	srv.HandleAdminSupportIO(recW, reqW)
	if recW.Code != http.StatusNoContent {
		t.Fatalf("admin write status = %d", recW.Code)
	}

	reqR := httptest.NewRequest(http.MethodGet, "/v1/support/io?key="+c.UUID+"&session="+cResp.SessionID, nil)
	recR := httptest.NewRecorder()
	srv.HandleSupportRouterIO(recR, reqR)
	if recR.Code != http.StatusOK || recR.Body.String() != "SSH-HELLO" {
		t.Fatalf("router read = %d %q", recR.Code, recR.Body.String())
	}

	// Router writes "SSH-BANNER" -> Admin reads it
	reqRW := httptest.NewRequest(http.MethodPost, "/v1/support/io?key="+c.UUID+"&session="+cResp.SessionID, bytes.NewBufferString("SSH-BANNER"))
	recRW := httptest.NewRecorder()
	srv.HandleSupportRouterIO(recRW, reqRW)
	if recRW.Code != http.StatusNoContent {
		t.Fatalf("router write status = %d", recRW.Code)
	}

	reqAR := httptest.NewRequest(http.MethodGet, "/v1/admin/support/io?session="+cResp.SessionID, nil)
	recAR := httptest.NewRecorder()
	srv.HandleAdminSupportIO(recAR, reqAR)
	got, _ := io.ReadAll(recAR.Body)
	if recAR.Code != http.StatusOK || string(got) != "SSH-BANNER" {
		t.Fatalf("admin read = %d %q", recAR.Code, string(got))
	}

	// 3. Diag round-trip
	doneCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		reqD := httptest.NewRequest(http.MethodPost, "/v1/admin/support/connect", bytes.NewBufferString(`{"uuid":"`+c.UUID+`","action":"diag"}`))
		recD := httptest.NewRecorder()
		srv.HandleAdminSupportConnect(recD, reqD)
		doneCh <- recD
	}()

	time.Sleep(50 * time.Millisecond)
	reqPD := httptest.NewRequest(http.MethodGet, "/v1/support/poll?key="+c.UUID+"&nowait=1", nil)
	recPD := httptest.NewRecorder()
	srv.HandleSupportPoll(recPD, reqPD)
	var diagTask SupportTask
	_ = json.Unmarshal(recPD.Body.Bytes(), &diagTask)
	if diagTask.Action != "diag" || diagTask.SessionID == "" {
		t.Fatalf("expected diag task, got %+v", diagTask)
	}

	reqUp := httptest.NewRequest(http.MethodPost, "/v1/support/diag?key="+c.UUID+"&session="+diagTask.SessionID, bytes.NewBufferString(`{"filename":"diag.txt","report":"ALL OK"}`))
	recUp := httptest.NewRecorder()
	srv.HandleSupportDiag(recUp, reqUp)
	if recUp.Code != http.StatusOK {
		t.Fatalf("diag upload status = %d", recUp.Code)
	}

	recD := <-doneCh
	if recD.Code != http.StatusOK || !bytes.Contains(recD.Body.Bytes(), []byte("ALL OK")) {
		t.Fatalf("admin diag resp = %d %s", recD.Code, recD.Body.String())
	}
}

func TestSupportAdminIP_NoXFFBypass(t *testing.T) {
	t.Setenv("SIRIN_SUPPORT_ADMIN_IPS", "203.0.113.10")

	// Прямой запрос с чужого IP + поддельный X-Forwarded-For / X-Real-IP должен быть отклонён
	reqSpoof := httptest.NewRequest(http.MethodGet, "/v1/admin/support/routers", nil)
	reqSpoof.RemoteAddr = "198.51.100.77:12345"
	reqSpoof.Header.Set("X-Forwarded-For", "203.0.113.10")
	reqSpoof.Header.Set("X-Real-IP", "203.0.113.10")
	if isSupportAdminIPAllowed(reqSpoof) {
		t.Fatal("spoofed XFF/X-Real-IP from non-loopback RemoteAddr must be rejected")
	}

	// Запрос через локальный прокси (127.0.0.1) с доверенным правым XFF — разрешён
	reqProxy := httptest.NewRequest(http.MethodGet, "/v1/admin/support/routers", nil)
	reqProxy.RemoteAddr = "127.0.0.1:43210"
	reqProxy.Header.Set("X-Forwarded-For", "198.51.100.77, 203.0.113.10")
	if !isSupportAdminIPAllowed(reqProxy) {
		t.Fatal("trusted rightmost XFF from 127.0.0.1 must be allowed")
	}

	// Запрос через локальный прокси (127.0.0.1) с поддельным левым XFF — отклонён
	reqProxySpoof := httptest.NewRequest(http.MethodGet, "/v1/admin/support/routers", nil)
	reqProxySpoof.RemoteAddr = "127.0.0.1:43210"
	reqProxySpoof.Header.Set("X-Forwarded-For", "203.0.113.10, 198.51.100.77")
	if isSupportAdminIPAllowed(reqProxySpoof) {
		t.Fatal("spoofed leftmost XFF behind 127.0.0.1 must be rejected")
	}
}

func TestSupportSanitizeDiagFilename(t *testing.T) {
	cases := map[string]string{
		"../../etc/cron.d/pwn": "pwn",
		`..\..\evil.txt`:       "evil.txt",
		"..":                   "sirin-diag.txt",
		".":                    "sirin-diag.txt",
		"":                     "sirin-diag.txt",
		"bad\x00name.txt":      "sirin-diag.txt",
		"bad\nname.txt":        "sirin-diag.txt",
		"router-diag-1.txt":    "router-diag-1.txt",
	}
	for in, want := range cases {
		if got := sanitizeDiagFilename(in); got != want {
			t.Errorf("sanitizeDiagFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSupportHub_ContextCancelDisplaceAndRouterDelete(t *testing.T) {
	hub := NewSupportHub()

	// 1. Отмена контекста немедленно освобождает TakePendingOrWait и очищает waiter
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan SupportTask, 1)
	go func() {
		done <- hub.TakePendingOrWait(ctx, "router-1", 10*time.Second)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case task := <-done:
		if task.Action != "none" {
			t.Fatalf("expected action=none on cancel, got %+v", task)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("TakePendingOrWait did not return on context cancel")
	}
	hub.mu.Lock()
	_, waiterLeft := hub.waiters["router-1"]
	hub.mu.Unlock()
	if waiterLeft {
		t.Fatal("waiter leaked after context cancel")
	}

	// 2. CreateSession закрывает вытесненную pending-сессию
	s1 := hub.CreateSession("router-1", "tunnel", "127.0.0.1:22", 0, "")
	s2 := hub.CreateSession("router-1", "tunnel", "127.0.0.1:80", 0, "")
	if !s1.IsClosed() {
		t.Fatal("displaced pending session s1 must be closed")
	}
	if _, ok := hub.GetSession(s1.id); ok {
		t.Fatal("displaced pending session s1 must be removed from hub.sessions")
	}
	if _, ok := hub.GetSession(s2.id); !ok {
		t.Fatal("new session s2 must be active")
	}

	// 3. DELETE от роутера удаляет сессию из hub.sessions через CloseSession
	stPath := filepath.Join(t.TempDir(), "clients.json")
	st, _ := NewStorage(stPath)
	c, _ := st.Add("RouterDel", 30)
	srv := New(&Config{AdminToken: "tok"}, st)
	sess := srv.support.CreateSession(c.UUID, "tunnel", "127.0.0.1:22", 0, "")

	reqDel := httptest.NewRequest(http.MethodDelete, "/v1/support/io?key="+c.UUID+"&session="+sess.id, nil)
	recDel := httptest.NewRecorder()
	srv.HandleSupportRouterIO(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("router DELETE status = %d, want 200", recDel.Code)
	}
	srv.support.mu.Lock()
	_, stillInMap := srv.support.sessions[sess.id]
	srv.support.mu.Unlock()
	if stillInMap {
		t.Fatal("router DELETE must remove session from support.sessions")
	}
}

func TestSupportDiagAndRouterIO_RejectRevokedClient(t *testing.T) {
	stPath := filepath.Join(t.TempDir(), "clients.json")
	st, err := NewStorage(stPath)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	c, err := st.Add("RevokedRouter", 30)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	srv := New(&Config{AdminToken: "tok"}, st)

	diagSess := srv.support.CreateSession(c.UUID, "diag", "", 0, "")
	tunSess := srv.support.CreateSession(c.UUID, "tunnel", "127.0.0.1:22", 0, "")

	// Отзываем клиента после создания сессий
	if err := st.Revoke(c.UUID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	reqDiag := httptest.NewRequest(http.MethodPost, "/v1/support/diag?key="+c.UUID+"&session="+diagSess.id, bytes.NewBufferString(`{"filename":"d.txt","report":"ok"}`))
	recDiag := httptest.NewRecorder()
	srv.HandleSupportDiag(recDiag, reqDiag)
	if recDiag.Code != http.StatusForbidden {
		t.Fatalf("HandleSupportDiag for revoked client: got %d, want 403", recDiag.Code)
	}

	reqIO := httptest.NewRequest(http.MethodGet, "/v1/support/io?key="+c.UUID+"&session="+tunSess.id, nil)
	recIO := httptest.NewRecorder()
	srv.HandleSupportRouterIO(recIO, reqIO)
	if recIO.Code != http.StatusForbidden {
		t.Fatalf("HandleSupportRouterIO for revoked client: got %d, want 403", recIO.Code)
	}
}
