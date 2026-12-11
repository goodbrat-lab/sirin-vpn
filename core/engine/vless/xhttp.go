package vless

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http2"
)

// XHTTPConfig содержит параметры для соединения VLESS через XHTTP (stream-one).
type XHTTPConfig struct {
	Reality *RealityConfig
	Path    string
	Mode    string
	CDNHost string // хост назначения за CDN (для :authority и Host), при этом SNI в TLS остаётся фронт-доменом
}

// buildXHTTPRequest формирует HTTP/2 POST запрос для XHTTP соединения с учётом CDN фронтинга.
func buildXHTTPRequest(ctx context.Context, cfg *XHTTPConfig, pr io.Reader) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sni := ""
	if cfg.Reality != nil {
		sni = cfg.Reality.SNI
		if sni == "" && len(cfg.Reality.SNIList) > 0 {
			sni = cfg.Reality.SNIList[0]
		}
	}
	if sni == "" {
		sni = DefaultRealitySNIs[0]
	}

	normPath := cfg.Path
	if normPath == "" {
		normPath = "/api/v2/stream"
	}
	if !strings.HasPrefix(normPath, "/") {
		normPath = "/" + normPath
	}
	if !strings.HasSuffix(normPath, "/") {
		normPath = normPath + "/"
	}

	// Для CDN фронтинга: TLS ClientHello SNI остаётся доменом CDN (cfg.Reality.SNI),
	// а HTTP/2 :authority и Host заголовок указывают на фактический бэкенд (cfg.CDNHost).
	hostHeader := sni
	if cfg.CDNHost != "" {
		hostHeader = cfg.CDNHost
	}

	reqURL := fmt.Sprintf("https://%s%s", hostHeader, normPath)
	req, err := http.NewRequestWithContext(ctx, "POST", reqURL, pr)
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Host = hostHeader

	ua, chPlatform, chMobile := xhttpBrowserHeadersForOS(runtime.GOOS)
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Priority", "u=1, i")
	req.Header.Set("Referer", fmt.Sprintf("https://%s%s?x_padding=XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX", hostHeader, normPath))
	req.Header.Set("Sec-CH-UA", `"Chromium";v="152", "Not?A_Brand";v="24", "Google Chrome";v="152"`)
	req.Header.Set("Sec-CH-UA-Mobile", chMobile)
	req.Header.Set("Sec-CH-UA-Platform", chPlatform)
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-Accel-Buffering", "no")

	return req, nil
}

// xhttpBrowserHeadersForOS подбирает консистентную тройку (User-Agent, Sec-CH-UA-Platform, Sec-CH-UA-Mobile)
// под реальную ОС клиента, чтобы исключить несоответствие с параметрами TCP/IP-стека (TTL, TCP Timestamp) при CDN-фронтинге.
func xhttpBrowserHeadersForOS(goos string) (userAgent, secPlatform, secMobile string) {
	const chromeVer = "152." + "0.0.0"
	switch goos {
	case "android":
		return "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + chromeVer + " Mobile Safari/537.36", `"Android"`, "?1"
	case "darwin":
		return "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + chromeVer + " Safari/537.36", `"macOS"`, "?0"
	case "ios":
		return "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/" + chromeVer + " Mobile/15E148 Safari/604.1", `"iOS"`, "?1"
	case "linux":
		return "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + chromeVer + " Safari/537.36", `"Linux"`, "?0"
	default:
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + chromeVer + " Safari/537.36", `"Windows"`, "?0"
	}
}

