package obfs

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	mathrand "math/rand/v2"
	"sync"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	HeaderLen   = 12
	PayloadType = 111 // Opus audio
	PaddingMax  = 24  // Audio padding max
	TagLen      = 16
	DummyPrefix = "SIRIN_JUNK\x00"
)

// State хранит состояние обфускации для одного направления RTP-потока.
type State struct {
	mu      sync.Mutex
	aead    cipher.AEAD
	ssrc    uint32
	initSeq uint16
	initTs  uint32
	count   uint64
	rng     *mathrand.ChaCha8

	replayMu   sync.Mutex
	replayInit bool
	replaySSRC uint32
	maxSeq     uint64
	winLo      uint64
	winHi      uint64
}

// NewReadOnlyState создаёт облегчённое состояние только для приёма (без обращения к CSPRNG).
func NewReadOnlyState(aead cipher.AEAD) *State {
	return &State{aead: aead}
}

// NewState инициализирует состояние обфускации с заданным 32-байтным ключом.
func NewState(key []byte) (*State, error) {
	if len(key) != 32 {
		return nil, errors.New("длина ключа obfs должна быть 32 байта")
	}
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, err
	}
	var b [42]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	var seed [32]byte
	copy(seed[:], b[10:42])
	return &State{
		aead:    aead,
		ssrc:    binary.BigEndian.Uint32(b[0:4]),
		initSeq: binary.BigEndian.Uint16(b[4:6]),
		initTs:  binary.BigEndian.Uint32(b[6:10]),
		rng:     mathrand.NewChaCha8(seed),
	}, nil
}

// Nonce собирает 12-байтный nonce из полей RTP-заголовка.
// Порядок полей: SSRC (4Б), Seq (2Б), 0x00, 0x00 (2Б), Timestamp (4Б).
func Nonce(n *[12]byte, ssrc uint32, seq uint16, ts uint32) {
	binary.BigEndian.PutUint32(n[0:4], ssrc)
	binary.BigEndian.PutUint16(n[4:6], seq)
	n[6], n[7] = 0, 0
	binary.BigEndian.PutUint32(n[8:12], ts)
}

// Wrap упаковывает полезную нагрузку в RTP-пакет с шифрованием ChaCha20-Poly1305 и набивкой.
// Итоговый пакет: [12Б заголовок][шифротекст+тег][набивка][1Б длина набивки].
func (s *State) Wrap(payload []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c := s.count
	s.count++

	seq := s.initSeq + uint16(c)
	ts := s.initTs + uint32(c)*960 + uint32(c>>16)

	// Длина набивки от 1 до PaddingMax байт (быстрый per-State ChaCha8 PRNG без syscall на каждый пакет)
	if s.rng == nil {
		var seed [32]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return nil, err
		}
		s.rng = mathrand.NewChaCha8(seed)
	}
	var padByte [1]byte
	_, _ = s.rng.Read(padByte[:])
	padTotal := int(padByte[0])%PaddingMax + 1

	var hdr [HeaderLen]byte
	hdr[0] = 0x80 | 0x20 // V=2, P=1, X=0, CC=0
	hdr[1] = PayloadType & 0x7F
	binary.BigEndian.PutUint16(hdr[2:4], seq)
	binary.BigEndian.PutUint32(hdr[4:8], ts)
	binary.BigEndian.PutUint32(hdr[8:12], s.ssrc)

	var nonce [12]byte
	Nonce(&nonce, s.ssrc, seq, ts)

	out := make([]byte, 0, HeaderLen+len(payload)+TagLen+padTotal)
	out = append(out, hdr[:]...)
	// AAD — сам 12-байтный заголовок RTP
	out = s.aead.Seal(out, nonce[:], payload, hdr[:])

	var pad [PaddingMax]byte
	if padTotal > 1 {
		_, _ = s.rng.Read(pad[:padTotal-1])
	}
	pad[padTotal-1] = byte(padTotal)
	out = append(out, pad[:padTotal]...)
	return out, nil
}

