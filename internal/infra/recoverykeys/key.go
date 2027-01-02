// Package recoverykeys holds the one-time keys people sign in with at a
// server's own UI when the cloud can't be reached. The agent's data folder
// keeps recovery-keys.json, with only the SHA-256 of each key.
package recoverykeys

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"strings"
	"unicode"
)

const (
	// alphabet is Crockford's base32: no I, L, O or U.
	alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	prefix   = "WFR"
	// keyBytes are 120 random bits, which make keyChars characters.
	keyBytes = 15
	keyChars = keyBytes * 8 / 5
	// maxTyped bounds what Hash looks at.
	maxTyped = 256
)

var encoding = base32.NewEncoding(alphabet).WithPadding(base32.NoPadding)

// Generate makes a new key, as shown to the user.
func Generate() (string, error) {
	raw := make([]byte, keyBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return format(encoding.EncodeToString(raw)), nil
}

// format is the shown form: WFR and the characters in groups of four.
func format(chars string) string {
	var b strings.Builder
	b.WriteString(prefix)
	for i := 0; i < len(chars); i += 4 {
		b.WriteByte('-')
		b.WriteString(chars[i : i+4])
	}
	return b.String()
}

// Hash is what is stored of a key: the SHA-256, in hex, of its shown form,
// however it was typed. Case, spaces and dashes don't count, and the letters
// the alphabet leaves out are read as the digits they look like. False when
// typed is not a key's shape.
func Hash(typed string) (string, bool) {
	if len(typed) > maxTyped {
		return "", false
	}
	chars := make([]byte, 0, len(prefix)+keyChars)
	for _, r := range typed {
		if unicode.IsSpace(r) || unicode.Is(unicode.Dash, r) {
			continue
		}
		if r > unicode.MaxASCII || len(chars) == len(prefix)+keyChars {
			return "", false
		}
		c := byte(unicode.ToUpper(r))
		if len(chars) >= len(prefix) {
			switch c {
			case 'O':
				c = '0'
			case 'I', 'L':
				c = '1'
			}
			if strings.IndexByte(alphabet, c) < 0 {
				return "", false
			}
		}
		chars = append(chars, c)
	}
	if len(chars) != len(prefix)+keyChars || string(chars[:len(prefix)]) != prefix {
		return "", false
	}
	sum := sha256.Sum256([]byte(format(string(chars[len(prefix):]))))
	return hex.EncodeToString(sum[:]), true
}
