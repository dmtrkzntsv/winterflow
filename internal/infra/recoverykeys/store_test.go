package recoverykeys

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func hashOf(n int) string { return fmt.Sprintf("%064x", n+1) }

func add(t *testing.T, s *Store, n int) {
	t.Helper()
	if err := s.Create(Key{ID: fmt.Sprintf("k%d", n), Label: "laptop", Hash: hashOf(n), MadeBy: "cli"}); err != nil {
		t.Fatalf("create %d: %v", n, err)
	}
}

func list(t *testing.T, s *Store) []Key {
	t.Helper()
	keys, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// open signs in with key n and answers what the session got and the keys left.
func open(s *Store, n int) (Key, int, error) {
	var got Key
	left, err := s.Use(context.Background(), hashOf(n), func(k Key) error { got = k; return nil })
	return got, left, err
}

func exists(t *testing.T, s *Store, gen string) bool {
	t.Helper()
	ok, err := s.Exists(gen)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func noSessions() (map[string]bool, error) { return nil, nil }

func TestNoFileIsNoKeys(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s := New(dir, Of("srv-1"))
	if keys := list(t, s); len(keys) != 0 {
		t.Fatalf("keys: %d", len(keys))
	}
	if exists(t, s, "x") {
		t.Error("a key exists")
	}
	if _, _, err := open(s, 0); !errors.Is(err, ErrNoKey) {
		t.Errorf("use: %v", err)
	}
	if err := s.Delete("k0"); !errors.Is(err, ErrNoID) {
		t.Errorf("delete: %v", err)
	}
	if err := errors.Join(s.Clear(), s.Forget(noSessions)); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("reading made the folder: %v", err)
	}
	add(t, s, 0)
	if len(list(t, s)) != 1 {
		t.Error("the key is not listed")
	}
}

func TestCreate(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	used := time.Now()
	in := Key{ID: "a", Label: "phone", Hash: hashOf(0), MadeBy: "someone", Gen: "chosen", UsedAt: &used, HeldAt: &used}
	if err := s.Create(in); err != nil {
		t.Fatal(err)
	}
	k := list(t, s)[0]
	if k.ID != "a" || k.Label != "phone" || k.Hash != hashOf(0) || k.MadeBy != "someone" {
		t.Errorf("stored %+v", k)
	}
	if k.Gen == "" || k.Gen == "chosen" || k.UsedAt != nil || k.HeldAt != nil || k.CreatedAt.IsZero() {
		t.Errorf("the caller chose what the store makes: %+v", k)
	}
	if err := s.Create(Key{ID: "a", Hash: hashOf(1)}); !errors.Is(err, ErrIDTaken) {
		t.Errorf("same id: %v", err)
	}
	// Sent again, since its answer was lost.
	if err := s.Create(in); err != nil {
		t.Errorf("the same key again: %v", err)
	}
	if again := list(t, s); len(again) != 1 || again[0].Gen != k.Gen {
		t.Errorf("the same key again made %+v", again)
	}
	if err := s.Create(Key{ID: "b", Hash: hashOf(0)}); !errors.Is(err, ErrExists) {
		t.Errorf("same key: %v", err)
	}
	for _, bad := range []Key{{Hash: hashOf(1)}, {ID: "b"}, {ID: "b", Hash: "short"}, {ID: "b", Hash: strings.Repeat("Z", 64)}} {
		if err := s.Create(bad); err == nil {
			t.Errorf("created id %q with a hash of %d characters", bad.ID, len(bad.Hash))
		}
	}
	if len(list(t, s)) != 1 {
		t.Error("a refused create wrote")
	}
}

// A key made in the local UI is its maker's, who signed in with an earlier one:
// otherwise it would outlive their account.
func TestCreateSignedInTakesTheMaker(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	create := func(id string, n int, gen string) error {
		return s.CreateSignedIn(Key{ID: id, Hash: hashOf(n), MadeBy: "local", MadeByID: "u-local"}, gen)
	}
	sign := func(n int) Key {
		t.Helper()
		k, _, err := open(s, n)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	if err := s.Create(Key{ID: "first", Hash: hashOf(0), MadeBy: "a@example.test", MadeByID: "u-a"}); err != nil {
		t.Fatal(err)
	}
	first := sign(0)
	if err := create("second", 1, first.Gen); err != nil {
		t.Fatal(err)
	}
	second := sign(1)
	if err := create("third", 2, second.Gen); err != nil {
		t.Fatal(err)
	}
	for _, k := range list(t, s) {
		if k.MadeBy != "a@example.test" || k.MadeByID != "u-a" {
			t.Errorf("%s was made by %q, %q", k.ID, k.MadeBy, k.MadeByID)
		}
	}

	add(t, s, 3)
	if err := create("from-cli", 4, sign(3).Gen); err != nil {
		t.Fatal(err)
	}
	if keys := list(t, s); keys[len(keys)-1].MadeBy != "cli" || keys[len(keys)-1].MadeByID != "" {
		t.Errorf("from a key made on the server: %+v", keys[len(keys)-1])
	}

	// Nobody's: the key was deleted, was never there, or is another server's.
	if err := s.Delete("second"); err != nil {
		t.Fatal(err)
	}
	n := len(list(t, s))
	for name, gen := range map[string]string{"deleted": second.Gen, "unknown": "x", "none": ""} {
		if err := create("late", 5, gen); !errors.Is(err, ErrSignedOut) {
			t.Errorf("%s: %v", name, err)
		}
	}
	other := New(filepath.Dir(s.path), Of("srv-2"))
	if err := other.CreateSignedIn(Key{ID: "late", Hash: hashOf(5), MadeBy: "local"}, first.Gen); !errors.Is(err, ErrSignedOut) {
		t.Errorf("another server's: %v", err)
	}
	if got := len(list(t, s)); got != n {
		t.Errorf("a refused create wrote: %d keys, want %d", got, n)
	}
	// Sent again, since its answer was lost: it was made while the key was there.
	if err := create("third", 2, second.Gen); err != nil {
		t.Errorf("the same key again: %v", err)
	}
}

func TestKeyOpensOnce(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	add(t, s, 1)
	k, left, err := open(s, 0)
	if err != nil || left != 1 || k.ID != "k0" || k.Gen == "" || k.UsedAt == nil {
		t.Fatalf("use: %+v, %d, %v", k, left, err)
	}
	if !exists(t, s, k.Gen) {
		t.Error("the session's key is gone")
	}
	if _, _, err := open(s, 0); !errors.Is(err, ErrNoKey) {
		t.Errorf("again: %v", err)
	}
	if _, _, err := open(s, 7); !errors.Is(err, ErrNoKey) {
		t.Errorf("unknown key: %v", err)
	}
	if keys := list(t, s); len(keys) != 2 || keys[0].UsedAt == nil || keys[1].UsedAt != nil {
		t.Errorf("listed: %+v", keys)
	}
}

func TestTwoSignInsOneKey(t *testing.T) {
	dir := t.TempDir()
	add(t, New(dir, Of("srv-1")), 0)
	add(t, New(dir, Of("srv-1")), 1)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = open(New(dir, Of("srv-1")), 0)
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrNoKey):
			t.Error(err)
		}
	}
	if won != 1 {
		t.Errorf("%d sign-ins with one key", won)
	}
}

