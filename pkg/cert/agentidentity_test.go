package cert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readAgentCert(t *testing.T, dir string) *x509.Certificate {
	t.Helper()
	c, _, err := loadCertificate(filepath.Join(dir, AgentCertFile))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEnsureAgentIdentityCreates(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "certs")
	certPEM, created, err := EnsureAgentIdentity(dir, "srv-1")
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if !bytes.Equal(certPEM, readFile(t, filepath.Join(dir, AgentCertFile))) {
		t.Error("returned PEM differs from agent.crt")
	}
	c := readAgentCert(t, dir)
	if c.Subject.CommonName != "srv-1" {
		t.Errorf("CN = %q", c.Subject.CommonName)
	}
	if len(c.ExtKeyUsage) != 1 || c.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || c.IsCA {
		t.Errorf("ExtKeyUsage = %v, IsCA = %v", c.ExtKeyUsage, c.IsCA)
	}
	if c.NotAfter.Before(time.Now().AddDate(9, 11, 0)) {
		t.Errorf("NotAfter = %v, want ~10 years", c.NotAfter)
	}
	if _, err := tls.LoadX509KeyPair(filepath.Join(dir, AgentCertFile), filepath.Join(dir, AgentKeyFile)); err != nil {
		t.Fatalf("pair: %v", err)
	}
	if k, err := loadECPrivateKey(filepath.Join(dir, AgentKeyFile)); err != nil || k.Curve != elliptic.P256() {
		t.Fatalf("key: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dir, AgentKeyFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode: %v %v", fi, err)
	}
	if id, ok := AgentIdentityID(dir); !ok || id != "srv-1" {
		t.Errorf("AgentIdentityID = %q, %v", id, ok)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("files = %v, want only agent.key and agent.crt", entries)
	}
}

// An existing pair is kept as is: secrets are encrypted to its key. A legacy
// CA-signed certificate counts too.
func TestEnsureAgentIdentityKeepsExisting(t *testing.T) {
	dir := t.TempDir()
	caCert, caKey, _, _ := selfSignedCA(t, t.TempDir())
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	certPEM, _, err := SignCSRAs(csrFor(t, "x", key), "srv-legacy", caCert, caKey, 5)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalECPrivateKey(key)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, AgentKeyFile), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, AgentCertFile), []byte(certPEM), 0o600); err != nil {
		t.Fatal(err)
	}

	got, created, err := EnsureAgentIdentity(dir, "srv-legacy")
	if err != nil || created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if string(got) != certPEM || !bytes.Equal(readFile(t, filepath.Join(dir, AgentKeyFile)), keyPEM) {
		t.Error("existing pair was replaced")
	}

	// Again, on a freshly created identity.
	dir2 := t.TempDir()
	first, _, _ := EnsureAgentIdentity(dir2, "srv-2")
	second, created, err := EnsureAgentIdentity(dir2, "srv-2")
	if err != nil || created || !bytes.Equal(first, second) {
		t.Fatalf("second call: created=%v err=%v", created, err)
	}
}

// Without a certificate for it the key is still what stored secrets are
// encrypted to: it gets a new certificate.
func TestEnsureAgentIdentityKeepsTheKey(t *testing.T) {
	for name, breakIt := range map[string]func(t *testing.T, dir string){
		"cert missing": func(t *testing.T, dir string) { _ = os.Remove(filepath.Join(dir, AgentCertFile)) },
		"cert garbage": func(t *testing.T, dir string) {
			_ = os.WriteFile(filepath.Join(dir, AgentCertFile), []byte("junk"), 0o600)
		},
		"cert of another key": func(t *testing.T, dir string) {
			other := t.TempDir()
			if _, _, err := EnsureAgentIdentity(other, "srv-2"); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(dir, AgentCertFile), readFile(t, filepath.Join(other, AgentCertFile)), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if _, _, err := EnsureAgentIdentity(dir, "srv-1"); err != nil {
				t.Fatal(err)
			}
			key := readFile(t, filepath.Join(dir, AgentKeyFile))
			breakIt(t, dir)
			if _, ok := AgentIdentityID(dir); ok {
				t.Error("AgentIdentityID accepted a broken pair")
			}
			certPEM, created, err := EnsureAgentIdentity(dir, "srv-3")
			if err != nil || !created {
				t.Fatalf("created=%v err=%v", created, err)
			}
			if !bytes.Equal(key, readFile(t, filepath.Join(dir, AgentKeyFile))) {
				t.Error("agent.key was replaced")
			}
			if id, ok := AgentIdentityID(dir); !ok || id != "srv-3" || !bytes.Equal(certPEM, readFile(t, filepath.Join(dir, AgentCertFile))) {
				t.Errorf("identity %q, %v", id, ok)
			}
		})
	}
}

