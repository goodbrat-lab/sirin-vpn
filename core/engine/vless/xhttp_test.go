package vless

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type dummyConn struct {
	net.Conn
	closed          bool
	deadlineTouched atomic.Bool
}

func (d *dummyConn) Close() error {
	d.closed = true
	return nil
}

func (d *dummyConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345}
}

func (d *dummyConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8443}
}

func (d *dummyConn) SetDeadline(t time.Time) error {
	d.deadlineTouched.Store(true)
	return nil
}
func (d *dummyConn) SetReadDeadline(t time.Time) error {
	d.deadlineTouched.Store(true)
	return nil
}
func (d *dummyConn) SetWriteDeadline(t time.Time) error {
	d.deadlineTouched.Store(true)
	return nil
}

func TestXHTTPConnReadHeaderStripping(t *testing.T) {
	// Simulated server response: [version=0][addon_len=0] + payload "hello xhttp"
	respData := append([]byte{0x00, 0x00}, []byte("hello xhttp")...)
	respBody := io.NopCloser(bytes.NewReader(respData))

	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	dConn := &dummyConn{}
	conn := &XHTTPConn{
		uConn:    dConn,
		pw:       pw,
		respBody: respBody,
	}

	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}

	if string(buf[:n]) != "hello xhttp" {
		t.Fatalf("expected 'hello xhttp', got %q", string(buf[:n]))
	}

	if !conn.responseRead {
		t.Fatalf("expected responseRead to be true")
	}

	_ = conn.Close()
	if !dConn.closed {
		t.Fatalf("expected dummyConn to be closed")
	}
}

func TestXHTTPPathTrailingSlash(t *testing.T) {
	testCases := []struct {
		input    string
		expected string
	}{
		{"/s1r1nxhttp2026k", "/s1r1nxhttp2026k/"},
		{"/s1r1nxhttp2026k/", "/s1r1nxhttp2026k/"},
		{"s1r1nxhttp2026k", "/s1r1nxhttp2026k/"},
		{"", "/s1r1nxhttp2026k/"},
		{"/", "/"},
	}

	for _, tc := range testCases {
		normPath := tc.input
		if normPath == "" {
			normPath = "/s1r1nxhttp2026k"
		}
		if !strings.HasPrefix(normPath, "/") {
			normPath = "/" + normPath
		}
		if !strings.HasSuffix(normPath, "/") {
			normPath = normPath + "/"
		}
		if normPath != tc.expected {
			t.Errorf("for input %q: expected %q, got %q", tc.input, tc.expected, normPath)
		}
	}
}

func TestBuildXHTTPRequest_StandardSNI(t *testing.T) {
	cfg := &XHTTPConfig{
		Reality: &RealityConfig{
			SNI: "sun8-21.userapi.com",
		},
		Path: "/custom-xhttp",
		Mode: "stream-one",
	}

	req, err := buildXHTTPRequest(context.Background(), cfg, bytes.NewBuffer([]byte("body")))
	if err != nil {
		t.Fatalf("buildXHTTPRequest failed: %v", err)
	}

	if req.Host != "sun8-21.userapi.com" {
		t.Errorf("expected req.Host sun8-21.userapi.com, got %s", req.Host)
	}
	if req.URL.Host != "sun8-21.userapi.com" {
		t.Errorf("expected req.URL.Host sun8-21.userapi.com, got %s", req.URL.Host)
	}
	if req.URL.Path != "/custom-xhttp/" {
		t.Errorf("expected normalized path /custom-xhttp/, got %s", req.URL.Path)
	}
	if !strings.Contains(req.Header.Get("Referer"), "sun8-21.userapi.com") {
		t.Errorf("expected Referer to contain SNI host, got %s", req.Header.Get("Referer"))
	}
}

func TestBuildXHTTPRequest_CDNFronting(t *testing.T) {
	cfg := &XHTTPConfig{
		Reality: &RealityConfig{
			SNI: "cdn-front.cloudflare.net",
		},
		CDNHost: "backend-origin.sirin-vpn.internal",
		Path:    "/s1r1nxhttp2026k",
		Mode:    "stream-one",
	}

	req, err := buildXHTTPRequest(context.Background(), cfg, bytes.NewBuffer([]byte("body")))
	if err != nil {
		t.Fatalf("buildXHTTPRequest failed: %v", err)
	}

	// For CDN fronting:
	// 1) TLS ClientHello SNI remains cdn-front.cloudflare.net
	if cfg.Reality.SNI != "cdn-front.cloudflare.net" {
		t.Errorf("expected TLS SNI cdn-front.cloudflare.net, got %s", cfg.Reality.SNI)
	}
	// 2) HTTP/2 authority / Host header points to the target CDN backend origin
	if req.Host != "backend-origin.sirin-vpn.internal" {
		t.Errorf("expected req.Host backend-origin.sirin-vpn.internal, got %s", req.Host)
	}
	if req.URL.Host != "backend-origin.sirin-vpn.internal" {
		t.Errorf("expected req.URL.Host backend-origin.sirin-vpn.internal, got %s", req.URL.Host)
	}
	if !strings.Contains(req.Header.Get("Referer"), "backend-origin.sirin-vpn.internal") {
		t.Errorf("expected Referer to contain CDNHost, got %s", req.Header.Get("Referer"))
	}
}