func TestLastKeyStaysUsableUntilAnotherExists(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	first, left, err := open(s, 0)
	if err != nil || left != 1 {
		t.Fatalf("use: %d, %v", left, err)
	}
	second, left, err := open(s, 0)
	if err != nil || left != 1 || second.Gen != first.Gen {
		t.Fatalf("again: %d, %v", left, err)
	}
	if k := list(t, s)[0]; k.UsedAt != nil || k.HeldAt == nil {
		t.Fatalf("the last key counts as used: %+v", k)
	}
	// Forgetting never takes the key that still opens the server.
	s.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	if err := s.Forget(noSessions); err != nil || len(list(t, s)) != 1 {
		t.Fatalf("forgot the last key: %v", err)
	}
	add(t, s, 1)
	if k := list(t, s)[0]; k.UsedAt == nil || k.HeldAt != nil {
		t.Errorf("another key exists and the old one is not used: %+v", k)
	}
	if _, _, err := open(s, 0); !errors.Is(err, ErrNoKey) {
		t.Errorf("the old key: %v", err)
	}
	if !exists(t, s, first.Gen) {
		t.Error("the open sessions ended")
	}
	// It stays used when the new key goes again.
	if err := s.Delete("k1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := open(s, 0); !errors.Is(err, ErrNoKey) {
		t.Errorf("the old key came back: %v", err)
	}
}

