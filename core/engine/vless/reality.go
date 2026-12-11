package vless

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/crypto/hkdf"
)

type RealityConfig struct {
	ServerHost  string
	ServerPort  int
	PublicKey   []byte
	ShortID     []byte
	SNI         string   // например, sun8-21.userapi.com
	SNIList     []string // NEW: список SNI для перебора
	Fingerprint string   // "chrome"
	Control     func(network, address string, c syscall.RawConn) error
	// DialContext задаёт нижележащий транспорт для цепочки серверов (detour / dialerProxy).
	// Работает строго в режиме fail-closed: при ошибке соединение прерывается без отката на прямой net.Dialer.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	Logf        func(format string, args ...any)
}

// DefaultRealitySNIs contains trusted TLS 1.3 domains (VK, Kinopoisk, WB, IKEA, Microsoft, Apple, Samsung)
// used for Reality masking when neither SNIList nor SNI is specified.
var DefaultRealitySNIs = []string{
	"sun8-21.userapi.com",
	"www.kinopoisk.ru",
	"wildberries.ru",
	"www.ikea.com",
	"www.microsoft.com",
	"dl.delivery.mp.microsoft.com",
	"swcdn.apple.com",
	"www.samsung.com",
}

// Dial выполняет TCP-соединение и TLS 1.3 рукопожатие по протоколу Reality с маскировкой под Chrome.
// Если SNIList не пустой — пробует каждый SNI по очереди.
func Dial(ctx context.Context, cfg *RealityConfig) (net.Conn, error) {
	snis := cfg.SNIList
	if len(snis) == 0 {
		if cfg.SNI != "" {
			snis = []string{cfg.SNI}
		} else {
			snis = DefaultRealitySNIs
		}
	}

	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	const perSNITimeout = 2500 * time.Millisecond

	var lastErr error
	for _, sni := range snis {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		logf("[engine] vless: trying SNI %s", sni)
		attemptCtx := ctx
		var cancel context.CancelFunc
		if len(snis) > 1 {
			attemptCtx, cancel = context.WithTimeout(ctx, perSNITimeout)
		}
		conn, err := dialOne(attemptCtx, cfg, sni)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			logf("[engine] vless: handshake OK")
			return conn, nil
		}
		logf("[engine] vless: handshake failed (%v)", err)
		lastErr = err
	}
	return nil, lastErr
}

func dialOne(ctx context.Context, cfg *RealityConfig, sni string) (net.Conn, error) {
	addr := net.JoinHostPort(cfg.ServerHost, fmt.Sprintf("%d", cfg.ServerPort))
	var (
		rawConn net.Conn
		err     error
	)
	if cfg.DialContext != nil {
		// Режим цепочки серверов (Unbihex fail-closed): никакого тихого отката на прямой TCP при падении звена.
		rawConn, err = cfg.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("chain fail-closed dial: %w", err)
		}
	} else {
		d := &net.Dialer{
			Timeout: 5 * time.Second,
			Control: cfg.Control,
		}
		rawConn, err = d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("tcp dial: %w", err)
		}
	}

	tlsConfig := &utls.Config{
		ServerName:             sni,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	}

	uConn := utls.UClient(rawConn, tlsConfig, utls.HelloChrome_Auto)
	if err := uConn.BuildHandshakeState(); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("build handshake state: %w", err)
	}

	hello := uConn.HandshakeState.Hello
	hello.SessionId = make([]byte, 32)
	copy(hello.Raw[39:], hello.SessionId) // the fixed location of `Session ID`
	hello.SessionId[0] = 26               // Xray major version
	hello.SessionId[1] = 3                // Xray minor version
	hello.SessionId[2] = 27               // Xray patch version
	hello.SessionId[3] = 0                // reserved
	binary.BigEndian.PutUint32(hello.SessionId[4:], uint32(time.Now().Unix()))
	copy(hello.SessionId[8:], cfg.ShortID)

	publicKey, err := ecdh.X25519().NewPublicKey(cfg.PublicKey)
	if err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("invalid server public key: %w", err)
	}

	ecdhe := uConn.HandshakeState.State13.KeyShareKeys.Ecdhe
	if ecdhe == nil {
		ecdhe = uConn.HandshakeState.State13.KeyShareKeys.MlkemEcdhe
	}
	if ecdhe == nil {
		rawConn.Close()
		return nil, fmt.Errorf("fingerprint does not support TLS 1.3")
	}

	sharedKey, err := ecdhe.ECDH(publicKey)
	if err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("ecdh: %w", err)
	}

	hReader := hkdf.New(sha256.New, sharedKey, hello.Random[:20], []byte("REALITY"))
	authKey := make([]byte, 32)
	if _, err := io.ReadFull(hReader, authKey); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("hkdf: %w", err)
	}

	block, err := aes.NewCipher(authKey)
	if err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("aes gcm: %w", err)
	}

	aead.Seal(hello.SessionId[:0], hello.Random[20:], hello.SessionId[:16], hello.Raw)
	copy(hello.Raw[39:], hello.SessionId)

	if err := uConn.HandshakeContext(ctx); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("utls reality handshake: %w", err)
	}

	if err := VerifyRealityCert(uConn.ConnectionState().PeerCertificates, authKey); err != nil {
		_ = uConn.Close()
		return nil, err
	}

	return uConn, nil
}

// ErrRealityUnauthentic возвращается, если сервер не подтвердил владение приватным ключом REALITY
// (например, при активном MITM или перенаправлении на реальный маскировочный домен dest).
var ErrRealityUnauthentic = errors.New("reality: server certificate failed HMAC authentication")

// VerifyRealityCert проверяет временный Ed25519-сертификат сервера Xray REALITY:
// подпись листового сертификата обязана совпадать с HMAC-SHA512(authKey, ed25519PublicKey).
func VerifyRealityCert(certs []*x509.Certificate, authKey []byte) error {
	if len(certs) == 0 || certs[0] == nil {
		return fmt.Errorf("%w: empty peer certificates", ErrRealityUnauthentic)
	}
	pub, ok := certs[0].PublicKey.(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: leaf cert is not Ed25519 (fallback or MITM)", ErrRealityUnauthentic)
	}
	mac := hmac.New(sha512.New, authKey)
	mac.Write(pub)
	if !hmac.Equal(mac.Sum(nil), certs[0].Signature) {
		return fmt.Errorf("%w: signature HMAC mismatch", ErrRealityUnauthentic)
	}
	return nil
}
