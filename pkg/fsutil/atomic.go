// Package fsutil writes files so a power cut leaves the old content or the
// new, never a truncated file: each write goes to a temp file that is
// fsynced, renamed into place, and made durable by fsyncing the folder.
package fsutil

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// WriteFile writes data (mode perm) to path through the temp file
// path+".tmp", removed again when a step fails.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err == nil {
		err = commit(f, path, func(f *os.File) error { _, err := f.Write(data); return err })
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}

// WriteReader streams r into path (mode 0600) through a temp file of its
// own, created in path's folder with os.CreateTemp(pattern): concurrent
// writes of one path never share a temp file, and the last rename wins
// whole. A reader that fails leaves path untouched.
func WriteReader(path, pattern string, r io.Reader) error {
	f, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return err
	}
	if err := commit(f, path, func(f *os.File) error { _, err := io.Copy(f, r); return err }); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return nil
}

// WriteFileAtomic writes data (mode perm) to path through a temp file of
// its own, created in path's folder with os.CreateTemp(pattern), so
// concurrent writes of one path never share a temp file. Unlike WriteFile
// it creates path's folder (0700) when it is missing. The temp file is
// removed again when a step fails.
func WriteFileAtomic(path string, data []byte, perm os.FileMode, pattern string) error {
	return writeAtomic(path, data, perm, pattern, func(*os.File) error { return nil })
}

// WriteFileOwned is WriteFileAtomic for a file root may write for a service:
// it has MatchOwner's owner before it takes path's place.
func WriteFileOwned(path string, data []byte, perm os.FileMode, pattern string) error {
	return writeAtomic(path, data, perm, pattern, MatchOwner)
}

func writeAtomic(path string, data []byte, perm os.FileMode, pattern string, own func(*os.File) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	err = commit(f, path, func(f *os.File) error {
		if err := f.Chmod(perm); err != nil {
			return err
		}
		if err := own(f); err != nil {
			return err
		}
		_, err := f.Write(data)
		return err
	})
	if err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return nil
}

// checkFile are the names that CheckWritable makes.
var checkFile = regexp.MustCompile(`^\.check-[0-9]+$`)

