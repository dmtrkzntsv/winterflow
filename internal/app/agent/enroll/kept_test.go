package enroll

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"winterflow/pkg/crypto/cryptotest"
)

// The times older installers put behind the names of what they set aside.
const (
	firstTime  = ".old-20270101T000000Z"
	secondTime = ".old-20270102T000000Z"
)

// makeKey writes a key to dir/agent.key+suffix, with a self-signed certificate
// beside it when withCert says so.
func makeKey(t *testing.T, dir, suffix string, withCert bool) *ecdsa.PublicKey {
	t.Helper()
	tmp := t.TempDir()
	pub := cryptotest.AgentKey(t, tmp)
	write(t, filepath.Join(dir, "agent.key"+suffix), read(t, filepath.Join(tmp, "agent.key")))
	if withCert {
		write(t, filepath.Join(dir, "agent.crt"+suffix), certFor(t, filepath.Join(tmp, "agent.key")))
	}
	return pub
}

// askedFor is the key the certificate was asked for.
func askedFor(t *testing.T, s *script) *ecdsa.PublicKey {
	t.Helper()
	block, _ := pem.Decode([]byte(s.getCSR()))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return csr.PublicKey.(*ecdsa.PublicKey)
}

// storedSecrets are the places with a secret sealed for the agent's key.
var storedSecrets = map[string]func(t *testing.T, dir, sealed string){
	"an app's variable": func(t *testing.T, dir, sealed string) {
		write(t, filepath.Join(dir, "apps-data/a1/.winterflow/secrets.json"), fmt.Sprintf(`{"variables":{"A":%q}}`, sealed))
	},
	"an app's file": func(t *testing.T, dir, sealed string) {
		write(t, filepath.Join(dir, "apps-data/a1/.winterflow/secrets.json"), fmt.Sprintf(`{"files":{"a.txt":%q}}`, sealed))
	},
	"an app's git token": func(t *testing.T, dir, sealed string) {
		write(t, filepath.Join(dir, "apps-data/a1/.winterflow/secrets.json"), fmt.Sprintf(`{"source_token":%q}`, sealed))
	},
	"a storage": func(t *testing.T, dir, sealed string) {
		write(t, filepath.Join(dir, aStorage), fmt.Sprintf(`{"name":"s3","type":"s3","s3":{"endpoint":"https://s3.example.com","region":"auto",
			"bucket":"backups","access_key_id":"id","secret_access_key":%q}}`, sealed))
	},
	"a shared secret": func(t *testing.T, dir, sealed string) {
		write(t, filepath.Join(dir, sharedVars), fmt.Sprintf(`{"org":[{"name":"A","is_secret":true,"ciphertext":%q}]}`, sealed))
	},
}

// Installers of older releases moved the key aside and made another before
// they asked for a code. When nobody entered it, that other key stayed without
// a certificate. It opens nothing.
func TestEnrollPutsTheRightKeyBack(t *testing.T) {
	for name, store := range storedSecrets {
		for _, claimed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, claimed %v", name, claimed), func(t *testing.T) {
				status := "claimed"
				if !claimed {
					status = "failed"
				}
				s, url := server(t, status)
				dir := t.TempDir()
				right := makeKey(t, dir, firstTime, true)
				makeKey(t, dir, "", false)
				path := filepath.Join(dir, "agent.key")
				leftover, kept := read(t, path), read(t, path+firstTime)
				store(t, dir, cryptotest.Encrypt(t, right, "secret"))
				var out bytes.Buffer
				if code, err := run(context.Background(), opts(url, dir, &out)); (code == ExitOK) != claimed || err != nil {
					t.Fatalf("code=%d err=%v", code, err)
				}
				if !right.Equal(askedFor(t, s)) {
					t.Error("the certificate was asked for the key that opens nothing")
				}
				if read(t, path) != kept || read(t, path+firstTime) != kept {
					t.Error("agent.key is not the key that was set aside, or that is gone")
				}
				if !strings.Contains(out.String(), path+firstTime) {
					t.Errorf("it does not say which key it took:\n%s", &out)
				}
				all, _ := filepath.Glob(path + ".old-*")
				if len(all) != 2 || read(t, all[1]) != leftover {
					t.Errorf("the other key was not kept: %v", all)
				}
			})
		}
	}
}

