package crypto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
	"winterflow/pkg/crypto/cryptotest"
)

func writeKeyAndCert(t *testing.T, dir string) (keyPath, certPath string, pub *ecdsa.PublicKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPath = filepath.Join(dir, "agent.key")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-agent"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Unix(1<<31, 0),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	certPath = filepath.Join(dir, "agent.crt")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0o644); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	return keyPath, certPath, &key.PublicKey
}

func TestECIESRoundTrip(t *testing.T) {
	dir := t.TempDir()
	keyPath, _, pub := writeKeyAndCert(t, dir)

	for _, secret := range []string{"hunter2", "", "a longer secret with spaces & symbols!@#"} {
		enc := cryptotest.Encrypt(t, pub, secret)
		got, err := DecryptWithPrivateKey(keyPath, enc)
		if err != nil {
			t.Fatalf("decrypt %q: %v", secret, err)
		}
		if got != secret {
			t.Errorf("round trip = %q, want %q", got, secret)
		}
	}
}

func TestPublicKeyPointFromCertMatchesKey(t *testing.T) {
	dir := t.TempDir()
	keyPath, certPath, pub := writeKeyAndCert(t, dir)

	// The point exported from the cert must encrypt to something the private key
	// can decrypt — i.e. it really is the agent's public key.
	pointB64, err := PublicKeyPointFromCertPath(certPath)
	if err != nil {
		t.Fatalf("export pubkey: %v", err)
	}
	wantPoint := base64.StdEncoding.EncodeToString(elliptic.Marshal(pub.Curve, pub.X, pub.Y)) //nolint:staticcheck
	if pointB64 != wantPoint {
		t.Fatalf("exported point mismatch")
	}

	enc := cryptotest.Encrypt(t, pub, "top-secret")
	got, err := DecryptWithPrivateKey(keyPath, enc)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if got != "top-secret" {
		t.Errorf("got %q", got)
	}
}

// The point from the key is the certificate's, and needs no certificate.
func TestPublicKeyPointFromKeyPath(t *testing.T) {
	dir := t.TempDir()
	keyPath, certPath, _ := writeKeyAndCert(t, dir)
	want, err := PublicKeyPointFromCertPath(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(certPath); err != nil {
		t.Fatal(err)
	}
	if got, err := PublicKeyPointFromKeyPath(keyPath); err != nil || got != want {
		t.Fatalf("point = %q, %v; want %q", got, err, want)
	}

	if _, err := PublicKeyPointFromKeyPath(filepath.Join(dir, "none.key")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing key: %v", err)
	}
	bad := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(bad, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PublicKeyPointFromKeyPath(bad); err == nil {
		t.Error("a damaged key gave a point")
	}
}

func TestDecryptRejectsShortPayload(t *testing.T) {
	dir := t.TempDir()
	keyPath, _, _ := writeKeyAndCert(t, dir)
	if _, err := DecryptWithPrivateKey(keyPath, base64.StdEncoding.EncodeToString([]byte("too short"))); err == nil {
		t.Fatal("expected error for short payload")
	}
}

func TestCheckCiphertext(t *testing.T) {
	if err := CheckCiphertext(cryptotest.Ciphertext(t, "s")); err != nil {
		t.Fatalf("a real ciphertext: %v", err)
	}
	if err := CheckCiphertext(cryptotest.Ciphertext(t, "")); err != nil {
		t.Fatalf("a ciphertext of an empty value: %v", err)
	}
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	point := append([]byte{0x04}, make([]byte, 64+12+16)...)
	odd := append([]byte{0x02}, make([]byte, 64+12+16)...)
	for name, s := range map[string]string{
		"plaintext":   "hunter2",
		"url base64":  base64.URLEncoding.EncodeToString([]byte{0xfb, 0xff}) + b64(point),
		"too short":   b64(point[:rawPubKeyLen+ivLen+gcmTagLen-1]),
		"not a point": b64(odd),
		"empty":       "",
	} {
		if err := CheckCiphertext(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Only a key that can't be used is ErrPrivateKey, not a payload it can't open.
func TestErrPrivateKey(t *testing.T) {
	dir := t.TempDir()
	keyPath, _, pub := writeKeyAndCert(t, dir)
	other, _, _ := writeKeyAndCert(t, t.TempDir())
	point, err := pub.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := Encrypt(base64.StdEncoding.EncodeToString(point), "secret")
	if err != nil {
		t.Fatal(err)
	}
	half := filepath.Join(dir, "half.key")
	if err := os.WriteFile(half, []byte("-----BEGIN EC PRIV"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		key, payload string
		want         bool
	}{
		"missing":       {filepath.Join(dir, "none.key"), sealed, true},
		"half written":  {half, sealed, true},
		"another key":   {other, sealed, false},
		"broken secret": {keyPath, "x", false},
	} {
		_, err := DecryptWithPrivateKey(tc.key, tc.payload)
		if err == nil || errors.Is(err, ErrPrivateKey) != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}