// DialXHTTP выполняет TLS Reality рукопожатие, инициирует HTTP/2 POST стрим
// и передаёт заголовок VLESS, возвращая net.Conn для прозрачной передачи данных.
func DialXHTTP(ctx context.Context, uuid [16]byte, target string, cfg *XHTTPConfig) (net.Conn, error) {
	conn, err := Dial(ctx, cfg.Reality)
	if err != nil {
		return nil, fmt.Errorf("reality dial: %w", err)
	}

	t := &http2.Transport{
		AllowHTTP:       false,
		ReadIdleTimeout: 15 * time.Second,
		PingTimeout:     5 * time.Second,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}
	cc, err := t.NewClientConn(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("http2 client conn: %w", err)
	}

	vlessReq := &Request{
		UUID:   uuid,
		Cmd:    CmdTCP,
		Target: target,
		Flow:   "",
	}
	hdr, err := vlessReq.Encode()
	if err != nil {
		cc.Close()
		conn.Close()
		return nil, fmt.Errorf("encode vless header: %w", err)
	}

	pr, pw := io.Pipe()

	req, err := buildXHTTPRequest(ctx, cfg, pr)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = cc.Close()
		_ = conn.Close()
		return nil, err
	}
	req.Header.Set("X-Accel-Buffering", "no")

	hdrDone := make(chan error, 1)
	go func() {
		_, werr := pw.Write(hdr)
		hdrDone <- werr
	}()

	resp, err := cc.RoundTrip(req)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = cc.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("xhttp roundtrip: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		_ = pr.Close()
		_ = pw.Close()
		_ = cc.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("xhttp unexpected status: %s", resp.Status)
	}

	xc := &XHTTPConn{
		uConn:    conn,
		h2Conn:   cc,
		pr:       pr,
		pw:       pw,
		respBody: resp.Body,
		hdrDone:  hdrDone,
	}
	xc.ensureInit()
	return xc, nil
}

// XHTTPConn реализует интерфейс net.Conn поверх HTTP/2 потока XHTTP.
// Дедлайны чтения/записи реализованы поверх потока, не затрагивая нижний uConn,
// чтобы таймауты proveRung/netToTun не разрушали http2.ClientConn.readLoop().
type XHTTPConn struct {
	uConn         net.Conn
	h2Conn        *http2.ClientConn
	pr            *io.PipeReader
	pw            *io.PipeWriter
	respBody      io.ReadCloser
	hdrDone       <-chan error
	hdrWaited     bool
	wmu           sync.Mutex
	rmu           sync.Mutex
	rxBuf         bytes.Buffer
	rxErr         error
	responseRead  bool
	initOnce      sync.Once
	readCh        chan struct{}
	readDlChanged chan struct{}
	readDeadline  time.Time
	writeDeadline time.Time
	dlMu          sync.Mutex
	closeMu       sync.Mutex
	closeCh       chan struct{}
	closed        bool
}

func (c *XHTTPConn) ensureInit() {
	c.initOnce.Do(func() {
		c.readCh = make(chan struct{}, 1)
		c.readDlChanged = make(chan struct{}, 1)
		c.closeCh = make(chan struct{})
		if c.respBody != nil {
			go c.readLoop()
		}
	})
}

func (c *XHTTPConn) notifyRead() {
	select {
	case c.readCh <- struct{}{}:
	default:
	}
}

func (c *XHTTPConn) readLoop() {
	var respHeader [2]byte
	if _, err := io.ReadFull(c.respBody, respHeader[:]); err != nil {
		c.rmu.Lock()
		c.rxErr = fmt.Errorf("read vless response header: %w", err)
		c.rmu.Unlock()
		c.notifyRead()
		return
	}
	addonLen := int(respHeader[1])
	if addonLen > 0 {
		addonBuf := make([]byte, addonLen)
		if _, err := io.ReadFull(c.respBody, addonBuf); err != nil {
			c.rmu.Lock()
			c.rxErr = fmt.Errorf("read vless response addon: %w", err)
			c.rmu.Unlock()
			c.notifyRead()
			return
		}
	}
	c.rmu.Lock()
	c.responseRead = true
	c.rmu.Unlock()

	tmp := make([]byte, 32*1024)
	for {
		n, err := c.respBody.Read(tmp)
		if n > 0 {
			c.rmu.Lock()
			c.rxBuf.Write(tmp[:n])
			c.rmu.Unlock()
			c.notifyRead()
		}
		if err != nil {
			c.rmu.Lock()
			c.rxErr = err
			c.rmu.Unlock()
			c.notifyRead()
			return
		}
	}
}

