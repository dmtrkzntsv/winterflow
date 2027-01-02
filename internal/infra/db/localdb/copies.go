package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
)

// ErrNoRoom: a copy was left out because the disk is too full for it.
var ErrNoRoom = errors.New("there is not enough free space")

// freeBytes is what a service may still write to the disk dir is on. A
// variable for the tests.
var freeBytes = func(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// CopyInfo is one copy of a database, and when it was made.
type CopyInfo struct {
	Path string
	At   time.Time
}

func copyName(path string, n int) string { return fmt.Sprintf("%s.copy-%d", path, n) }

// Copies lists the copies of the database at path, newest first. Their order is
// that of their names: a clock may have been wrong.
func Copies(path string) []CopyInfo {
	path, err := resolve(path)
	if err != nil {
		return nil
	}
	var out []CopyInfo
	for n := 1; n <= 2; n++ {
		if fi, err := os.Lstat(copyName(path, n)); err == nil && fi.Mode().IsRegular() {
			out = append(out, CopyInfo{Path: copyName(path, n), At: fi.ModTime()})
		}
	}
	return out
}

// CopyTo writes a copy of the open database to dst, whole and checked or not at
// all. The database can't be used meanwhile.
func CopyTo(ctx context.Context, conn *db.DB, dst string) error {
	if conn.Driver != backend.SQLite {
		return errors.New("only a SQLite database can be copied")
	}
	file, err := write(ctx, conn.SQL, dst, nil)
	if err != nil {
		return err
	}
	if err := place(file, dst); err != nil {
		_ = remove(file)
		return err
	}
	return nil
}

// Copy makes a new .copy-1 of the open database at path and keeps the one
// before it as .copy-2. Damage that SQLite notices fails it and changes
// neither.
func Copy(ctx context.Context, conn *db.DB, path string) error {
	if conn.Driver != backend.SQLite {
		return errors.New("only a SQLite database can be copied")
	}
	path, err := resolve(path)
	if err != nil {
		return err
	}
	return rotate(ctx, conn.SQL, path)
}

func rotate(ctx context.Context, src *sql.DB, path string) error {
	var size int64
	for _, suffix := range []string{"", "-wal"} {
		fi, err := os.Stat(path + suffix)
		if errors.Is(err, fs.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			return err
		}
		size += fi.Size()
	}
	free, err := freeBytes(filepath.Dir(path))
	if err != nil {
		return err
	}
	if need := 2 * uint64(size); free < need {
		return fmt.Errorf("%w for a copy of %s: %d bytes are needed and %d are free", ErrNoRoom, path, need, free)
	}
	file, err := write(ctx, src, path, nil)
	if err != nil {
		return err
	}
	err = os.Rename(copyName(path, 1), copyName(path, 2))
	did("rotated")
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		err = place(file, copyName(path, 1))
	}
	if err != nil {
		_ = remove(file)
	}
	return err
}