// The other key was enrolled, but the secrets were never entered again.
func TestEnrollPutsBackTheKeyOfTheSecrets(t *testing.T) {
	_, url := server(t, "claimed")
	dir := t.TempDir()
	right := makeKey(t, dir, firstTime, true)
	makeKey(t, dir, "", false)
	path := filepath.Join(dir, "agent.key")
	write(t, filepath.Join(dir, "agent.crt"+secondTime), certFor(t, path))
	storedSecrets["a storage"](t, dir, cryptotest.Encrypt(t, right, "secret"))
	if code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{})); code != ExitOK || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if read(t, path) != read(t, path+firstTime) {
		t.Error("the key in place opens nothing")
	}
}

func TestEnrollWithTwoKeys(t *testing.T) {
	const app = "apps-data/a1/.winterflow/secrets.json"
	for name, tt := range map[string]struct {
		setup func(t *testing.T, dir string, current, kept *ecdsa.PublicKey)
		says  string // in the output
		// Refused, with both names and this.
		refused string
	}{
		"the key in place opens a secret": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q}}`, cryptotest.Encrypt(t, current, "s")))
		}},
		"both open one": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q,"B":%q}}`, cryptotest.Encrypt(t, kept, "s"), cryptotest.Encrypt(t, current, "s")))
		}, says: firstTime},
		"the certificate of the key in place was set aside last": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, anApp), "{}")
			write(t, filepath.Join(dir, "agent.crt"+secondTime), certFor(t, filepath.Join(dir, "agent.key")))
		}, says: firstTime},
		"in use, a secret of neither": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q}}`, cryptotest.Ciphertext(t, "s")))
			write(t, filepath.Join(dir, "agent.crt"), certFor(t, filepath.Join(dir, "agent.key")))
		}, says: "can't open 1 of 1 stored secret"},
		"in use, the other opens a secret, not all can be read": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q}}`, cryptotest.Encrypt(t, kept, "s")))
			write(t, filepath.Join(dir, "agent.crt"), certFor(t, filepath.Join(dir, "agent.key")))
			write(t, filepath.Join(dir, "storages"), "")
		}, says: "1 of them can be opened with"},
		"a secret of neither": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q}}`, cryptotest.Ciphertext(t, "s")))
		}, refused: "1 app"},
		"not all can be read": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q}}`, cryptotest.Encrypt(t, kept, "s")))
			write(t, filepath.Join(dir, "storages"), "")
		}, refused: "storages"},
		"an app whose secrets can't be read": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q}}`, cryptotest.Encrypt(t, kept, "s")))
			write(t, filepath.Join(dir, "apps-data/b2/.winterflow/secrets.json"), "x")
		}, refused: "secrets.json"},
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			kept := makeKey(t, dir, firstTime, true)
			current := makeKey(t, dir, "", false)
			path := filepath.Join(dir, "agent.key")
			before := read(t, path)
			tt.setup(t, dir, current, kept)
			var out bytes.Buffer
			code, err := run(context.Background(), opts(url, dir, &out))
			if read(t, path) != before || onlyKept(t, dir) != path+firstTime {
				t.Error("a key was moved")
			}
			if tt.refused != "" {
				if code != ExitError || err == nil || atomic.LoadInt32(&s.starts) != 0 {
					t.Fatalf("code=%d err=%v", code, err)
				}
				for _, want := range []string{path + " ", path + firstTime, tt.refused} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q, want %q", err, want)
					}
				}
				return
			}
			if code != ExitOK || err != nil {
				t.Fatalf("code=%d err=%v", code, err)
			}
			if !current.Equal(askedFor(t, s)) {
				t.Error("the certificate was asked for the other key")
			}
			if (tt.says != "") != strings.Contains(out.String(), firstTime) || !strings.Contains(out.String(), tt.says) {
				t.Errorf("output %q, want %q", &out, tt.says)
			}
		})
	}
}

// certFor is a self-signed certificate for the key at path.
func certFor(t *testing.T, path string) string {
	t.Helper()
	key, err := loadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "srv-old"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// An installer of an older release, run with this binary, has just moved the
// key aside together with its certificate.
func TestEnrollTakesBackTheKeyAnInstallerSetAside(t *testing.T) {
	const app = "apps-data/a1/.winterflow/secrets.json"
	for name, tt := range map[string]struct {
		setup func(t *testing.T, dir string, first, second *ecdsa.PublicKey)
		want  string
	}{
		"none opens a secret: the last one in use": {func(t *testing.T, dir string, _, _ *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, anApp), "{}")
		}, secondTime},
		"nothing is stored": {func(*testing.T, string, *ecdsa.PublicKey, *ecdsa.PublicKey) {}, secondTime},
		"the older one opens a secret": {func(t *testing.T, dir string, first, _ *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q}}`, cryptotest.Encrypt(t, first, "s")))
		}, firstTime},
		"both do": {func(t *testing.T, dir string, first, second *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, app), fmt.Sprintf(`{"variables":{"A":%q,"B":%q}}`, cryptotest.Encrypt(t, first, "s"), cryptotest.Encrypt(t, second, "s")))
		}, secondTime},
		"the newer one has no certificate": {func(t *testing.T, dir string, _, _ *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, anApp), "{}")
			if err := os.Remove(filepath.Join(dir, "agent.crt"+secondTime)); err != nil {
				t.Fatal(err)
			}
		}, firstTime},
		"the newer one has the certificate of another": {func(t *testing.T, dir string, _, _ *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, "agent.crt"+secondTime), read(t, filepath.Join(dir, "agent.crt"+firstTime)))
		}, firstTime},
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			first, second := makeKey(t, dir, firstTime, true), makeKey(t, dir, secondTime, true)
			path := filepath.Join(dir, "agent.key")
			for _, f := range []string{firstTime, secondTime} {
				if err := os.Chmod(path+f, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			tt.setup(t, dir, first, second)
			var out bytes.Buffer
			if code, err := run(context.Background(), opts(url, dir, &out)); code != ExitOK || err != nil {
				t.Fatalf("code=%d err=%v", code, err)
			}
			if got := read(t, path); got != read(t, path+tt.want) {
				t.Error("another key was taken")
			}
			if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("agent.key: %v, %v", fi.Mode(), err)
			}
			if !strings.Contains(out.String(), path+tt.want) {
				t.Errorf("it does not say which key it took:\n%s", &out)
			}
			key, err := loadKey(path)
			if err != nil || !key.PublicKey.Equal(askedFor(t, s)) {
				t.Errorf("the certificate was asked for another key (%v)", err)
			}
		})
	}
}

