package sqlite

import (
	"io"

	"winterflow/pkg/fsutil"

	"golang.org/x/sys/unix"
)

// SQLite locks these bytes of the file while it has the database open.
const (
	lockedFrom  = 0x40000000
	lockedBytes = 2 + 510
)

// Held reports whether a program has the database at path open, without opening
// it: closing it again could write its -wal back. Don't ask in a process that has
// it open itself, which then loses its locks.
func Held(path string) (bool, error) {
	f, err := fsutil.OpenRegular(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: lockedFrom, Len: lockedBytes}
	if err := unix.FcntlFlock(f.Fd(), unix.F_OFD_GETLK, &lock); err != nil {
		return false, err
	}
	return lock.Type != unix.F_UNLCK, nil
}
