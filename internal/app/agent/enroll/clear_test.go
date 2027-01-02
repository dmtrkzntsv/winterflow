package enroll

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/pkg/crypto/cryptotest"
)

// localUI are the files that open the local UI for the people of an earlier
// connection.
var localUI = []string{"recovery-keys.json", ".recovery-keys-1.tmp"}

// history are the files with what the server recorded, which stay with it.
var history = []string{"winterflow.sqlite", "winterflow.sqlite-wal", "winterflow.sqlite.copy-1", "winterflow.sqlite.copy-2", "winterflow.sqlite.broken-17",
	"winterflow.sqlite.adopted", "winterflow.sqlite.rehearsal", "winterflow.sqlite.copied", "winterflow.sqlite.before-connect", "winterflow.sqlite.restore",
	"console.sqlite", "console.sqlite-wal", "console.sqlite.broken", "console.sqlite.adopted", "exec/app/run-1.json"}

// missingOf are the files of names that dir lacks.
func missingOf(dir string, names []string) (gone []string) {
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			gone = append(gone, name)
		}
	}
	return gone
}

// connectedBefore fills dir with them and a neighbour, and answers which are
// still there.
func connectedBefore(t *testing.T, dir string) (left func() []string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "exec", "app"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range append(localUI[1:], history...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hash := strings.Repeat("0", 64)
	if err := recoverykeys.New(dir, recoverykeys.Of("srv-0")).Create(recoverykeys.Key{ID: "old", Hash: hash}); err != nil {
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
	for name, reenroll := range map[string]bool{"without a certificate": false, "over a valid one": true} {
		t.Run(name, func(t *testing.T) { testOldKeysGoFirst(t, reenroll) })
	}
}

func testOldKeysGoFirst(t *testing.T, reenroll bool) {
	match := matchOwner
	t.Cleanup(func() { matchOwner = match })
	hub := reenroll // seen without a certificate
	for failAt := 1; ; failAt++ {
		s := &script{t: t, statuses: []string{"pending", "claimed"}}
		srv := httptest.NewServer(s.handler())
		dir := t.TempDir()
		old := ""
		if reenroll {
			old = enrolled(t, dir)
		}
		left := connectedBefore(t, dir)
		writes, claimed := 0, false
		o := opts(srv.URL, dir, &bytes.Buffer{})
		o.reenroll = reenroll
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
		if gone := missingOf(dir, history); len(gone) != 0 {
			t.Errorf("history that went too: %v", gone)
		}
		crt, certErr := os.ReadFile(filepath.Join(dir, "agent.crt"))
		if err != nil && reenroll {
			if string(crt) != old || !strings.Contains(err.Error(), "run this again with --reenroll") {
				t.Errorf("failed at write %d: the old certificate is there: %v, %v", failAt, string(crt) == old, err)
			}
			continue
		}
		if err == nil {
			if string(crt) == old {
				t.Error("the old certificate is still there")
			}
			if !hub {
				t.Error("no failure between hub.json and the certificate was tried")
			}
			if code != ExitOK || certErr != nil || failAt < 4 {
				t.Errorf("connected with code %d after %d writes, certificate: %v", code, writes, certErr)
			}
			return
		}
		if certErr == nil {
			t.Errorf("failed at write %d with a certificate", failAt)
		}
		// From hub.json on, a start finds the new server's id and no key.
		if raw, err := os.ReadFile(filepath.Join(dir, "hub.json")); err == nil {
			if hub = true; !strings.Contains(string(raw), `"server_id":"srv-1"`) {
				t.Errorf("failed at write %d: hub.json = %s", failAt, raw)
			}
		}
	}
}

// When the old keys can't be removed, nothing new is written and it says what
// to do.
func TestStopsWhenOldKeysStay(t *testing.T) {
	for _, name := range []string{"recovery-keys.json", "console.sqlite-wal", "winterflow.sqlite.copy-1"} {
		t.Run(name, func(t *testing.T) {
			s := &script{t: t, statuses: []string{"claimed"}}
			srv := httptest.NewServer(s.handler())
			defer srv.Close()
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, name, "x"), 0o700); err != nil { // can't be removed
				t.Fatal(err)
			}
			o := opts(srv.URL, dir, &bytes.Buffer{})
			if name != "recovery-keys.json" {
				o.newOwner, o.database = true, filepath.Join(dir, "winterflow.sqlite")
			}
			code, err := run(context.Background(), o)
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

// enrolled makes dir a server's that is connected, and answers its certificate.
func enrolled(t *testing.T, dir string) string {
	t.Helper()
	srv := httptest.NewServer((&script{t: t, statuses: []string{"claimed"}}).handler())
	defer srv.Close()
	if code, err := run(context.Background(), opts(srv.URL, dir, &bytes.Buffer{})); code != ExitOK {
		t.Fatal(err)
	}
	crt, err := os.ReadFile(filepath.Join(dir, "agent.crt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(crt)
}

// contents are the files in dir.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			raw = []byte(err.Error()) // a folder
		}
		out[e.Name()] = string(raw)
	}
	return out
}

// A server that was removed in the cloud still has its valid certificate. With
// --reenroll it gets another one for the same key.
func TestReenroll(t *testing.T) {
	dir := t.TempDir()
	old := enrolled(t, dir)
	before := contents(t, dir)
	s := &script{t: t, statuses: []string{"pending", "claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	var out bytes.Buffer
	o := opts(srv.URL, dir, &out)
	o.connected = true
	if code, err := run(context.Background(), o); code != ExitAlreadyEnrolled || err != nil || !strings.Contains(out.String(), "--reenroll") || !strings.Contains(out.String(), "removed") {
		t.Errorf("without the flag: code %d, %v\n%s", code, err, &out)
	}
	if !maps.Equal(contents(t, dir), before) || atomic.LoadInt32(&s.starts) != 0 {
		t.Error("without the flag something was changed or asked")
	}
	o.reenroll = true
	if code, err := run(context.Background(), o); code != ExitOK || err != nil {
		t.Fatalf("code %d, %v", code, err)
	}
	after := contents(t, dir)
	if after["agent.crt"] == old || after["agent.key"] != before["agent.key"] {
		t.Errorf("another certificate: %v, the same key: %v", after["agent.crt"] != old, after["agent.key"] == before["agent.key"])
	}
}

// Until the code is entered, and when the answer can't be used, a server that
// enrolls again stays as it was.
func TestReenrollThatComesToNothing(t *testing.T) {
	for name, tt := range map[string]struct {
		s     *script
		setup func(t *testing.T, o *options)
	}{
		"no code entered": {s: &script{statuses: []string{"pending", "expired", "failed"}}},
		"a bad answer":    {s: &script{statuses: []string{"claimed"}, otherCA: true}},
		"a new key":       {s: &script{statuses: []string{"failed"}}, setup: func(_ *testing.T, o *options) { o.newKey, o.yes = true, true }},
		// That key is the right one, but the certificate in use is not for it.
		"a key set aside opens the secrets": {s: &script{statuses: []string{"failed"}}, setup: func(t *testing.T, o *options) {
			addSecret(t, o.dataDir, makeKey(t, o.certDir, ".old-20260101T000000Z", true))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			enrolled(t, dir)
			connectedBefore(t, dir)
			tt.s.t = t
			srv := httptest.NewServer(tt.s.handler())
			defer srv.Close()
			o := opts(srv.URL, dir, &bytes.Buffer{})
			o.connected, o.reenroll = true, true
			if tt.setup != nil {
				tt.setup(t, &o)
			}
			before := contents(t, dir)
			if code, err := run(context.Background(), o); code == ExitOK || atomic.LoadInt32(&tt.s.starts) != 1 {
				t.Errorf("code %d, %v, %d codes", code, err, atomic.LoadInt32(&tt.s.starts))
			}
			after := contents(t, dir)
			for file := range before {
				if after[file] != before[file] {
					t.Errorf("%s was changed", file)
				}
			}
			if len(after) != len(before) {
				t.Errorf("files: %d, before %d", len(after), len(before))
			}
		})
	}
}

// Once the code is entered, the key that opens the secrets takes its place.
func TestReenrollTakesTheRightKeyBack(t *testing.T) {
	dir := t.TempDir()
	enrolled(t, dir)
	right := makeKey(t, dir, ".old-20260101T000000Z", true)
	addSecret(t, dir, right)
	s := &script{t: t, statuses: []string{"claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	o := opts(srv.URL, dir, &bytes.Buffer{})
	o.reenroll = true
	if code, err := run(context.Background(), o); code != ExitOK {
		t.Fatal(err)
	}
	if !askedFor(t, s).Equal(right) {
		t.Error("the certificate is for another key")
	}
	if key, err := loadKey(filepath.Join(dir, "agent.key")); err != nil || !key.PublicKey.Equal(right) {
		t.Errorf("agent.key is another one (%v)", err)
	}
}

// holdKeys takes the lock of the recovery keys, as another program does.
func holdKeys(t *testing.T, dir string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, "recovery-keys.lock"), os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
}

// A code can be used only once, so keys that are in use are noticed before.
func TestKeysInUse(t *testing.T) {
	for name, late := range map[string]bool{"before the code": false, "once it is entered": true} {
		t.Run(name, func(t *testing.T) {
			s := &script{t: t, statuses: []string{"claimed"}}
			srv := httptest.NewServer(s.handler())
			defer srv.Close()
			dir := t.TempDir()
			left := connectedBefore(t, dir)
			o := opts(srv.URL, dir, &bytes.Buffer{})
			if late {
				o.sleep = func(context.Context, time.Duration) { holdKeys(t, dir) }
			} else {
				holdKeys(t, dir)
			}
			code, err := run(context.Background(), o)
			if code != ExitError || err == nil {
				t.Fatalf("code %d, %v", code, err)
			}
			if text := err.Error(); !strings.Contains(text, "in use") || strings.Contains(text, "..") || strings.Contains(text, "yourself") ||
				late != strings.Contains(text, "remove the server in Winterflow") {
				t.Errorf("err = %q", text)
			}
			if starts := atomic.LoadInt32(&s.starts); (starts == 1) != late {
				t.Errorf("%d codes", starts)
			}
			if got := left(); len(got) != len(localUI) {
				t.Errorf("left: %v", got)
			}
		})
	}
}

// addSecret stores a secret that only the key opens.
func addSecret(t *testing.T, dir string, key *ecdsa.PublicKey) {
	t.Helper()
	storedSecrets["a storage"](t, dir, cryptotest.Encrypt(t, key, "secret"))
}

// A new owner gets nothing of what the server recorded for the earlier one, in
// whatever file. The neighbours and the apps stay.
func TestNewOwnerLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	enrolled(t, dir)
	left := connectedBefore(t, dir)
	for name, content := range map[string]string{"winterflow.sqlite": "SQLite format 3\x00", "winterflow.sqlite.mine": "", "settings.json": "{}", "apps-data/a1/compose.yml": ""} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := &script{t: t, statuses: []string{"pending", "claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	o := opts(srv.URL, dir, &bytes.Buffer{})
	o.reenroll, o.newOwner, o.database = true, true, filepath.Join(dir, "winterflow.sqlite")
	o.sleep = func(context.Context, time.Duration) {
		gone := missingOf(dir, history)
		// Looking whether a program has a database open writes its -wal back.
		gone = slices.DeleteFunc(gone, func(name string) bool { return strings.HasSuffix(name, "-wal") })
		if len(gone) != 0 {
			t.Errorf("removed before the code was entered: %v", gone)
		}
	}
	if code, err := run(context.Background(), o); code != ExitOK {
		t.Fatal(err)
	}
	if got := left(); len(got) != 0 {
		t.Errorf("left: %v", got)
	}
	if gone := missingOf(dir, history); len(gone) != len(history) {
		t.Errorf("only these went: %v", gone)
	}
	if gone := missingOf(dir, []string{"winterflow.sqlite.mine", "settings.json", "apps-data/a1/compose.yml", "agent.key"}); len(gone) != 0 {
		t.Errorf("went too: %v", gone)
	}
}

// The path may be anywhere, but has to be a database's. That is found out
// before a code is asked for.
func TestNewOwnerChecksTheDatabase(t *testing.T) {
	for name, tt := range map[string]struct {
		database func(t *testing.T, dir string) string
		ok       bool
	}{
		"not known":       {func(*testing.T, string) string { return "" }, false},
		"a relative path": {func(*testing.T, string) string { return "winterflow.sqlite" }, false},
		"another file":    {func(_ *testing.T, dir string) string { return filepath.Join(dir, "agent.key") }, false},
		"a folder":        {func(_ *testing.T, dir string) string { return dir }, false},
		"a link to nothing": {func(t *testing.T, dir string) string {
			if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(dir, "link")
		}, false},
		"missing": {func(_ *testing.T, dir string) string { return filepath.Join(dir, "gone.sqlite") }, true},
		"empty": {func(t *testing.T, dir string) string {
			if err := os.WriteFile(filepath.Join(dir, "empty"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(dir, "empty")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			enrolled(t, dir)
			s := &script{t: t, statuses: []string{"claimed"}}
			srv := httptest.NewServer(s.handler())
			defer srv.Close()
			o := opts(srv.URL, dir, &bytes.Buffer{})
			o.reenroll, o.newOwner, o.database = true, true, tt.database(t, dir)
			code, err := run(context.Background(), o)
			if asked := atomic.LoadInt32(&s.starts) == 1; (code == ExitOK) != tt.ok || asked != tt.ok {
				t.Errorf("code %d, asked for a code: %v, %v", code, asked, err)
			}
		})
	}
}

// An older release that still runs takes no lock, and would go on writing to the
// files that were removed.
func TestNewOwnerNoticesAnOpenDatabase(t *testing.T) {
	for _, name := range []string{"winterflow.sqlite", "console.sqlite"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			enrolled(t, dir)
			open, err := sqlite.Open(t.Context(), sqlite.Scheme+filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			defer open.Close()
			if _, err := open.Exec(`CREATE TABLE t (x)`); err != nil {
				t.Fatal(err)
			}
			s := &script{t: t, statuses: []string{"claimed"}}
			srv := httptest.NewServer(s.handler())
			defer srv.Close()
			o := opts(srv.URL, dir, &bytes.Buffer{})
			o.reenroll, o.newOwner, o.database = true, true, filepath.Join(dir, "winterflow.sqlite")
			code, err := run(context.Background(), o)
			if code != ExitError || err == nil || !strings.Contains(err.Error(), filepath.Join(dir, name)+" open") || atomic.LoadInt32(&s.starts) != 0 {
				t.Errorf("code %d, %v, asked %d times for a code", code, err, atomic.LoadInt32(&s.starts))
			}
			if _, err := open.Exec(`INSERT INTO t VALUES (1)`); err != nil {
				t.Errorf("the one that has it open: %v", err)
			}
		})
	}
}

// What is checked at the last moment can still refuse, and nothing is changed.
func TestBeforeRefuses(t *testing.T) {
	dir := t.TempDir()
	left := connectedBefore(t, dir)
	s := &script{t: t, statuses: []string{"claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	o := opts(srv.URL, dir, &bytes.Buffer{})
	o.before = func() error { return errors.New("Somebody registered.") }
	code, err := run(context.Background(), o)
	if code != ExitError || err == nil || !strings.HasPrefix(err.Error(), "Somebody registered. This server was not connected.") {
		t.Errorf("code %d, %v", code, err)
	}
	if got := left(); len(got) != len(localUI) || len(missingOf(dir, history)) != 0 || len(missingOf(dir, []string{"hub.json", "ca.crt", "agent.crt"})) != 3 {
		t.Errorf("something was changed: %v", contents(t, dir))
	}
}

func TestParseNewOwner(t *testing.T) {
	folders := []string{"--cert-dir", "/c", "--data-dir", "/d", "--env-out", "/e"}
	for name, tt := range map[string]struct {
		args         []string
		fromSettings bool
		want         string
	}{
		"without --reenroll":             {append(folders, "--new-owner", "--database", "/d/wf.sqlite"), false, "--reenroll"},
		"without --database":             {append(folders, "--new-owner", "--reenroll"), false, "--database"},
		"all":                            {append(folders, "--new-owner", "--reenroll", "--database", "/d/wf.sqlite"), false, ""},
		"settings, without --reenroll":   {[]string{"--new-owner"}, true, "--reenroll"},
		"settings":                       {[]string{"--new-owner", "--reenroll"}, true, ""},
		"settings don't take a database": {[]string{"--new-owner", "--reenroll", "--database", "/x"}, true, "not defined"},
	} {
		var stderr bytes.Buffer
		c, err := Parse(tt.args, tt.fromSettings, &stderr)
		if (err == nil) != (tt.want == "") || !strings.Contains(stderr.String(), tt.want) || err == nil && !(c.NewOwner && c.Reenroll) {
			t.Errorf("%s: %v, %s", name, err, &stderr)
		}
	}
}
