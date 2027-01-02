package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/migrate"
	"winterflow/internal/infra/db/sqlite"
)

// withCopies is a database whose rows are "now", with copies "new" and "old".
func withCopies(t testing.TB, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "winterflow.sqlite")
	populated(t, path, "now")
	populated(t, path+".copy-1", "new")
	populated(t, path+".copy-2", "old")
	return path
}

func truncate(t testing.TB, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	ok(t, err)
	ok(t, os.Truncate(path, fi.Size()/2))
}

func TestDamagedIsRestoredFromNewestSoundCopy(t *testing.T) {
	empty := func(t testing.TB, p string) { ok(t, os.Truncate(p, 0)) }
	for name, c := range map[string]struct {
		spoil func(t testing.TB, path string)
		want  string
	}{
		"no length":      {empty, "new"},
		"truncated":      {truncate, "new"},
		"flipped page":   {flipPage, "new"},
		"not a database": {func(t testing.TB, p string) { ok(t, os.WriteFile(p, []byte(strings.Repeat("no", 4096)), 0o600)) }, "new"},
		"without tables": {func(t testing.TB, p string) {
			ok(t, os.Remove(p))
			c, err := sqlite.Open(context.Background(), sqlite.Scheme+p)
			ok(t, err)
			ok(t, c.Close())
		}, "new"},
		"missing":              {func(t testing.TB, p string) { ok(t, os.Remove(p)) }, "new"},
		"newest copy damaged":  {func(t testing.TB, p string) { truncate(t, p); flipPage(t, p+".copy-1") }, "old"},
		"newest copy is empty": {func(t testing.TB, p string) { truncate(t, p); empty(t, p+".copy-1") }, "old"},
	} {
		t.Run(name, func(t *testing.T) {
			path := withCopies(t, t.TempDir())
			c.spoil(t, path)
			openedWith(t, path, connected(""), c.want)
			wantBroken := 1
			if name == "missing" {
				wantBroken = 0
			}
			if m := matching(t, path+".broken-*"); len(m) != wantBroken {
				t.Errorf("set aside: %v", m)
			}
			noFile(t, path+".restore")
			// Once per process: a disk that spoils every file doesn't end in a loop.
			truncate(t, path)
			if _, err := Open(context.Background(), path, connected("")); !sqlite.Corrupt(err) {
				t.Errorf("second damage: %v", err)
			}
		})
	}
}

func TestWithoutGoodCopyItStartsEmpty(t *testing.T) {
	path := withCopies(t, t.TempDir())
	for _, p := range []string{path, path + ".copy-1", path + ".copy-2"} {
		truncate(t, p)
	}
	need := connected("")
	need.NeedAccount = true
	if _, err := Open(context.Background(), path, need); !sqlite.Corrupt(err) {
		t.Fatalf("where an account is needed: %v", err)
	}
	conn := mustOpen(t, path, connected(""))
	if n := query(t, conn.SQL, `SELECT count(*) FROM users`); n != 0 {
		t.Errorf("%d users", n)
	}
	ok(t, conn.Shutdown())
	ok(t, mustOpen(t, path, connected("")).Shutdown()) // the bad copies don't matter now
	if m := matching(t, path+".broken-*"); len(m) != 1 {
		t.Errorf("set aside: %v", m)
	}
}

func TestRestoreEveryCrashPoint(t *testing.T) {
	dir := t.TempDir()
	path := withCopies(t, dir)
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "now") })
	flipPage(t, path+".copy-2") // never the one that is taken
	ok(t, os.Truncate(path, 5000))
	ok(t, os.Truncate(path+"-wal", 100)) // or it would make up for it
	names, states := crashPoints(t, dir, func() { openedWith(t, path, connected(""), "new") })
	for i, files := range states {
		t.Run(fmt.Sprintf("%d %s", i, names[i]), func(t *testing.T) {
			dir := t.TempDir()
			plant(t, dir, files)
			path := filepath.Join(dir, "winterflow.sqlite")
			openedWith(t, path, connected(""), "new")
			if m := matching(t, path+".broken-*[0-9]"); len(m) != 1 {
				t.Errorf("set aside: %v", m)
			}
			noFile(t, path+".restore")
			if m := matching(t, filepath.Join(dir, ".*")); len(m) > 0 {
				t.Errorf("left: %v", m)
			}
		})
	}
}

func TestRestoredCopyHasNoTokens(t *testing.T) {
	path := withCopies(t, t.TempDir())
	cleaned := false
	info, err := Restore(context.Background(), path, nil, func(c *sql.DB) error {
		cleaned = true
		_, err := c.Exec(`DELETE FROM user_connected_accounts`)
		return err
	})
	ok(t, err)
	if !cleaned || info.Path != path+".copy-1" {
		t.Errorf("cleaned %v, from %s", cleaned, info.Path)
	}
	conn := mustOpen(t, path, Options{Log: dbtest.Log})
	for _, table := range []string{"access_tokens", "user_connected_accounts"} {
		if n := query(t, conn.SQL, `SELECT count(*) FROM `+table); n != 0 {
			t.Errorf("%d rows in %s", n, table)
		}
	}
	if samples(t, conn.SQL, "new") != dataRows {
		t.Error("the history is not the copy's")
	}
	c, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+path+".copy-1")
	ok(t, err)
	defer done()
	if query(t, c, `SELECT count(*) FROM access_tokens`) != 1 {
		t.Error("the copy itself was changed")
	}
}

