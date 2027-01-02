package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/fsutil"
)

// sides are the files SQLite keeps beside a database. It takes them for the
// database's own whatever they were written for, so none may be there when
// another file is renamed to its name.
var sides = []string{"-wal", "-shm", "-journal"}

// link is a variable for the tests: not every filesystem has links.
var link = os.Link

// step is called after each file operation, for the tests: nil otherwise.
var step func(name string)

func did(name string) {
	if step != nil {
		step(name)
	}
}

// resolve is the full path of the file itself: SQLite keeps its own files
// beside that one, not beside a link to it, and renaming must not replace the
// link. The file need not be there, but what a link leads to must be: its disk
// may not be mounted.
func resolve(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for links := 0; ; links++ {
		fi, err := os.Lstat(path)
		if err == nil && fi.Mode()&fs.ModeSymlink == 0 || errors.Is(err, fs.ErrNotExist) {
			dir, derr := filepath.EvalSymlinks(filepath.Dir(path))
			if links == 0 && errors.Is(derr, fs.ErrNotExist) {
				return path, fsutil.Absent(path)
			}
			if derr != nil {
				return "", derr
			}
			return filepath.Join(dir, filepath.Base(path)), nil
		}
		if err != nil {
			return "", err
		}
		if links == 40 {
			return "", &fs.PathError{Op: "open", Path: path, Err: syscall.ELOOP}
		}
		to, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(to) {
			// From the folder's real place: ".." after a link isn't where it looks.
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return "", err
			}
			to = filepath.Join(dir, to)
		}
		path = to
	}
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// remove removes a file that may not be there.
func remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func removeSides(path string) error {
	for _, side := range sides {
		if err := remove(path + side); err != nil {
			return err
		}
	}
	return nil
}

// syncDir makes the renames in a folder durable. Unlike fsutil.SyncDir it
// reports a failure, since what comes next may rely on them; a filesystem that
// can't sync a folder is not one.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return nil
}

// moving is the file that names where the database at path is being set aside
// to. Without it a -wal that is there already could be this database's, moved
// before a crash, or what is left of one that somebody deleted.
func moving(path string) string { return path + ".setting-aside" }

// movedTo is the name in moving, "" when nothing is under way.
func movedTo(path string) (string, error) {
	raw, err := os.ReadFile(moving(path))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	name := string(raw)
	if !strings.HasPrefix(name, filepath.Base(path)+".") || name != filepath.Base(name) {
		return "", nil
	}
	return filepath.Join(filepath.Dir(path), name), nil
}

// free is name, or name-2 and so on when a database has it, or only a file that
// SQLite keeps beside one: SQLite would take that for the next one's.
func free(name string) (string, error) {
	for n, try := 2, name; ; n++ {
		found, err := files(try)
		if err != nil || len(found) == 0 {
			return try, err
		}
		try = fmt.Sprintf("%s-%d", name, n)
	}
}

// files lists the database at path and what SQLite keeps beside it, as far as
// they are there.
func files(path string) (out []File, err error) {
	for _, suffix := range append([]string{""}, sides...) {
		fi, err := os.Lstat(path + suffix)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, File{Path: path + suffix, Size: uint64(fi.Size())})
	}
	return out, nil
}

// setAside renames the database at from, with the files SQLite keeps beside
// it, to another name in its folder, which it answers: to, or one like it when
// that is taken. The database goes last, so after a crash it is still there to
// do this with again, and goes where its other files already are.
func setAside(from, to string) (string, error) {
	begun, err := movedTo(from)
	if err != nil {
		return "", err
	}
	if begun != "" {
		if whole, err := exists(begun); err != nil {
			return "", err
		} else if whole { // that one was finished
			begun = ""
		}
	}
	if begun != "" {
		to = begun
	} else {
		if to, err = free(to); err != nil {
			return "", err
		}
		if err := fsutil.WriteFileOwned(moving(from), []byte(filepath.Base(to)), 0o600, tempPrefix(from)+"-*.tmp"); err != nil {
			return "", err
		}
		if err := syncDir(filepath.Dir(from)); err != nil {
			return "", err
		}
		did("named " + filepath.Base(to))
	}
	for _, suffix := range append(append([]string{}, sides...), "") {
		err := os.Rename(from+suffix, to+suffix)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		did("set aside " + filepath.Base(to) + suffix)
	}
	// Before anything takes the name: a power cut must not leave the new file
	// beside the old one's -wal.
	if err := syncDir(filepath.Dir(to)); err != nil {
		return "", err
	}
	return to, remove(moving(from))
}

