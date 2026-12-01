package engine

import (
	"crypto/sha256"
	"io"

	"golang.org/x/crypto/hkdf"
)

// wrapKeyLen — длина ключа ChaCha20-Poly1305.
const wrapKeyLen = 32

// deriveWrapKey повторяет вывод ключа роутерного клиента дословно.
// Соль и info — константы протокола, менять нельзя: обе стороны
// выводят ключ независимо и должны получить один и тот же.
func deriveWrapKey(password string) ([]byte, error) {
	key := make([]byte, wrapKeyLen)
	r := hkdf.New(
		sha256.New,
		[]byte(password),
		[]byte("WDTT-WRAP-v1"),
		[]byte("rtp-obfs/chacha20poly1305"),
	)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, err
	}
	return key, nil
}

// deriveFSObfsKeys выводит пару однонаправленных эфемерных 32-байтных ключей ChaCha20-Poly1305
// из сессионных ключей Noise NK Split() (c2sRaw = k1, s2cRaw = k2) для обеспечения Forward Secrecy.
func deriveFSObfsKeys(c2sRaw, s2cRaw []byte) (txKey, rxKey []byte) {
	txKey = make([]byte, wrapKeyLen)
	rxKey = make([]byte, wrapKeyLen)
	rTx := hkdf.New(sha256.New, c2sRaw, []byte("SIRIN-FS-OBFS-v1"), []byte("c2s/chacha20poly1305"))
	_, _ = io.ReadFull(rTx, txKey)
	rRx := hkdf.New(sha256.New, s2cRaw, []byte("SIRIN-FS-OBFS-v1"), []byte("s2c/chacha20poly1305"))
	_, _ = io.ReadFull(rRx, rxKey)
	return txKey, rxKey
}
