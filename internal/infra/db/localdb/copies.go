package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/pkg/fsutil"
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

// Room is ErrNoRoom when the disk has too little free space for another copy of
// the database at path.
func Room(path string) error {
	path, err := resolve(path)
	if err != nil {
		return err
	}
	size, err := sizeOf(path)
	if err != nil {
		return err
	}
	return room(filepath.Dir(path), path, 2*size)
}

// RoomFor is ErrNoRoom when the disk of the database at path has less free space
// than n times that one and more together. One that is not there has no size.
func RoomFor(n uint64, path string, more ...string) error {
	path, err := resolve(path)
	if err != nil {
		return err
	}
	var all uint64
	for _, file := range append([]string{path}, more...) {
		size, err := sizeOf(file)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		all += size
	}
	return room(filepath.Dir(path), path, n*all)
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

// rotate never leaves fewer sound copies than there were, whichever step is the
// last: .copy-1 is replaced in one step, and the one before it has a second
// name by then.
func rotate(ctx context.Context, src *sql.DB, path string) error {
	if err := Room(path); err != nil {
		return err
	}
	file, err := write(ctx, src, path, nil)
	if err != nil {
		return err
	}
	defer func() { _ = remove(file) }() // gone once it has its name
	first, second := copyName(path, 1), copyName(path, 2)
	has, err := exists(first)
	if err != nil {
		return err
	}
	if !has {
		return place(file, first)
	}
	before, err := twin(first, path)
	if err != nil {
		return err
	}
	defer func() { _ = remove(before) }()
	did("kept")
	if err := place(file, first); err != nil {
		return err
	}
	return place(before, second)
}

// twin gives the file another, temporary name beside path: a link, or a synced
// copy where the filesystem has no links.
func twin(file, path string) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), tempPrefix(path)+"-*.tmp") // 0600
	if err != nil {
		return "", err
	}
	name := f.Name()
	defer f.Close()
	// Only the name is wanted. One is removed just for a moment, so nothing
	// else takes it.
	if err := os.Remove(name); err != nil {
		return "", err
	}
	if err := link(file, name); err == nil {
		return name, nil
	}
	if err := duplicate(file, name); err != nil {
		_ = remove(name)
		return "", err
	}
	return name, nil
}

// duplicate copies a file that nobody writes to, with its time, which says when
// the copy of the database was made.
func duplicate(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	fi, err := src.Stat()
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = fsutil.MatchOwner(dst)
	if err == nil {
		_, err = io.Copy(dst, src)
	}
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Chtimes(to, fi.ModTime(), fi.ModTime())
}