// A standalone that was started has a certificate it signed itself. That is no
// enrollment.
func TestEnrollOverASelfSignedCertificate(t *testing.T) {
	s, url := server(t, "claimed")
	dir := t.TempDir()
	pub := makeKey(t, dir, "", true)
	makeKey(t, dir, firstTime, true) // the certificate in place says which one is in use
	write(t, filepath.Join(dir, anApp), "{}")
	key, self := read(t, filepath.Join(dir, "agent.key")), read(t, filepath.Join(dir, "agent.crt"))
	if code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{})); code != ExitOK || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if read(t, filepath.Join(dir, "agent.key")) != key || !pub.Equal(askedFor(t, s)) {
		t.Error("the key was not kept")
	}
	if read(t, filepath.Join(dir, "agent.crt")) == self {
		t.Error("the certificate is still its own")
	}
	// Now it has one of the cloud.
	if code, _ := run(context.Background(), opts(url, dir, &bytes.Buffer{})); code != ExitAlreadyEnrolled {
		t.Errorf("again: code=%d", code)
	}
}

// It may be the right one, so it is not passed over, unless the key in place
// shows that it is right, or there is nothing that it could open.
func TestEnrollKeptKeyThatCantBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	const olderTime = ".old-20261201T000000Z"
	app := func(t *testing.T, dir string) { write(t, filepath.Join(dir, anApp), "{}") }
	secret := func(t *testing.T, dir string) {
		storedSecrets["a storage"](t, dir, cryptotest.Ciphertext(t, "secret"))
	}
	older := func(t *testing.T, dir string) *ecdsa.PublicKey { return makeKey(t, dir, olderTime, true) }
	inPlace := func(t *testing.T, dir string) *ecdsa.PublicKey { return makeKey(t, dir, "", false) }
	for name, tt := range map[string]struct {
		key    func(t *testing.T, dir string) *ecdsa.PublicKey // the one to use, nil for a new one
		stored func(t *testing.T, dir string)
		ok     bool
		quiet  bool // it says nothing about the other key
	}{
		"nothing stored":                         {ok: true},
		"nothing stored, an older one":           {key: older, ok: true},
		"nothing stored, a key in place":         {key: inPlace, ok: true},
		"an app without secrets":                 {stored: app},
		"an app without secrets, an older one":   {key: older, stored: app, ok: true},
		"an app without secrets, a key in place": {key: inPlace, stored: app, ok: true},
		"a secret":                               {stored: secret},
		"a secret, an older one":                 {key: older, stored: secret},
		"a secret, a key in place":               {key: inPlace, stored: secret},
		"not all can be read, a key in place":    {key: inPlace, stored: func(t *testing.T, dir string) { write(t, filepath.Join(dir, "storages"), "") }},
		"a key in place that opens a secret": {key: func(t *testing.T, dir string) *ecdsa.PublicKey {
			pub := inPlace(t, dir)
			storedSecrets["a storage"](t, dir, cryptotest.Encrypt(t, pub, "secret"))
			return pub
		}, ok: true, quiet: true},
		"a key in place that is in use": {key: func(t *testing.T, dir string) *ecdsa.PublicKey {
			return makeKey(t, dir, "", true)
		}, stored: secret, ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			makeKey(t, dir, firstTime, true)
			kept := filepath.Join(dir, "agent.key"+firstTime)
			if err := os.Chmod(kept, 0); err != nil {
				t.Fatal(err)
			}
			var want *ecdsa.PublicKey
			if tt.key != nil {
				want = tt.key(t, dir)
			}
			if tt.stored != nil {
				tt.stored(t, dir)
			}
			var out bytes.Buffer
			code, err := run(context.Background(), opts(url, dir, &out))
			if !tt.ok {
				if code != ExitError || err == nil || !strings.Contains(err.Error(), kept) || atomic.LoadInt32(&s.starts) != 0 {
					t.Errorf("code=%d err=%v", code, err)
				}
				return
			}
			if code != ExitOK || err != nil {
				t.Fatalf("code=%d err=%v", code, err)
			}
			if got := askedFor(t, s); want != nil && !want.Equal(got) {
				t.Error("the certificate was asked for another key")
			}
			if !tt.quiet && !strings.Contains(out.String(), kept) {
				t.Errorf("it does not name the key it can't read:\n%s", &out)
			}
			if _, err := os.Lstat(kept); err != nil {
				t.Error(err)
			}
		})
	}
}

