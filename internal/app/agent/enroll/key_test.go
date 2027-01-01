package enroll

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"winterflow/pkg/crypto/cryptotest"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// server is a control plane that answers the statuses in turn.
func server(t *testing.T, statuses ...string) (*script, string) {
	t.Helper()
	s := &script{t: t, statuses: statuses}
	srv := httptest.NewServer(s.handler())
	t.Cleanup(srv.Close)
	return s, srv.URL
}

const (
	anApp      = "apps-data/a1/.winterflow/config.json"
	aStorage   = "storages/s3.json"
	sharedVars = "vars/snapshot.json"
)

func TestEnrollKeepsTheKey(t *testing.T) {
	s, url := server(t, "claimed")
	dir := t.TempDir()
	pub := cryptotest.AgentKey(t, dir)
	path := filepath.Join(dir, "agent.key")
	write(t, filepath.Join(dir, anApp), "{}")
	key := read(t, path)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{})); code != ExitOK || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	after, err := os.Stat(path)
	if err != nil || read(t, path) != key || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("agent.key was written again (%v)", err)
	}
	block, _ := pem.Decode([]byte(s.getCSR()))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !pub.Equal(csr.PublicKey) {
		t.Error("the certificate was asked for another key")
	}
}

func TestEnrollNeverReplacesABrokenKey(t *testing.T) {
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(p384)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"garbage":       "not a key",
		"empty":         "",
		"another curve": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})),
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			path := filepath.Join(dir, "agent.key")
			write(t, path, content)
			code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{}))
			if code != ExitError || err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "--new-key") {
				t.Errorf("code=%d err=%v", code, err)
			}
			if read(t, path) != content || atomic.LoadInt32(&s.starts) != 0 {
				t.Error("the key was replaced, or an enrollment started")
			}
		})
	}
	t.Run("of another user", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads everything")
		}
		_, url := server(t, "claimed")
		dir := t.TempDir()
		path := filepath.Join(dir, "agent.key")
		write(t, path, "key")
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{}))
		// The key is fine, so no hint to give it up.
		if code != ExitError || err == nil || !strings.Contains(err.Error(), "the user that owns it") || strings.Contains(err.Error(), "--new-key") {
			t.Errorf("code=%d err=%v", code, err)
		}
	})
	t.Run("a link to a disk that is not there", func(t *testing.T) {
		s, url := server(t, "claimed")
		dir := t.TempDir()
		path := filepath.Join(dir, "agent.key")
		if err := os.Symlink(filepath.Join(dir, "gone", "agent.key"), path); err != nil {
			t.Fatal(err)
		}
		if code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{})); code != ExitError || err == nil || atomic.LoadInt32(&s.starts) != 0 {
			t.Errorf("code=%d err=%v, %d enrollments started", code, err, atomic.LoadInt32(&s.starts))
		}
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the link was replaced (%v)", err)
		}
	})
}

func TestEnrollWithoutTheKeyOfStoredData(t *testing.T) {
	for name, tt := range map[string]struct {
		files map[string]string
		want  string
	}{
		"an app":    {map[string]string{anApp: "{}"}, "the secrets of 1 app."},
		"a storage": {map[string]string{aStorage: "{}"}, "the secrets of 1 storage"},
		"shared secrets": {map[string]string{sharedVars: `{"org":[{"name":"A","is_secret":true,"ciphertext":"x"},{"name":"B","value":"v"}],
			"server":[{"name":"C","is_secret":true,"ciphertext":"x"},{"name":"D","is_secret":true}]}`}, "2 shared secrets."},
		"all": {map[string]string{anApp: "{}", "apps-data/b2/x": "", aStorage: "{}",
			sharedVars: `{"org":[{"name":"A","is_secret":true,"ciphertext":"x"}]}`}, "the secrets of 2 apps, the secrets of 1 storage and 1 shared secret"},
		"an installer set it aside": {map[string]string{anApp: "{}", "agent.key.old-20270101T000000Z": "x",
			"agent.key.old-20270102T000000Z": "x"}, "agent.key.old-20270102T000000Z"},
		"the apps' disk is not there":             {map[string]string{"apps-folder.mark": "id\n"}, "The apps folder is missing"},
		"an app, and storages that can't be read": {map[string]string{anApp: "{}", "storages": ""}, "read storages"},
		"storages that can't be read":             {map[string]string{"storages": ""}, "can't be checked"},
		"broken shared variables":                 {map[string]string{sharedVars: "x"}, "can't be checked"},
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			for file, content := range tt.files {
				write(t, filepath.Join(dir, file), content)
			}
			code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{}))
			if code != ExitError || err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "--new-key") {
				t.Errorf("code=%d err=%v, want %q", code, err, tt.want)
			}
			if _, err := os.Lstat(filepath.Join(dir, "agent.key")); err == nil || atomic.LoadInt32(&s.starts) != 0 {
				t.Error("a key was made, or an enrollment started")
			}
		})
	}
}

