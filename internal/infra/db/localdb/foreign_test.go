package localdb

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/sqlite"
)

// A standalone's database is known by its accounts, whether it is open or not,
// and looking changes nothing.
func TestForeign(t *testing.T) {
	own := func(provider string) func(*sql.DB) { return func(c *sql.DB) { seed(t, c, provider, "x") } }
	for name, tt := range map[string]struct {
		make func(path string)
		want bool
	}{
		"none":                     {func(string) {}, false},
		"empty":                    {func(p string) { ok(t, os.WriteFile(p, nil, 0o600)) }, false},
		"without accounts":         {func(p string) { makeDB(t, p, false, nil) }, false},
		"this server's":            {func(p string) { populated(t, p, "x") }, false},
		"somebody's":               {func(p string) { makeDB(t, p, false, own("local")) }, true},
		"somebody's, in the -wal":  {func(p string) { makeDB(t, p, true, own("local")) }, true},
		"somebody's, damaged":      {func(p string) { makeDB(t, p, false, own("local")); flipPage(t, p) }, true},
		"somebody's copy":          {func(p string) { makeDB(t, p+".copy-1", false, own("local")) }, true},
		"somebody's copy, garbage": {func(p string) { makeDB(t, p+".copy-1", false, own("local")); garbage(t, p) }, true},
		"own copy, garbage":        {func(p string) { populated(t, p+".copy-2", "x"); garbage(t, p) }, false},
		"garbage":                  {func(p string) { garbage(t, p) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "winterflow.sqlite")
			tt.make(path)
			before := tree(t, dir)
			for range 2 {
				if got, err := Foreign(context.Background(), path); err != nil || got != tt.want {
					t.Errorf("Foreign = %v, %v; want %v", got, err, tt.want)
				}
			}
			sameTree(t, before, tree(t, dir))
			if left := matching(t, filepath.Join(dir, ".*")); len(left) != 0 {
				t.Errorf("left: %v", left)
			}
		})
	}
}

// What was found is kept for as long as the file is the same one.
func TestForeignIsReadOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	makeDB(t, path, false, func(c *sql.DB) { seed(t, c, "local", "x") })
	is := func(want bool) {
		t.Helper()
		if got, err := Foreign(context.Background(), path); err != nil || got != want {
			t.Errorf("Foreign = %v, %v; want %v", got, err, want)
		}
	}
	is(true)
	garbage(t, path) // the same file, so it isn't read
	is(true)
	ok(t, os.Remove(path))
	is(false)
}

func garbage(t testing.TB, path string) {
	t.Helper()
	ok(t, os.WriteFile(path, []byte(strings.Repeat("no", 4096)), 0o600))
}

// A damaged database goes on where the caller asks for it, no copy could take its
// place and the accounts can be read.
func TestDamagedGoesOn(t *testing.T) {
	for name, tt := range map[string]struct {
		make func(t *testing.T, path string)
		want bool
	}{
		"no copy":      {func(t *testing.T, p string) { populated(t, p, "x"); flipPage(t, p) }, true},
		"old, no copy": {func(t *testing.T, p string) { oldSchema(t, p, "x"); flipPage(t, p) }, true},
		"only spoilt copies": {func(t *testing.T, p string) {
			withCopies(t, filepath.Dir(p))
			for _, f := range []string{p, p + ".copy-1", p + ".copy-2"} {
				flipPage(t, f)
			}
		}, true},
		"a sound copy": {func(t *testing.T, p string) {
			withCopies(t, filepath.Dir(p))
			flipPage(t, p)
			truncate(t, p+".copy-1")
		}, false},
		"no account":     {func(t *testing.T, p string) { makeDB(t, p, false, nil); flipPage(t, p) }, false},
		"passwords":      {func(t *testing.T, p string) { populated(t, p, "x"); flipTable(t, p, "user_credentials") }, false},
		"sessions":       {func(t *testing.T, p string) { populated(t, p, "x"); flipTable(t, p, "access_tokens") }, false},
		"not a database": {func(t *testing.T, p string) { garbage(t, p) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "winterflow.sqlite")
			tt.make(t, path)
			copied := tree(t, filepath.Dir(path))
			delete(copied, "winterflow.sqlite")
			var damage error
			conn, err := Open(context.Background(), path, Options{Log: dbtest.Log, Damaged: func(err error) { damage = err }})
			if !tt.want {
				if !sqlite.Corrupt(err) || damage != nil {
					t.Errorf("error %v, told %v; want that it is damaged", err, damage)
				}
				return
			}
			ok(t, err)
			if !sqlite.Corrupt(damage) {
				t.Errorf("told %v", damage)
			}
			if n := query(t, conn.SQL, `SELECT count(*) FROM schema_migrations`); n <= 31 {
				t.Errorf("%d migrations: the pending ones were not applied", n)
			}
			ok(t, conn.Shutdown())
			now := tree(t, filepath.Dir(path))
			delete(now, "winterflow.sqlite")
			sameTree(t, copied, now) // no copy is made or replaced
		})
	}
}