// CheckWritable reports why no file can be made in dir, nil when one can. It also
// removes the empty file that one which was killed left.
func CheckWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".check-*")
	if err != nil {
		return err
	}
	_ = f.Close()
	// Another check at the same time may have taken it for a left one.
	if err := os.Remove(f.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !checkFile.MatchString(e.Name()) {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && fi.Size() == 0 {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

// Variables for the tests: what MoveNew tries, in this order.
var (
	moveNoReplace = renameNoReplace
	link          = os.Link
)

// MoveNew renames a file to a name nothing has, and answers fs.ErrExist when
// something does: unlike a rename it never replaces a file, also not one that
// is made meanwhile. Where the system can't promise that it is an error.
func MoveNew(from, to string) error {
	err := moveNoReplace(from, to)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	// Some filesystems can't do that, others have no hard links.
	if err := link(from, to); err != nil {
		return err
	}
	if err := os.Remove(from); err != nil {
		_ = os.Remove(to)
		return err
	}
	return nil
}

// Variables for the tests, which don't run as root.
var (
	geteuid = os.Geteuid
	fchown  = (*os.File).Chown
)

// MatchOwner gives what root just made the owner of its folder, so that the
// service that owns the folder can read it. Anybody else's files are theirs.
// It takes the open file, since that user can put another under its name.
func MatchOwner(f *os.File) error { return ownLike(f, filepath.Dir(f.Name())) }

// ownLike gives what root just made the owner of the file or folder like.
func ownLike(f *os.File, like string) error {
	if geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(like)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return fchown(f, int(st.Uid), int(st.Gid))
}

// WriteNew writes a file that nothing has the name of yet, and answers
// fs.ErrExist when something does. The name is there only once the whole content
// is on the disk. Made by root it gets the owner of the file or folder like, or
// with "" its folder's.
func WriteNew(path string, data []byte, perm os.FileMode, pattern, like string) error {
	f, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone once it has its name
	err = fillSynced(f, func(f *os.File) error {
		if err := f.Chmod(perm); err != nil {
			return err
		}
		if like == "" {
			like = filepath.Dir(path)
		}
		if err := ownLike(f, like); err != nil {
			return err
		}
		_, err := f.Write(data)
		return err
	})
	if err == nil {
		err = MoveNew(f.Name(), path)
	}
	if err != nil {
		return err
	}
	SyncDir(filepath.Dir(path))
	return nil
}

// MkdirAll is os.MkdirAll, with MatchOwner for every folder it makes.
func MkdirAll(dir string, perm os.FileMode) error {
	if _, err := os.Stat(dir); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return os.MkdirAll(dir, perm) // there, or why not
	}
	if parent := filepath.Dir(dir); parent != dir {
		if err := MkdirAll(parent, perm); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, perm); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return os.MkdirAll(dir, perm)
		}
		return err
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return MatchOwner(f)
}

// OpenRegular opens a file for reading, and nothing else: no link is followed
// and no pipe waited for.
func OpenRegular(path string) (*os.File, error) { return openRegular(path, os.O_RDONLY) }

func openRegular(path string, mode int) (*os.File, error) {
	f, err := os.OpenFile(path, mode|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = &fs.PathError{Op: "open", Path: path, Err: errors.New("not a regular file")}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Absent is nil when nothing says that path should be there, or it is. An
// error means that it is, or is below, a link to something that isn't there,
// such as a disk that is not mounted, or that it can't be looked for.
func Absent(path string) error {
	for {
		_, err := os.Lstat(path)
		if err == nil {
			_, err = os.Stat(path)
			return err
		}
		if up := filepath.Dir(path); errors.Is(err, fs.ErrNotExist) && up != path {
			path = up
			continue
		}
		return err
	}
}

// Rewrite replaces the content of the file at path by what edit makes of it,
// and keeps its owner and mode. It follows no link.
func Rewrite(path string, edit func([]byte) ([]byte, error)) error {
	tmp, err := rewritten(path, edit)
	if err != nil || tmp == "" {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	SyncDir(filepath.Dir(path))
	return nil
}

// CheckRewrite is Rewrite without its last step: it reports why that would
// fail and changes nothing.
func CheckRewrite(path string, edit func([]byte) ([]byte, error)) error {
	tmp, err := rewritten(path, edit)
	if err != nil || tmp == "" {
		return err
	}
	return os.Remove(tmp)
}

// rewritten makes the file that Rewrite puts in place of the one at path, and
// answers its name, "" when edit changes nothing.
func rewritten(path string, edit func([]byte) ([]byte, error)) (string, error) {
	old, err := openRegular(path, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer old.Close()
	fi, err := old.Stat()
	if err != nil {
		return "", err
	}
	was, err := io.ReadAll(old)
	if err != nil {
		return "", err
	}
	raw, err := edit(was)
	if err != nil || bytes.Equal(raw, was) {
		return "", err
	}
	// A file made immutable can't be replaced either.
	w, err := openRegular(path, os.O_WRONLY)
	if err != nil {
		return "", err
	}
	w.Close()
	f, err := os.CreateTemp(filepath.Dir(path), ".rewrite-*")
	if err != nil {
		return "", err
	}
	err = fillSynced(f, func(f *os.File) error {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			if err := fchown(f, int(st.Uid), int(st.Gid)); err != nil {
				return err
			}
		}
		if err := f.Chmod(fi.Mode().Perm()); err != nil {
			return err
		}
		_, err := f.Write(raw)
		return err
	})
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// commit fills the open temp file f, fsyncs and closes it, renames it to
// path and fsyncs path's folder. The caller removes f on an error.
func commit(f *os.File, path string, fill func(*os.File) error) error {
	err := fillSynced(f, fill)
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	SyncDir(filepath.Dir(path))
	return nil
}

// fillSynced fills the open temp file f, fsyncs and closes it.
func fillSynced(f *os.File, fill func(*os.File) error) error {
	err := fill(f)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// SyncDir fsyncs a folder so the renames and removals in it are durable.
// Best effort: some filesystems refuse to sync a folder, and the files
// themselves are already synced.
func SyncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
