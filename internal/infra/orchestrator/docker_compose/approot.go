package dockercompose

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	git "github.com/go-git/go-git/v5"
	"golang.org/x/sys/unix"
)

// A container can have the app's folder mounted and change anything in it at
// any time, also between two steps of the agent. What is here works on the
// folder through an os.Root, so that a link put in the place of a file or
// folder never leads the agent out of it.

// errOutside is a path in the app's folder that leads out of it.
var errOutside = errors.New("it is, or is in, a link that leads out of the app's folder")

// errTaken is why a file is not put back: what the app made stays.
var errTaken = errors.New("the app made another file there meanwhile")

// inFolder is where the file rel of the folder dir is, which has links
// followed: the file need not exist. It is for the files a user can have made
// links; by the time it is used it may be a link again.
func inFolder(dir, rel string) (string, error) {
	top, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	path, err := followed(filepath.Join(top, rel), 40)
	if err != nil {
		return "", err
	}
	in, err := filepath.Rel(top, path)
	if err != nil || !filepath.IsLocal(in) {
		return "", errOutside
	}
	return in, nil
}

// followed is filepath.EvalSymlinks for a path that need not exist, of at most
// so many links.
func followed(path string, links int) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if err == nil || !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return real, err
	}
	dir, err := followed(filepath.Dir(path), links)
	if err != nil {
		return "", err
	}
	path = filepath.Join(dir, filepath.Base(path))
	to, err := os.Readlink(path)
	if err != nil {
		return path, nil // there is nothing
	}
	if links == 0 {
		return "", syscall.ELOOP
	}
	if !filepath.IsAbs(to) {
		to = filepath.Join(dir, to)
	}
	return followed(to, links-1)
}

// openSource opens source/, or the folder one is made in.
func openSource(srcDir string) (*os.Root, error) {
	app, err := os.OpenRoot(filepath.Dir(srcDir))
	if err != nil {
		return nil, err
	}
	defer app.Close()
	return app.OpenRoot(filepath.Base(srcDir))
}

// checkClone refuses a source/.git that is not a folder in source/, before
// go-git, which works by path, follows it into somebody else's repository: a
// link, or a file that names another folder. None at all is fine.
func checkClone(app *os.Root) error {
	info, err := app.Lstat(filepath.Join(sourceDirRel, git.GitDirName))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && info.IsDir() {
		return nil
	}
	return errSource("Winterflow can't use the app's source folder: it or the .git in it is a link or a file, or can't be read, so nothing was changed. Put the folder back, or remove what is in its place, and try again.")
}

// openRepo opens the clone in source/.
func openRepo(dir string) (*git.Repository, error) {
	app, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer app.Close()
	if err := checkClone(app); err != nil {
		return nil, err
	}
	return git.PlainOpen(filepath.Join(dir, sourceDirRel))
}

// openFound opens the file or folder rel as it is found there, and no link:
// os.Root follows those that stay inside.
func openFound(root *os.Root, rel string, flag int) (*os.File, fs.FileInfo, error) {
	found, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, err
	}
	if !found.Mode().IsRegular() && !found.IsDir() {
		return nil, nil, errTaken
	}
	// Should it be a named pipe by now, this does not wait for its other end.
	f, err := root.OpenFile(rel, flag|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !os.SameFile(info, found) {
		err = errTaken
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// openRegular is openFound for a regular file.
func openRegular(root *os.Root, rel string, flag int) (*os.File, fs.FileInfo, error) {
	f, info, err := openFound(root, rel, flag)
	if err == nil && !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, &fs.PathError{Op: "open", Path: rel, Err: syscall.EISDIR}
	}
	return f, info, err
}

// chown is a variable for the tests.
var chown = (*os.File).Chown

// ownAs gives the file or folder rel, made anew, the mode of the one it stands
// for, and its owner as far as the agent may.
func ownAs(root *os.Root, rel string, was fs.FileInfo) error {
	f, _, err := openFound(root, rel, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chmod(was.Mode()); err != nil {
		return err
	}
	if st, ok := was.Sys().(*syscall.Stat_t); ok && chown(f, int(st.Uid), int(st.Gid)) == nil {
		_ = f.Chmod(was.Mode()) // a change of owner can clear bits of it
	}
	return nil
}

// writeCopy makes the file rel with what from holds, which only the agent can
// read and which is on the disk when it returns.
func writeCopy(root *os.Root, rel string, from io.Reader) error {
	return writeNew(root, rel, from, 0o600)
}

func writeNew(root *os.Root, rel string, from io.Reader, perm fs.FileMode) error {
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	err = fill(f, from)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(rel)
	}
	return err
}

// fill writes from to f, on the disk when it returns.
func fill(f *os.File, from io.Reader) error {
	if _, err := io.Copy(f, from); err != nil {
		return err
	}
	return f.Sync()
}

// replaceFile is fsutil.WriteFile in an app's folder. Its callers hold a lock.
func replaceFile(root *os.Root, rel string, data []byte, perm fs.FileMode) error {
	tmp := rel + ".tmp"
	err := root.Remove(tmp) // a crash left it
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		err = writeNew(root, tmp, bytes.NewReader(data), perm)
	}
	if err == nil {
		if err = root.Rename(tmp, rel); err != nil {
			_ = root.Remove(tmp)
		}
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(rel), pathless(err))
	}
	if dir, err := root.Open(filepath.Dir(rel)); err == nil {
		_ = dir.Sync() // best effort, as fsutil.SyncDir
		_ = dir.Close()
	}
	return nil
}

// overwriteFile writes what from holds into the open file f. It is a variable
// for the tests.
var overwriteFile = func(f, from *os.File) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	return fill(f, from)
}

// sameContent reports whether two regular files hold the same.
func sameContent(root *os.Root, a, b string) bool {
	fa, infoA, err := openRegular(root, a, os.O_RDONLY)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, infoB, err := openRegular(root, b, os.O_RDONLY)
	if err != nil {
		return false
	}
	defer fb.Close()
	if infoA.Size() != infoB.Size() {
		return false
	}
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, errA := io.ReadFull(fa, bufA)
		m, errB := io.ReadFull(fb, bufB)
		if !bytes.Equal(bufA[:n], bufB[:m]) {
			return false
		}
		if errA != nil || errB != nil {
			ended := func(err error) bool { return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) }
			return ended(errA) && ended(errB)
		}
	}
}

// removeDir removes the folder rel if it is empty, and nothing that is not a
// folder, which os.Root.Remove would.
func removeDir(root *os.Root, rel string) {
	dir, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return
	}
	defer dir.Close()
	_ = unix.Unlinkat(int(dir.Fd()), filepath.Base(rel), unix.AT_REMOVEDIR)
}

// removeEmptyDirs removes rel if it is a folder with nothing but folders in
// it.
func removeEmptyDirs(root *os.Root, rel string) {
	if info, err := root.Lstat(rel); err != nil || !info.IsDir() {
		return
	}
	var dirs []string
	_ = fs.WalkDir(root.FS(), filepath.ToSlash(rel), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for _, d := range slices.Backward(dirs) {
		removeDir(root, d)
	}
}
