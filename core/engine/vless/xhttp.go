package vless

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"
)

// XHTTPConfig содержит параметры для соединения VLESS через XHTTP ("stream-one" или "packet-up").
type XHTTPConfig struct {
	Reality *RealityConfig
	Path    string
	Mode    string // "stream-one" (по умолчанию) или "packet-up" (для CDN / TurboFlare / белых списков)
	CDNHost string // хост назначения за CDN (для :authority и Host), при этом SNI в TLS остаётся фронт-доменом

	// Параметры режима packet-up (xmux / CDN rate-limit защита):
	MaxConcurrency     int // макс. одновременных POST-запросов (по умолчанию 4)
	MaxEachPostBytes   int // макс. размер одного POST (по умолчанию 512 КБ)
	MinPostsIntervalMs int // мин. интервал между POST в мс (по умолчанию 25 мс)
}

func randomXPadding() string {
	var lenByte [1]byte
	_, _ = rand.Read(lenByte[:])
	// 32..95 случайных байт -> 64..190 hex-символов (устраняет статическую сигнатуру XXX...)
	n := 32 + int(lenByte[0])%64
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func randomSessionIDHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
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
	req.Header.Set("Referer", fmt.Sprintf("https://%s%s?x_padding=%s", hostHeader, normPath, randomXPadding()))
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

// DialXHTTP выполняет TLS Reality рукопожатие, инициирует HTTP/2 стрим
// ("stream-one" по умолчанию или "packet-up" для CDN/TurboFlare)
// и передаёт заголовок VLESS, возвращая net.Conn для прозрачной передачи данных.
func DialXHTTP(ctx context.Context, uuid [16]byte, target string, cfg *XHTTPConfig) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Mode), "packet-up") {
		return dialXHTTPPacketUp(ctx, uuid, target, cfg)
	}
	conn, err := Dial(ctx, cfg.Reality)
	if err != nil {
		return nil, fmt.Errorf("reality dial: %w", err)
	}

	t := &http2.Transport{
		AllowHTTP: false,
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

	bp := newBufferedPipe(256 * 1024)

	// Отдельный контекст жизни HTTP/2-стрима: отмена dial ctx (например raceCtx после победы в гонке)
	// обрывает только начальный RoundTrip, но не убивает уже установленный XHTTP-туннель.
	streamCtx, streamCancel := context.WithCancel(context.Background())
	req, err := buildXHTTPRequest(streamCtx, cfg, bp)
	if err != nil {
		streamCancel()
		_ = bp.Close()
		_ = cc.Close()
		_ = conn.Close()
		return nil, err
	}
	req.Header.Set("X-Accel-Buffering", "no")

	stopCancel := context.AfterFunc(ctx, streamCancel)
	hdrDone := make(chan error, 1)
	go func() {
		_, werr := bp.Write(hdr)
		hdrDone <- werr
	}()

	resp, err := cc.RoundTrip(req)
	if !stopCancel() && err == nil && streamCtx.Err() != nil {
		_ = resp.Body.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		} else {
			err = streamCtx.Err()
		}
	}
	if err != nil {
		streamCancel()
		_ = bp.Close()
		_ = cc.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("xhttp roundtrip: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		streamCancel()
		_ = resp.Body.Close()
		_ = bp.Close()
		_ = cc.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("xhttp unexpected status: %s", resp.Status)
	}

	xc := &XHTTPConn{
		uConn:        conn,
		h2Conn:       cc,
		pr:           bp,
		pw:           bp,
		respBody:     resp.Body,
		hdrDone:      hdrDone,
		streamCancel: streamCancel,
	}
	return xc, nil
}

// bufferedPipe — потокобезопасный буферизованный io.ReadWriteCloser вместо синхронного io.Pipe().
// Позволяет XHTTPConn.Write не блокироваться на каждом 1280-байтном пакете и даёт http2.ClientConn
// агрегировать пакеты в крупные 16 КБ HTTP/2 DATA-фреймы (устраняет мелкую фрагментацию и падение скорости).
type bufferedPipe struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	maxBuf int
	rClosed bool
	wClosed bool
}