// onlyKept is the one old key set aside in dir, "" for none.
func onlyKept(t *testing.T, dir string) string {
	t.Helper()
	kept, err := filepath.Glob(filepath.Join(dir, "agent.key.old-*"))
	if err != nil || len(kept) > 1 {
		t.Fatalf("kept keys: %v, %v", kept, err)
	}
	if len(kept) == 0 {
		return ""
	}
	return kept[0]
}

func TestEnrollNewKey(t *testing.T) {
	const old = "old key" // broken, as good as any for what is kept
	for name, tt := range map[string]struct {
		terminal, yes bool
		answer        string
		noKey, noData bool
		wantErr       string
		asks          bool
	}{
		"yes typed":                       {terminal: true, answer: "y\n", asks: true},
		"no typed":                        {terminal: true, answer: "n\n", asks: true, wantErr: "Nothing was changed"},
		"just Enter":                      {terminal: true, answer: "\n", asks: true, wantErr: "Nothing was changed"},
		"the input ends":                  {terminal: true, asks: true, wantErr: "Nothing was changed"},
		"no terminal":                     {answer: "y\n", wantErr: "--yes"},
		"no terminal, --yes":              {yes: true},
		"a terminal, --yes":               {terminal: true, yes: true},
		"the key is lost":                 {terminal: true, answer: "yes\n", noKey: true, asks: true},
		"the key is lost, no terminal":    {noKey: true, wantErr: "--yes"},
		"a key without data, no terminal": {noData: true, wantErr: "--yes"},
		"nothing to lose":                 {noKey: true, noData: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			path := filepath.Join(dir, "agent.key")
			if !tt.noKey {
				write(t, path, old)
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if !tt.noData {
				write(t, filepath.Join(dir, anApp), "{}")
			}
			var out bytes.Buffer
			o := opts(url, dir, &out)
			o.newKey, o.yes, o.terminal, o.in = true, tt.yes, tt.terminal, strings.NewReader(tt.answer)
			code, err := run(context.Background(), o)
			if asked := strings.Contains(out.String(), "[y/N]"); asked != tt.asks {
				t.Errorf("asked = %v, want %v:\n%s", asked, tt.asks, &out)
			}
			if tt.asks && !strings.Contains(out.String(), "the secrets of 1 app") {
				t.Errorf("it does not say what will be lost:\n%s", &out)
			}
			kept := onlyKept(t, dir)
			if tt.wantErr != "" {
				if code != ExitError || err == nil || !strings.Contains(err.Error(), tt.wantErr) || atomic.LoadInt32(&s.starts) != 0 {
					t.Errorf("code=%d err=%v, want %q", code, err, tt.wantErr)
				}
				if kept != "" || !tt.noKey && read(t, path) != old {
					t.Error("the key was touched")
				}
				return
			}
			if code != ExitOK || err != nil {
				t.Fatalf("code=%d err=%v", code, err)
			}
			if _, err := loadKey(path); err != nil {
				t.Errorf("the new key: %v", err)
			}
			if tt.noKey {
				if kept != "" {
					t.Errorf("kept %s", kept)
				}
			} else if kept == "" || read(t, kept) != old {
				t.Errorf("the old key was not kept (%q)", kept)
			} else if fi, err := os.Stat(kept); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("mode of the kept key: %v, %v", fi.Mode(), err)
			}
		})
	}
}

// Until the code is entered and the answer checked, the old key stays in use.
func TestEnrollNewKeyOnlyOnceClaimed(t *testing.T) {
	for name, statuses := range map[string][]string{"no code entered": {"failed"}, "not collected": {"uncollected"}, "a bad answer": {"claimed"}} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, statuses...)
			s.hubAddr = "hub host:1"
			dir := t.TempDir()
			path := filepath.Join(dir, "agent.key")
			write(t, path, "old key")
			o := opts(url, dir, &bytes.Buffer{})
			o.newKey, o.yes = true, true
			if code, _ := run(context.Background(), o); code == ExitOK {
				t.Fatal("it enrolled")
			}
			if read(t, path) != "old key" || onlyKept(t, dir) != "" {
				t.Error("the key was touched")
			}
		})
	}
}

// A key that came back while the code was waited for (a disk mounted, a copy
// put back) is not replaced by the one made meanwhile.
func TestEnrollKeepsAKeyThatCameBack(t *testing.T) {
	s, url := server(t, "claimed")
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.key")
	o := opts(url, dir, &bytes.Buffer{})
	o.sleep = func(context.Context, time.Duration) { write(t, path, "came back") }
	if code, err := run(context.Background(), o); code != ExitError || err == nil {
		t.Errorf("code=%d err=%v", code, err)
	}
	if read(t, path) != "came back" || atomic.LoadInt32(&s.starts) != 1 {
		t.Error("the key was replaced")
	}
	if _, err := os.Stat(filepath.Join(dir, "agent.crt")); err == nil {
		t.Error("a certificate for another key was stored")
	}
}

