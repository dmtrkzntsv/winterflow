package localdb

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// left is the database at path that the disconnect id gave an owner.
func left(t *testing.T, path, id string) {
	t.Helper()
	makeDB(t, path, false, func(c *sql.DB) {
		seed(t, c, recoveryProvider, id)
		exec(t, c, `INSERT INTO installation (name, value) VALUES ('disconnect_id', ?)`, id)
	})
}

// A database says which disconnect made it a standalone's, and asking changes
// nothing beside it.
func TestDisconnectID(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	path := filepath.Join(dir, "w.sqlite")
	if _, err := DisconnectID(ctx, path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("without a database: %v", err)
	}
	noFile(t, path)
	left(t, path, "leave-1")
	populated(t, filepath.Join(dir, "other.sqlite"), "a")
	oldSchema(t, filepath.Join(dir, "old.sqlite"), "a")
	before := tree(t, dir)
	for name, want := range map[string]string{"w.sqlite": "leave-1", "other.sqlite": "", "old.sqlite": ""} {
		if got, err := DisconnectID(ctx, filepath.Join(dir, name)); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, want)
		}
	}
	sameTree(t, before, tree(t, dir))
}

// The disconnect's database is found through a copy too, when the file itself
// is gone or damaged, and another disconnect's is never taken for it.
func TestConverted(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		lay  func(path string)
		want bool
	}{
		"nothing":        {func(string) {}, false},
		"its own":        {func(p string) { left(t, p, "leave-1") }, true},
		"another's":      {func(p string) { left(t, p, "leave-0") }, false},
		"not converted":  {func(p string) { populated(t, p, "a") }, false},
		"only a copy":    {func(p string) { left(t, copyName(p, 2), "leave-1") }, true},
		"another's copy": {func(p string) { left(t, copyName(p, 1), "leave-0") }, false},
		"damaged, a copy": {func(p string) {
			plant(t, filepath.Dir(p), map[string][]byte{"w.sqlite": []byte("no database at all")})
			left(t, copyName(p, 1), "leave-1")
		}, true},
	} {
		path := filepath.Join(t.TempDir(), "w.sqlite")
		tt.lay(path)
		if got, err := Converted(ctx, path, "leave-1"); err != nil || got != tt.want {
			t.Errorf("%s: %v, %v, want %v", name, got, err, tt.want)
		}
	}
}

// No copy from before the disconnect is left that could come back.
func TestKeepCopies(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "w.sqlite")
	ok(t, KeepCopies(path, 0)) // none there
	left(t, path, "leave-1")
	left(t, copyName(path, 1), "leave-1")
	populated(t, copyName(path, 2), "a")
	if !NewestCopyOf(ctx, path, "leave-1") || NewestCopyOf(ctx, path, "leave-0") {
		t.Error("the newest copy isn't the disconnect's alone")
	}
	ok(t, KeepCopies(path, 1))
	noFile(t, copyName(path, 2))
	if !there(copyName(path, 1)) || !there(path) {
		t.Error("the newest copy or the database is gone")
	}
	ok(t, KeepCopies(path, 0))
	noFile(t, copyName(path, 1))
	if NewestCopyOf(ctx, path, "leave-1") || !there(path) {
		t.Error("a copy is still there, or the database is gone")
	}
}

// Only a database nothing is left of is gone: what was cut short leaves it under
// another name.
func TestGone(t *testing.T) {
	for _, name := range []string{"", "w.sqlite", "w.sqlite.copy-1", "w.sqlite.copy-2", "w.sqlite.restore", "w.sqlite.restore-by-hand", "w.sqlite.setting-aside"} {
		dir := t.TempDir()
		if name != "" {
			plant(t, dir, map[string][]byte{name: nil})
		}
		if gone, err := Gone(filepath.Join(dir, "w.sqlite")); err != nil || gone != (name == "") {
			t.Errorf("with %q: %v, %v", name, gone, err)
		}
	}
	dir := t.TempDir()
	if gone, err := Gone(filepath.Join(dir, "no", "folder", "w.sqlite")); err != nil || !gone {
		t.Errorf("without its folder: %v, %v", gone, err)
	}
	// A link to a disk that isn't there.
	if err := os.Symlink(filepath.Join(dir, "disk", "w.sqlite"), filepath.Join(dir, "w.sqlite")); err != nil {
		t.Fatal(err)
	}
	if gone, err := Gone(filepath.Join(dir, "w.sqlite")); err != nil || !gone {
		t.Errorf("a broken link: %v, %v", gone, err)
	}
}
