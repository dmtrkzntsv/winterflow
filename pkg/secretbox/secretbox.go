// Package secretbox encrypts small secrets at rest (notification channel
// URLs, API tokens) with AES-256-GCM under a key derived from a server secret
// (ENCRYPTION_KEY) by HKDF-SHA256, one key per purpose. Rotating the server secret makes existing
// ciphertexts unreadable: they must be re-entered.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// info is the key of New (channel URLs); NewFor derives from purposeInfo and
// its purpose, which can never spell info.
const (
	info        = "winterflow notification channel urls v1"
	purposeInfo = "winterflow sealed value v1: "
)

var (
	// ErrNoSecret is returned by New for an empty server secret.
	ErrNoSecret = errors.New("secretbox: empty secret")
	// ErrCorrupt is returned by Open for a ciphertext it cannot read:
	// tampered, truncated, or sealed under another secret.
	ErrCorrupt = errors.New("cannot decrypt the stored URL (was ENCRYPTION_KEY changed?); re-enter it")
	// ErrUnreadable is ErrCorrupt's equivalent for a box made by NewFor.
	ErrUnreadable = errors.New("cannot decrypt the stored value (was ENCRYPTION_KEY changed?); enter it again")

	errNoPurpose = errors.New("secretbox: empty purpose")
)

// Box seals and opens strings. Safe for concurrent use.
type Box struct {
	aead cipher.AEAD
	// unreadable is what Open answers for a value it cannot read.
	unreadable error
}

// New derives the box key of notification channel URLs from secret.
func New(secret string) (*Box, error) {
	return newBox(secret, info, ErrCorrupt)
}

// NewFor derives a box key of its own for purpose: what one purpose sealed
// opens under no other, nor under New.
func NewFor(secret, purpose string) (*Box, error) {
	if purpose == "" {
		return nil, errNoPurpose
	}
	return newBox(secret, purposeInfo+purpose, ErrUnreadable)
}

func newBox(secret, info string, unreadable error) (*Box, error) {
	if secret == "" {
		return nil, ErrNoSecret
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, info, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead, unreadable: unreadable}, nil
}

// Seal encrypts plain into base64(nonce || ciphertext).
func (b *Box) Seal(plain string) (string, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b.aead.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// Open decrypts what Seal produced.
func (b *Box) Open(sealed string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < b.aead.NonceSize()+b.aead.Overhead() {
		return "", b.unreadable
	}
	n := b.aead.NonceSize()
	plain, err := b.aead.Open(nil, raw[:n], raw[n:], nil)
	if err != nil {
		return "", b.unreadable
	}
	return string(plain), nil
}
