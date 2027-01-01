package cert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func mustConsole(t *testing.T, dir string) (tls.Certificate, string) {
	t.Helper()
	pair, fp, err := EnsureConsole(dir)
	if err != nil {
		t.Fatal(err)
	}
	return pair, fp
}

func TestEnsureConsole(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "certs")
	pair, fp := mustConsole(t, dir)
	sum := sha256.Sum256(pair.Certificate[0])
	if fp != hex.EncodeToString(sum[:]) {
		t.Errorf("fingerprint %s is not the certificate's", fp)
	}
	c := pair.Leaf
	if pub, ok := c.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() {
		t.Errorf("the key is %T, want P-256", c.PublicKey)
	}
	if years := time.Until(c.NotAfter).Hours() / 24 / 365; years < 9.9 || years > 10.1 {
		t.Errorf("it lasts %.1f years", years)
	}
	if fi, err := os.Stat(filepath.Join(dir, ConsoleKeyFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v, %v", fi, err)
	}

	names := []string{"localhost", "127.0.0.1", "::1"}
	if host, err := os.Hostname(); err == nil && !strings.ContainsAny(host, " :") {
		names = append(names, host)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if ip, _, err := net.ParseCIDR(a.String()); err == nil && !ip.IsLinkLocalUnicast() {
			names = append(names, ip.String())
		}
	}
	for _, name := range names {
		if err := c.VerifyHostname(name); err != nil {
			t.Error(err)
		}
	}

	// A client that trusts exactly this certificate can use it.
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	srv.StartTLS()
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(c)
	client := http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	defer client.CloseIdleConnections()
	if res, err := client.Get(srv.URL); err != nil {
		t.Error(err)
	} else {
		res.Body.Close()
	}

	// The next start has the same, and so does the command line.
	if _, again := mustConsole(t, dir); again != fp {
		t.Errorf("fingerprint %s became %s", fp, again)
	}
	if got, err := ConsoleFingerprint(dir); err != nil || got != fp {
		t.Errorf("ConsoleFingerprint = %s, %v, want %s", got, err, fp)
	}
}

func TestConsoleIsNeverTheAgentsKey(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := EnsureAgentIdentity(dir, "srv-1"); err != nil {
		t.Fatal(err)
	}
	agentKey, agentCrt := readFile(t, filepath.Join(dir, AgentKeyFile)), readFile(t, filepath.Join(dir, AgentCertFile))
	check := func(when string) {
		t.Helper()
		pair, _ := mustConsole(t, dir)
		key, err := loadECPrivateKey(filepath.Join(dir, AgentKeyFile))
		if err != nil {
			t.Fatal(err)
		}
		if key.PublicKey.Equal(pair.Leaf.PublicKey) {
			t.Errorf("%s: the console has the agent's key", when)
		}
		if !bytes.Equal(readFile(t, filepath.Join(dir, AgentKeyFile)), agentKey) || !bytes.Equal(readFile(t, filepath.Join(dir, AgentCertFile)), agentCrt) {
			t.Errorf("%s: the agent's files changed", when)
		}
	}
	check("new")
	// Somebody copied the agent's pair there.
	for name, data := range map[string][]byte{ConsoleKeyFile: agentKey, ConsoleCertFile: agentCrt} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check("a copy")
}

