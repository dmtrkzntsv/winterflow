package agentsig

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newKeyCert(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "srv-1"}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestPayload(t *testing.T) {
	if got := string(Payload("srv-1", 1700000000, "abc")); got != "winterflow-agent-hub-v1\nsrv-1\n1700000000\nabc" {
		t.Fatalf("payload = %q", got)
	}
}

func TestSignVerify(t *testing.T) {
	key, certPEM := newKeyCert(t)
	payload := Payload("srv-1", 1700000000, "n1")
	sig, err := Sign(key, payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(certPEM, payload, sig); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if err := Verify(certPEM, Payload("srv-1", 1700000001, "n1"), sig); err == nil {
		t.Fatal("tampered payload verified")
	}
	_, otherPEM := newKeyCert(t)
	if err := Verify(otherPEM, payload, sig); err == nil {
		t.Fatal("other key verified")
	}
	for _, bad := range []string{"", "!!!", "AAAA"} {
		if err := Verify(certPEM, payload, bad); err == nil {
			t.Fatalf("signature %q verified", bad)
		}
	}
	if err := Verify("not a pem", payload, sig); err == nil {
		t.Fatal("garbage certificate verified")
	}
}

func TestDisconnectPayload(t *testing.T) {
	if got := string(DisconnectPayload("srv-1", 1700000000, "abc")); got != "winterflow-agent-disconnect-v1\nsrv-1\n1700000000\nabc" {
		t.Fatalf("payload = %q", got)
	}
}

func TestSignVerifyDisconnect(t *testing.T) {
	key, certPEM := newKeyCert(t)
	sig, err := SignDisconnect(key, "srv-1", 1700000000, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyDisconnect(certPEM, "srv-1", 1700000000, "n1", sig); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	_, otherPEM := newKeyCert(t)
	for name, err := range map[string]error{
		"other key":    VerifyDisconnect(otherPEM, "srv-1", 1700000000, "n1", sig),
		"other server": VerifyDisconnect(certPEM, "srv-2", 1700000000, "n1", sig),
		"other time":   VerifyDisconnect(certPEM, "srv-1", 1700000001, "n1", sig),
		"other nonce":  VerifyDisconnect(certPEM, "srv-1", 1700000000, "n2", sig),
	} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

// A signature made for one purpose is worth nothing for the other.
func TestPurposesDoNotMix(t *testing.T) {
	key, certPEM := newKeyCert(t)
	hub, err := Sign(key, Payload("srv-1", 1700000000, "n1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyDisconnect(certPEM, "srv-1", 1700000000, "n1", hub); !errors.Is(err, ErrInvalid) {
		t.Errorf("a hub signature disconnects: %v", err)
	}
	leave, err := SignDisconnect(key, "srv-1", 1700000000, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(certPEM, Payload("srv-1", 1700000000, "n1"), leave); !errors.Is(err, ErrInvalid) {
		t.Errorf("a disconnect signature asks for a hub: %v", err)
	}
}

func TestLoadKey(t *testing.T) {
	key, _ := newKeyCert(t)
	dir := t.TempDir()
	sec1, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, block := range map[string]*pem.Block{
		"sec1":  {Type: "EC PRIVATE KEY", Bytes: sec1},
		"pkcs8": {Type: "PRIVATE KEY", Bytes: pkcs8},
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := LoadKey(path)
		if err != nil || !got.Equal(key) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	bad := filepath.Join(dir, "bad")
	_ = os.WriteFile(bad, []byte("nope"), 0o600)
	if _, err := LoadKey(bad); err == nil {
		t.Fatal("garbage key loaded")
	}
	if _, err := LoadKey(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing key loaded")
	}
}