// A key that opens nothing is not called the right one.
func TestEnrollWithoutTheKeyInUse(t *testing.T) {
	dangling := func(t *testing.T, link string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), link); err != nil {
			t.Fatal(err)
		}
	}
	for name, tt := range map[string]struct {
		two   bool // two keys were set aside, not one
		setup func(t *testing.T, dir string)
		// Refused, with the names of all keys and this, or taken back, saying this.
		refused, says string
	}{
		"a secret of a lost key": {setup: func(t *testing.T, dir string) {
			storedSecrets["an app's variable"](t, dir, cryptotest.Ciphertext(t, "s"))
		}, refused: "does not open the secrets of 1 app"},
		"a secret of a lost key, two others": {two: true, setup: func(t *testing.T, dir string) {
			storedSecrets["a shared secret"](t, dir, cryptotest.Ciphertext(t, "s"))
		}, refused: "1 shared secret"},
		"the apps' disk is not there": {two: true, setup: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "apps-folder.mark"), "id\n")
		}, refused: "The apps folder is missing"},
		"the apps' disk is not there, one key": {setup: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "apps-folder.mark"), "id\n")
		}, says: "The apps folder is missing"},
		"the apps folder is a link to nothing": {two: true, setup: func(t *testing.T, dir string) {
			dangling(t, filepath.Join(dir, "apps-data"))
		}, refused: "apps-data"},
		"the storages are a link to nothing": {two: true, setup: func(t *testing.T, dir string) {
			dangling(t, filepath.Join(dir, "storages"))
		}, refused: "storages"},
		"the shared variables are in a link to nothing": {two: true, setup: func(t *testing.T, dir string) {
			dangling(t, filepath.Join(dir, "vars"))
		}, refused: "vars"},
		"an app's secrets are a link to nothing": {two: true, setup: func(t *testing.T, dir string) {
			dangling(t, filepath.Join(dir, "apps-data/a1/.winterflow/secrets.json"))
		}, refused: "secrets.json"},
		"the newer key is broken": {two: true, setup: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "agent.key"+secondTime), "x")
			storedSecrets["a storage"](t, dir, cryptotest.Ciphertext(t, "s"))
		}, refused: secondTime + ": "},
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			path := filepath.Join(dir, "agent.key")
			names := []string{path + firstTime}
			makeKey(t, dir, firstTime, true)
			if tt.two {
				makeKey(t, dir, secondTime, true)
				names = append(names, path+secondTime)
			}
			tt.setup(t, dir)
			var out bytes.Buffer
			code, err := run(context.Background(), opts(url, dir, &out))
			if tt.refused == "" {
				if code != ExitOK || err != nil || !strings.Contains(out.String(), tt.says) || read(t, path) != read(t, names[0]) {
					t.Errorf("code=%d err=%v:\n%s", code, err, &out)
				}
				return
			}
			if code != ExitError || err == nil || atomic.LoadInt32(&s.starts) != 0 {
				t.Fatalf("code=%d err=%v:\n%s", code, err, &out)
			}
			for _, want := range append(names, tt.refused, "--new-key") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q, want %q", err, want)
				}
			}
			if _, err := os.Lstat(path); err == nil {
				t.Error("a key was put there")
			}
		})
	}
}

