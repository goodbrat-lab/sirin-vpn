package vless

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"crypto/x509"
	"errors"
	"net"
	"strings"
	"testing"
)

func TestVerifyRealityCert(t *testing.T) {
	authKey := make([]byte, 32)
	_, _ = rand.Read(authKey)

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	mac := hmac.New(sha512.New, authKey)
	mac.Write(pub)
	validSig := mac.Sum(nil)

	validCert := &x509.Certificate{
		PublicKey: pub,
		Signature: validSig,
	}
	if err := VerifyRealityCert([]*x509.Certificate{validCert}, authKey); err != nil {
		t.Fatalf("expected valid REALITY cert to pass, got: %v", err)
	}

	// Wrong HMAC (MITM / wrong authKey)
	badSig := append([]byte(nil), validSig...)
	badSig[0] ^= 0xFF
	tamperedCert := &x509.Certificate{
		PublicKey: pub,
		Signature: badSig,
	}
	if err := VerifyRealityCert([]*x509.Certificate{tamperedCert}, authKey); !errors.Is(err, ErrRealityUnauthentic) {
		t.Fatalf("expected ErrRealityUnauthentic for tampered signature, got: %v", err)
	}

	// Non-Ed25519 fallback site certificate (e.g., RSA/ECDSA from real SNI site)
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fallbackCert := &x509.Certificate{
		PublicKey: &rsaPriv.PublicKey,
		Signature: validSig,
	}
	if err := VerifyRealityCert([]*x509.Certificate{fallbackCert}, authKey); !errors.Is(err, ErrRealityUnauthentic) {
		t.Fatalf("expected ErrRealityUnauthentic for RSA fallback cert, got: %v", err)
	}

	// Empty certs
	if err := VerifyRealityCert(nil, authKey); !errors.Is(err, ErrRealityUnauthentic) {
		t.Fatalf("expected ErrRealityUnauthentic for empty certs, got: %v", err)
	}
}

func TestChainedClient_FailClosed(t *testing.T) {
	if _, err := NewChainedClient(nil, [16]byte{}, &RealityConfig{}); err == nil {
		t.Fatalf("expected error when upstream client is nil")
	}

	// Проверяем fail-closed: если DialContext цепочки возвращает ошибку,
	// Dial НЕ должен откатываться на прямой net.Dialer даже при валидном локальном адресе.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	tcpAddr := ln.Addr().(*net.TCPAddr)

	chainErr := errors.New("hop A unreachable")
	chainCalled := false
	cfg := &RealityConfig{
		ServerHost: "127.0.0.1",
		ServerPort: tcpAddr.Port,
		SNI:        "example.com",
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			chainCalled = true
			return nil, chainErr
		},
	}

	_, err = Dial(context.Background(), cfg)
	if !chainCalled {
		t.Fatalf("expected custom chain DialContext to be invoked")
	}
	if err == nil || !strings.Contains(err.Error(), "chain fail-closed") || !errors.Is(err, chainErr) {
		t.Fatalf("expected chain fail-closed error wrapping chainErr, got: %v", err)
	}
}

func TestBuildOrderedSNIList_StickyFirst(t *testing.T) {
	serverKey := "198.51.100.10:443"
	lastGoodSNIMu.Lock()
	lastGoodSNI[serverKey] = "www.ikea.com"
	lastGoodSNIMu.Unlock()

	ordered := buildOrderedSNIList(serverKey, DefaultRealitySNIs)
	if len(ordered) != len(DefaultRealitySNIs) {
		t.Fatalf("expected %d SNIs, got %d", len(DefaultRealitySNIs), len(ordered))
	}
	if ordered[0] != "www.ikea.com" {
		t.Fatalf("expected sticky last-good SNI www.ikea.com first, got %s", ordered[0])
	}

	// Verify uTLS fingerprint selection does not panic and returns valid ClientHelloIDs
	for _, fp := range []string{"", "chrome", "firefox", "edge", "safari", "random"} {
		id := selectUTLSClientHelloID(fp)
		if id.Client == "" {
			t.Fatalf("empty ClientHelloID for fingerprint %q", fp)
		}
	}
}