func newBufferedPipe(maxBuf int) *bufferedPipe {
	bp := &bufferedPipe{
		buf:    make([]byte, 0, 32*1024),
		maxBuf: maxBuf,
	}
	bp.cond = sync.NewCond(&bp.mu)
	return bp
}

func (bp *bufferedPipe) Read(p []byte) (int, error) {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	for len(bp.buf) == 0 {
		if bp.rClosed {
			return 0, io.ErrClosedPipe
		}
		if bp.wClosed {
			return 0, io.EOF
		}
		bp.cond.Wait()
	}
	n := copy(p, bp.buf)
	if n == len(bp.buf) {
		bp.buf = bp.buf[:0]
	} else {
		copy(bp.buf, bp.buf[n:])
		bp.buf = bp.buf[:len(bp.buf)-n]
	}
	bp.cond.Broadcast()
	return n, nil
}

func (bp *bufferedPipe) Write(p []byte) (int, error) {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	written := 0
	for written < len(p) {
		if bp.rClosed || bp.wClosed {
			return written, io.ErrClosedPipe
		}
		for len(bp.buf) >= bp.maxBuf && !bp.rClosed && !bp.wClosed {
			bp.cond.Wait()
		}
		if bp.rClosed || bp.wClosed {
			return written, io.ErrClosedPipe
		}
		space := bp.maxBuf - len(bp.buf)
		chunk := len(p) - written
		if chunk > space {
			chunk = space
		}
		bp.buf = append(bp.buf, p[written:written+chunk]...)
		written += chunk
		bp.cond.Signal()
	}
	return written, nil
}

func (bp *bufferedPipe) CloseRead() error {
	bp.mu.Lock()
	bp.rClosed = true
	bp.buf = nil
	bp.cond.Broadcast()
	bp.mu.Unlock()
	return nil
}

func (bp *bufferedPipe) CloseWrite() error {
	bp.mu.Lock()
	bp.wClosed = true
	bp.cond.Broadcast()
	bp.mu.Unlock()
	return nil
}

func (bp *bufferedPipe) Close() error {
	bp.mu.Lock()
	bp.rClosed = true
	bp.wClosed = true
	bp.buf = nil
	bp.cond.Broadcast()
	bp.mu.Unlock()
	return nil
}

type streamReadResult struct {
	data []byte
	err  error
}

// streamDeadlineReader обеспечивает безопасный per-stream SetReadDeadline поверх HTTP/2 resp.Body
// без вызова SetReadDeadline на разделяемом uConn (что иначе роняет readLoop http2.ClientConn).
type streamDeadlineReader struct {
	src io.ReadCloser

	dlMu     sync.Mutex
	started  bool
	closed   bool
	ch       chan streamReadResult
	done     chan struct{}
	deadline time.Time
	dlNotify chan struct{}

	rmu sync.Mutex
	buf []byte
	err error
}

func (r *streamDeadlineReader) ensureStarted() (chan streamReadResult, chan struct{}, bool) {
	r.dlMu.Lock()
	defer r.dlMu.Unlock()
	if r.closed {
		return nil, nil, false
	}
	if !r.started {
		r.started = true
		// 32 × 16 КБ = 512 КБ буфер чтения под BDP на 80-150 мс RTT (устраняет искусственный backpressure HTTP/2)
		r.ch = make(chan streamReadResult, 32)
		r.done = make(chan struct{})
		src, ch, done := r.src, r.ch, r.done
		go func() {
			defer close(ch)
			for {
				tmp := make([]byte, 16*1024)
				n, err := src.Read(tmp)
				if n > 0 {
					select {
					case ch <- streamReadResult{data: tmp[:n]}:
					case <-done:
						return
					}
				}
				if err != nil {
					select {
					case ch <- streamReadResult{err: err}:
					case <-done:
					}
					return
				}
			}
		}()
	}
	return r.ch, r.done, true
}

func (r *streamDeadlineReader) SetReadDeadline(t time.Time) {
	r.dlMu.Lock()
	r.deadline = t
	if r.dlNotify != nil {
		close(r.dlNotify)
		r.dlNotify = nil
	}
	r.dlMu.Unlock()
}