// Nothing stored tells the keys apart, so the one that was enrolled is right
// and the one a failed re-enrollment left is not.
func TestEnrollPutsBackTheKeyInUse(t *testing.T) {
	for name, files := range map[string]string{"nothing is stored": "x", "an app without secrets": anApp} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			kept := makeKey(t, dir, firstTime, true)
			makeKey(t, dir, "", false)
			path := filepath.Join(dir, "agent.key")
			leftover := read(t, path)
			write(t, filepath.Join(dir, files), "{}")
			if code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{})); code != ExitOK || err != nil {
				t.Fatalf("code=%d err=%v", code, err)
			}
			if !kept.Equal(askedFor(t, s)) || read(t, path) != read(t, path+firstTime) {
				t.Error("the key that was in use is not back")
			}
			if all, _ := filepath.Glob(path + ".old-*"); len(all) != 2 || read(t, all[1]) != leftover {
				t.Errorf("the other key was not kept: %v", all)
			}
		})
	}
}

// The user can't see otherwise that the key and the secrets don't belong
// together.
func TestEnrollSaysWhatTheKeyDoesNotOpen(t *testing.T) {
	_, url := server(t, "claimed")
	dir := t.TempDir()
	makeKey(t, dir, "", false)
	storedSecrets["a storage"](t, dir, cryptotest.Ciphertext(t, "s"))
	var out bytes.Buffer
	if code, err := run(context.Background(), opts(url, dir, &out)); code != ExitOK || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "can't open 1 of 1 stored secret") {
		t.Errorf("output:\n%s", &out)
	}
}

