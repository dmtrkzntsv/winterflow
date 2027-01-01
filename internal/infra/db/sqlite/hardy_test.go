package sqlite

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A Hardy database is in WAL mode like any other, but maps no file, not even
// the -shm one that is mapped whatever mmap_size says.
func TestHardyMapsNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.sqlite")
	for i := range 2 { // a new one, then one that is in WAL mode already
		db, err := Open(context.Background(), Scheme+path, Hardy)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS t (x); INSERT INTO t VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		for pragma, want := range map[string]string{"journal_mode": "wal", "locking_mode": "exclusive", "foreign_keys": "1", "synchronous": "1"} {
			var got string
			if err := db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
				t.Errorf("open %d: %s = %q, %v; want %q", i, pragma, got, err, want)
			}
		}
		var size int
		if err := db.QueryRow("PRAGMA mmap_size").Scan(&size); err == nil && size != 0 {
			t.Errorf("open %d: %d bytes are mapped", i, size)
		}
		if _, err := os.Stat(path + "-wal"); err != nil {
			t.Errorf("open %d: %v", i, err)
		}
		if _, err := os.Stat(path + "-shm"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("open %d: there is a -shm file: %v", i, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