func (r *streamDeadlineReader) Close() {
	r.dlMu.Lock()
	if r.closed {
		r.dlMu.Unlock()
		return
	}
	r.closed = true
	if r.done != nil {
		close(r.done)
	}
	r.dlMu.Unlock()
}

func (r *streamDeadlineReader) Read(b []byte) (int, error) {
	ch, done, ok := r.ensureStarted()
	if !ok {
		return 0, net.ErrClosed
	}

	r.rmu.Lock()
	defer r.rmu.Unlock()

	for {
		if len(r.buf) > 0 {
			n := copy(b, r.buf)
			r.buf = r.buf[n:]
			return n, nil
		}
		if r.err != nil {
			return 0, r.err
		}

		r.dlMu.Lock()
		if r.closed {
			r.dlMu.Unlock()
			return 0, net.ErrClosed
		}
		dl := r.deadline
		if r.dlNotify == nil {
			r.dlNotify = make(chan struct{})
		}
		notify := r.dlNotify
		r.dlMu.Unlock()

		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer := time.NewTimer(wait)
			select {
			case res, chOK := <-ch:
				timer.Stop()
				if !chOK {
					r.err = io.EOF
					return 0, io.EOF
				}
				if len(res.data) > 0 {
					r.buf = res.data
				}
				if res.err != nil {
					r.err = res.err
				}
			case <-timer.C:
				return 0, os.ErrDeadlineExceeded
			case <-notify:
				timer.Stop()
			case <-done:
				timer.Stop()
				return 0, net.ErrClosed
			}
		} else {
			select {
			case res, chOK := <-ch:
				if !chOK {
					r.err = io.EOF
					return 0, io.EOF
				}
				if len(res.data) > 0 {
					r.buf = res.data
				}
				if res.err != nil {
					r.err = res.err
				}
			case <-notify:
			case <-done:
				return 0, net.ErrClosed
			}
		}
	}
}

// XHTTPConn реализует интерфейс net.Conn поверх HTTP/2 потока XHTTP.
type XHTTPConn struct {
	uConn        net.Conn
	h2Conn       *http2.ClientConn
	pr           io.ReadCloser
	pw           io.WriteCloser
	respBody     io.ReadCloser
	hdrDone      <-chan error
	hdrWaited    bool
	streamCancel context.CancelFunc
	sr           *streamDeadlineReader
	wmu          sync.Mutex
	rmu          sync.Mutex
	closeMu      sync.Mutex
	responseRead bool
	closed       bool
}

func (c *XHTTPConn) reader() *streamDeadlineReader {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.sr == nil {
		c.sr = &streamDeadlineReader{src: c.respBody}
		if c.closed {
			c.sr.Close()
		}
	}
	return c.sr
}

func (c *XHTTPConn) Read(b []byte) (int, error) {
	rd := c.reader()
	c.rmu.Lock()
	if !c.responseRead {
		var respHeader [2]byte
		if _, err := io.ReadFull(rd, respHeader[:]); err != nil {
			c.rmu.Unlock()
			return 0, fmt.Errorf("read vless response header: %w", err)
		}
		addonLen := int(respHeader[1])
		if addonLen > 0 {
			addonBuf := make([]byte, addonLen)
			if _, err := io.ReadFull(rd, addonBuf); err != nil {
				c.rmu.Unlock()
				return 0, fmt.Errorf("read vless response addon: %w", err)
			}
		}
		c.responseRead = true
	}
	c.rmu.Unlock()

	return rd.Read(b)
}

func (c *XHTTPConn) Write(b []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if !c.hdrWaited && c.hdrDone != nil {
		if err := <-c.hdrDone; err != nil {
			return 0, fmt.Errorf("write vless request header: %w", err)
		}
		c.hdrWaited = true
	}
	return c.pw.Write(b)
}

func (c *XHTTPConn) Close() error {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return nil
	}
	c.closed = true
	sr := c.sr
	streamCancel := c.streamCancel
	c.closeMu.Unlock()

	if streamCancel != nil {
		streamCancel()
	}
	if sr != nil {
		sr.Close()
	}
	if c.pr != nil {
		_ = c.pr.Close()
	}
	if c.pw != nil && any(c.pw) != any(c.pr) {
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
	return c.SetReadDeadline(t)
}