// A key that is there but can't be used is never replaced.
func TestEnsureAgentIdentityRefusesABrokenKey(t *testing.T) {
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalECPrivateKey(p384)
	for name, breakIt := range map[string]func(path string) error{
		"garbage": func(path string) error { return os.WriteFile(path, []byte("junk"), 0o600) },
		"empty":   func(path string) error { return os.WriteFile(path, nil, 0o600) },
		"another curve": func(path string) error {
			return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
		},
		"unreadable": func(path string) error { return os.Chmod(path, 0) },
		"a link to a disk that is not there": func(path string) error {
			_ = os.Remove(path)
			return os.Symlink(path+".gone", path)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			dir := t.TempDir()
			path := filepath.Join(dir, AgentKeyFile)
			if _, _, err := EnsureAgentIdentity(dir, "srv-1"); err != nil {
				t.Fatal(err)
			}
			if err := breakIt(path); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			cert := readFile(t, filepath.Join(dir, AgentCertFile))
			if _, created, err := EnsureAgentIdentity(dir, "srv-1"); err == nil || created || !strings.Contains(err.Error(), path) {
				t.Errorf("created=%v err=%v", created, err)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
				t.Errorf("agent.key was replaced (%v)", err)
			}
			if !bytes.Equal(cert, readFile(t, filepath.Join(dir, AgentCertFile))) {
				t.Error("agent.crt was replaced")
			}
		})
	}
}

func TestEnsureAgentIdentityWithoutAKey(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := EnsureAgentIdentity(dir, "srv-1"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, AgentKeyFile)); err != nil {
		t.Fatal(err)
	}
	if _, created, err := EnsureAgentIdentity(dir, "srv-1"); err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if id, ok := AgentIdentityID(dir); !ok || id != "srv-1" {
		t.Errorf("identity %q, %v", id, ok)
	}
}

