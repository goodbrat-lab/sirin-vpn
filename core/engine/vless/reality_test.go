package vless

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"crypto/x509"
	"errors"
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