func TestUsedKeysDoNotCount(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	for n := range MaxUsable {
		add(t, s, n)
	}
	if MaxUsable != 20 {
		t.Errorf("limit %d", MaxUsable)
	}
	if err := s.Create(Key{ID: "more", Hash: hashOf(100)}); !errors.Is(err, ErrTooMany) {
		t.Fatalf("21st: %v", err)
	}
	if _, left, err := open(s, 0); err != nil || left != MaxUsable-1 {
		t.Fatalf("use: %d, %v", left, err)
	}
	add(t, s, 100)
	if err := s.Create(Key{ID: "more", Hash: hashOf(101)}); !errors.Is(err, ErrTooMany) {
		t.Errorf("full again: %v", err)
	}
	if len(list(t, s)) != MaxUsable+1 {
		t.Errorf("listed %d", len(list(t, s)))
	}
}

func TestDeleteRacesUse(t *testing.T) {
	dir := t.TempDir()
	server, cli := New(dir, Of("srv-1")), New(dir, Of("srv-1"))
	add(t, server, 0)
	add(t, server, 1)
	in, deleted := make(chan string), make(chan error, 1)
	release := make(chan struct{})
	used := make(chan error, 1)
	go func() {
		_, err := server.Use(context.Background(), hashOf(0), func(k Key) error {
			in <- k.Gen
			<-release
			return nil
		})
		used <- err
	}()
	gen := <-in
	go func() { deleted <- cli.Delete("k0") }()
	select {
	case err := <-deleted:
		t.Fatalf("deleted in the middle of a sign-in: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := errors.Join(<-used, <-deleted); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if exists(t, server, gen) {
			t.Fatal("a deleted key still holds its session")
		}
	}
}

func TestRecreatedIDIsAnotherKey(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	old := list(t, s)[0].Gen
	if !exists(t, s, old) {
		t.Fatal("not there")
	}
	if err := s.Delete("k0"); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(Key{ID: "k0", Hash: hashOf(0), Gen: old}); err != nil {
		t.Fatal(err)
	}
	if exists(t, s, old) || list(t, s)[0].Gen == old {
		t.Error("the new key revived the old sessions")
	}
}

func TestFailedSessionKeepsOrWastesKey(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	add(t, s, 1)
	boom := errors.New("no session")
	fail := func(Key) error { return boom }
	// A key that is not the last is wasted: marked before the session.
	if _, err := s.Use(context.Background(), hashOf(0), fail); !errors.Is(err, boom) {
		t.Fatalf("use: %v", err)
	}
	if _, _, err := open(s, 0); !errors.Is(err, ErrNoKey) {
		t.Errorf("the wasted key: %v", err)
	}
	// The last one is kept.
	if _, err := s.Use(context.Background(), hashOf(1), fail); !errors.Is(err, boom) {
		t.Fatalf("use: %v", err)
	}
	if _, _, err := open(s, 1); err != nil {
		t.Errorf("the last key: %v", err)
	}
}

// Whoever left while the file was busy gets no session, so their key stays.
func TestAbandonedUseKeepsTheKey(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	add(t, s, 1)
	release := hold(t, s.lockPath)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		_, err := s.Use(ctx, hashOf(0), func(Key) error { return ctx.Err() })
		done <- err
	}()
	time.Sleep(50 * time.Millisecond) // it waits for the lock
	cancel()
	release()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("use = %v, want it canceled", err)
	}
	if _, _, err := open(s, 0); err != nil {
		t.Errorf("the key afterwards: %v", err)
	}
}

func TestOtherProcessSeesChange(t *testing.T) {
	dir := t.TempDir()
	server, cli := New(dir, Of("srv-1")), New(dir, Of("srv-1"))
	add(t, cli, 0)
	gen := list(t, server)[0].Gen
	if !exists(t, server, gen) {
		t.Fatal("not seen")
	}
	add(t, cli, 1)
	if !exists(t, server, list(t, cli)[1].Gen) {
		t.Error("a new key is not seen")
	}
	if err := cli.Delete("k0"); err != nil {
		t.Fatal(err)
	}
	if exists(t, server, gen) {
		t.Error("a deleted key is still seen")
	}
	if err := cli.Clear(); err != nil {
		t.Fatal(err)
	}
	if len(list(t, server)) != 0 || exists(t, server, gen) {
		t.Error("cleared keys are still seen")
	}
}