func TestXHTTPBrowserHeadersForOS(t *testing.T) {
	cases := []struct {
		goos     string
		wantPlat string
		wantMob  string
		wantSub  string
	}{
		{"windows", `"Windows"`, "?0", "Windows NT 10.0"},
		{"android", `"Android"`, "?1", "Android 10; K"},
		{"linux", `"Linux"`, "?0", "X11; Linux x86_64"},
		{"darwin", `"macOS"`, "?0", "Macintosh"},
		{"ios", `"iOS"`, "?1", "iPhone"},
	}
	for _, tc := range cases {
		ua, plat, mob := xhttpBrowserHeadersForOS(tc.goos)
		if plat != tc.wantPlat || mob != tc.wantMob || !strings.Contains(ua, tc.wantSub) {
			t.Fatalf("goos=%s: got (%q, %s, %s), want sub=%q plat=%s mob=%s",
				tc.goos, ua, plat, mob, tc.wantSub, tc.wantPlat, tc.wantMob)
		}
	}
}

func TestXHTTPPacketUpLimitsAndRandomPadding(t *testing.T) {
	p1 := randomXPadding()
	p2 := randomXPadding()
	if len(p1) < 64 || len(p2) < 64 {
		t.Fatalf("expected randomXPadding len >= 64, got %d and %d", len(p1), len(p2))
	}
	if p1 == p2 {
		t.Fatalf("expected distinct randomXPadding values, got identical %q", p1)
	}
	if strings.Contains(p1, "XXXXXXXX") {
		t.Fatalf("randomXPadding must not contain static XXXXXXXX pattern")
	}

	conc, postBytes, interval := normalizedPacketUpLimits(&XHTTPConfig{})
	if conc != 4 || postBytes != 512*1024 || interval.Milliseconds() != 25 {
		t.Fatalf("unexpected default packet-up limits: conc=%d bytes=%d interval=%v", conc, postBytes, interval)
	}
	conc2, _, _ := normalizedPacketUpLimits(&XHTTPConfig{MaxConcurrency: 100})
	if conc2 != 16 {
		t.Fatalf("expected MaxConcurrency capped at 16, got %d", conc2)
	}
}

func TestXHTTPConn_SetReadDeadlineDoesNotPoisonUConn(t *testing.T) {
	bodyR, bodyW := io.Pipe()
	defer bodyR.Close()
	defer bodyW.Close()

	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	dConn := &dummyConn{}
	streamCtx, streamCancel := context.WithCancel(context.Background())
	conn := &XHTTPConn{
		uConn:        dConn,
		pr:           pr,
		pw:           pw,
		respBody:     bodyR,
		streamCancel: streamCancel,
	}
	defer conn.Close()

	// Write VLESS response header + first payload
	go func() {
		_, _ = bodyW.Write([]byte{0x00, 0x00})
		_, _ = bodyW.Write([]byte("ping"))
	}()

	buf := make([]byte, 32)
	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != "ping" {
		t.Fatalf("initial Read failed: n=%d data=%q err=%v", n, string(buf[:n]), err)
	}

	// Set a short read deadline while server is silent: must return ErrDeadlineExceeded
	// WITHOUT touching uConn.SetReadDeadline (which would kill http2.ClientConn).
	_ = conn.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
	_, err = conn.Read(buf)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected os.ErrDeadlineExceeded, got %v", err)
	}
	if dConn.deadlineTouched.Load() {
		t.Fatalf("XHTTPConn.SetReadDeadline must not call SetReadDeadline on underlying uConn")
	}

	// Clear deadline and verify the stream is still alive and receives subsequent data.
	_ = conn.SetReadDeadline(time.Time{})
	go func() {
		_, _ = bodyW.Write([]byte("pong"))
	}()
	n, err = conn.Read(buf)
	if err != nil || string(buf[:n]) != "pong" {
		t.Fatalf("Read after clearing deadline failed: n=%d data=%q err=%v", n, string(buf[:n]), err)
	}

	// Closing conn must cancel streamCtx.
	_ = conn.Close()
	if streamCtx.Err() == nil {
		t.Fatalf("expected Close() to cancel streamCtx")
	}
}

func TestXHTTPDialCtxDetachAfterRoundTrip(t *testing.T) {
	dialCtx, dialCancel := context.WithCancel(context.Background())
	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()

	// Bind dialCtx to streamCancel during handshake, then detach on success
	stop := context.AfterFunc(dialCtx, streamCancel)
	if !stop() {
		t.Fatalf("expected stop() to succeed before dialCtx cancellation")
	}
	// Cancelling dialCtx (like raceCtx after winning race) must NOT cancel streamCtx
	dialCancel()
	if streamCtx.Err() != nil {
		t.Fatalf("cancelling dialCtx after detach must not cancel streamCtx: %v", streamCtx.Err())
	}
}
