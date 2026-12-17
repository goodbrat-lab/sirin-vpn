package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseDefaultSupportSSHPubKey(t *testing.T) {
	pub, err := parseOpenSSHEd25519PubKey(defaultSupportSSHPubKey)
	if err != nil {
		t.Fatalf("failed to parse embedded support SSH pubkey: %v", err)
	}
	if len(pub) != ed25519.PublicKeySize {
		t.Fatalf("expected %d-byte Ed25519 pubkey, got %d", ed25519.PublicKeySize, len(pub))
	}
}

func TestVerifyAssistTaskSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Now()
	routerUUID := "11111111-2222-4333-8444-555555555555"
	ts := now.Unix()
	msg := fmt.Sprintf("sirin-assist-v1|%s|tunnel|127.0.0.1:22|%d", routerUUID, ts)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(msg)))

	validTask := remoteAssistTask{
		SessionID: "abc12345",
		Action:    "tunnel",
		Target:    "127.0.0.1:22",
		Timestamp: ts,
		Signature: sig,
	}
	if err := verifyAssistTaskSignature(pub, routerUUID, validTask, now); err != nil {
		t.Fatalf("expected valid signature to pass, got: %v", err)
	}

	// Missing signature
	unsigned := validTask
	unsigned.Signature = ""
	if err := verifyAssistTaskSignature(pub, routerUUID, unsigned, now); err == nil {
		t.Fatalf("expected unsigned task to fail")
	}

	// Wrong router UUID (replay against another router)
	if err := verifyAssistTaskSignature(pub, "99999999-2222-4333-8444-555555555555", validTask, now); err == nil {
		t.Fatalf("expected wrong router UUID to fail")
	}

	// Tampered target
	tampered := validTask
	tampered.Target = "127.0.0.1:80"
	if err := verifyAssistTaskSignature(pub, routerUUID, tampered, now); err == nil {
		t.Fatalf("expected tampered target to fail")
	}

	// Expired timestamp
	if err := verifyAssistTaskSignature(pub, routerUUID, validTask, now.Add(5*time.Minute)); err == nil {
		t.Fatalf("expected expired task to fail")
	}

	// Wrong key ("чужой")
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := verifyAssistTaskSignature(otherPub, routerUUID, validTask, now); err == nil {
		t.Fatalf("expected signature from foreign key to fail")
	}
}

func TestLoadAssistConfigResilient(t *testing.T) {
	dir := t.TempDir()
	brokenPath := filepath.Join(dir, "broken.toml")
	// Намеренно ломаем синтаксис TOML в секции [split_tunnel], чтобы обычный LoadConfig упал,
	// а loadAssistConfigResilient всё равно вытащил password и api_url.
	content := `
password = "11111111-2222-4333-8444-555555555555"
api_url = "https://crp.guseynovia.ru"
device_id = "router-broken-test"

[split_tunnel]
mode = [invalid toml syntax
`
	if err := os.WriteFile(brokenPath, []byte(content), 0600); err != nil {
		t.Fatalf("write broken toml: %v", err)
	}
	if _, err := LoadConfig(brokenPath); err == nil {
		t.Fatalf("expected LoadConfig to fail on broken TOML")
	}
	cfg := loadAssistConfigResilient(brokenPath)
	if cfg == nil {
		t.Fatalf("expected loadAssistConfigResilient to recover config from broken TOML")
	}
	if cfg.Password != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("unexpected password: %q", cfg.Password)
	}
	if cfg.DeviceID != "router-broken-test" {
		t.Fatalf("unexpected device_id: %q", cfg.DeviceID)
	}
	if !cfg.IsRemoteAssistEnabled() {
		t.Fatalf("expected remote assist enabled by default")
	}
}
