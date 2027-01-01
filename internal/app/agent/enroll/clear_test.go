package enroll

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winterflow/internal/infra/recoverykeys"
)

// localUI are the files of the local UI that an earlier connection leaves.
var localUI = []string{"recovery-keys.json", ".recovery-keys-1.tmp", "console.sqlite", "console.sqlite-wal", "console.sqlite-shm",
	"console.sqlite.broken", "console.sqlite.broken-wal"}

// connectedBefore fills dir with them and a neighbour, and answers which are
// still there.
func connectedBefore(t *testing.T, dir string) (left func() []string) {
	t.Helper()
	for _, name := range append([]string{"winterflow.sqlite"}, localUI[1:]...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hash := strings.Repeat("0", 64)
	if err := recoverykeys.New(dir).Create(recoverykeys.Key{ID: "old", Hash: hash}); err != nil {
		t.Fatal(err)
	}
	return func() (left []string) {
		for _, name := range localUI {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				left = append(left, name)
			}
		}
		return left
	}
}

// Whatever step of storing the new connection fails, and wherever a crash cuts
// it: once anything of the new one is written, no key or session of the old one
// is there.
func TestOldKeysGoBeforeAnythingNew(t *testing.T) {
	match := matchOwner
	t.Cleanup(func() { matchOwner = match })
	for failAt := 1; ; failAt++ {
		s := &script{t: t, statuses: []string{"pending", "claimed"}}
		srv := httptest.NewServer(s.handler())
		dir := t.TempDir()
		left := connectedBefore(t, dir)
		writes, claimed := 0, false
		o := opts(srv.URL, dir, &bytes.Buffer{})
		o.sleep = func(context.Context, time.Duration) {
			if got := left(); len(got) != len(localUI) {
				t.Errorf("before the code was entered only %v is left", got)
			}
			claimed = true
		}
		matchOwner = func(f *os.File) error {
			if !claimed {
				return match(f) // the key, which outlives connections
			}
			if got := left(); len(got) != 0 {
				t.Errorf("%v is there beside something new", got)
			}
			if writes++; writes == failAt {
				return errors.New("the disk is full")
			}
			return match(f)
		}
		code, err := run(context.Background(), o)
		srv.Close()
		if got := left(); len(got) != 0 {
			t.Errorf("failed at write %d: %v is left", failAt, got)
		}
		if _, err := os.Stat(filepath.Join(dir, "winterflow.sqlite")); err != nil {
			t.Error("the standalone's database went too")
		}
		_, certErr := os.Stat(filepath.Join(dir, "agent.crt"))
		if err == nil {
			if code != ExitOK || certErr != nil || failAt < 4 {
				t.Errorf("connected with code %d after %d writes, certificate: %v", code, writes, certErr)
			}
			return
		}
		if certErr == nil {
			t.Errorf("failed at write %d with a certificate", failAt)
		}
	}
}

// When the old keys can't be removed, nothing new is written and it says what
// to do.
func TestStopsWhenOldKeysStay(t *testing.T) {
	for _, name := range []string{"recovery-keys.json", "console.sqlite", "console.sqlite-wal"} {
		t.Run(name, func(t *testing.T) {
			s := &script{t: t, statuses: []string{"claimed"}}
			srv := httptest.NewServer(s.handler())
			defer srv.Close()
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, name, "x"), 0o700); err != nil { // can't be removed
				t.Fatal(err)
			}
			code, err := run(context.Background(), opts(srv.URL, dir, &bytes.Buffer{}))
			if code != ExitError || err == nil {
				t.Fatalf("code = %d, err = %v", code, err)
			}
			for _, want := range []string{name, "was not connected", "remove the server in Winterflow", "run this again"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want %q in it", err, want)
				}
			}
			for _, file := range []string{"ca.crt", "agent.env", "hub.json", "agent.crt"} {
				if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
					t.Errorf("%s was written", file)
				}
			}
		})
	}
}

// An answer that can't be used costs no keys.
func TestBadAnswerKeepsKeys(t *testing.T) {
	s := &script{t: t, statuses: []string{"claimed"}, otherCA: true}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	dir := t.TempDir()
	left := connectedBefore(t, dir)
	if code, err := run(context.Background(), opts(srv.URL, dir, &bytes.Buffer{})); code != ExitError || err == nil {
		t.Fatalf("code = %d, err = %v", code, err)
	}
	if got := left(); len(got) != len(localUI) {
		t.Errorf("left: %v", got)
	}
}
