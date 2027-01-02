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
	// Skipped says, for a copy that is being restored, which newer ones can't be
	// used and why.
	Skipped []string
}

func copyName(path string, n int) string { return fmt.Sprintf("%s.copy-%d", path, n) }

// Copies lists the copies of the database at path, newest first. Their order is
// that of their names: a clock may have been wrong. One that can't be looked at
// is left out.
func Copies(path string) []CopyInfo {
	path, err := resolve(path)
	if err != nil {
		return nil
	}
	out, _ := copies(path)
	return out
}

// copies is Copies of a resolved path, with why one could not be looked at:
// nobody may take that for a database that has none.
func copies(path string) (out []CopyInfo, err error) {
	for n := 1; n <= 2; n++ {
		name := copyName(path, n)
		if has, herr := exists(name); herr != nil || !has {
			err = errors.Join(err, herr)
			continue
		}
		fi, serr := os.Stat(name) // it may be a link that leads nowhere
		if serr == nil && !fi.Mode().IsRegular() {
			serr = &fs.PathError{Op: "open", Path: name, Err: errors.New("not a regular file")}
		}
		if serr != nil {
			err = errors.Join(err, serr)
			continue
		}
		out = append(out, CopyInfo{Path: name, At: fi.ModTime()})
	}
	return out, err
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
	size, err := sizeOf(path)
	if err != nil {
		return err
	}
	if err := room(filepath.Dir(path), path, 2*size); err != nil {
		return err
	}
	file, err := write(ctx, src, path, nil)
	if err != nil {
		return err
	}
	if err = makeSecond(path); err == nil {
		err = place(file, copyName(path, 1))
	}
	if err != nil {
		_ = remove(file)
	}
	return err
}

// makeSecond renames the newest copy to the second one's name, if there is one.
func makeSecond(path string) error {
	first, second := copyName(path, 1), copyName(path, 2)
	if has, err := exists(first); err != nil || !has {
		return err
	}
	// Whoever opened the second one may have left a -wal, which would join the
	// file that takes the name.
	if err := removeSides(second); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.Rename(first, second); err != nil {
		return err
	}
	did("rotated")
	return nil
}
