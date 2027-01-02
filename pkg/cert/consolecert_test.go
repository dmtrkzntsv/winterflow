package cert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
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
	// What Apple asks of a certificate, else its browsers may refuse it for good.
	if days := c.NotAfter.Sub(c.NotBefore).Hours() / 24; days != 820 {
		t.Errorf("it lasts %.1f days", days)
	}
	if !slices.Equal(c.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) || len(c.DNSNames) == 0 {
		t.Errorf("usage %v, names %q", c.ExtKeyUsage, c.DNSNames)
	}
	if fi, err := os.Stat(filepath.Join(dir, ConsoleKeyFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v, %v", fi, err)
	}

	names := []string{"localhost", "127.0.0.1", "::1"}
	if host, err := os.Hostname(); err == nil && !strings.ContainsAny(host, " :") {
		names = append(names, host)
	}
	for _, a := range interfaceAddrs() {
		if ip, _, err := net.ParseCIDR(a.addr); err == nil && !ip.IsLinkLocalUnicast() && !containerLink.MatchString(a.link) {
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
			if _, _, err := ensureConsole(filepath.Dir(key), time.Now().AddDate(0, 0, -821)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			_, first := mustConsole(t, dir)
			spoil(t, filepath.Join(dir, ConsoleKeyFile), filepath.Join(dir, ConsoleCertFile))
			before, _ := os.ReadFile(filepath.Join(dir, ConsoleKeyFile))
			pair, fp := mustConsole(t, dir)
			goodKey := name != "no key" && name != "a broken key"
			if goodKey && !bytes.Equal(readFile(t, filepath.Join(dir, ConsoleKeyFile)), before) {
				t.Error("a good key was replaced")
			}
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
// compared. They are told, since no browser takes the certificate for valid.
func TestConsoleKeptWhenTheClockIsBehind(t *testing.T) {
	dir := t.TempDir()
	_, fp := mustConsole(t, dir)
	if _, got, err := ensureConsole(dir, time.Unix(0, 0)); err == nil || !strings.Contains(err.Error(), "clock") || got != fp {
		t.Errorf("fingerprint %s, %v, want %s and the clock named", got, err, fp)
	}
	var reported error
	c, err := newConsole(dir, func(err error) { reported = err }, func() time.Time { return time.Unix(0, 0) })
	if err != nil || reported == nil || c.Fingerprint() != fp {
		t.Errorf("the holder: %v, reported %v", err, reported)
	}
}

// A pipe called agent.key must not hold up the start.
func TestConsoleAgentKeyIsAPipe(t *testing.T) {
	dir := t.TempDir()
	_, fp := mustConsole(t, dir)
	if err := syscall.Mkfifo(filepath.Join(dir, AgentKeyFile), 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan string, 1)
	go func() {
		_, got, _ := EnsureConsole(dir)
		done <- got
	}()
	select {
	case got := <-done:
		if got != fp {
			t.Errorf("fingerprint %s, want %s", got, fp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("it waits for the pipe")
	}
}

// A crash while writing may leave a key behind under a temporary name.
func TestConsoleLeftoversAreRemoved(t *testing.T) {
	dir := t.TempDir()
	left, other := filepath.Join(dir, ".console-123.tmp"), filepath.Join(dir, ".agent-123.tmp")
	for _, path := range []string{left, other} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustConsole(t, dir)
	if _, err := os.Lstat(left); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("still there: %v", err)
	}
	if _, err := os.Lstat(other); err != nil {
		t.Errorf("somebody else's file is gone: %v", err)
	}
}

// The renewal does not wait for a visitor.
func TestConsoleLook(t *testing.T) {
	dir := t.TempDir()
	old := daysLeft(t, dir, 31)
	now, looks := time.Now(), 0
	c, err := newConsole(dir, func(error) { looks++ }, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	now = now.AddDate(0, 0, 2)
	c.Look()
	if fp, err := ConsoleFingerprint(dir); err != nil || fp == old || looks != 2 {
		t.Errorf("on disk %s (%v) after %d looks, want another than %s", fp, err, looks, old)
	}
	if c.Fingerprint(); looks != 2 {
		t.Error("a visit right after it looked again")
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
	dns, ips := consoleNames("höst", []linkAddr{
		{"eth0", "192.0.2.7/24"}, {"eth0", "fe80::1/64"}, {"eth1", "192.0.2.7/32"}, {"eth1", "2001:db8::1/64"}, {"eth1", "x"},
		{"docker0", "172.17.0.1/16"}, {"docker_gwbridge", "172.18.0.1/16"}, {"br-0123456789ab", "172.19.0.1/16"}, {"veth12ab", "172.20.0.1/16"},
		{"br-lan", "192.168.1.1/24"}, {"br0", "192.168.2.1/24"}, {"tailscale0", "100.64.0.7/32"}, {"wg0", "10.8.0.1/24"},
	})
	if !slices.Equal(dns, []string{"localhost"}) {
		t.Errorf("names %q", dns)
	}
	var got []string
	for _, ip := range ips {
		got = append(got, ip.String())
	}
	if want := []string{"127.0.0.1", "::1", "192.0.2.7", "2001:db8::1", "192.168.1.1", "192.168.2.1", "100.64.0.7", "10.8.0.1"}; !slices.Equal(got, want) {
		t.Errorf("addresses %q, want %q", got, want)
	}
	if dns, _ := consoleNames("my-box.example.test", nil); !slices.Equal(dns, []string{"localhost", "my-box.example.test"}) {
		t.Errorf("names %q", dns)
	}
}

// daysLeft makes dir's certificate one with that many days left.
func daysLeft(t *testing.T, dir string, days int) string {
	t.Helper()
	_ = os.Remove(filepath.Join(dir, ConsoleCertFile))
	_, fp, err := ensureConsole(dir, time.Now().AddDate(0, 0, days-820).Add(time.Hour+time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func TestConsoleRenewed(t *testing.T) {
	dir := t.TempDir()
	old := daysLeft(t, dir, 30)
	if _, fp := mustConsole(t, dir); fp != old {
		t.Error("renewed with 30 days left")
	}
	old = daysLeft(t, dir, 29)
	key := readFile(t, filepath.Join(dir, ConsoleKeyFile))
	pair, fp := mustConsole(t, dir)
	if fp == old || time.Until(pair.Leaf.NotAfter) < 800*24*time.Hour {
		t.Error("not renewed with 29 days left")
	}
	if !bytes.Equal(readFile(t, filepath.Join(dir, ConsoleKeyFile)), key) {
		t.Error("the key changed")
	}
}

// noWrites makes dir refuse new files until the test ends or undo.
func noWrites(t *testing.T, dir string) (undo func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	undo = func() { _ = os.Chmod(dir, 0o700) }
	t.Cleanup(undo)
	return undo
}

func TestConsoleHolder(t *testing.T) {
	dir := t.TempDir()
	old := daysLeft(t, dir, 40)
	now := time.Now()
	var reports []error
	c, err := newConsole(dir, func(err error) { reports = append(reports, err) }, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	served := func() string {
		t.Helper()
		pair, err := c.GetCertificate(nil)
		if err != nil {
			return "error"
		}
		return fingerprintDER(pair.Certificate[0])
	}
	expect := func(when, want string, looks int, failed bool) {
		t.Helper()
		if got := served(); got != want {
			t.Errorf("%s: serves %s, want %s", when, got, want)
		}
		if len(reports) != looks || (reports[len(reports)-1] != nil) != failed {
			t.Errorf("%s: reports %v, want %d, the last failed: %v", when, reports, looks, failed)
		}
	}
	expect("at the start", old, 1, false)
	undo := noWrites(t, dir)
	now = now.Add(23 * time.Hour)
	expect("the same day", old, 1, false)
	now = now.AddDate(0, 0, 15)
	expect("a renewal that fails", old, 2, true)
	expect("again at once", old, 2, true)
	now = now.AddDate(0, 0, 30)
	expect("expired", "error", 3, true)
	if c.Fingerprint() != "" {
		t.Error("the fingerprint of an expired one is shown")
	}
	undo()
	// Nothing can be served, so it does not wait for a day.
	now = now.Add(2 * time.Minute)
	fp := c.Fingerprint()
	if fp == "" || fp == old {
		t.Errorf("fingerprint %q after the repair", fp)
	}
	expect("repaired", fp, 4, false)
	if onDisk, err := ConsoleFingerprint(dir); err != nil || onDisk != fp {
		t.Errorf("on disk %s, %v, want %s", onDisk, err, fp)
	}
}

// Files that can't be read for a while don't take the page away.
func TestConsoleHolderKeepsWhatItHas(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	var last error
	c, err := newConsole(dir, func(err error) { last = err }, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	fp := c.Fingerprint()
	path := filepath.Join(dir, ConsoleCertFile)
	if err := errors.Join(os.Remove(path), os.Mkdir(path, 0o700)); err != nil {
		t.Fatal(err)
	}
	now = now.AddDate(0, 0, 2)
	if got := c.Fingerprint(); got != fp || last == nil {
		t.Errorf("fingerprint %s, want %s; reported %v", got, fp, last)
	}
}

func TestConsoleHolderAtTheStart(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ConsoleKeyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConsole(dir, func(error) {}); err == nil {
		t.Error("no error with nothing to serve")
	}
	dir = t.TempDir()
	old := daysLeft(t, dir, 10)
	noWrites(t, dir)
	var reported error
	c, err := NewConsole(dir, func(err error) { reported = err })
	if err != nil || reported == nil || c.Fingerprint() != old {
		t.Errorf("a start that can't renew: %v, reported %v", err, reported)
	}
}

func TestConsoleHolderConcurrently(t *testing.T) {
	c, err := NewConsole(t.TempDir(), func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := c.GetCertificate(nil); err != nil || c.Fingerprint() == "" {
				t.Error("nothing served", err)
			}
		})
	}
	wg.Wait()
}