// Root enrolling by hand must not be led to another file by the user that owns
// the folder.
func TestEnrollKeptKeyThatIsNoFileOfTheService(t *testing.T) {
	for name, swap := range map[string]func(t *testing.T, kept string){
		"a link": func(t *testing.T, kept string) {
			if err := os.Rename(kept, kept+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(kept+".real", kept); err != nil {
				t.Fatal(err)
			}
		},
		"a pipe": func(t *testing.T, kept string) {
			if err := os.Remove(kept); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(kept, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, url := server(t, "claimed")
			dir := t.TempDir()
			makeKey(t, dir, firstTime, true)
			kept := filepath.Join(dir, "agent.key"+firstTime)
			swap(t, kept)
			write(t, filepath.Join(dir, anApp), "{}") // else a new key would do
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			code, err := run(ctx, opts(url, dir, &bytes.Buffer{}))
			if code != ExitError || err == nil || !strings.Contains(err.Error(), kept) || atomic.LoadInt32(&s.starts) != 0 {
				t.Errorf("code=%d err=%v", code, err)
			}
			if _, err := os.Lstat(filepath.Join(dir, "agent.key")); err == nil {
				t.Error("it was copied")
			}
		})
	}
}

func TestReadKeptOwner(t *testing.T) {
	uid := uidOf
	t.Cleanup(func() { uidOf = uid })
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.key"+firstTime)
	write(t, path, "key")
	for _, tt := range []struct {
		file, folder uint32
		ok           bool
	}{{5, 5, true}, {0, 5, true}, {6, 5, false}, {5, 0, false}} {
		uidOf = func(fi fs.FileInfo) uint32 {
			if fi.IsDir() {
				return tt.folder
			}
			return tt.file
		}
		if raw, err := readKept(path); (err == nil) != tt.ok || tt.ok && string(raw) != "key" {
			t.Errorf("file of %d in a folder of %d: %q, %v", tt.file, tt.folder, raw, err)
		}
	}
}

// The table of what is done with which keys, then all combinations against the
// rules that must hold in each.
func TestDecide(t *testing.T) {
	const opens, none, unreadable = keyOpens, keyOpensNone, keyUnreadable
	type data struct{ stored, secrets, read bool }
	nothing, noSecrets, secrets := data{false, false, true}, data{true, false, true}, data{true, true, true}
	unread, unreadSecrets := data{false, false, false}, data{true, true, false}
	for _, tt := range []struct {
		name    string
		inPlace keyState
		kept    []keyState
		data    data
		want    decision
		n       int
	}{
		{"broken", keyUnreadable, []keyState{opens}, secrets, refuse, 0},
		{"opens", keyOpens, nil, secrets, useInPlace, 0},
		{"opens, one opens too", keyOpens, []keyState{opens}, secrets, useInPlace, 0},
		{"opens, one can't be read", keyOpens, []keyState{unreadable}, secrets, useInPlace, 0},

		{"opens none, alone", keyOpensNone, nil, secrets, useInPlace, 0},
		{"opens none, one opens", keyOpensNone, []keyState{opens}, secrets, takeBack, 0},
		{"opens none, the older opens", keyOpensNone, []keyState{none, opens}, secrets, takeBack, 1},
		{"opens none, nobody does", keyOpensNone, []keyState{none}, secrets, refuse, 0},
		{"opens none, nothing stored", keyOpensNone, []keyState{none, none}, nothing, takeBack, 0},
		{"opens none, no secrets", keyOpensNone, []keyState{none}, noSecrets, takeBack, 0},
		{"opens none, one can't be read, nothing stored", keyOpensNone, []keyState{unreadable}, nothing, useInPlace, 0},
		{"opens none, the newest can't be read, no secrets", keyOpensNone, []keyState{unreadable, none}, noSecrets, takeBack, 1},
		{"opens none, one can't be read", keyOpensNone, []keyState{unreadable, opens}, secrets, refuse, 0},
		{"opens none, not all read", keyOpensNone, []keyState{none}, unread, refuse, 0},
		{"opens none, one opens, not all read", keyOpensNone, []keyState{opens}, unreadSecrets, refuse, 0},

		{"in use, one opens", keyInUse, []keyState{opens}, secrets, takeBack, 0},
		{"in use, one opens, not all read", keyInUse, []keyState{opens}, unreadSecrets, useInPlace, 0},
		{"in use, nobody opens", keyInUse, []keyState{none}, secrets, useInPlace, 0},
		{"in use, no secrets", keyInUse, []keyState{none}, noSecrets, useInPlace, 0},
		{"in use, one can't be read", keyInUse, []keyState{unreadable}, secrets, useInPlace, 0},

		{"missing, nothing stored", keyMissing, nil, nothing, makeNew, 0},
		{"missing, an app without secrets", keyMissing, nil, noSecrets, refuse, 0},
		{"missing, secrets", keyMissing, nil, secrets, refuse, 0},
		{"missing, not all read", keyMissing, nil, unread, refuse, 0},
		{"missing, one, no secrets", keyMissing, []keyState{none}, noSecrets, takeBack, 0},
		{"missing, several, nothing stored", keyMissing, []keyState{none, none}, nothing, takeBack, 0},
		{"missing, the older opens", keyMissing, []keyState{none, opens}, secrets, takeBack, 1},
		{"missing, nobody opens", keyMissing, []keyState{none}, secrets, refuse, 0},
		{"missing, one, not all read", keyMissing, []keyState{none}, unread, takeBack, 0},
		{"missing, one opens none, not all read", keyMissing, []keyState{none}, unreadSecrets, refuse, 0},
		{"missing, several, not all read", keyMissing, []keyState{none, none}, unread, refuse, 0},
		{"missing, the newest opens, not all read", keyMissing, []keyState{opens, none}, unreadSecrets, takeBack, 0},
		{"missing, the older opens, not all read", keyMissing, []keyState{none, opens}, unreadSecrets, refuse, 0},
		{"missing, one that can't be read, nothing stored", keyMissing, []keyState{unreadable}, nothing, makeNew, 0},
		{"missing, one that can't be read, an app without secrets", keyMissing, []keyState{unreadable}, noSecrets, refuse, 0},
		{"missing, one that can't be read, not all read", keyMissing, []keyState{unreadable}, unread, refuse, 0},
		{"missing, the newest can't be read, nothing stored", keyMissing, []keyState{unreadable, none}, nothing, takeBack, 1},
		{"missing, the newest can't be read, no secrets", keyMissing, []keyState{unreadable, none}, noSecrets, takeBack, 1},
		{"missing, the newest can't be read, not all read", keyMissing, []keyState{unreadable, none}, unread, refuse, 0},
		{"missing, the newest can't be read, the older opens", keyMissing, []keyState{unreadable, opens}, secrets, refuse, 0},
	} {
		got, n := decide(keyFacts{tt.inPlace, tt.kept, tt.data.stored, tt.data.secrets, tt.data.read})
		if got != tt.want || n != tt.n {
			t.Errorf("%s: %v %d, want %v %d", tt.name, got, n, tt.want, tt.n)
		}
	}

	lists := [][]keyState{nil}
	states := []keyState{opens, none, unreadable}
	for _, a := range states {
		lists = append(lists, []keyState{a})
		for _, b := range states {
			lists = append(lists, []keyState{a, b})
		}
	}
	for _, inPlace := range []keyState{keyMissing, keyUnreadable, keyOpens, keyInUse, keyOpensNone} {
		for _, kept := range lists {
			for bits := range 8 {
				read := bits&4 != 0
				f := keyFacts{inPlace, kept, bits&1 != 0, bits&2 != 0, read}
				opensOne := inPlace == keyOpens || slices.Contains(kept, opens)
				if f.secrets && !f.stored || opensOne && !f.secrets {
					continue // can't be
				}
				got, n := decide(f)
				readable := slices.ContainsFunc(kept, func(k keyState) bool { return k != unreadable })
				bad := ""
				switch {
				case inPlace == keyUnreadable && got != refuse:
					bad = "a broken key is not refused"
				case inPlace == keyOpens && got != useInPlace:
					bad = "a key that opens a secret is not used"
				case got == useInPlace && inPlace == keyMissing:
					bad = "there is no key in place"
				case got == makeNew && (inPlace != keyMissing || readable || f.stored || f.secrets || !read):
					bad = "a new key where there may be an old one or secrets"
				case got == takeBack && kept[n] == keyUnreadable:
					bad = "a key that can't be read is taken back"
				case got == takeBack && kept[n] == keyOpensNone && !(!f.secrets && (read || len(kept) == 1)):
					bad = "a key that opens nothing is called right"
				case got == refuse && inPlace != keyUnreadable && read && !f.stored:
					bad = "refused although nothing is stored"
				}
				if bad != "" {
					t.Errorf("%+v: %v %d: %s", f, got, n, bad)
				}
			}
		}
	}
}