func TestUsable(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	want := func(want bool, when string) {
		t.Helper()
		if got, err := s.Usable(); err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", when, got, err, want)
		}
	}
	want(false, "no file")
	add(t, s, 0)
	want(true, "a new key")
	if _, _, err := open(s, 0); err != nil {
		t.Fatal(err)
	}
	want(true, "the last key, signed in with")
	add(t, s, 1)
	if err := s.Delete("k1"); err != nil {
		t.Fatal(err)
	}
	want(false, "only a used key")
}

// Exists runs on every signed-in request: nothing but a stat, and no lock,
// while the file is the same.
func TestExistsIsCached(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	gen := list(t, s)[0].Gen
	s.now = func() time.Time { return time.Now().Add(settled) }
	exists(t, s, gen)
	s.wait = 10 * time.Millisecond
	defer hold(t, s.lockPath)()
	if !exists(t, s, gen) {
		t.Error("not there")
	}
}

// Two files written within one tick of the clock can have the same size, time
// and inode, so a file that new is read again each time.
func TestExistsReadsANewFileAgain(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	old := list(t, s)[0].Gen
	before, err := os.Stat(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, s, old) {
		t.Fatal("not there")
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	next := strings.Repeat("0", len(old))
	err = os.WriteFile(s.path, []byte(strings.Replace(string(data), old, next, 1)), 0o600)
	if err := errors.Join(err, os.Chtimes(s.path, before.ModTime(), before.ModTime())); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(s.path)
	if err != nil || stampOf(after) != stampOf(before) {
		t.Fatalf("the stamp differs: %v", err)
	}
	if exists(t, s, old) || !exists(t, s, next) {
		t.Error("the first file was remembered")
	}
}

// A crash between making a temporary file and the rename leaves it behind,
// hashes included, also when there was no key file yet.
func TestClearRemovesWhatACrashLeft(t *testing.T) {
	for _, withFile := range []bool{true, false} {
		dir := t.TempDir()
		s := New(dir, Of("srv-1"))
		if withFile {
			add(t, s, 0)
		}
		for name, keep := range map[string]bool{".recovery-keys-123.tmp": false, ".recovery-keys-.tmp": false, "settings.json": true, ".other-1.tmp": true} {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if _, err := os.Lstat(path); (err == nil) != keep {
					t.Errorf("key file %v, %s: %v", withFile, name, err)
				}
			}()
		}
		if withFile {
			s.wait = 20 * time.Millisecond
			release := hold(t, s.lockPath)
			if err := s.Clear(); !errors.Is(err, ErrBusy) {
				t.Errorf("cleared without the lock: %v", err)
			}
			release()
		}
		if err := s.Clear(); err != nil {
			t.Error(err)
		}
	}
}

// hold takes the lock as another process would.
func hold(t *testing.T, path string) (release func()) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return func() { f.Close() }
}

func TestLockWaitIsBounded(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	s.wait = 50 * time.Millisecond
	release := hold(t, s.lockPath)
	start := time.Now()
	if _, _, err := open(s, 0); !errors.Is(err, ErrBusy) {
		t.Errorf("use: %v", err)
	}
	if _, err := s.Exists("x"); !errors.Is(err, ErrBusy) {
		t.Errorf("exists: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %s", took)
	}
	release()
	if _, _, err := open(s, 0); err != nil {
		t.Error(err)
	}
}