// place renames a complete, synced file to path. What is there is replaced in
// one step; the files SQLite keeps beside it go first.
func place(file, path string) error {
	// They would join the file that takes the name.
	if err := removeSides(path); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.Rename(file, path); err != nil {
		return err
	}
	did("placed " + filepath.Base(path))
	return syncDir(filepath.Dir(path))
}

func tempPrefix(path string) string { return "." + filepath.Base(path) }

// write makes a complete copy of src in a temporary file beside path and
// answers its name. edit, which may be nil, changes the copy before it is
// checked and synced. An error is sqlite.Corrupt only when src is damaged: a
// bad copy is the disk's fault and says nothing about what it was made from.
func write(ctx context.Context, src *sql.DB, path string, edit func(file string) error) (file string, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), tempPrefix(path)+"-*.tmp") // 0600
	if err != nil {
		return "", err
	}
	file = f.Name()
	defer func() {
		if err != nil {
			_ = removeSides(file)
			_ = os.Remove(file)
			file = ""
		}
	}()
	err = fsutil.MatchOwner(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return file, err
	}
	// It writes into an empty file, and nothing else is there to be taken over.
	if _, err = src.ExecContext(ctx, `VACUUM INTO ?`, file); err != nil {
		return file, err
	}
	did("written")
	if edit != nil {
		if err = edit(file); err != nil {
			return file, badWrite(err)
		}
		did("edited")
	}
	if err = seal(ctx, file); err != nil {
		return file, badWrite(err)
	}
	did("synced")
	return file, nil
}

// badWrite takes the damage out of an error about a file that was just written.
func badWrite(err error) error {
	if sqlite.Corrupt(err) {
		return fmt.Errorf("the copy was not written correctly: %v", err)
	}
	return err
}

// Files lists the files of the database at path: itself and what SQLite keeps
// beside it, nil without one.
func Files(path string) ([]File, error) {
	path, err := resolve(path)
	if err != nil {
		return nil, err
	}
	if has, err := exists(path); err != nil || !has {
		return nil, err
	}
	return files(path)
}

// RemoveAdopted removes what the local UI's database of an older release at
// from was renamed to, once it isn't needed any more.
func RemoveAdopted(from string) error {
	entries, err := os.ReadDir(filepath.Dir(from))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	made := regexp.MustCompile(`^` + regexp.QuoteMeta(filepath.Base(from)) + `\.adopted(-[0-9]+)?(-wal|-shm|-journal)?$`)
	var errs []error
	for _, e := range entries {
		if made.MatchString(e.Name()) {
			errs = append(errs, remove(filepath.Join(filepath.Dir(from), e.Name())))
		}
	}
	return errors.Join(errs...)
}

// sizeOf is the size of a database with its -wal.
func sizeOf(path string) (uint64, error) {
	var size int64
	for _, suffix := range []string{"", "-wal"} {
		fi, err := os.Stat(path + suffix)
		if errors.Is(err, fs.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			return 0, err
		}
		size += fi.Size()
	}
	return uint64(size), nil
}

// room is ErrNoRoom when the disk of dir has less than need bytes free for a
// copy of file.
func room(dir, file string, need uint64) error {
	free, err := freeBytes(dir)
	if err != nil {
		return err
	}
	if free < need {
		return fmt.Errorf("%w for a copy of %s: %d bytes are needed and %d are free", ErrNoRoom, file, need, free)
	}
	return nil
}