// Two new keys within one second: the first old one is not overwritten.
func TestSetAsideKeyTwice(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.key")
	now := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, key := range []string{"first", "second", "third"} {
		write(t, path, key)
		if err := installKey(path, []byte("new"), true, now); err != nil {
			t.Fatal(err)
		}
		if read(t, path) != "new" {
			t.Error("no new key")
		}
	}
	base := path + ".old-20270102T030405Z"
	for file, want := range map[string]string{base: "first", base + "-2": "second", base + "-3": "third"} {
		if got := read(t, file); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
}

func TestEnrollFolderNotWritable(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir string, o *options){
		"data folder": func(t *testing.T, dir string, o *options) {
			write(t, filepath.Join(dir, "file"), "")
			o.dataDir = filepath.Join(dir, "file", "data")
		},
		"data folder, read-only": func(t *testing.T, dir string, o *options) {
			if os.Geteuid() == 0 {
				t.Skip("root writes everywhere")
			}
			o.dataDir = filepath.Join(dir, "data")
			if err := os.Mkdir(o.dataDir, 0o500); err != nil {
				t.Fatal(err)
			}
		},
		"hub.json is a folder": func(t *testing.T, dir string, o *options) {
			if err := os.Mkdir(filepath.Join(dir, "hub.json"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"certificate folder": func(t *testing.T, dir string, o *options) {
			write(t, filepath.Join(dir, "file"), "")
			o.certDir = filepath.Join(dir, "file", "certs")
		},
		"the folder of the environment lines": func(t *testing.T, dir string, o *options) {
			o.envOut = filepath.Join(dir, "missing", "enroll.env")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			o := opts(url, dir, &bytes.Buffer{})
			setup(t, dir, &o)
			if code, err := run(context.Background(), o); code != ExitError || err == nil {
				t.Errorf("code=%d err=%v", code, err)
			}
			if atomic.LoadInt32(&s.starts) != 0 {
				t.Error("an enrollment started")
			}
			for _, file := range []string{"agent.key", "agent.crt", "ca.crt", "agent.env"} {
				if _, err := os.Lstat(filepath.Join(dir, file)); err == nil {
					t.Errorf("%s was written", file)
				}
			}
		})
	}
}

// The certificate is what says "enrolled", so all else is there before it.
func TestHubJSONBeforeTheCertificate(t *testing.T) {
	_, url := server(t, "claimed")
	dir := t.TempDir()
	o := opts(url, dir, &bytes.Buffer{})
	// The certificate can't be stored: a folder has its name.
	o.sleep = func(context.Context, time.Duration) { _ = os.MkdirAll(filepath.Join(dir, "agent.crt", "x"), 0o700) }
	if code, err := run(context.Background(), o); code != ExitError || err == nil {
		t.Errorf("code=%d err=%v", code, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hub.json")); err != nil {
		t.Errorf("no hub.json: %v", err)
	}
}

// Installers look for --new-key in the help before they let a release enroll.
func TestHelpListsNewKey(t *testing.T) {
	var out, errOut bytes.Buffer
	Main([]string{"--help"}, "", &out, &errOut)
	if !strings.Contains(errOut.String(), "-new-key") {
		t.Errorf("help:\n%s", &errOut)
	}
}

// failMove makes the nth move of installKey fail.
func failMove(t *testing.T, nth int, before func()) {
	t.Helper()
	move, n := moveNew, 0
	t.Cleanup(func() { moveNew = move })
	moveNew = func(from, to string) error {
		if n++; n == nth {
			if before == nil {
				return errors.New("disk error")
			}
			before()
		}
		return move(from, to)
	}
}

func TestInstallKeyFails(t *testing.T) {
	now := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for nth := 1; nth <= 2; nth++ {
		t.Run(fmt.Sprintf("move %d", nth), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "agent.key")
			write(t, path, "old")
			failMove(t, nth, nil)
			if err := installKey(path, []byte("new"), true, now); err == nil || !strings.Contains(err.Error(), "disk error") {
				t.Errorf("err = %v", err)
			}
			if read(t, path) != "old" {
				t.Error("the old key is not back")
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 1 {
				t.Errorf("left behind: %v", entries)
			}
		})
	}
	t.Run("a key appears between the moves", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "agent.key")
		write(t, path, "old")
		failMove(t, 2, func() { write(t, path, "appeared") })
		if err := installKey(path, []byte("new"), true, now); err == nil {
			t.Error("no error")
		}
		if read(t, path) != "appeared" || read(t, onlyKept(t, dir)) != "old" {
			t.Error("a key was overwritten")
		}
	})
}

// Enrolled by hand as root, the service must still read what was written.
func TestEnrollMatchesTheOwner(t *testing.T) {
	_, url := server(t, "claimed")
	dir := t.TempDir()
	match := matchOwner
	t.Cleanup(func() { matchOwner = match })
	matched := map[string]bool{}
	matchOwner = func(f *os.File) error {
		path := f.Name()
		raw, err := os.ReadFile(path)
		if err != nil || filepath.Dir(path) != dir {
			t.Errorf("%s: %v", path, err)
		}
		matched[string(raw)] = true
		return nil
	}
	if code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{})); code != ExitOK || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	for _, file := range []string{"agent.key", "agent.crt", "ca.crt"} {
		if !matched[read(t, filepath.Join(dir, file))] {
			t.Errorf("%s keeps root as its owner", file)
		}
	}
}
