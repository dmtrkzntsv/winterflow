package localdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"winterflow/internal/infra/db/dbtest"
)

func TestCopyRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	populated(t, path, "x")
	conn := mustOpen(t, path, connected(""))
	for i := range 3 {
		if i > 0 {
			exec(t, conn.SQL, `UPDATE metric_samples SET data = ?`, string(rune('x'+i)))
		}
		ok(t, Copy(context.Background(), conn, path))
	}
	copies := Copies(path)
	if len(copies) != 2 || copies[0].Path != path+".copy-1" || copies[1].Path != path+".copy-2" || copies[0].At.IsZero() {
		t.Fatalf("copies %+v", copies)
	}
	if reads(t, copies[0].Path, "z") != dataRows || reads(t, copies[1].Path, "y") != dataRows {
		t.Error("the copies are not the newest two, newest first")
	}
	fi, err := os.Stat(copies[0].Path)
	ok(t, err)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if m := matching(t, filepath.Join(filepath.Dir(path), ".*")); len(m) > 0 {
		t.Errorf("left: %v", m)
	}
}

func TestCopyNeedsRoom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	populated(t, path, "x")
	conn := mustOpen(t, path, connected(""))
	ok(t, Copy(context.Background(), conn, path))
	was := freeBytes
	defer func() { freeBytes = was }()
	freeBytes = func(string) (uint64, error) { return 1 << 10, nil }
	if err := Copy(context.Background(), conn, path); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("error %v", err)
	}
	if n := len(Copies(path)); n != 1 {
		t.Errorf("%d copies", n)
	}
}

func TestCopyToElsewhere(t *testing.T) {
	dir := t.TempDir()
	path, to := filepath.Join(dir, "winterflow.sqlite"), filepath.Join(dir, "winterflow.sqlite.rehearsal")
	populated(t, path, "x")
	conn := mustOpen(t, path, connected(""))
	ok(t, CopyTo(context.Background(), conn, to))
	ok(t, CopyTo(context.Background(), conn, to)) // replaces the earlier one
	if n := reads(t, to, "x"); n != dataRows {
		t.Errorf("%d rows", n)
	}
}

func TestCopyBeforeMigrating(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	oldSchema(t, path, "x")
	openedWith(t, path, Options{Log: dbtest.Log}, "x")
	copies := Copies(path)
	if len(copies) != 1 {
		t.Fatalf("copies %+v", copies)
	}
	if n := reads(t, copies[0].Path, "x"); n != dataRows {
		t.Errorf("%d rows in the copy", n)
	}
	openedWith(t, path, Options{Log: dbtest.Log}, "x")
	if n := len(Copies(path)); n != 1 {
		t.Errorf("%d copies after a start without migrations", n)
	}
	// A new database has nothing to copy.
	fresh := filepath.Join(t.TempDir(), "winterflow.sqlite")
	ok(t, mustOpen(t, fresh, Options{Log: dbtest.Log}).Shutdown())
	if n := len(Copies(fresh)); n != 0 {
		t.Errorf("%d copies of a new database", n)
	}
}

func TestMigratesWithoutRoomForACopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	oldSchema(t, path, "x")
	was := freeBytes
	defer func() { freeBytes = was }()
	freeBytes = func(string) (uint64, error) { return 0, nil }
	openedWith(t, path, Options{Log: dbtest.Log}, "x")
	if n := len(Copies(path)); n != 0 {
		t.Errorf("%d copies", n)
	}
}

// What an ended process left goes, a neighbour's temporary files stay.
func TestTempsAreRemoved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "winterflow.sqlite")
	plant(t, dir, map[string][]byte{
		".winterflow.sqlite-1.tmp": nil, ".winterflow.sqlite-1.tmp-journal": nil, ".winterflow.sqlite.rehearsal-2.tmp": nil,
		".winterflow.sqlite-3.tmp/winterflow-db-4/copy.sqlite": nil, ".winterflow.sqlite3-5.tmp": nil,
	})
	ok(t, mustOpen(t, path, connected("")).Shutdown())
	if m := matching(t, filepath.Join(dir, ".*")); len(m) != 1 {
		t.Errorf("left: %v", m)
	}
}

// Every state between two copies has a sound one.
func TestCopyEveryCrashPoint(t *testing.T) {
	dir := t.TempDir()
	path := withCopies(t, dir)
	conn := mustOpen(t, path, connected(""))
	_, states := crashPoints(t, dir, func() { ok(t, Copy(context.Background(), conn, path)) })
	for _, files := range states {
		dir := t.TempDir()
		plant(t, dir, files)
		path := filepath.Join(dir, "winterflow.sqlite")
		ok(t, os.Truncate(path, 5000))
		ok(t, os.Remove(path+"-wal"))
		conn := mustOpen(t, path, connected(""))
		if samples(t, conn.SQL, "new")+samples(t, conn.SQL, "now") != dataRows {
			t.Error("not one of the newest two")
		}
	}
}

// twoSound fails when the two copies are not both there, sound and different.
func twoSound(t *testing.T, path, when string) {
	t.Helper()
	marks := map[string]bool{}
	for n := 1; n <= 2; n++ {
		name := copyName(path, n)
		if !there(name) {
			t.Errorf("%s: there is no %s", when, filepath.Base(name))
			continue
		}
		for _, mark := range []string{"now", "new", "old"} {
			if reads(t, name, mark) == dataRows {
				marks[mark] = true
			}
		}
	}
	if len(marks) != 2 {
		t.Errorf("%s: the copies hold %v, want two different ones", when, marks)
	}
}

// Whichever step fails, or is the last one of a process, both copies stay.
func TestCopyNeverCostsACopy(t *testing.T) {
	for name, can := range map[string]bool{"links": true, "no links": false} {
		t.Run(name, func(t *testing.T) {
			if !can {
				link = func(string, string) error { return errors.ErrUnsupported }
				defer func() { link = os.Link }()
			}
			dir := t.TempDir()
			path := withCopies(t, dir)
			conn := mustOpen(t, path, connected(""))
			names, states := crashPoints(t, dir, func() { ok(t, Copy(context.Background(), conn, path)) })
			for i, files := range states {
				dir := t.TempDir()
				plant(t, dir, files)
				twoSound(t, filepath.Join(dir, "winterflow.sqlite"), "ended after "+names[i])
			}
			if os.Geteuid() == 0 {
				t.Skip("root may write to every folder")
			}
			for i := range names {
				dir := t.TempDir()
				path := withCopies(t, dir)
				conn := mustOpen(t, path, connected(""))
				n := 0
				step = func(string) {
					if n == i { // from here on nothing can be renamed or removed
						ok(t, os.Chmod(dir, 0o500))
					}
					n++
				}
				err := Copy(context.Background(), conn, path)
				step = nil
				ok(t, os.Chmod(dir, 0o700))
				if err == nil && i < len(names)-1 {
					t.Errorf("no error after %s", names[i])
				}
				twoSound(t, path, "failed after "+names[i])
			}
		})
	}
}
