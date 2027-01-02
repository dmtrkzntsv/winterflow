// Package password hashes and verifies local-account passwords: argon2id for
// new hashes, bcrypt accepted for accounts created before the switch.
package password

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
)

// Argon2id parameters (OWASP recommendation: 19 MiB memory, 2 passes, 1 lane).
// They are stored in each PHC string, so tuning them later only affects new
// hashes; Verify always uses the parameters in the hash.
const (
	memoryKiB uint32 = 19456
	passes    uint32 = 2
	lanes     uint8  = 1
	saltLen          = 16
	keyLen    uint32 = 32
)

// Verification caps: a crafted stored string must not drive unbounded
// allocation.
const (
	maxMemoryKiB uint32 = 4194304 // 4 GiB
	maxPasses    uint32 = 64
	maxLanes     uint8  = 16
)

// MaxConcurrent is how many Hash/Verify calls may run at once in this
// process. Each argon2id computation allocates memoryKiB (19 MiB); without a
// bound a login flood from a few IPs could run dozens at once and OOM a small
// box. Callers beyond the cap wait for a slot, bounded by their ctx.
const MaxConcurrent = 2

var slots = make(chan struct{}, MaxConcurrent)

// acquire takes a slot or returns ctx's error once it is done.
func acquire(ctx context.Context) (release func(), err error) {
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Hash returns an argon2id PHC string:
// $argon2id$v=19$m=<KiB>,t=<passes>,p=<lanes>$<b64 salt>$<b64 key> (raw std base64).
// It waits for one of MaxConcurrent slots; ctx bounds the wait.
func Hash(ctx context.Context, pw string) (string, error) {
	release, err := acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	salt := make([]byte, saltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", err
	}
	return encode(pw, salt, memoryKiB, passes, lanes, keyLen), nil
}

func encode(pw string, salt []byte, m, t uint32, p uint8, kl uint32) string {
	key := argon2.IDKey([]byte(pw), salt, t, m, p, kl)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, m, t, p, b64.EncodeToString(salt), b64.EncodeToString(key))
}

// argon2idPrefix starts every hash that Hash makes.
const argon2idPrefix = "$argon2id$"

// IsHash reports whether s is a whole hash as Hash makes them, which some
// password can verify against: a password, an empty or a cut text is none.
func IsHash(s string) bool {
	h, ok := parseArgon2id(s)
	return ok && len(h.salt) == saltLen && uint32(len(h.key)) == keyLen
}

// Verify checks pw against an argon2id PHC or a bcrypt ($2a$/$2b$/$2y$) hash.
// A mismatch or malformed/unknown hash is ok=false with a nil error.
// needsRehash is set only when ok is true and the hash is bcrypt or argon2id
// with weaker parameters than Hash currently produces. It waits for one of
// MaxConcurrent slots; ctx bounds the wait (its error is returned).
func Verify(ctx context.Context, hash, pw string) (ok bool, needsRehash bool, err error) {
	release, err := acquire(ctx)
	if err != nil {
		return false, false, err
	}
	defer release()
	switch {
	case strings.HasPrefix(hash, argon2idPrefix):
		m, t, p, good := verifyArgon2id(hash, pw)
		if !good {
			return false, false, nil
		}
		return true, m < memoryKiB || t < passes || p < lanes, nil
	case strings.HasPrefix(hash, "$2a$"), strings.HasPrefix(hash, "$2b$"), strings.HasPrefix(hash, "$2y$"):
		if bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) != nil {
			return false, false, nil
		}
		return true, true, nil
	default:
		return false, false, nil
	}
}

// verifyArgon2id recomputes the key with the stored parameters and compares in
// constant time. Anything malformed fails closed.
func verifyArgon2id(stored, pw string) (m, t uint32, p uint8, ok bool) {
	h, ok := parseArgon2id(stored)
	if !ok {
		return
	}
	computed := argon2.IDKey([]byte(pw), h.salt, h.t, h.m, h.p, uint32(len(h.key)))
	return h.m, h.t, h.p, subtle.ConstantTimeCompare(computed, h.key) == 1
}

// argon2idHash is a PHC string's parts.
type argon2idHash struct {
	m, t      uint32
	p         uint8
	salt, key []byte
}

// parseArgon2id reads a PHC string; not ok is one that nothing verifies against.
func parseArgon2id(stored string) (h argon2idHash, ok bool) {
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return
	}
	if n, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &h.m, &h.t, &h.p); err != nil || n != 3 || h.m == 0 || h.t == 0 || h.p == 0 {
		return
	}
	if h.m > maxMemoryKiB || h.t > maxPasses || h.p > maxLanes {
		return
	}
	b64 := base64.RawStdEncoding
	var err error
	if h.salt, err = b64.DecodeString(parts[4]); err != nil {
		return
	}
	if h.key, err = b64.DecodeString(parts[5]); err != nil || len(h.key) == 0 {
		return
	}
	return h, true
}

var (
	dummyOnce sync.Once
	dummyHash string
)

// VerifyDummy spends what a Verify of a real argon2id hash costs and always
// fails, so a login for an unknown email takes as long as one for a known
// email with a wrong password (no account-existence oracle). It takes a slot
// like Verify; a ctx error is returned.
func VerifyDummy(ctx context.Context, pw string) error {
	dummyOnce.Do(func() {
		salt := make([]byte, saltLen)
		_, _ = io.ReadFull(rand.Reader, salt)
		// A random password nobody knows: the comparison never succeeds.
		secret := make([]byte, 32)
		_, _ = io.ReadFull(rand.Reader, secret)
		dummyHash = encode(string(secret), salt, memoryKiB, passes, lanes, keyLen)
	})
	_, _, err := Verify(ctx, dummyHash, pw)
	return err
}
