package api

import (
	"bytes"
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