// Before migration 21 the tokens were in another table, which it moves over.
func TestRestoredOldCopyHasNoTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	c, err := sqlite.Open(context.Background(), sqlite.Scheme+path+".copy-1")
	ok(t, err)
	ok(t, migrate.MigrateTo(context.Background(), c, backend.SQLite, 20))
	exec(t, c, `INSERT INTO users (user_id, name) VALUES ('u', 'u')`)
	exec(t, c, `INSERT INTO user_tokens (token_id, user_id, name, token_prefix, token_hash, token_type) VALUES ('p', 'u', 'n', 'x', 'h', 'pat')`)
	ok(t, c.Close())
	_, err = Restore(context.Background(), path, nil, nil)
	ok(t, err)
	if n := query(t, mustOpen(t, path, Options{Log: dbtest.Log}).SQL, `SELECT count(*) FROM access_tokens`); n != 0 {
		t.Errorf("%d tokens", n)
	}
}

func TestRestoreAsksAboutEachCopy(t *testing.T) {
	path := withCopies(t, t.TempDir())
	before := tree(t, filepath.Dir(path))
	no := errors.New("this copy has no account")
	if _, err := Restore(context.Background(), path, func(*sql.DB) error { return no }, nil); !errors.Is(err, ErrNoCopy) || !errors.Is(err, no) {
		t.Fatalf("error %v", err)
	}
	if _, err := Restore(context.Background(), path, nil, func(*sql.DB) error { return no }); !errors.Is(err, no) {
		t.Fatalf("error %v", err)
	}
	sameTree(t, before, tree(t, filepath.Dir(path)))
	info, err := Restore(context.Background(), path, func(c *sql.DB) error {
		if samples(t, c, "old") == 0 {
			return no
		}
		return nil
	}, nil)
	ok(t, err)
	if info.Path != path+".copy-2" {
		t.Errorf("took %s", info.Path)
	}
}

func TestStaleWALNeverJoinsTheRestoredFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "winterflow.sqlite")
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "stale") })
	ok(t, os.Remove(path))
	populated(t, path+".restore", "good")
	openedWith(t, path, Options{Log: dbtest.Log}, "good")

	// The same beside a file that is adopted.
	path, from := places(t.TempDir())
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "stale") })
	ok(t, os.Remove(path))
	populated(t, from, "good")
	openedWith(t, path, connected(from), "good")
}

func TestBusyOrFullIsNotDamage(t *testing.T) {
	refused := func(t *testing.T, path string) {
		t.Helper()
		before := tree(t, filepath.Dir(path))
		_, err := Open(context.Background(), path, connected(""))
		if err == nil || damaged(err) {
			t.Fatalf("error %v", err)
		}
		t.Log(err)
		after := tree(t, filepath.Dir(path))
		delete(before, filepath.Base(path)+"-shm")
		delete(after, filepath.Base(path)+"-shm")
		sameTree(t, before, after)
	}
	t.Run("busy", func(t *testing.T) {
		path := withCopies(t, t.TempDir())
		other, err := sqlite.Open(context.Background(), sqlite.Scheme+path, sqlite.Hardy)
		ok(t, err)
		defer other.Close()
		exec(t, other, `UPDATE metric_samples SET data = 'busy'`)
		refused(t, path)
	})
	t.Run("permission", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root may read everything")
		}
		dir := t.TempDir()
		path := withCopies(t, dir)
		ok(t, os.Chmod(dir, 0o500))
		defer os.Chmod(dir, 0o700)
		ok(t, os.Chmod(path, 0o400))
		refused(t, path)
	})
	t.Run("full", func(t *testing.T) {
		c, err := sqlite.Open(context.Background(), sqlite.Scheme+filepath.Join(t.TempDir(), "x"), sqlite.Hardy)
		ok(t, err)
		defer c.Close()
		exec(t, c, `CREATE TABLE t (x)`)
		exec(t, c, `PRAGMA max_page_count = 2`)
		if _, err := c.Exec(`INSERT INTO t VALUES (zeroblob(100000))`); err == nil || damaged(err) {
			t.Errorf("error %v", err)
		}
	})
}

