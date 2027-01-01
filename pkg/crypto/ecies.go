// Package crypto implements the ECIES (P-256) scheme WinterFlow uses to protect
// app secrets in transit and at rest.
//
// The browser encrypts a secret with the agent's EC public key and the agent
// decrypts it with its EC private key (its mTLS keypair). The wire format is a
// base64 string of:
//
//	[ ephemeral public key (65 bytes, 0x04 || X || Y) | IV (12) | ciphertext+tag ]
//
// The symmetric key is derived by ECDH between the ephemeral key and the
// agent's key, taking SHA-256 of the 32-byte big-endian X coordinate of the
// shared point, used as an AES-256-GCM key. This mirrors v1 exactly so existing
// secrets and the browser implementation interoperate. The API encrypts the same
// way (Encrypt) what it sends a server itself.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
)

const (
	rawPubKeyLen = 65 // 0x04 || X(32) || Y(32) for P-256
	ivLen        = 12 // AES-GCM nonce
	coordSize    = 32 // P-256 coordinate size
	gcmTagLen    = 16
)

// ErrPrivateKey: the private key could not be read, which says nothing about
// the payload.
var ErrPrivateKey = errors.New("read private key")

// DecryptWithPrivateKey decrypts a base64 ECIES payload using the EC (P-256)
// private key at keyPath. Returns the plaintext; ErrPrivateKey without a
// usable key.
func DecryptWithPrivateKey(keyPath, encryptedBase64 string) (string, error) {
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPrivateKey, err)
	}
	priv, err := parseECPrivateKey(keyData)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPrivateKey, err)
	}
	return Decrypt(priv, encryptedBase64)
}

