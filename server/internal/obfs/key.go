package obfs

import (
	"crypto/sha256"
	"io"

	"golang.org/x/crypto/hkdf"
)

const (
	wrapSalt = "WDTT-WRAP-v1"
	wrapInfo = "rtp-obfs/chacha20poly1305"
	WrapKeyLen = 32
)

// DeriveWrapKey выводит 32-байтный ключ ChaCha20-Poly1305
// из пароля (UUID клиента) с использованием HKDF-SHA256 (RFC 5869).
func DeriveWrapKey(password string) ([]byte, error) {
	r := hkdf.New(
		sha256.New,
		[]byte(password),
		[]byte(wrapSalt),
		[]byte(wrapInfo),
	)
	key := make([]byte, WrapKeyLen)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, err
	}
	return key, nil
}

// DeriveFSKeys выводит пару однонаправленных эфемерных 32-байтных ключей ChaCha20-Poly1305
// из сессионных ключей Noise NK Split() (c2sRaw = k1, s2cRaw = k2) для Forward Secrecy.
func DeriveFSKeys(c2sRaw, s2cRaw []byte) (rxKey, txKey []byte) {
	rxKey = make([]byte, WrapKeyLen)
	txKey = make([]byte, WrapKeyLen)
	rRx := hkdf.New(sha256.New, c2sRaw, []byte("SIRIN-FS-OBFS-v1"), []byte("c2s/chacha20poly1305"))
	_, _ = io.ReadFull(rRx, rxKey)
	rTx := hkdf.New(sha256.New, s2cRaw, []byte("SIRIN-FS-OBFS-v1"), []byte("s2c/chacha20poly1305"))
	_, _ = io.ReadFull(rTx, txKey)
	return rxKey, txKey
}
