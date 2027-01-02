package localdb

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/serverstate"
)

// content is what the files in dir hold.
func content(t *testing.T, dir string) map[string]string {
	t.Helper()
	all := map[string]string{}
	entries, err := os.ReadDir(dir)
	ok(t, err)
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		ok(t, err)
		all[e.Name()] = string(raw)
	}
	return all
}

func sameContent(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	got := content(t, dir)
	for name, was := range want {
		if got[name] != was {
			t.Errorf("%s changed", name)
		}
		delete(got, name)
	}
	for name := range got {
		t.Errorf("%s was made", name)
	}
}

// What a server that was killed left in its -wal is in the copy, and stays where
// it is.
func TestCopyStopped(t *testing.T) {
	dir, to := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "winterflow.sqlite")
	populated(t, path, "x")
	conn, err := sqlite.Open(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	addSample(t, conn, 40, "only in the wal")
	killed := t.TempDir()
	for name, raw := range content(t, dir) {
		if name != "winterflow.sqlite-shm" {
			ok(t, os.WriteFile(filepath.Join(killed, name), []byte(raw), 0o600))
		}
	}
	ok(t, conn.Close())
	before := content(t, killed)
	if len(before) != 2 {
		t.Fatalf("no -wal: %d files", len(before))
	}
	copied, err := CopyStopped(context.Background(), filepath.Join(killed, "winterflow.sqlite"), to)
	ok(t, err)
	sameContent(t, killed, before)
	d, err := Open(context.Background(), copied, connected(""))
	ok(t, err)
	defer d.Shutdown()
	var n int
	ok(t, d.SQL.QueryRow(`SELECT count(*) FROM metric_samples`).Scan(&n))
	if n != dataRows+1 {
		t.Errorf("%d samples, want %d", n, dataRows+1)
	}
}

func TestCopyStoppedRefuses(t *testing.T) {
	for name, tt := range map[string]struct {
		setup func(t *testing.T, path string)
		want  error
	}{
		"open in a release without our lock": {func(t *testing.T, path string) {
			populated(t, path, "x")
			c, err := sqlite.Open(context.Background(), sqlite.Scheme+path)
			ok(t, err)
			t.Cleanup(func() { c.Close() })
			query(t, c, `SELECT count(*) FROM users`)
		}, ErrHeld},
		"a restore that was decided": {func(t *testing.T, path string) {
			populated(t, path, "x")
			populated(t, path+".restore-by-hand", "y")
		}, ErrToRestore},
		"lost": {func(t *testing.T, path string) { populated(t, path+".copy-1", "x") }, ErrToRestore},
		"empty, with a copy": {func(t *testing.T, path string) {
			ok(t, os.WriteFile(path, nil, 0o600))
			populated(t, path+".copy-2", "x")
		}, ErrToRestore},
	} {
		t.Run(name, func(t *testing.T) {
			dir, to := t.TempDir(), t.TempDir()
			path := filepath.Join(dir, "winterflow.sqlite")
			tt.setup(t, path)
			if _, err := CopyStopped(context.Background(), path, to); !errors.Is(err, tt.want) {
				t.Errorf("error %v, want %v", err, tt.want)
			}
			if left := content(t, to); len(left) != 0 {
				t.Errorf("copied %d files", len(left))
			}
		})
	}
	// A server that never ran has none, and the conversion makes one.
	dir := t.TempDir()
	copied, err := CopyStopped(context.Background(), filepath.Join(dir, "winterflow.sqlite"), t.TempDir())
	if _, serr := os.Stat(copied); err != nil || !errors.Is(serr, fs.ErrNotExist) {
		t.Errorf("without a database: %q, %v, %v", copied, err, serr)
	}
	sameContent(t, dir, nil)
}

func TestRoomFor(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	ok(t, os.WriteFile(a, make([]byte, 60), 0o600))
	ok(t, os.WriteFile(a+"-wal", make([]byte, 20), 0o600))
	ok(t, os.WriteFile(b, make([]byte, 20), 0o600))
	defer func(was func(string) (uint64, error)) { freeBytes = was }(freeBytes)
	for free, want := range map[uint64]bool{299: false, 300: true} {
		freeBytes = func(string) (uint64, error) { return free, nil }
		if err := RoomFor(3, a, b, filepath.Join(dir, "none")); (err == nil) != want || err != nil && !errors.Is(err, ErrNoRoom) {
			t.Errorf("%d bytes free: %v", free, err)
		}
	}
}

// A server that was killed while it copied its database on request leaves that
// copy, which has every secret in it.
func TestStartRemovesACopyOnRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	copied := path + serverstate.RehearsalSuffix
	for _, file := range []string{copied, copied + "-wal"} {
		ok(t, os.WriteFile(file, nil, 0o600))
	}
	removeTemps(path)
	for _, file := range []string{copied, copied + "-wal"} {
		if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is there: %v", file, err)
		}
	}
}

// Whoever owns the folder can put links there: nothing is written through one.
func TestCopyStoppedFollowsNoLink(t *testing.T) {
	path, dir := filepath.Join(t.TempDir(), "w.sqlite"), t.TempDir()
	other := filepath.Join(t.TempDir(), "other")
	ok(t, os.WriteFile(path, []byte("x"), 0o600))
	ok(t, os.WriteFile(path+"-wal", []byte("y"), 0o600))
	ok(t, os.WriteFile(other, []byte("theirs"), 0o600))
	ok(t, os.Symlink(other, filepath.Join(dir, "w.sqlite-wal")))
	ok(t, sqlite.CopyFiles(t.Context(), path, filepath.Join(dir, "w.sqlite")))
	if raw, err := os.ReadFile(other); err != nil || string(raw) != "theirs" {
		t.Errorf("%q, %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "w.sqlite-wal")); err != nil || string(raw) != "y" {
		t.Errorf("the copy: %q, %v", raw, err)
	}
}

// What is left of a private folder goes with the next command, or the next start.
func TestPrivateFolder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "winterflow.sqlite")
	own := filepath.Join(dir, ".winterflow.sqlite-123.tmp") // the running server's
	ok(t, os.WriteFile(own, nil, 0o600))
	copying := filepath.Join(dir, ".winterflow.sqlite.rehearsal-123.tmp") // its copy for the command
	ok(t, os.WriteFile(copying, nil, 0o600))
	for name, remove := range map[string]func(){
		"the next command": func() { ok(t, RemovePrivateFolders(path)) },
		"the next start":   func() { removeTemps(path) },
	} {
		private, err := PrivateFolder(path)
		ok(t, err)
		if fi, err := os.Stat(private); err != nil || fi.Mode().Perm() != 0o700 || filepath.Dir(private) != dir {
			t.Errorf("%s: %v, %v", private, fi, err)
		}
		ok(t, os.WriteFile(filepath.Join(private, "winterflow.sqlite"), nil, 0o600))
		if _, err := os.Stat(own); err != nil && name == "the next command" {
			t.Fatal(err)
		}
		remove()
		if _, err := os.Stat(private); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: it is there: %v", name, err)
		}
		for _, file := range []string{own, copying} {
			if _, err := os.Stat(file); err != nil && name == "the next command" {
				t.Errorf("the server's own file: %v", err)
			}
			ok(t, os.WriteFile(file, nil, 0o600))
		}
	}
}