// Encrypt encrypts plaintext for the agent whose EC (P-256) public key is
// publicKey: the base64 of the uncompressed point, as
// PublicKeyPointFromCertPath answers it. It is what the browser does.
func Encrypt(publicKey, plaintext string) (string, error) {
	point, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil {
		return "", fmt.Errorf("decode public key: %w", err)
	}
	pub, err := ecdh.P256().NewPublicKey(point)
	if err != nil {
		return "", fmt.Errorf("public key: %w", err)
	}
	ephemeral, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generate ephemeral key: %w", err)
	}
	shared, err := ephemeral.ECDH(pub) // the X coordinate, 32 bytes
	if err != nil {
		return "", fmt.Errorf("derive shared secret: %w", err)
	}
	keyHash := sha256.Sum256(shared)
	blockCipher, err := aes.NewCipher(keyHash[:])
	if err != nil {
		return "", fmt.Errorf("create AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(blockCipher)
	if err != nil {
		return "", fmt.Errorf("create AES-GCM: %w", err)
	}
	payload := append(make([]byte, 0, rawPubKeyLen+ivLen+len(plaintext)+gcmTagLen), ephemeral.PublicKey().Bytes()...)
	payload = append(payload, make([]byte, ivLen)...)
	iv := payload[rawPubKeyLen:]
	if _, err := rand.Read(iv); err != nil {
		return "", fmt.Errorf("generate IV: %w", err)
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(payload, iv, []byte(plaintext), nil)), nil
}

// CheckCiphertext reports whether s has the wire format's shape: standard
// base64 of an uncompressed point (first byte 0x04), an IV and at least a
// GCM tag. It cannot tell whether s decrypts; it tells a plaintext sent
// where a ciphertext belongs.
func CheckCiphertext(s string) error {
	_, err := decodePayload(s)
	return err
}

// decodePayload decodes and shape-checks a base64 ECIES payload.
func decodePayload(encryptedBase64 string) ([]byte, error) {
	encryptedData, err := base64.StdEncoding.DecodeString(encryptedBase64)
	if err != nil {
		return nil, fmt.Errorf("decode base64 payload: %w", err)
	}
	if len(encryptedData) < rawPubKeyLen+ivLen+gcmTagLen {
		return nil, fmt.Errorf("encrypted payload too short: got %d bytes", len(encryptedData))
	}
	if encryptedData[0] != 0x04 {
		return nil, fmt.Errorf("unexpected EC public key format: first byte 0x%02x, want 0x04", encryptedData[0])
	}
	return encryptedData, nil
}

// Decrypt is DecryptWithPrivateKey for a P-256 key already read.
func Decrypt(ecKey *ecdsa.PrivateKey, encryptedBase64 string) (string, error) {
	encryptedData, err := decodePayload(encryptedBase64)
	if err != nil {
		return "", err
	}

	rawPubKey := encryptedData[:rawPubKeyLen]
	iv := encryptedData[rawPubKeyLen : rawPubKeyLen+ivLen]
	ciphertext := encryptedData[rawPubKeyLen+ivLen:]

	x := new(big.Int).SetBytes(rawPubKey[1 : 1+coordSize])
	y := new(big.Int).SetBytes(rawPubKey[1+coordSize : 1+2*coordSize])

	curve := elliptic.P256()
	if !curve.IsOnCurve(x, y) {
		return "", fmt.Errorf("ephemeral public key is not on the P-256 curve")
	}

	// ECDH: shared point = ephemeral_pub * agent_priv.
	sharedX, _ := curve.ScalarMult(x, y, ecKey.D.Bytes())
	if sharedX == nil {
		return "", fmt.Errorf("failed to derive shared secret")
	}

	keyHash := sha256.Sum256(leftPad(sharedX.Bytes(), coordSize))

	blockCipher, err := aes.NewCipher(keyHash[:])
	if err != nil {
		return "", fmt.Errorf("create AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(blockCipher)
	if err != nil {
		return "", fmt.Errorf("create AES-GCM: %w", err)
	}
	plaintext, err := gcm.Open(nil, iv, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt: %w", err)
	}
	return string(plaintext), nil
}

// PublicKeyPointFromCertPath reads an X.509 certificate (PEM) and returns its EC
// public key as the base64 of the uncompressed point (0x04 || X || Y). This is
// the form the browser needs to perform the matching ECIES encryption.
func PublicKeyPointFromCertPath(certPath string) (string, error) {
	pemData, err := os.ReadFile(certPath)
	if err != nil {
		return "", fmt.Errorf("read certificate: %w", err)
	}
	block, _ := pem.Decode(pemData)
	if block == nil {
		return "", fmt.Errorf("decode certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("parse certificate: %w", err)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return "", fmt.Errorf("certificate does not hold an EC public key")
	}
	return encodePoint(pub), nil
}

// PublicKeyPointFromKeyPath answers the same point from the private key (PEM)
// itself, so it needs no certificate.
func PublicKeyPointFromKeyPath(keyPath string) (string, error) {
	pemData, err := os.ReadFile(keyPath)
	if err != nil {
		return "", fmt.Errorf("read private key: %w", err)
	}
	key, err := parseECPrivateKey(pemData)
	if err != nil {
		return "", err
	}
	return encodePoint(&key.PublicKey), nil
}

func encodePoint(pub *ecdsa.PublicKey) string {
	point := elliptic.Marshal(pub.Curve, pub.X, pub.Y) //nolint:staticcheck // uncompressed point form is the wire contract
	return base64.StdEncoding.EncodeToString(point)
}

func parseECPrivateKey(pemData []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, fmt.Errorf("decode private key PEM")
	}
	switch block.Type {
	case "EC PRIVATE KEY":
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse EC private key: %w", err)
		}
		return key, nil
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS8 private key: %w", err)
		}
		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("private key is not EC")
		}
		return ec, nil
	default:
		return nil, fmt.Errorf("unsupported private key type %q (want EC P-256)", block.Type)
	}
}

func leftPad(b []byte, size int) []byte {
	if len(b) >= size {
		return b
	}
	padded := make([]byte, size)
	copy(padded[size-len(b):], b)
	return padded
}