func (c *XHTTPConn) SetReadDeadline(t time.Time) error {
	c.reader().SetReadDeadline(t)
	return nil
}

func (c *XHTTPConn) SetWriteDeadline(t time.Time) error {
	// Намеренно не выставляем дедлайн на uConn: его разделяет http2.ClientConn,
	// и i/o timeout на uConn необратимо закрывает весь HTTP/2 транспорт.
	return nil
}

// normalizedPacketUpLimits возвращает безопасные лимиты режима packet-up для CDN / TurboFlare.
func normalizedPacketUpLimits(cfg *XHTTPConfig) (maxConc int, maxPostBytes int, minInterval time.Duration) {
	maxConc = cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = 4
	}
	if maxConc > 16 {
		maxConc = 16
	}
	maxPostBytes = cfg.MaxEachPostBytes
	if maxPostBytes <= 0 {
		maxPostBytes = 512 * 1024
	}
	minMs := cfg.MinPostsIntervalMs
	if minMs <= 0 {
		minMs = 25
	}
	return maxConc, maxPostBytes, time.Duration(minMs) * time.Millisecond
}

// dialXHTTPPacketUp реализует режим XHTTP packet-up (раздельный GET download + серия пронумерованных POST upload)
// с ограничением MaxConcurrency / MaxEachPostBytes / MinPostsIntervalMs для стабильной работы через CDN (Cloudflare/TurboFlare).
func dialXHTTPPacketUp(ctx context.Context, uuid [16]byte, target string, cfg *XHTTPConfig) (net.Conn, error) {
	conn, err := Dial(ctx, cfg.Reality)
	if err != nil {
		return nil, fmt.Errorf("reality dial: %w", err)
	}

	t := &http2.Transport{
		AllowHTTP: false,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}
	cc, err := t.NewClientConn(conn)
	if err != nil {
		_ = conn.Close()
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
		_ = cc.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("encode vless header: %w", err)
	}

	sessionID := randomSessionIDHex()
	streamCtx, streamCancel := context.WithCancel(context.Background())
	baseReq, err := buildXHTTPRequest(streamCtx, cfg, nil)
	if err != nil {
		streamCancel()
		_ = cc.Close()
		_ = conn.Close()
		return nil, err
	}
	baseURL := strings.TrimSuffix(baseReq.URL.String(), "/")
	hostHeader := baseReq.Host

	// 1. Download-стрим: GET <path>/<sessionID>
	getReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, baseURL+"/"+sessionID, nil)
	if err != nil {
		streamCancel()
		_ = cc.Close()
		_ = conn.Close()
		return nil, err
	}
	getReq.Host = hostHeader
	getReq.Header = baseReq.Header.Clone()
	getReq.Header.Del("Content-Type")

	stopCancel := context.AfterFunc(ctx, streamCancel)
	resp, err := cc.RoundTrip(getReq)
	if !stopCancel() && err == nil && streamCtx.Err() != nil {
		_ = resp.Body.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		} else {
			err = streamCtx.Err()
		}
	}
	if err != nil {
		streamCancel()
		_ = cc.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("xhttp packet-up GET: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		streamCancel()
		_ = resp.Body.Close()
		_ = cc.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("xhttp packet-up GET status: %s", resp.Status)
	}

	maxConc, maxPostBytes, minInterval := normalizedPacketUpLimits(cfg)
	pc := &XHTTPPacketUpConn{
		uConn:        conn,
		h2Conn:       cc,
		respBody:     resp.Body,
		streamCtx:    streamCtx,
		streamCancel: streamCancel,
		baseURL:      baseURL + "/" + sessionID,
		hostHeader:   hostHeader,
		baseHeaders:  baseReq.Header.Clone(),
		sem:          make(chan struct{}, maxConc),
		maxPostBytes: maxPostBytes,
		minInterval:  minInterval,
	}

	// 2. Отправляем VLESS-заголовок первым POST (seq=0)
	if _, err := pc.Write(hdr); err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("xhttp packet-up header POST: %w", err)
	}
	return pc, nil
}