// An update does without its copy when that takes too long.
func TestCopyBeforeAnUpdateIsBounded(t *testing.T) {
	defer func(was time.Duration) { copyBound = was }(copyBound)
	copyBound = time.Nanosecond
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	oldSchema(t, path, "x")
	openedWith(t, path, Options{Log: dbtest.Log}, "x")
	noFile(t, path+".copy-1")
}

func TestRoom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	populated(t, path, "x")
	ok(t, Room(path))
	defer func(was func(string) (uint64, error)) { freeBytes = was }(freeBytes)
	freeBytes = func(string) (uint64, error) { return 1 << 10, nil }
	if err := Room(path); err == nil || !strings.Contains(err.Error(), "not enough free space") {
		t.Errorf("error %v", err)
	}
}

// A program that took no lock of ours is noticed.
func TestInUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	is := func(when string, want bool) {
		t.Helper()
		if got, err := InUse(context.Background(), path); err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", when, got, err, want)
		}
	}
	is("missing", false)
	noFile(t, path)
	populated(t, path, "x")
	is("closed", false)
	old, err := sqlite.Open(context.Background(), sqlite.Scheme+path) // as older releases
	ok(t, err)
	query(t, old, `SELECT count(*) FROM users`)
	is("open", true)
	ok(t, old.Close())
	garbage(t, path)
	is("garbage", false)
}

// A copy is only made when the file alone doesn't say whose it is. One that
// fails keeps nobody from a file that is known to be this server's, and never
// makes a standalone's this server's.
func TestForeignWhenTheCopyFails(t *testing.T) {
	// The rows of then are only in the -wal.
	left := func(t *testing.T, first, then string) string {
		path := filepath.Join(t.TempDir(), "winterflow.sqlite")
		makeDB(t, path, false, func(c *sql.DB) {
			if first != "" {
				seed(t, c, first, "x")
			}
		})
		alone, err := os.ReadFile(path)
		ok(t, err)
		c, err := sqlite.Open(context.Background(), sqlite.Scheme+path)
		ok(t, err)
		exec(t, c, `PRAGMA wal_autocheckpoint = 0`)
		if then != "" {
			seed(t, c, then, "y")
		} else {
			addSample(t, c, dataRows, "y")
		}
		wal, err := os.ReadFile(path + "-wal")
		ok(t, err)
		ok(t, c.Close()) // which writes it back, so it is undone
		ok(t, os.WriteFile(path, alone, 0o600))
		ok(t, os.WriteFile(path+"-wal", wal, 0o600))
		return path
	}
	was := freeBytes
	defer func() { freeBytes = was }()
	for fault, fail := range map[string]func(cancel func()) (uint64, error){
		"full disk": func(func()) (uint64, error) { return 1 << 10, nil },
		"too slow":  func(cancel func()) (uint64, error) { cancel(); return 1 << 40, nil },
	} {
		for name, tt := range map[string]struct {
			first, then   string
			foreign, errs bool
		}{
			"this server's":                 {recoveryProvider, "", false, false},
			"somebody's":                    {"local", "", true, false},
			"somebody's, only in the -wal":  {"", "local", false, true},
			"this server's, only in it too": {"", recoveryProvider, false, true}, // nothing tells it from the one above
		} {
			t.Run(fault+"/"+name, func(t *testing.T) {
				path := left(t, tt.first, tt.then)
				before := tree(t, filepath.Dir(path))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				freeBytes = func(string) (uint64, error) { return fail(cancel) }
				got, err := Foreign(ctx, path)
				if got != tt.foreign || (err != nil) != tt.errs {
					t.Errorf("Foreign = %v, %v; want %v, an error: %v", got, err, tt.foreign, tt.errs)
				}
				sameTree(t, before, tree(t, filepath.Dir(path)))
				if name == "this server's" {
					ok(t, mustOpen(t, path, connected("")).Shutdown())
				}
			})
		}
	}
}

// A start that is tried again doesn't read a big sound copy each time.
func TestDamagedReadsTheCopiesOnce(t *testing.T) {
	path := withCopies(t, t.TempDir())
	flipPage(t, path)
	old, n := checkCopy, 0
	defer func() { checkCopy = old }()
	checkCopy = func(ctx context.Context, c *sql.DB) error { n++; return old(ctx, c) }
	for range 3 {
		if _, err := Open(context.Background(), path, Options{Log: dbtest.Log, Damaged: func(error) {}}); !sqlite.Corrupt(err) {
			t.Fatalf("error %v", err)
		}
	}
	if n != 1 {
		t.Errorf("read %d times", n)
	}
}