// WrapDummy формирует валидный RTP-пакет заданной длины со случайным заполнением и меткой Junk.
func (s *State) WrapDummy(payloadLen int) ([]byte, error) {
	if payloadLen < len(DummyPrefix) {
		payloadLen = len(DummyPrefix) + 32
	}
	payload := make([]byte, payloadLen)
	copy(payload, DummyPrefix)
	if _, err := rand.Read(payload[len(DummyPrefix):]); err != nil {
		return nil, err
	}
	return s.Wrap(payload)
}

// Unwrap разбирает входящий RTP-пакет и расшифровывает полезную нагрузку.
// Возвращает полезную нагрузку или ошибку, если пакет повреждён или не является валидным RTP.
// Для фиктивных junk-пакетов возвращает пустой срез []byte{} без ошибки.
func (s *State) Unwrap(wire []byte) ([]byte, error) {
	if len(wire) < HeaderLen+1 {
		return nil, errors.New("пакет короче минимальной длины RTP")
	}
	if wire[0]>>6 != 2 { // проверка версии RTP = 2
		return nil, errors.New("неверная версия RTP")
	}

	payloadEnd := len(wire)
	if wire[0]&0x20 != 0 { // бит P — есть набивка
		padLen := int(wire[len(wire)-1])
		if padLen == 0 || padLen > len(wire)-HeaderLen {
			return nil, errors.New("некорректная длина набивки RTP")
		}
		payloadEnd = len(wire) - padLen
	}
	if payloadEnd < HeaderLen+TagLen {
		return nil, errors.New("длина полезной нагрузки меньше тега аутентификации")
	}

	seq := binary.BigEndian.Uint16(wire[2:4])
	ts := binary.BigEndian.Uint32(wire[4:8])
	ssrc := binary.BigEndian.Uint32(wire[8:12])

	var nonce [12]byte
	Nonce(&nonce, ssrc, seq, ts)

	plain, err := s.aead.Open(nil, nonce[:], wire[HeaderLen:payloadEnd], wire[:HeaderLen])
	if err != nil {
		return nil, err
	}
	if !s.acceptReplayWindow(ssrc, seq) {
		return nil, errors.New("obfs: обнаружен повторный пакет (replay)")
	}
	if len(plain) >= len(DummyPrefix) && string(plain[:len(DummyPrefix)]) == DummyPrefix {
		return []byte{}, nil
	}
	return plain, nil
}

func (s *State) acceptReplayWindow(ssrc uint32, seq uint16) bool {
	s.replayMu.Lock()
	defer s.replayMu.Unlock()

	if !s.replayInit {
		s.replayInit = true
		s.replaySSRC = ssrc
		s.maxSeq = uint64(seq)
		s.winLo = 1
		s.winHi = 0
		return true
	}
	if s.replaySSRC != ssrc {
		return false
	}

	low16 := uint16(s.maxSeq)
	delta := int16(seq - low16)
	var extSeq uint64
	if delta >= 0 {
		extSeq = s.maxSeq + uint64(uint16(delta))
	} else {
		back := uint64(uint16(-delta))
		if back > s.maxSeq {
			return false
		}
		extSeq = s.maxSeq - back
	}

	if extSeq > s.maxSeq {
		shift := extSeq - s.maxSeq
		if shift >= 128 {
			s.winHi = 0
			s.winLo = 1
		} else if shift >= 64 {
			s.winHi = s.winLo << (shift - 64)
			s.winLo = 1
		} else {
			s.winHi = (s.winHi << shift) | (s.winLo >> (64 - shift))
			s.winLo = (s.winLo << shift) | 1
		}
		s.maxSeq = extSeq
		return true
	}

	diff := s.maxSeq - extSeq
	if diff >= 128 {
		return false
	}
	if diff < 64 {
		mask := uint64(1) << diff
		if s.winLo&mask != 0 {
			return false
		}
		s.winLo |= mask
		return true
	}
	mask := uint64(1) << (diff - 64)
	if s.winHi&mask != 0 {
		return false
	}
	s.winHi |= mask
	return true
}
