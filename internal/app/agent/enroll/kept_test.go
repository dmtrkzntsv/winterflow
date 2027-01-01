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
		"nothing is stored": {setup: func(*testing.T, string, *ecdsa.PublicKey, *ecdsa.PublicKey) {}, says: firstTime},
		"the certificate of the key in place was set aside last": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, anApp), "{}")
			write(t, filepath.Join(dir, "agent.crt"+secondTime), certFor(t, filepath.Join(dir, "agent.key")))
		}, says: firstTime},
		"an app without secrets": {setup: func(t *testing.T, dir string, current, kept *ecdsa.PublicKey) {
			write(t, filepath.Join(dir, anApp), "{}")
		}, refused: "1 app"},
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
			if (tt.says != "") != strings.Contains(out.String(), firstTime) {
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

// It may be the right one, so it is not passed over.
func TestEnrollKeptKeyThatCantBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	for _, inPlace := range []bool{true, false} {
		s, url := server(t, "claimed")
		dir := t.TempDir()
		makeKey(t, dir, firstTime, true)
		if inPlace {
			makeKey(t, dir, "", false)
		}
		kept := filepath.Join(dir, "agent.key"+firstTime)
		if err := os.Chmod(kept, 0); err != nil {
			t.Fatal(err)
		}
		code, err := run(context.Background(), opts(url, dir, &bytes.Buffer{}))
		if code != ExitError || err == nil || !strings.Contains(err.Error(), kept) || atomic.LoadInt32(&s.starts) != 0 {
			t.Errorf("a key in place %v: code=%d err=%v", inPlace, code, err)
		}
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
