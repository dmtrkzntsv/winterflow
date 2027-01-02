package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A server that left the cloud is a standalone, at the same address and with the
// same database as before. With another one it would start empty.
func TestDisconnected(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_DATA_DIR", dir)
	for _, name := range []string{"DATABASE_URL", "WEB_PORT", "API_PORT", "WEB_TLS", "WEB_LISTEN_ADDR", "API_LISTEN_ADDR"} {
		unsetenv(t, name)
	}
	t.Setenv("REGISTRATION_ENABLED", "true")
	was, is := NewServerConfig("connected"), NewServerConfig("disconnected")
	if !is.IsDisconnected() || !is.IsStandalone() || is.IsConnected() {
		t.Errorf("disconnected %v, standalone %v, connected %v", is.IsDisconnected(), is.IsStandalone(), is.IsConnected())
	}
	if was.IsDisconnected() || NewServerConfig("standalone").IsDisconnected() {
		t.Error("others read as disconnected")
	}
	if is.IsRegistrationEnabled() {
		t.Error("registration is open")
	}
	for _, env := range []map[string]string{
		{},
		{"DATABASE_URL": "postgres://db/winterflow", "WEB_TLS": "off"},
		{"DATABASE_URL": "sqlite:///srv/wf.sqlite", "WEB_PORT": "9000", "WEB_LISTEN_ADDR": "127.0.0.1"},
		{"WEB_PORT": "nonsense", "WEB_TLS": "nonsense"},
		{"WEB_PORT": "0", "WEB_TLS": "on"},
	} {
		for name, value := range env {
			t.Setenv(name, value)
		}
		if was.GetWebPort() != is.GetWebPort() || was.GetWebListenAddr() != is.GetWebListenAddr() || was.WebTLS() != is.WebTLS() ||
			was.DatabasePath() != is.DatabasePath() || is.DatabasePath() == "" || strings.Join(was.WebEnvWarnings(), " ") != strings.Join(is.WebEnvWarnings(), " ") {
			t.Errorf("%v: the address or the database changed: %v %v %q", env, is.GetWebPort(), is.WebTLS(), is.DatabasePath())
		}
		if err := is.ValidateDatabaseURL(); err != nil {
			t.Error(err)
		}
		for name := range env {
			unsetenv(t, name)
		}
	}
}

func TestEncryptionKeyFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_DATA_DIR", dir)
	unsetenv(t, EncryptionKeyEnv)
	unsetenv(t, LegacyEncryptionKeyEnv)
	c := NewServerConfig("disconnected")
	if k := c.GetEncryptionKey(); k.Value != "" || k.Problem == "" {
		t.Errorf("without a file: %+v", k)
	}
	path := filepath.Join(dir, EncryptionKeyFile)
	if err := os.WriteFile(path, []byte("from-the-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if k := c.GetEncryptionKey(); k != (EncryptionKey{Value: "from-the-file"}) {
		t.Errorf("from the file: %+v", k)
	}
	for _, mode := range []string{"standalone", "connected", "distributed"} {
		if k := NewServerConfig(mode).GetEncryptionKey(); k != (EncryptionKey{}) {
			t.Errorf("%s reads the file: %+v", mode, k)
		}
	}
	t.Setenv(EncryptionKeyEnv, "from-env")
	if k := c.GetEncryptionKey(); k.Value != "from-env" {
		t.Errorf("the environment doesn't win: %+v", k)
	}
}