func TestStandaloneIsNotRestored(t *testing.T) {
	for name, spoil := range map[string]func(testing.TB, string){
		"truncated": truncate,
		"no length": func(t testing.TB, p string) { ok(t, os.Truncate(p, 0)) },
	} {
		t.Run(name, func(t *testing.T) {
			path := withCopies(t, t.TempDir())
			spoil(t, path)
			before := tree(t, filepath.Dir(path))
			_, err := Open(context.Background(), path, Options{Log: dbtest.Log})
			if !sqlite.Corrupt(err) {
				t.Fatalf("error %v", err)
			}
			sameTree(t, before, tree(t, filepath.Dir(path)))
		})
	}
	t.Run("missing", func(t *testing.T) { // never an empty one that anybody could claim
		path := withCopies(t, t.TempDir())
		ok(t, os.Remove(path))
		_, err := Open(context.Background(), path, Options{Log: dbtest.Log})
		if !errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), path+".copy-1") {
			t.Fatalf("error %v", err)
		}
		noFile(t, path)
	})
}

func TestNeedAccount(t *testing.T) {
	need := Options{Log: dbtest.Log, NeedAccount: true}
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	if _, err := Open(context.Background(), path, need); !errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), path) {
		t.Fatalf("missing: %v", err)
	}
	noFile(t, path)
	makeDB(t, path, false, nil)
	if _, err := Open(context.Background(), path, need); !errors.Is(err, ErrMissing) {
		t.Fatalf("without an account: %v", err)
	}
	ok(t, os.Truncate(path, 0))
	if _, err := Open(context.Background(), path, need); !sqlite.Corrupt(err) {
		t.Fatalf("no length: %v", err)
	}
	populated(t, path, "x")
	openedWith(t, path, need, "x")
}

// The database may be a link to a file on another disk: its copies and its
// -wal are there, and the link stays one.
func TestRestoreThroughALink(t *testing.T) {
	dir := t.TempDir()
	real := withCopies(t, filepath.Join(dir, "disk"))
	link := filepath.Join(dir, "winterflow.sqlite")
	ok(t, os.Symlink(filepath.Join("disk", "winterflow.sqlite"), link))
	truncate(t, real)
	openedWith(t, link, connected(""), "new")
	fi, err := os.Lstat(link)
	ok(t, err)
	if fi.Mode()&os.ModeSymlink == 0 || len(Copies(link)) != 2 {
		t.Error("the link was replaced")
	}
	// The disk isn't mounted: no new database beside the link.
	ok(t, os.Rename(filepath.Join(dir, "disk"), filepath.Join(dir, "away")))
	if _, err := Open(context.Background(), link, connected("")); err == nil {
		t.Error("a database was made without the disk")
	}
	noFile(t, filepath.Join(dir, "disk"))
}

func TestOnlyTwoBrokenOnesAreKept(t *testing.T) {
	path := withCopies(t, t.TempDir())
	for range 4 {
		_, err := Restore(context.Background(), path, nil, nil)
		ok(t, err)
	}
	if m := matching(t, path+".broken-*"); len(m) != 2 {
		t.Errorf("set aside: %v", m)
	}
}

func TestRemoveLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	path := withCopies(t, dir)
	for _, s := range []string{"-wal", "-shm", ".restore", ".before-connect", ".before-connect-wal", ".broken", ".broken-17", ".broken-17-wal", ".adopted", ".adopted-wal", ".rehearsal"} {
		ok(t, os.WriteFile(path+s, []byte("x"), 0o600))
	}
	ok(t, os.WriteFile(filepath.Join(dir, ".winterflow.sqlite-1.tmp"), nil, 0o600))
	other := path + "3"
	ok(t, os.WriteFile(other, nil, 0o600))
	ok(t, Remove(path))
	if files := tree(t, dir); len(files) != 1 || !there(other) {
		t.Errorf("left: %v", matching(t, filepath.Join(dir, "*")))
	}
	ok(t, Remove(path))
	ok(t, Remove(filepath.Join(dir, "gone", "x.sqlite")))
}

// Restore by command, over a database whose rows are only in its -wal: what is
// set aside keeps them wherever the process ended, and the next start of a
// standalone finishes what was decided.
func TestDecidedRestoreIsFinished(t *testing.T) {
	dir := t.TempDir()
	path := withCopies(t, dir)
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "now") })
	names, states := crashPoints(t, dir, func() {
		_, err := Restore(context.Background(), path, nil, nil)
		ok(t, err)
	})
	decided := false
	for i, files := range states {
		decided = decided || names[i] == "prepared"
		t.Run(fmt.Sprintf("%d %s", i, names[i]), func(t *testing.T) {
			dir := t.TempDir()
			plant(t, dir, files)
			path := filepath.Join(dir, "winterflow.sqlite")
			if !decided {
				openedWith(t, path, Options{Log: dbtest.Log}, "now")
				return
			}
			openedWith(t, path, Options{Log: dbtest.Log}, "new")
			m := matching(t, path+".broken-*[0-9]")
			if len(m) != 1 || reads(t, m[0], "now") != dataRows {
				t.Errorf("set aside: %v, not whole", m)
			}
		})
	}
}
