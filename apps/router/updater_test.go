package main

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

func TestRouterUpdater_SemverAndWindow(t *testing.T) {
	if !isNewerRouterVersion("2.3.3", "2.3.2") {
		t.Fatal("expected 2.3.3 > 2.3.2")
	}
	if !isNewerRouterVersion("router-v2.4.0", "2.3.9") {
		t.Fatal("expected router-v2.4.0 > 2.3.9")
	}
	if isNewerRouterVersion("2.3.2", "2.3.2") {
		t.Fatal("equal versions must not be newer")
	}
	if isNewerRouterVersion("2.2.9", "2.3.0") {
		t.Fatal("older version must not be newer")
	}

	// Обычное ночное окно 03:00–05:00
	t330 := time.Date(2026, 12, 8, 3, 30, 0, 0, time.UTC)
	t1200 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if !isWithinMaintenanceWindow(t330, "03:00", "05:00") {
		t.Fatal("03:30 must be inside 03:00–05:00")
	}
	if isWithinMaintenanceWindow(t1200, "03:00", "05:00") {
		t.Fatal("12:00 must be outside 03:00–05:00")
	}

	// Переход через полночь 23:00–02:00
	t0030 := time.Date(2026, 12, 8, 0, 30, 0, 0, time.UTC)
	t2315 := time.Date(2026, 12, 8, 23, 15, 0, 0, time.UTC)
	if !isWithinMaintenanceWindow(t0030, "23:00", "02:00") || !isWithinMaintenanceWindow(t2315, "23:00", "02:00") {
		t.Fatal("00:30 and 23:15 must be inside 23:00–02:00")
	}
	if isWithinMaintenanceWindow(t1200, "23:00", "02:00") {
		t.Fatal("12:00 must be outside 23:00–02:00")
	}
}

func TestRouterUpdater_VerifyPGPAndSHA256(t *testing.T) {
	// 1. Проверяем, что встроенный sirin_pubkey.asc валидно читается openpgp
	if _, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(routerPubKeyASC)); err != nil {
		t.Fatalf("embedded sirin_pubkey.asc is invalid: %v", err)
	}

	// 2. Генерируем тестовую пару ключей OpenPGP и проверяем valid + tampered подпись
	ent, err := openpgp.NewEntity("Sirin Test", "test", "test@sirin.local", nil)
	if err != nil {
		t.Fatalf("NewEntity: %v", err)
	}
	var pubBuf bytes.Buffer
	w, err := armor.Encode(&pubBuf, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ent.Serialize(w); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	checksums := []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  sirin-client-2.3.3-arm64.tar.gz\n")
	var sigBuf bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&sigBuf, ent, bytes.NewReader(checksums), nil); err != nil {
		t.Fatalf("ArmoredDetachSign: %v", err)
	}

	if err := verifyOpenPGPDetachedSignature(pubBuf.Bytes(), checksums, sigBuf.Bytes()); err != nil {
		t.Fatalf("expected valid OpenPGP signature to pass, got: %v", err)
	}

	// Подмена данных должна жёстко отклоняться (fail-closed)
	tampered := append([]byte(nil), checksums...)
	tampered[0] = 'f'
	if err := verifyOpenPGPDetachedSignature(pubBuf.Bytes(), tampered, sigBuf.Bytes()); err == nil {
		t.Fatalf("expected tampered checksums to fail OpenPGP verification")
	}

	// Проверка парсинга SHA-256
	gotHash, err := parseSHA256FromChecksums(checksums, "sirin-client-2.3.3-arm64.tar.gz")
	if err != nil || gotHash != "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected parsed SHA-256: %q err=%v", gotHash, err)
	}
}

func TestRouterUpdater_StatePersistence(t *testing.T) {
	p := filepath.Join(t.TempDir(), "update-state.json")
	saveRouterUpdateState(p, routerUpdateState{
		FailedVersion: "2.3.3",
		LastError:     "rollback: tunnel did not confirm",
		LastCheckTS:   1700000000,
	})
	got := loadRouterUpdateState(p)
	if got.FailedVersion != "2.3.3" || got.LastCheckTS != 1700000000 {
		t.Fatalf("unexpected loaded state: %+v", got)
	}
}
