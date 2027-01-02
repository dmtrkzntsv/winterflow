package localdb

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"winterflow/internal/infra/db/sqlite"
	"winterflow/pkg/fsutil"
)

var (
	// ErrHeld: a program has the database open. A release from before the lock in
	// the data folder is noticed only by this.
	ErrHeld = errors.New("another program has the database open")
	// ErrToRestore: the next start would take a copy as the database.
	ErrToRestore = errors.New("the database is missing, or a restore of it is not finished")
)

// privateName is what the private folders of the database at path are called.
// It is one of besideKinds, so a start and --purge remove it too.
func privateName(path string) string { return tempPrefix(path) + ".rehearsal-*.tmp" }

// PrivateFolder makes a folder for a copy of the database at path, beside it,
// since the system's folder for temporary files may be small. One that is left
// behind is removed by the next Open of the database.
func PrivateFolder(path string) (string, error) {
	path, err := resolve(path)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(filepath.Dir(path), privateName(path)) // 0700
	if err != nil {
		return "", err
	}
	// Who owns the folder it is in could put a link there.
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err == nil {
		err = fsutil.MatchOwner(f) // made by root, the service has to remove it
		_ = f.Close()
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// RemovePrivateFolders removes those that a killed process left. The server may
// run, so its own temporary files stay.
func RemovePrivateFolders(path string) error {
	path, err := resolve(path)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		// The server's half-written copy for the command has such a name too, and
		// is a file.
		if ok, _ := filepath.Match(privateName(filepath.Base(path)), e.Name()); ok && e.IsDir() {
			errs = append(errs, os.RemoveAll(filepath.Join(filepath.Dir(path), e.Name())))
		}
	}
	return errors.Join(errs...)
}

// CopyStopped copies the files of the database at path, which nobody may have
// open, into dir, as they are, and answers the copy's path. It changes nothing:
// what is only in the -wal stays there. Without a database there is no copy
// either.
func CopyStopped(ctx context.Context, path, dir string) (string, error) {
	path, err := resolve(path)
	if err != nil {
		return "", err
	}
	to := filepath.Join(dir, filepath.Base(path))
	for _, k := range []kind{automatic, byHand} {
		if ready, err := exists(path + k.ready); err != nil {
			return "", err
		} else if ready {
			return "", ErrToRestore
		}
	}
	fi, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err != nil || fi.Size() == 0 {
		if all, cerr := copies(path); cerr != nil || len(all) > 0 {
			return "", errors.Join(ErrToRestore, cerr)
		}
	}
	if err != nil {
		return to, nil
	}
	if held, err := sqlite.Held(path); err != nil {
		return "", err
	} else if held {
		return "", ErrHeld
	}
	return to, sqlite.CopyFiles(ctx, path, to)
}
