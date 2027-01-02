package localdb

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/sqlite"
)

// at runs do when a step whose name starts with prefix is done.
func at(t testing.TB, prefix string, do func()) {
	t.Helper()
	step = func(name string) {
		if strings.HasPrefix(name, prefix) {
			do()
		}
	}
	t.Cleanup(func() { step = nil })
}

// spoilWritten damages every file that is written for a database in dir.
func spoilWritten(t testing.TB, dir string) {
	t.Helper()
	at(t, "written", func() {
		for _, p := range matching(t, filepath.Join(dir, ".*.tmp")) {
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				truncate(t, p)
			}
		}
	})
}

// What was just written may be bad, on a disk that is failing. That says
// nothing about what it was made from.
func TestBadWriteIsNotDamageOfTheSource(t *testing.T) {
	t.Run("before migrating", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "winterflow.sqlite")
		oldSchema(t, path, "x")
		populated(t, path+".copy-1", "older")
		spoilWritten(t, filepath.Dir(path))
		openedWith(t, path, connected(""), "x")
		if m := matching(t, path+".broken-*"); len(m) > 0 {
			t.Errorf("a sound database was set aside: %v", m)
		}
	})
	t.Run("restoring", func(t *testing.T) {
		path := withCopies(t, t.TempDir())
		truncate(t, path)
		before := tree(t, filepath.Dir(path))
		spoilWritten(t, filepath.Dir(path))
		_, err := Restore(context.Background(), path, nil, nil)
		if err == nil || errors.Is(err, ErrNoCopy) || sqlite.Corrupt(err) {
			t.Errorf("Restore: %v", err)
		}
		if _, err := Open(context.Background(), path, connected("")); err == nil || errors.Is(err, ErrNoCopy) {
			t.Errorf("Open: %v", err)
		}
		sameTree(t, before, tree(t, filepath.Dir(path)))
		step = nil
		openedWith(t, path, connected(""), "new")
	})
	t.Run("adopting", func(t *testing.T) {
		path, from := places(t.TempDir())
		populated(t, from, "x")
		ok(t, os.MkdirAll(filepath.Dir(path), 0o700))
		spoilWritten(t, filepath.Dir(path))
		if _, err := Open(context.Background(), path, connected(from)); err == nil || sqlite.Corrupt(err) {
			t.Errorf("error %v", err)
		}
		noFile(t, path)
		step = nil
		openedWith(t, path, connected(from), "x")
	})
}

func TestNeedAccountTakesACopyThatHasOne(t *testing.T) {
	path := withCopies(t, t.TempDir())
	makeDB(t, path+".copy-1", false, nil)
	truncate(t, path)
	o := connected("")
	o.NeedAccount = true
	openedWith(t, path, o, "old")
}