// openReadOnly opens a database to read it and changes nothing beside it. What
// its -wal holds is read from a copy, which goes beside path: the system's
// folder for temporary files may be small.
func openReadOnly(ctx context.Context, file, path string) (*sql.DB, func(), error) {
	if fi, err := os.Stat(file + "-wal"); err == nil && fi.Size() > 0 {
		size, err := sizeOf(file)
		if err == nil {
			err = room(filepath.Dir(path), file, size)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	dir, err := os.MkdirTemp(filepath.Dir(path), tempPrefix(path)+"-*.tmp") // 0700
	if err != nil {
		return nil, nil, err
	}
	c, done, err := sqlite.OpenReadOnlyIn(ctx, sqlite.Scheme+file, dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	return c, func() { done(); _ = os.RemoveAll(dir) }, nil
}

// seal checks a database nobody has open, which must be one file, and syncs
// it.
func seal(ctx context.Context, file string) error {
	for _, side := range sides {
		if left, err := exists(file + side); err != nil || left {
			return errors.Join(fmt.Errorf("%s was left behind", filepath.Base(file+side)), err)
		}
	}
	c, done, err := sqlite.OpenReadOnly(ctx, sqlite.Scheme+file)
	if err != nil {
		return err
	}
	err = sqlite.Check(ctx, c)
	done()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// besideKinds is what the files this package makes beside a database have after
// its name, in the order they are removed. database_names in
// scripts/install-agent.sh has the same list, as DB_BESIDE: change both.
var besideKinds = []string{`\.restore(-by-hand)?`, `\.replaced-[0-9]+`, `\.copy-[0-9]+`, `\.before-connect(-[0-9]+)?`, `\.broken(-[0-9]+)?`, `\.adopted(-[0-9]+)?`, `\.setting-aside`, `\.rehearsal`, `\.copied`}

// removeTemps removes what an ended process left. Best effort: it is only in
// the way of the disk's space.
func removeTemps(path string) {
	// A copy on request has every secret in it.
	_ = remove(path + serverstate.RehearsalSuffix)
	_ = removeSides(path + serverstate.RehearsalSuffix)
	// The temporary files of a copy have the copy's name in theirs. Another
	// database's name may begin with this one's.
	made := regexp.MustCompile(`^` + regexp.QuoteMeta(tempPrefix(path)) + `(` + strings.Join(besideKinds, "|") + `)?-[0-9]+\.tmp(-wal|-shm|-journal)?$`)
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if made.MatchString(e.Name()) {
			_ = os.RemoveAll(filepath.Join(filepath.Dir(path), e.Name()))
		}
	}
}

// InUse reports whether another program has the database at path open. A release
// that took no lock of its own is noticed only by this. A damaged or missing
// one is not in use as far as anybody can tell.
func InUse(ctx context.Context, path string) (bool, error) {
	path, err := resolve(path)
	if err != nil {
		return false, err
	}
	if fi, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) || err == nil && fi.Size() == 0 {
		return false, nil // opening it would make one
	} else if err != nil {
		return false, err
	}
	conn, err := sqlite.Open(ctx, sqlite.Scheme+path, sqlite.Hardy, sqlite.Unchecked)
	if err == nil {
		err = conn.Close()
	}
	if sqlite.Corrupt(err) {
		return false, nil
	}
	if sqlite.Locked(err) {
		return true, nil
	}
	return false, err
}

// Remove removes the database at path and every file this package can make
// beside it, and no other: copies, a prepared one, those set aside, the adopted
// one and temporary files. It is for both the database and the one that was
// adopted, when a server goes to somebody else. The database
// goes last, so that a crash in between never lets a copy take its place.
func Remove(path string) error {
	path, err := resolve(path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	removeTemps(path)
	// A prepared one first: it is what the next start would take.
	for _, kind := range besideKinds {
		made := regexp.MustCompile(`^` + regexp.QuoteMeta(filepath.Base(path)) + kind + `(-wal|-shm|-journal)?$`)
		for _, e := range entries {
			if made.MatchString(e.Name()) {
				if err := remove(filepath.Join(dir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	if err := removeSides(path); err != nil {
		return err
	}
	if err := remove(path); err != nil {
		return err
	}
	return syncDir(dir)
}