func TestForget(t *testing.T) {
	s := New(t.TempDir(), Of("srv-1"))
	for n := range 3 {
		add(t, s, n)
	}
	a, _, errA := open(s, 0)
	b, _, errB := open(s, 1)
	if err := errors.Join(errA, errB); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("no database")
	if err := s.Forget(func() (map[string]bool, error) { return nil, boom }); !errors.Is(err, boom) || len(list(t, s)) != 3 {
		t.Fatalf("forgot without knowing the sessions: %v", err)
	}
	// No sign-in can come between reading the sessions and forgetting.
	err := s.Forget(func() (map[string]bool, error) {
		other := New(filepath.Dir(s.path), Of("srv-1"))
		other.wait = 20 * time.Millisecond
		if _, _, err := open(other, 2); !errors.Is(err, ErrBusy) {
			t.Errorf("signed in meanwhile: %v", err)
		}
		return map[string]bool{a.Gen: true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, s, a.Gen) || exists(t, s, b.Gen) || len(list(t, s)) != 2 {
		t.Errorf("kept %d keys", len(list(t, s)))
	}
}

func TestBrokenFileIsAnError(t *testing.T) {
	const secret = "5ec7e7"
	entry := `{"id":"a","hash":"` + hashOf(0) + `","gen":"g"}`
	for name, content := range map[string]string{
		"empty":      "",
		"not json":   secret,
		"cut":        `{"keys":[` + entry,
		"no keys":    `{}`,
		"null":       `null`,
		"no id":      `{"keys":[{"hash":"` + hashOf(0) + `","gen":"g"}]}`,
		"no gen":     `{"keys":[{"id":"a","hash":"` + hashOf(0) + `"}]}`,
		"short hash": `{"keys":[{"id":"a","hash":"` + secret + `","gen":"g"}]}`,
		"bad time":   `{"keys":[{"id":"a","created_at":"` + secret + `"}]}`,
		"too big":    `{"keys":[]}` + strings.Repeat(" ", maxFile),
		"a folder":   "",
	} {
		t.Run(name, func(t *testing.T) {
			s := New(t.TempDir(), Of("srv-1"))
			add(t, s, 1)
			exists(t, s, "g") // something is cached
			if name == "a folder" {
				if err := errors.Join(os.Remove(s.path), os.Mkdir(s.path, 0o700)); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(s.path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, errList := s.List()
			_, errExists := s.Exists("g")
			_, _, errUse := open(s, 0)
			for op, err := range map[string]error{
				"list": errList, "exists": errExists, "use": errUse,
				"create": s.Create(Key{ID: "b", Hash: hashOf(2)}),
				"delete": s.Delete("a"), "forget": s.Forget(noSessions),
			} {
				if err == nil || errors.Is(err, ErrNoKey) || errors.Is(err, ErrNoID) {
					t.Errorf("%s: %v", op, err)
				} else if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), hashOf(0)) {
					t.Errorf("%s quotes the file: %v", op, err)
				}
			}
			if name != "a folder" {
				if now, err := os.ReadFile(s.path); err != nil || string(now) != content {
					t.Errorf("the file was rewritten: %v", err)
				}
				// Clearing reads nothing: it is the way out.
				if err := s.Clear(); err != nil || len(list(t, s)) != 0 {
					t.Errorf("clear: %v", err)
				}
			}
		})
	}
}

// The folder's owner can put anything where root will look.
func TestNothingPlantedIsFollowed(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	content := `{"keys":[]}`
	if err := os.WriteFile(outside, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
	untouched := func() {
		t.Helper()
		data, err := os.ReadFile(outside)
		fi, serr := os.Stat(outside)
		if err := errors.Join(err, serr); err != nil || string(data) != content || fi.Mode().Perm() != 0o640 {
			t.Errorf("the target changed: %v", err)
		}
	}
	for _, plant := range []func(path string) error{
		func(p string) error { return os.Symlink(outside, p) },
		func(p string) error { return os.Symlink(outside+".none", p) },
		func(p string) error { return syscall.Mkfifo(p, 0o600) },
	} {
		for _, name := range []string{"recovery-keys.json", "recovery-keys.lock"} {
			s := New(t.TempDir(), Of("srv-1"))
			if err := plant(filepath.Join(filepath.Dir(s.path), name)); err != nil {
				t.Fatal(err)
			}
			if err := s.Create(Key{ID: "a", Hash: hashOf(0)}); err == nil {
				t.Errorf("created through a planted %s", name)
			}
			untouched()
			if _, err := os.Lstat(outside + ".none"); err == nil {
				t.Error("made the target of a dangling link")
			}
		}
	}
	// Temporary files are made new, under names of their own.
	s := New(t.TempDir(), Of("srv-1"))
	add(t, s, 0)
	entries, err := os.ReadDir(filepath.Dir(s.path))
	if err != nil || len(entries) != 2 {
		t.Errorf("left behind: %v, %v", entries, err)
	}
}

func TestFileModeAndOwner(t *testing.T) {
	dir := t.TempDir()
	root := os.Geteuid() == 0
	if root {
		if err := os.Chown(dir, 65534, 65534); err != nil {
			t.Log(err)
			root = false // a root that may not give files away
		}
	}
	s := New(dir, Of("srv-1"))
	add(t, s, 0)
	add(t, s, 1)
	for _, path := range []string{s.path, s.lockPath} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v", filepath.Base(path), fi.Mode())
		}
	}
	t.Run("owner", func(t *testing.T) {
		if !root {
			t.Skip("needs root")
		}
		for _, path := range []string{s.path, s.lockPath} {
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if st := fi.Sys().(*syscall.Stat_t); st.Uid != 65534 || st.Gid != 65534 {
				t.Errorf("%s belongs to %d:%d", filepath.Base(path), st.Uid, st.Gid)
			}
		}
	})
}

// A key belongs to the server id it was made under. Under another one, or
// without one, it is not there; but it stays in the file, which a process from
// before the server was connected again may still use.
func TestKeysOfAnotherServerID(t *testing.T) {
	dir := t.TempDir()
	before, after := New(dir, Of("srv-1")), New(dir, Of("srv-2"))
	for n := range MaxUsable {
		add(t, before, n)
	}
	old, _, err := open(before, 0)
	if err != nil {
		t.Fatal(err)
	}
	nothing := func(when string) {
		t.Helper()
		if keys := list(t, after); len(keys) != 0 {
			t.Errorf("%s: %d keys are listed", when, len(keys))
		}
		if ok, err := after.Usable(); ok || err != nil {
			t.Errorf("%s: usable = %v, %v", when, ok, err)
		}
		if exists(t, after, old.Gen) {
			t.Errorf("%s: its sessions live on", when)
		}
		if _, _, err := open(after, 1); !errors.Is(err, ErrNoKey) {
			t.Errorf("%s: use = %v", when, err)
		}
		if err := after.Delete("k1"); !errors.Is(err, ErrNoID) {
			t.Errorf("%s: delete = %v", when, err)
		}
	}
	nothing("another id")

	// Neither their number, ids and hashes nor the last one's use concern it.
	add(t, after, 1)
	if k, left, err := open(after, 1); err != nil || left != 1 || k.HeldAt == nil || k.UsedAt != nil {
		t.Errorf("the only key of its own: %+v, %d, %v", k, left, err)
	}
	if err := after.Forget(noSessions); err != nil {
		t.Fatal(err)
	}
	if err := after.Delete("k1"); err != nil {
		t.Errorf("delete = %v", err)
	}
	if got := len(list(t, before)); got != MaxUsable || !exists(t, before, old.Gen) {
		t.Errorf("the earlier id has %d keys left, its session: %v", got, exists(t, before, old.Gen))
	}

	// A key that names no server.
	raw, err := os.ReadFile(before.path)
	if err != nil {
		t.Fatal(err)
	}
	stripped := strings.ReplaceAll(string(raw), `"server_id":"srv-1"`, `"server_id":""`)
	if stripped == string(raw) {
		t.Fatal("the file names no server")
	}
	if err := os.WriteFile(before.path, []byte(stripped), 0o600); err != nil {
		t.Fatal(err)
	}
	nothing("no id")

	// Nor does a server whose id isn't known have any, and it gets none.
	unknown := New(dir, Of(""))
	if ok, err := unknown.Usable(); ok || err != nil || exists(t, unknown, old.Gen) {
		t.Errorf("no id anywhere: usable = %v, %v", ok, err)
	}
	if _, _, err := open(unknown, 1); !errors.Is(err, ErrNoKey) {
		t.Errorf("no id anywhere: use = %v", err)
	}
	if err := unknown.Create(Key{ID: "x", Hash: hashOf(99)}); !errors.Is(err, ErrNoServer) {
		t.Errorf("create = %v", err)
	}
	if keys := list(t, unknown); len(keys) != 0 {
		t.Errorf("no id anywhere: %d keys are listed", len(keys))
	}
}