// XHTTPPacketUpConn реализует net.Conn поверх XHTTP packet-up (GET download + sequenced POST upload).
type XHTTPPacketUpConn struct {
	uConn        net.Conn
	h2Conn       *http2.ClientConn
	respBody     io.ReadCloser
	streamCtx    context.Context
	streamCancel context.CancelFunc
	srMu         sync.Mutex
	sr           *streamDeadlineReader
	baseURL      string
	hostHeader   string
	baseHeaders  http.Header
	sem          chan struct{}
	maxPostBytes int
	minInterval  time.Duration

	seq         atomic.Uint64
	lastPostMu  sync.Mutex
	lastPostAt  time.Time
	rmu         sync.Mutex
	hdrStripped bool
	closed      atomic.Bool
}

func (c *XHTTPPacketUpConn) reader() *streamDeadlineReader {
	c.srMu.Lock()
	defer c.srMu.Unlock()
	if c.sr == nil {
		c.sr = &streamDeadlineReader{src: c.respBody}
		if c.closed.Load() {
			c.sr.Close()
		}
	}
	return c.sr
}

func (c *XHTTPPacketUpConn) Read(b []byte) (int, error) {
	rd := c.reader()
	c.rmu.Lock()
	defer c.rmu.Unlock()

	if !c.hdrStripped {
		var hdr [2]byte
		if _, err := io.ReadFull(rd, hdr[:]); err != nil {
			return 0, err
		}
		addonLen := int(hdr[1])
		if addonLen > 0 {
			if _, err := io.CopyN(io.Discard, rd, int64(addonLen)); err != nil {
				return 0, err
			}
		}
		c.hdrStripped = true
	}
	return rd.Read(b)
}

func (c *XHTTPPacketUpConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	reqCtx := c.streamCtx
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	totalWritten := 0
	for len(p) > 0 {
		chunkSize := len(p)
		if chunkSize > c.maxPostBytes {
			chunkSize = c.maxPostBytes
		}
		chunk := p[:chunkSize]
		p = p[chunkSize:]

		c.sem <- struct{}{}
		c.lastPostMu.Lock()
		if !c.lastPostAt.IsZero() {
			if wait := c.minInterval - time.Since(c.lastPostAt); wait > 0 {
				time.Sleep(wait)
			}
		}
		c.lastPostAt = time.Now()
		seq := c.seq.Add(1) - 1
		c.lastPostMu.Unlock()

		postURL := fmt.Sprintf("%s/%d", c.baseURL, seq)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, postURL, bytes.NewReader(chunk))
		if err != nil {
			<-c.sem
			return totalWritten, err
		}
		req.Host = c.hostHeader
		req.Header = c.baseHeaders.Clone()
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Referer", fmt.Sprintf("%s?x_padding=%s", c.baseURL, randomXPadding()))
		req.ContentLength = int64(len(chunk))

		resp, err := c.h2Conn.RoundTrip(req)
		<-c.sem
		if err != nil {
			return totalWritten, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return totalWritten, fmt.Errorf("xhttp packet-up POST seq=%d status: %s", seq, resp.Status)
		}
		totalWritten += len(chunk)
	}
	return totalWritten, nil
}

func (c *XHTTPPacketUpConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	if c.streamCancel != nil {
		c.streamCancel()
	}
	c.srMu.Lock()
	sr := c.sr
	c.srMu.Unlock()
	if sr != nil {
		sr.Close()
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

func (c *XHTTPPacketUpConn) LocalAddr() net.Addr  { return c.uConn.LocalAddr() }
func (c *XHTTPPacketUpConn) RemoteAddr() net.Addr { return c.uConn.RemoteAddr() }
func (c *XHTTPPacketUpConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}
func (c *XHTTPPacketUpConn) SetReadDeadline(t time.Time) error {
	c.reader().SetReadDeadline(t)
	return nil
}
func (c *XHTTPPacketUpConn) SetWriteDeadline(t time.Time) error { return nil }
