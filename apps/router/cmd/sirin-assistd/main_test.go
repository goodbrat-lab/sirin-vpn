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

func TestStandaloneAssistEd25519Verify(t *testing.T) {
	if _, err := parseOpenSSHEd25519PubKey(defaultSupportSSHPubKey); err != nil {
		t.Fatalf("parse embedded pubkey: %v", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Now()
	uuid := "11111111-2222-4333-8444-555555555555"
	msg := fmt.Sprintf("sirin-assist-v1|%s|upgrade|2.3.13|%d", uuid, now.Unix())
	task := assistTask{
		SessionID: "sess1234",
		Action:    "upgrade",
		Target:    "2.3.13",
		Timestamp: now.Unix(),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(msg))),
	}
	if err := verifyTaskSignature(pub, uuid, task, now); err != nil {
		t.Fatalf("expected valid signature: %v", err)
	}
	task.Target = "9.9.9"
	if err := verifyTaskSignature(pub, uuid, task, now); err == nil {
		t.Fatalf("expected tampered target to fail")
	}
}

func TestStandaloneAssistConfigResilientAndPlaceholder(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "placeholder.toml")
	_ = os.WriteFile(p1, []byte("password = \"REPLACE_WITH_YOUR_UUID\"\n"), 0600)
	if cfg := loadAssistConfigResilient(p1); cfg == nil || cfg.Password != "" {
		t.Fatalf("expected placeholder password to be ignored, got %+v", cfg)
	}

	p2 := filepath.Join(dir, "broken.toml")
	_ = os.WriteFile(p2, []byte("password = \"11111111-2222-4333-8444-555555555555\"\n[broken\nfoo = [\n"), 0600)
	cfg := loadAssistConfigResilient(p2)
	if cfg == nil || cfg.Password != "11111111-2222-4333-8444-555555555555" || !cfg.Enabled {
		t.Fatalf("expected resilient config parse, got %+v", cfg)
	}
}
