package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/sqlite"
)

// places are the new database and the console.sqlite it is made from, in
// folders of their own.
func places(dir string) (path, from string) {
	return filepath.Join(dir, "new", "winterflow.sqlite"), filepath.Join(dir, "data", "console.sqlite")
}

func TestAdoptMovesRowsOfTheWAL(t *testing.T) {
	path, from := places(t.TempDir())
	makeDB(t, from, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "x") })
	// The file alone must not have them.
	raw, err := os.ReadFile(from)
	ok(t, err)
	alone := filepath.Join(t.TempDir(), "alone.sqlite")
	ok(t, os.WriteFile(alone, raw, 0o600))
	if n := reads(t, alone, "x"); n != 0 {
		t.Fatalf("the file has %d rows without its -wal", n)
	}

	openedWith(t, path, connected(from), "x")
	noFile(t, from, from+"-wal", from+"-shm")
	if n := reads(t, from+".adopted", "x"); n != dataRows {
		t.Errorf("the adopted file kept %d rows", n)
	}
	fi, err := os.Stat(path)
	ok(t, err)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	openedWith(t, path, connected(from), "x") // nothing is left to adopt
}

func TestAdoptEveryCrashPoint(t *testing.T) {
	for _, over := range []string{"nothing", "an empty database"} {
		t.Run(over, func(t *testing.T) {
			dir := t.TempDir()
			path, from := places(dir)
			makeDB(t, from, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "x") })
			if over != "nothing" {
				makeDB(t, path, true, func(c *sql.DB) { exec(t, c, `INSERT INTO organizations (organization_id, name) VALUES ('e', 'e')`) })
				makeDB(t, path+".copy-1", false, nil) // never stands in for the history
			}
			names, states := crashPoints(t, dir, func() { openedWith(t, path, connected(from), "x") })
			for i, files := range states {
				t.Run(fmt.Sprintf("%d %s", i, names[i]), func(t *testing.T) {
					dir := t.TempDir()
					plant(t, dir, files)
					path, from := places(dir)
					openedWith(t, path, connected(from), "x")
					noFile(t, from, from+"-wal")
					if m := matching(t, filepath.Join(dir, "*", ".*.tmp*")); len(m) > 0 {
						t.Errorf("left: %v", m)
					}
				})
			}
		})
	}
}

func TestAdoptSameFile(t *testing.T) {
	for name, link := range map[string]func(from, to string) error{
		"equal":     nil,
		"symlink":   os.Symlink,
		"hard link": os.Link,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path, from := filepath.Join(dir, "winterflow.sqlite"), filepath.Join(dir, "console.sqlite")
			populated(t, from, "x")
			if link == nil {
				path = from
			} else {
				ok(t, link(from, path))
			}
			openedWith(t, path, connected(from), "x")
			if !there(from) || there(from+".adopted") {
				t.Error("the file was moved")
			}
		})
	}
}

func TestAdoptOverEmptyDatabase(t *testing.T) {
	path, from := places(t.TempDir())
	populated(t, from, "x")
	makeDB(t, path, true, func(c *sql.DB) { exec(t, c, `INSERT INTO organizations (organization_id, name) VALUES ('e', 'e')`) })
	openedWith(t, path, connected(from), "x")
	c, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+path+".before-connect")
	ok(t, err)
	defer done()
	if n := query(t, c, `SELECT count(*) FROM organizations WHERE organization_id = 'e'`); n != 1 {
		t.Error("the database set aside lost what was in its -wal")
	}
	noFile(t, from)
}

func TestAdoptRefusesTwoPopulated(t *testing.T) {
	dir := t.TempDir()
	path, from := places(dir)
	makeDB(t, from, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "x") })
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, "local", "y") })
	before := tree(t, dir)
	_, err := Open(context.Background(), path, connected(from))
	if !errors.Is(err, ErrTwoDatabases) {
		t.Fatalf("error %v", err)
	}
	sameTree(t, before, tree(t, dir))
}

// An older release ran for a while and made a console.sqlite of its own.
func TestAdoptedThenOlderReleaseThenAgain(t *testing.T) {
	path, from := places(t.TempDir())
	populated(t, from, "x")
	openedWith(t, path, connected(from), "x")
	populated(t, from, "y")
	openedWith(t, path, connected(from), "x")
	noFile(t, from)
	if n := reads(t, from+".adopted-2", "y"); n != dataRows {
		t.Errorf("the left-over was not kept: %d rows", n)
	}
}

// A server that got another id between the adoption and the left-over's
// renaming is not stuck.
func TestLeftOverOfTheEarlierID(t *testing.T) {
	path, from := places(t.TempDir())
	populated(t, from, "x")
	populated(t, path, "x")
	o := connected(from)
	o.ServerID = dbtest.ID(2)
	openedWith(t, path, o, "x")
	noFile(t, from)
}

func TestDamagedConsoleDatabaseIsSetAside(t *testing.T) {
	path, from := places(t.TempDir())
	populated(t, from, "x")
	flipPage(t, from)
	standalone := connected(from)
	standalone.AutoRestore = false
	if _, err := Open(context.Background(), path, standalone); !sqlite.Corrupt(err) {
		t.Fatalf("error %v", err)
	}
	noFile(t, path)
	conn := mustOpen(t, path, connected(from))
	if n := query(t, conn.SQL, `SELECT count(*) FROM users`); n != 0 {
		t.Errorf("%d users in a new database", n)
	}
	noFile(t, from)
	if m := matching(t, from+".broken-*"); len(m) != 1 {
		t.Errorf("set aside: %v", m)
	}
}

// Once adopted, what an older release left is not even read.
func TestDamagedLeftOverIsOnlyRenamed(t *testing.T) {
	path, from := places(t.TempDir())
	populated(t, path, "x")
	populated(t, from, "y")
	flipPage(t, from)
	openedWith(t, path, connected(from), "x")
	noFile(t, from)
	if !there(from + ".adopted") {
		t.Error("the left-over is gone")
	}
}
