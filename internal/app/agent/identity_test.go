package agent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"winterflow/pkg/config"
)

func identityEnv(t *testing.T) *config.ServerConfig {
	t.Helper()
	t.Setenv("AGENT_DATA_DIR", t.TempDir())
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	t.Setenv("AGENT_ID", "")
	return config.NewServerConfig("distributed")
}

func writeAgentCert(t *testing.T, cfg *config.ServerConfig, cn string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.GetAgentCertPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.GetAgentCertPath(),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSameConnection(t *testing.T) {
	cfg := identityEnv(t)
	writeAgentCert(t, cfg, "srv-1")
	same := SameConnection(cfg, KeyOwner(cfg))
	if !same() {
		t.Error("nothing changed")
	}
	if err := os.Remove(cfg.GetAgentCertPath()); err != nil {
		t.Fatal(err)
	}
	if !same() {
		t.Error("no certificate is no other connection")
	}
	writeAgentCert(t, cfg, "srv-2")
	if same() {
		t.Error("connected as another server")
	}
}

// Only what enrolling wrote counts. An id the agent once made for itself is
// one the cloud never heard of.
func TestConnectedServerID(t *testing.T) {
	cfg := identityEnv(t)
	old := filepath.Join(cfg.GetAgentDataDir(), "agent-id")
	if err := os.WriteFile(old, []byte("made-up"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ConnectedServerID(cfg); got != "" {
		t.Errorf("neither variable nor certificate: %q, want none", got)
	}
	writeAgentCert(t, cfg, "cn-id")
	if got := ConnectedServerID(cfg); got != "cn-id" {
		t.Errorf("certificate: %q, want cn-id", got)
	}
	t.Setenv("AGENT_ID", " enrolled-id ")
	if got := ConnectedServerID(cfg); got != "enrolled-id" {
		t.Errorf("AGENT_ID: %q, want enrolled-id", got)
	}
}

// The id of the keys is the certificate's, whatever AGENT_ID line was left
// behind, and a process keeps the one it started with.
func TestKeyOwner(t *testing.T) {
	cfg := identityEnv(t)
	late := KeyOwner(cfg)
	if got := late(); got != "" {
		t.Errorf("no id known: %q", got)
	}
	t.Setenv("AGENT_ID", " srv-0 ")
	if got := KeyOwner(cfg)(); got != "srv-0" {
		t.Errorf("no certificate: %q, want srv-0", got)
	}
	writeAgentCert(t, cfg, "srv-1")
	old := KeyOwner(cfg)
	writeAgentCert(t, cfg, "srv-2")
	if got := old(); got != "srv-1" {
		t.Errorf("after another enrollment: %q, want srv-1", got)
	}
	if got := KeyOwner(cfg)(); got != "srv-2" {
		t.Errorf("after the restart: %q, want srv-2", got)
	}
	if got := late(); got != "srv-2" {
		t.Errorf("known late: %q, want srv-2", got)
	}
}

// Enrolling keeps the id in hub.json, which is there when the certificate is
// lost and no settings line has it. Everything else goes before it.
func TestIDFromHubFile(t *testing.T) {
	cfg := identityEnv(t)
	hubFile := func(id string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfg.GetAgentDataDir(), "hub.json"), []byte(`{"host":"h","port":"1","server_id":`+id+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := func(what, connected, owner string) {
		t.Helper()
		if got := ConnectedServerID(cfg); got != connected {
			t.Errorf("%s: the server is %q, want %q", what, got, connected)
		}
		if got := KeyOwner(cfg)(); got != owner {
			t.Errorf("%s: the keys' server is %q, want %q", what, got, owner)
		}
	}
	for _, odd := range []string{`""`, `"a b"`, `"srv\n1"`, `"../x"`, `7`, `null`, `{}`} {
		hubFile(odd)
		want(odd, "", "")
	}
	hubFile(`"srv-hub"`)
	want("hub.json alone", "srv-hub", "srv-hub")
	if CertifiedOwner(cfg, KeyOwner(cfg)) {
		t.Error("hub.json proves as little as AGENT_ID: no keys may be dropped by it")
	}
	// Cut off between hub.json and the certificate, over the one of an earlier
	// connection.
	writeAgentCert(t, cfg, "srv-crt")
	want("with a certificate", "srv-crt", "srv-crt")
	t.Setenv("AGENT_ID", "srv-env")
	want("with both", "srv-env", "srv-crt")
	if err := os.Remove(cfg.GetAgentCertPath()); err != nil {
		t.Fatal(err)
	}
	want("with AGENT_ID", "srv-env", "srv-env")
}

// A hub.json that can't be read, or that is none, gives no id and holds nothing
// up.
func TestNoIDFromABrokenHubFile(t *testing.T) {
	for name, make := range map[string]func(path string) error{
		"not JSON": func(path string) error { return os.WriteFile(path, []byte(`{"server_id":"srv-1"`), 0o600) },
		"a folder": func(path string) error { return os.Mkdir(path, 0o700) },
		"a pipe":   func(path string) error { return syscall.Mkfifo(path, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := identityEnv(t)
			if err := make(filepath.Join(cfg.GetAgentDataDir(), "hub.json")); err != nil {
				t.Fatal(err)
			}
			if got, owner := ConnectedServerID(cfg), KeyOwner(cfg)(); got != "" || owner != "" {
				t.Errorf("ids %q and %q, want none", got, owner)
			}
		})
	}
}