// Each start of a service whose update fails is a new process.
func TestFailingUpdateKeepsTheCopies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	oldSchema(t, path, "x")
	populated(t, path+".copy-1", "yesterday")
	// The table that the last migration makes is there already.
	c, err := sqlite.Open(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	exec(t, c, `CREATE TABLE server_index_revs (x)`)
	ok(t, c.Close())
	var first os.FileInfo
	for i := range 4 {
		if _, err := Open(context.Background(), path, Options{Log: dbtest.Log}); err == nil {
			t.Fatal("the update went through")
		}
		fi, err := os.Stat(path + ".copy-1")
		ok(t, err)
		if i == 0 {
			first = fi
		} else if !os.SameFile(first, fi) {
			t.Fatalf("start %d made another copy", i+1)
		}
	}
	if reads(t, path+".copy-1", "x") != dataRows || reads(t, path+".copy-2", "yesterday") != dataRows {
		t.Error("the copies are not this update's and the one before")
	}
	noFile(t, path+".copy-2-wal")
	// A mark of long ago says nothing: a release that doesn't know it may have run.
	long := time.Now().Add(-2 * copiedFor)
	ok(t, os.Chtimes(path+".copied", long, long))
	if _, err := Open(context.Background(), path, Options{Log: dbtest.Log}); err == nil {
		t.Fatal("the update went through")
	}
	if fi, err := os.Stat(path + ".copy-1"); err != nil || os.SameFile(first, fi) {
		t.Errorf("no new copy: %v", err)
	}
	// Once it succeeds, the next update makes its own again.
	c, err = sqlite.Open(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	exec(t, c, `DROP TABLE server_index_revs`)
	ok(t, c.Close())
	openedWith(t, path, Options{Log: dbtest.Log}, "x")
	noFile(t, path+".copied")
	c, err = sqlite.Open(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	exec(t, c, `DROP TABLE server_index_revs`)
	exec(t, c, `DELETE FROM schema_migrations WHERE version = 32`)
	exec(t, c, `UPDATE metric_samples SET data = 'z'`)
	ok(t, c.Close())
	openedWith(t, path, Options{Log: dbtest.Log}, "z")
	if reads(t, path+".copy-1", "z") != dataRows {
		t.Error("the next update made no copy")
	}
}

// A damaged copy is no reason to go without one.
func TestFailingUpdateReplacesADamagedCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	oldSchema(t, path, "x")
	c, err := sqlite.Open(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	exec(t, c, `CREATE TABLE server_index_revs (x)`)
	ok(t, c.Close())
	for range 2 {
		if _, err := Open(context.Background(), path, Options{Log: dbtest.Log}); err == nil {
			t.Fatal("the update went through")
		}
		if reads(t, path+".copy-1", "x") != dataRows {
			t.Fatal("no copy")
		}
		truncate(t, path+".copy-1")
	}
}

func TestRotatedCopyHasNoStaleWAL(t *testing.T) {
	dir := t.TempDir()
	path := withCopies(t, dir)
	makeDB(t, path+".copy-2", true, func(c *sql.DB) { seed(t, c, recoveryProvider, "stale") })
	conn := mustOpen(t, path, connected(""))
	ok(t, Copy(context.Background(), conn, path))
	if reads(t, path+".copy-1", "now") != dataRows || reads(t, path+".copy-2", "new") != dataRows {
		t.Error("the copy before did not become .copy-2")
	}
	noFile(t, path+".copy-2-wal")
}

// ioError is a real one: a folder can be opened, but not read.
func ioError(t testing.TB) error {
	t.Helper()
	c, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+t.TempDir())
	if err == nil {
		err = sqlite.Check(context.Background(), c)
		done()
	}
	if !sqlite.Unreadable(err) {
		t.Fatalf("not an I/O error: %v", err)
	}
	return err
}

func TestUnreadableCopiesAreNotNone(t *testing.T) {
	bad := ioError(t)
	path := withCopies(t, t.TempDir())
	truncate(t, path)
	before := tree(t, filepath.Dir(path))
	defer func() { checkCopy = sqlite.Check }()
	checkCopy = func(context.Context, *sql.DB) error { return bad }
	if _, err := Restore(context.Background(), path, nil, nil); err == nil || errors.Is(err, ErrNoCopy) {
		t.Errorf("Restore: %v", err)
	}
	if _, err := Open(context.Background(), path, connected("")); err == nil {
		t.Error("Open made a new database")
	}
	sameTree(t, before, tree(t, filepath.Dir(path)))
	// The older one can be read.
	calls := 0
	checkCopy = func(ctx context.Context, c *sql.DB) error {
		if calls++; calls == 1 {
			return bad
		}
		return sqlite.Check(ctx, c)
	}
	openedWith(t, path, connected(""), "old")
}

func TestModeThatCantBeChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	populated(t, path, "x")
	ok(t, os.Chmod(path, 0o644))
	defer func() { chmod = os.Chmod }()
	chmod = func(string, os.FileMode) error { return os.ErrPermission }
	openedWith(t, path, Options{Log: dbtest.Log}, "x")
}

// Something is where a copy should be, so the database is not a new one.
func TestCopiesThatCantBeLookedAt(t *testing.T) {
	for _, o := range []Options{connected(""), {Log: dbtest.Log}} {
		path := filepath.Join(t.TempDir(), "winterflow.sqlite")
		ok(t, os.Symlink("gone", path+".copy-1"))
		if _, err := Open(context.Background(), path, o); err == nil {
			t.Error("a new database was made")
		}
		noFile(t, path)
		populated(t, path, "x")
		openedWith(t, path, o, "x") // one that is there doesn't need them
	}
}

func TestNeedsRoom(t *testing.T) {
	defer func(was func(string) (uint64, error)) { freeBytes = was }(freeBytes)
	freeBytes = func(string) (uint64, error) { return 1 << 10, nil }
	t.Run("adopting", func(t *testing.T) {
		for _, inWAL := range []bool{false, true} {
			dir := t.TempDir()
			path, from := places(dir)
			makeDB(t, from, inWAL, func(c *sql.DB) { seed(t, c, recoveryProvider, "x") })
			before := tree(t, dir)
			if _, err := Open(context.Background(), path, connected(from)); !errors.Is(err, ErrNoRoom) {
				t.Errorf("error %v", err)
			}
			sameTree(t, before, tree(t, dir))
		}
	})
	t.Run("restoring", func(t *testing.T) {
		path := withCopies(t, t.TempDir())
		truncate(t, path)
		before := tree(t, filepath.Dir(path))
		if _, err := Open(context.Background(), path, connected("")); !errors.Is(err, ErrNoRoom) {
			t.Errorf("error %v", err)
		}
		sameTree(t, before, tree(t, filepath.Dir(path)))
	})
}

