package e2e

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
)

const KeyLen = 32

var (
	ErrBadKey     = errors.New("e2e: key must be 32 bytes")
	ErrBadPacket  = errors.New("e2e: malformed sealed packet")
	ErrOpenFailed = errors.New("e2e: authentication failed")
)

// NewAESGCM builds an AES-256-GCM AEAD from a 32-byte key.
func NewAESGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeyLen {
		return nil, ErrBadKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// NewChaCha20Poly1305 builds a ChaCha20-Poly1305 AEAD from a 32-byte key.
func NewChaCha20Poly1305(key []byte) (cipher.AEAD, error) {
	if len(key) != KeyLen {
		return nil, ErrBadKey
	}
	return chacha20poly1305.New(key)
}

// DeriveKey expands a TLS exporter secret into a per-direction AEAD key.
func DeriveKey(secret []byte, label string) []byte {
	h := sha256.New()
	h.Write([]byte(label))
	h.Write(secret)
	return h.Sum(nil)
}

func nonceFor(pn uint64) [12]byte {
	var n [12]byte
	binary.BigEndian.PutUint64(n[4:], pn)
	return n
}

// Seal encodes the header and encrypts plaintext (a complete original IP
// packet). The returned packet is header||ciphertext||tag; the header is the
// AEAD additional data.
func Seal(aead cipher.AEAD, h Header, plaintext []byte) ([]byte, error) {
	if h.IsPlaintext() {
		return nil, fmt.Errorf("%w: plaintext frame cannot be sealed", ErrFlags)
	}
	hdr, err := h.Marshal()
	if err != nil {
		return nil, err
	}
	nonce := nonceFor(h.PacketNumber)
	out := make([]byte, len(hdr), len(hdr)+len(plaintext)+aead.Overhead())
	copy(out, hdr)
	return aead.Seal(out, nonce[:], plaintext, hdr), nil
}

// SealPlaintext builds a plaintext bootstrap frame: header + plaintext, no tag.
func SealPlaintext(h Header, plaintext []byte) ([]byte, error) {
	h.Flags |= FlagPlaintext
	hdr, err := h.Marshal()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(hdr)+len(plaintext))
	out = append(out, hdr...)
	out = append(out, plaintext...)
	return out, nil
}

// Open parses and authenticates a sealed packet, returning its header and the
// decrypted original IP packet.
func Open(aead cipher.AEAD, packet []byte) (Header, []byte, error) {
	h, consumed, err := ParseHeader(packet)
	if err != nil {
		return Header{}, nil, err
	}
	if h.IsPlaintext() {
		return Header{}, nil, fmt.Errorf("%w: plaintext frame requires the bootstrap path", ErrFlags)
	}
	if len(packet) < consumed+aead.Overhead() {
		return Header{}, nil, ErrBadPacket
	}
	nonce := nonceFor(h.PacketNumber)
	pt, err := aead.Open(nil, nonce[:], packet[consumed:], packet[:consumed])
	if err != nil {
		return Header{}, nil, fmt.Errorf("%w: %v", ErrOpenFailed, err)
	}
	return h, pt, nil
}