func (c *XHTTPConn) Read(b []byte) (int, error) {
	c.ensureInit()
	for {
		c.rmu.Lock()
		if c.rxBuf.Len() > 0 {
			n, err := c.rxBuf.Read(b)
			c.rmu.Unlock()
			return n, err
		}
		if c.rxErr != nil {
			err := c.rxErr
			c.rmu.Unlock()
			return 0, err
		}
		c.rmu.Unlock()

		c.dlMu.Lock()
		dl := c.readDeadline
		c.dlMu.Unlock()

		var timer *time.Timer
		var timerC <-chan time.Time
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(rem)
			timerC = timer.C
		}

		select {
		case <-c.readCh:
			if timer != nil {
				timer.Stop()
			}
		case <-c.readDlChanged:
			if timer != nil {
				timer.Stop()
			}
		case <-c.closeCh:
			if timer != nil {
				timer.Stop()
			}
			return 0, net.ErrClosed
		case <-timerC:
			return 0, os.ErrDeadlineExceeded
		}
	}
}

func (c *XHTTPConn) Write(b []byte) (int, error) {
	c.ensureInit()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if !c.hdrWaited && c.hdrDone != nil {
		select {
		case err := <-c.hdrDone:
			if err != nil {
				return 0, fmt.Errorf("write vless request header: %w", err)
			}
			c.hdrWaited = true
		case <-c.closeCh:
			return 0, net.ErrClosed
		}
	}

	c.dlMu.Lock()
	dl := c.writeDeadline
	c.dlMu.Unlock()

	if dl.IsZero() {
		return c.pw.Write(b)
	}
	rem := time.Until(dl)
	if rem <= 0 {
		return 0, os.ErrDeadlineExceeded
	}

	// Запись с дедлайном: при истечении срока закрываем pipe/соединение, чтобы
	// заблокированный io.PipeWriter не завис навечно на мёртвом HTTP/2 потоке.
	type wres struct {
		n   int
		err error
	}
	ch := make(chan wres, 1)
	go func() {
		n, err := c.pw.Write(b)
		ch <- wres{n, err}
	}()
	timer := time.NewTimer(rem)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.n, r.err
	case <-c.closeCh:
		return 0, net.ErrClosed
	case <-timer.C:
		_ = c.Close()
		return 0, os.ErrDeadlineExceeded
	}
}

func (c *XHTTPConn) Close() error {
	c.ensureInit()
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return nil
	}
	c.closed = true
	close(c.closeCh)
	c.closeMu.Unlock()

	if c.pr != nil {
		_ = c.pr.Close()
	}
	if c.pw != nil {
		_ = c.pw.Close()
	}
	if c.respBody != nil {
		_ = c.respBody.Close()
	}
	if c.h2Conn != nil {
		_ = c.h2Conn.Close()
	}
	if c.uConn != nil {
		return c.uConn.Close()
	}
	return nil
}

func (c *XHTTPConn) LocalAddr() net.Addr {
	return c.uConn.LocalAddr()
}

func (c *XHTTPConn) RemoteAddr() net.Addr {
	return c.uConn.RemoteAddr()
}

func (c *XHTTPConn) SetDeadline(t time.Time) error {
	c.ensureInit()
	c.dlMu.Lock()
	c.readDeadline = t
	c.writeDeadline = t
	c.dlMu.Unlock()
	select {
	case c.readDlChanged <- struct{}{}:
	default:
	}
	return nil
}

func (c *XHTTPConn) SetReadDeadline(t time.Time) error {
	c.ensureInit()
	c.dlMu.Lock()
	c.readDeadline = t
	c.dlMu.Unlock()
	select {
	case c.readDlChanged <- struct{}{}:
	default:
	}
	return nil
}

func (c *XHTTPConn) SetWriteDeadline(t time.Time) error {
	c.dlMu.Lock()
	c.writeDeadline = t
	c.dlMu.Unlock()
	return nil
}