func TestOldDatabaseDamagedMeanwhile(t *testing.T) {
	path, from := places(t.TempDir())
	populated(t, from, "x")
	makeDB(t, path, false, nil)
	at(t, "looked", func() { truncate(t, from) })
	conn := mustOpen(t, path, connected(from))
	if n := query(t, conn.SQL, `SELECT count(*) FROM users`); n != 0 {
		t.Errorf("%d users", n)
	}
	if len(matching(t, from+".broken-*")) != 1 || len(matching(t, path+".broken-*")) != 0 {
		t.Error("not the old one was set aside")
	}
}

func TestLeftOverThatCantBeRenamed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write everywhere")
	}
	path, from := places(t.TempDir())
	populated(t, from, "x")
	at(t, "placed winterflow.sqlite", func() { ok(t, os.Chmod(filepath.Dir(from), 0o500)) })
	defer os.Chmod(filepath.Dir(from), 0o700)
	openedWith(t, path, connected(from), "x")
	openedWith(t, path, connected(from), "x")
	if !there(from) {
		t.Error("the folder could be written to")
	}
}

// Copies of the empty database that was there before must not be restored in
// place of the adopted history.
func TestCopiesFromBeforeTheAdoptionGo(t *testing.T) {
	path, from := places(t.TempDir())
	populated(t, from, "x")
	makeDB(t, path, false, nil)
	makeDB(t, path+".copy-1", false, nil)
	populated(t, path+".copy-2", "kept") // has data, so it is nobody's to delete
	openedWith(t, path, connected(from), "x")
	if c := Copies(path); len(c) != 1 || c[0].Path != path+".copy-2" {
		t.Errorf("copies %+v", c)
	}
}

func TestCancelledWhileAskingAboutACopy(t *testing.T) {
	path := withCopies(t, t.TempDir())
	ok(t, os.Remove(path+".copy-2"))
	ctx, cancel := context.WithCancel(context.Background())
	_, err := Restore(ctx, path, func(_ CopyInfo, c *sql.DB) error { cancel(); return c.PingContext(ctx) }, nil)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrNoCopy) {
		t.Errorf("error %v", err)
	}
}

// The process ended between the two renames of an adoption, and a copy from
// before it has data. The history is in the old database, not in that copy.
func TestInterruptedAdoptionGoesOn(t *testing.T) {
	dir := t.TempDir()
	path, from := places(dir)
	populated(t, from, "x")
	makeDB(t, path, false, nil)
	makeDB(t, path+".copy-1", false, func(c *sql.DB) { seed(t, c, "local", "before") })
	names, states := crashPoints(t, dir, func() { openedWith(t, path, connected(from), "x") })
	for i, files := range states {
		dir := t.TempDir()
		plant(t, dir, files)
		path, from := places(dir)
		t.Log(names[i])
		openedWith(t, path, connected(from), "x")
		noFile(t, from)
	}
}

// Once adopted the copies are its own: a database lost later comes back from
// them, whatever an older release left since.
func TestLostAfterAnAdoption(t *testing.T) {
	path, from := places(t.TempDir())
	populated(t, path+".copy-1", "x")
	makeDB(t, path+".before-connect", false, nil)
	populated(t, from, "y")
	openedWith(t, path, connected(from), "x")
}

func TestUnreadableCopiesSayWhatToDo(t *testing.T) {
	const wayOut = "If this stays, move that copy to another folder and it starts without it."
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	ok(t, os.Symlink("gone", path+".copy-1"))
	_, err := Open(context.Background(), path, connected(""))
	_, rerr := Restore(context.Background(), path, nil, nil)
	populated(t, path, "x")
	truncate(t, path)
	_, derr := Open(context.Background(), path, connected(""))
	for _, err := range []error{err, rerr, derr} {
		if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrNoCopy) || !strings.Contains(err.Error(), wayOut) || !strings.Contains(err.Error(), ".copy-1") {
			t.Errorf("error %v", err)
		}
	}
}