func TestEnsureAgentIdentityRefusesAnotherServer(t *testing.T) {
	// A valid pair for another server id is refused, not replaced: its key
	// is what stored secrets are encrypted to.
	dir := t.TempDir()
	if _, _, err := EnsureAgentIdentity(dir, "srv-old"); err != nil {
		t.Fatal(err)
	}
	keyBefore, err := os.ReadFile(filepath.Join(dir, AgentKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := EnsureAgentIdentity(dir, "srv-new"); err == nil || created {
		t.Fatalf("created=%v err=%v, want a refusal", created, err)
	}
	keyAfter, _ := os.ReadFile(filepath.Join(dir, AgentKeyFile))
	if !bytes.Equal(keyBefore, keyAfter) {
		t.Error("agent.key was replaced")
	}
	if c := readAgentCert(t, dir); c.Subject.CommonName != "srv-old" {
		t.Errorf("CN = %q", c.Subject.CommonName)
	}
}

// Files are written by a rename of a temp file beside them: nothing is left
// behind, and stray legacy files in the directory are not touched.
func TestEnsureAgentIdentityAtomic(t *testing.T) {
	dir := t.TempDir()
	stray := filepath.Join(dir, "hub_fullchain.crt")
	if err := os.WriteFile(stray, []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureAgentIdentity(dir, "srv-1"); err != nil {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, ".*.tmp*")); len(m) != 0 {
		t.Fatalf("temp files left: %v", m)
	}
	if string(readFile(t, stray)) != "legacy" {
		t.Error("stray legacy file changed")
	}

	// An unwritable directory fails without a half-written pair.
	if os.Geteuid() != 0 {
		ro := t.TempDir()
		if err := os.Chmod(ro, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
		if _, _, err := EnsureAgentIdentity(ro, "srv-1"); err == nil {
			t.Fatal("expected an error in a read-only directory")
		}
		if entries, _ := os.ReadDir(ro); len(entries) != 0 {
			t.Errorf("left %v", entries)
		}
	}
}

func TestEnsureAgentIdentityRequiresArgs(t *testing.T) {
	if _, _, err := EnsureAgentIdentity("", "srv"); err == nil {
		t.Error("empty dir accepted")
	}
	if _, _, err := EnsureAgentIdentity(t.TempDir(), " "); err == nil {
		t.Error("empty server id accepted")
	}
	if _, ok := AgentIdentityID(t.TempDir()); ok {
		t.Error("AgentIdentityID ok on an empty dir")
	}
}

// A key put back from another tool may be in this form; enroll takes it too.
func TestEnsureAgentIdentityWithAPKCS8Key(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, AgentKeyFile)
	raw := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, created, err := EnsureAgentIdentity(dir, "srv-1"); err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, after) {
		t.Errorf("the key was not kept (%v)", err)
	}
	if id, ok := AgentIdentityID(dir); !ok || id != "srv-1" {
		t.Errorf("identity %q, %v", id, ok)
	}
}

// signedElsewhere puts a certificate for dir's key there that another one signed,
// as an enrollment does.
func signedElsewhere(t *testing.T, dir, serverID string) {
	t.Helper()
	key, err := loadECPrivateKey(filepath.Join(dir, AgentKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: serverID}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	issuer := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Winterflow CA"}, NotBefore: tmpl.NotBefore, NotAfter: tmpl.NotAfter, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &key.PublicKey, ca)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, AgentCertFile), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRenewAgentIdentity(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := EnsureAgentIdentity(dir, "srv-1"); err != nil {
		t.Fatal(err)
	}
	signedElsewhere(t, dir, "srv-1")
	keyPath, certPath := filepath.Join(dir, AgentKeyFile), filepath.Join(dir, AgentCertFile)
	before, _ := os.Stat(keyPath)
	if self, err := SelfSigned(certPath); self || err != nil {
		t.Fatalf("self-signed %v, %v", self, err)
	}
	if err := RenewAgentIdentity(dir, "srv-1"); err != nil {
		t.Fatal(err)
	}
	if self, err := SelfSigned(certPath); !self || err != nil {
		t.Errorf("self-signed %v, %v", self, err)
	}
	if id, ok := AgentIdentityID(dir); !ok || id != "srv-1" {
		t.Errorf("identity %q, %v", id, ok)
	}
	if after, _ := os.Stat(keyPath); !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Error("agent.key was written")
	}
	first := readFile(t, certPath)
	if err := RenewAgentIdentity(dir, "srv-1"); err != nil || !bytes.Equal(first, readFile(t, certPath)) {
		t.Errorf("repeating it made another one (%v)", err)
	}
	// One that is missing or damaged is made.
	_ = os.Remove(certPath)
	if err := RenewAgentIdentity(dir, "srv-1"); err != nil {
		t.Error(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("left behind: %v", entries)
	}
}

func TestRenewAgentIdentityNeedsTheKey(t *testing.T) {
	for name, key := range map[string][]byte{"none": nil, "garbage": []byte("junk")} {
		dir := t.TempDir()
		if key != nil {
			if err := os.WriteFile(filepath.Join(dir, AgentKeyFile), key, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := RenewAgentIdentity(dir, "srv-1"); err == nil {
			t.Errorf("%s: no error", name)
		}
		if raw, _ := os.ReadFile(filepath.Join(dir, AgentKeyFile)); !bytes.Equal(raw, key) {
			t.Errorf("%s: agent.key was written", name)
		}
		if _, err := os.Stat(filepath.Join(dir, AgentCertFile)); err == nil {
			t.Errorf("%s: a certificate was made", name)
		}
	}
	if err := RenewAgentIdentity(t.TempDir(), " "); err == nil {
		t.Error("no id: no error")
	}
}

func TestTryAgentIdentity(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := EnsureAgentIdentity(dir, "srv-1"); err != nil {
		t.Fatal(err)
	}
	signedElsewhere(t, dir, "srv-1")
	before, err := os.ReadFile(filepath.Join(dir, AgentCertFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := TryAgentIdentity(dir, "srv-1"); err != nil {
		t.Error(err)
	}
	if after, err := os.ReadFile(filepath.Join(dir, AgentCertFile)); err != nil || string(after) != string(before) {
		t.Errorf("the certificate changed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, AgentKeyFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if TryAgentIdentity(dir, "srv-1") == nil {
		t.Error("a damaged key was used")
	}
}