func TestConsoleMadeAgain(t *testing.T) {
	put := func(t *testing.T, path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, spoil := range map[string]func(t *testing.T, key, crt string){
		"no key":            func(t *testing.T, key, _ string) { _ = os.Remove(key) },
		"no certificate":    func(t *testing.T, _, crt string) { _ = os.Remove(crt) },
		"a broken key":      func(t *testing.T, key, _ string) { put(t, key, []byte("x")) },
		"an empty file":     func(t *testing.T, _, crt string) { put(t, crt, nil) },
		"a cut certificate": func(t *testing.T, _, crt string) { put(t, crt, readFile(t, crt)[:200]) },
		"another pair's key": func(t *testing.T, key, _ string) {
			other := t.TempDir()
			mustConsole(t, other)
			put(t, key, readFile(t, filepath.Join(other, ConsoleKeyFile)))
		},
		"expired": func(t *testing.T, key, crt string) {
			_ = os.Remove(crt)
			if _, _, err := ensureConsole(filepath.Dir(key), time.Now().AddDate(-10, 0, -1)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			_, first := mustConsole(t, dir)
			spoil(t, filepath.Join(dir, ConsoleKeyFile), filepath.Join(dir, ConsoleCertFile))
			pair, fp := mustConsole(t, dir)
			if fp == first || time.Now().After(pair.Leaf.NotAfter) {
				t.Error("the old certificate is still in use")
			}
			if _, again := mustConsole(t, dir); again != fp {
				t.Error("the new one was not kept")
			}
			if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

// A clock that is behind at a start must not cost people the fingerprint they
// compared.
func TestConsoleKeptWhenTheClockIsBehind(t *testing.T) {
	dir := t.TempDir()
	_, fp := mustConsole(t, dir)
	if _, got, err := ensureConsole(dir, time.Unix(0, 0)); err != nil || got != fp {
		t.Errorf("fingerprint %s, %v, want %s", got, err, fp)
	}
}

// What can't be read may be fine: it is an error, and nothing is replaced.
func TestConsoleThatCantBeReadIsKept(t *testing.T) {
	for _, file := range []string{ConsoleKeyFile, ConsoleCertFile} {
		for name, spoil := range map[string]func(path string) (undo func() error, err error){
			"not allowed": func(path string) (func() error, error) {
				return func() error { return os.Chmod(path, 0o600) }, os.Chmod(path, 0)
			},
			"a folder": func(path string) (func() error, error) {
				if err := os.Rename(path, path+".kept"); err != nil {
					return nil, err
				}
				return func() error { return os.Rename(path+".kept", path) }, os.Mkdir(path, 0o700)
			},
		} {
			t.Run(file+" "+name, func(t *testing.T) {
				if os.Geteuid() == 0 && name == "not allowed" {
					t.Skip("root reads everything")
				}
				dir := t.TempDir()
				_, fp := mustConsole(t, dir)
				path := filepath.Join(dir, file)
				undo, err := spoil(path)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := EnsureConsole(dir); err == nil {
					t.Error("no error")
				}
				if name == "a folder" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
				if err := undo(); err != nil {
					t.Fatal(err)
				}
				if _, got := mustConsole(t, dir); got != fp {
					t.Error("it was replaced")
				}
			})
		}
	}
}

func TestConsoleWithoutAFolder(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, _, err := EnsureConsole(""); err == nil {
		t.Error("no error without a folder")
	}
	if fp, err := ConsoleFingerprint(""); fp != "" || err != nil {
		t.Errorf("fingerprint %q, %v", fp, err)
	}
	if fp, err := ConsoleFingerprint("nowhere"); fp != "" || err != nil {
		t.Errorf("no certificate: %q, %v", fp, err)
	}
	if left, _ := os.ReadDir("."); len(left) > 0 {
		t.Errorf("made %v", left)
	}
}

// A name a certificate can't hold is left out; it must not cost the page.
func TestConsoleNames(t *testing.T) {
	dns, ips := consoleNames("höst", []string{"192.0.2.7/24", "fe80::1/64", "192.0.2.7/32", "2001:db8::1/64", "x"})
	if !slices.Equal(dns, []string{"localhost"}) {
		t.Errorf("names %q", dns)
	}
	var got []string
	for _, ip := range ips {
		got = append(got, ip.String())
	}
	if want := []string{"127.0.0.1", "::1", "192.0.2.7", "2001:db8::1"}; !slices.Equal(got, want) {
		t.Errorf("addresses %q, want %q", got, want)
	}
	if dns, _ := consoleNames("my-box.example.test", nil); !slices.Equal(dns, []string{"localhost", "my-box.example.test"}) {
		t.Errorf("names %q", dns)
	}
}
