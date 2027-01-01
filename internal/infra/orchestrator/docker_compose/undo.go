package dockercompose

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	git "github.com/go-git/go-git/v5"
)

const (
	// undoDirRel holds the files a save or rollback is about to change or
	// remove as they were, under their own names, for as long as it may still
	// fail before its commit. Only the agent reads it (they may be secrets),
	// and no commit takes it in (tempArtifacts).
	undoDirRel = ".winterflow/undo.tmp"
	// unsavedPrefix and unsavedSuffix make the name, in .winterflow/, of a
	// folder with files that could not be put back (setAside).
	unsavedPrefix, unsavedSuffix = "unsaved-", ".tmp"
	gitIndexRel                  = git.GitDirName + "/index"
)

// saveUndo puts an app's folder back the way it was before a save or rollback
// that failed before its commit (sourceUndo does so for the clone in source/).
// It knows the files it wrote, as they were right before that, and touches no
// other: the running app writes to its own folder, so the last commit's files
// are not the ones to go back to. The copies are made before anything is
// written, so that one that can't be made (a full disk, a file of another
// user) refuses the save while nothing was touched. It is in memory only: what
// a crash leaves of the copies is set aside by the next one.
//
// That of a save that makes the app's folder keeps nothing. A nil one is that
// of a save that did not get to the files outside source/.
type saveUndo struct {
	dir     string
	created bool // the save makes the app's folder: it goes as a whole
	files   []*keptFile
	// made are the folders that were not there.
	made  []string
	noGit bool // nor was .git
}

// keptFile is a file as it was.
type keptFile struct {
	rel  string
	path string      // the file itself: where rel leads when it is a link
	info fs.FileInfo // nil: there was none
	copy string
	// moved: copy is the file itself (another name of it, or it was moved
	// there), not a copy of it.
	moved bool
	link  string // where the link at path led; it has no copy, as an empty folder
	// touched says that the save wrote or removed it. Until then whatever is
	// there is the app's.
	touched bool
	gone    bool // it was removed, and nothing written in its place
}

// newSaveUndo is made before the save or rollback changes anything outside
// source/. The caller holds the app's file lock.
func (r *Repository) newSaveUndo(appID string, created bool) (*saveUndo, error) {
	u := &saveUndo{dir: r.appDataDir(appID), created: created}
	if created {
		return u, nil
	}
	kept, err := setAside(u.dir, undoDirRel)
	if err != nil {
		return nil, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	if kept != "" {
		r.log.Warn("an earlier save did not finish; the files as they were before it are kept", "app_id", appID, "kept", kept)
	}
	_, err = os.Lstat(filepath.Join(u.dir, git.GitDirName))
	u.noGit = errors.Is(err, fs.ErrNotExist)
	u.folders(configRel)
	if u.noGit {
		return u, nil
	}
	// A commit that fails has changed the index.
	if err := u.own(gitIndexRel); err != nil {
		_ = u.discard()
		return nil, err
	}
	return u, nil
}

// folders records which of the folders rel is in are not there (a file in the
// place of one goes before).
func (u *saveUndo) folders(rel string) {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if info, err := os.Stat(filepath.Join(u.dir, dir)); err != nil || !info.IsDir() {
			u.made = append(u.made, dir)
		}
	}
}

// keep copies the files the save is going to write as they are now.
func (u *saveUndo) keep(rels ...string) error {
	if u.created {
		return nil
	}
	for _, rel := range rels {
		if u.find(rel) != nil {
			continue
		}
		u.folders(rel)
		k, err := u.copyOf(rel)
		if err != nil {
			return err
		}
		if k != nil {
			u.files = append(u.files, k)
		}
	}
	return nil
}

// own is keep for files that only the agent writes, in more than one place.
func (u *saveUndo) own(rels ...string) error {
	if err := u.keep(rels...); err != nil {
		return err
	}
	for _, rel := range rels {
		if k := u.find(rel); k != nil {
			k.touched = true
		}
	}
	return nil
}

func (u *saveUndo) find(rel string) *keptFile {
	i := slices.IndexFunc(u.files, func(k *keptFile) bool { return k.rel == rel })
	if i < 0 {
		return nil
	}
	return u.files[i]
}

// writing is called right before the save writes the file rel: it has what the
// app wrote there since keep, too.
func (u *saveUndo) writing(rel string) error {
	if u.created {
		return nil
	}
	k := u.find(rel)
	if k == nil || k.touched {
		return nil // a folder (keep), which the save can't write
	}
	now, _ := os.Stat(k.path)
	if (now == nil) != (k.info == nil) || now != nil && !sameFile(now, k.info) {
		fresh, err := u.copyOf(rel)
		if err != nil {
			return err
		}
		if fresh == nil {
			return nil
		}
		*k = *fresh
	}
	if k.moved { // writing into it would change what is kept
		if err := os.Remove(k.path); err != nil {
			return err
		}
	}
	k.touched = true
	return nil
}

// sameFile reports whether a file is as it was seen.
func sameFile(now, was fs.FileInfo) bool {
	return os.SameFile(now, was) && now.Size() == was.Size() && now.Mode() == was.Mode() && now.ModTime().Equal(was.ModTime())
}

// linkFile is a variable for the tests.
var linkFile = os.Link

// copyOf copies the file rel, nil for what is none (a folder). One that can't
// be read gets a second name.
func (u *saveUndo) copyOf(rel string) (*keptFile, error) {
	k := &keptFile{rel: rel, path: filepath.Join(u.dir, rel)}
	info, err := os.Stat(k.path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		// Writing to a link that leads nowhere makes the file there.
		if to, err := os.Readlink(k.path); err == nil {
			if !filepath.IsAbs(to) {
				to = filepath.Join(filepath.Dir(k.path), to)
			}
			k.path = to
		}
		return k, nil
	}
	if err != nil {
		return nil, errUnreadable(rel, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	if k.path, err = filepath.EvalSymlinks(k.path); err != nil {
		return nil, errUnreadable(rel, err)
	}
	k.info, k.copy = info, filepath.Join(u.dir, undoDirRel, rel)
	if err := os.MkdirAll(filepath.Dir(k.copy), 0o700); err != nil {
		return nil, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	if err := os.Remove(k.copy); err != nil && !errors.Is(err, fs.ErrNotExist) { // an older one
		return nil, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	from, err := os.Open(k.path)
	if err != nil {
		if linkFile(k.path, k.copy) != nil {
			return nil, errUnreadable(rel, err)
		}
		k.moved = true
		return k, nil
	}
	defer from.Close()
	if err := writeCopy(k.copy, from); err != nil {
		return nil, fmt.Errorf("prepare the save: copy %s: %w", rel, pathless(err))
	}
	return k, nil
}

// remove takes a file away for a save, as os.Remove does, but so that it can
// come back: by a rename, which needs no right to read it and keeps its owner.
func (u *saveUndo) remove(rel string) error {
	path := filepath.Join(u.dir, rel)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if u.created {
		return os.Remove(path)
	}
	k := &keptFile{rel: rel, path: path, info: info, copy: filepath.Join(u.dir, undoDirRel, rel), moved: true, touched: true, gone: true}
	if info.IsDir() { // only an empty one goes
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if info.Mode().Type() == fs.ModeSymlink {
		if k.link, err = os.Readlink(path); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(k.copy), 0o700); err != nil {
			return err
		}
		if err := os.Rename(path, k.copy); err != nil { // the file may be on another disk
			if k, err = u.copyOf(rel); err != nil {
				return err
			}
			if k == nil {
				return os.Remove(path)
			}
			if err := os.Remove(path); err != nil {
				_ = os.Remove(k.copy)
				return err
			}
			k.touched, k.gone = true, true
		}
	}
	u.files = append(u.files, k)
	return nil
}

// symlink makes rel the link to, in the place of a file or link that is there.
func (u *saveUndo) symlink(to, rel string) error {
	u.folders(rel)
	path := filepath.Join(u.dir, rel)
	if err := u.remove(rel); errors.Is(err, fs.ErrNotExist) {
		u.files = append(u.files, &keptFile{rel: rel, path: path, touched: true})
	} else if err != nil {
		return err
	} else if k := u.find(rel); k != nil {
		k.gone = false
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.Symlink(to, path)
}

// discard removes the copies: the save was committed, or is undone.
func (u *saveUndo) discard() error {
	if u.created {
		return nil
	}
	return os.RemoveAll(filepath.Join(u.dir, undoDirRel))
}

// restore puts the files back. One that fails keeps none of the others back:
// the error names each, and where it is kept.
func (u *saveUndo) restore() error {
	if u == nil {
		return nil
	}
	if u.created { // no half-saved app is ever listed
		return pathless(os.RemoveAll(u.dir))
	}
	var failed []error
	fail := func(rel string, err error) {
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", rel, pathless(err)))
		}
	}
	// What the save added goes first: it may be in the way of the others.
	for _, k := range u.files {
		if k.touched && k.info == nil {
			if err := os.Remove(k.path); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				fail(k.rel, err)
			}
		}
	}
	if u.noGit {
		fail(git.GitDirName, os.RemoveAll(filepath.Join(u.dir, git.GitDirName)))
	}
	slices.SortFunc(u.made, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, rel := range u.made {
		if rel != filepath.Dir(undoDirRel) { // until the copies are gone
			_ = syscall.Rmdir(filepath.Join(u.dir, rel)) // not with the app's files in it, nor a file
		}
	}
	for _, k := range u.files {
		switch {
		case k.info == nil:
		case !k.touched:
			if err := os.Remove(k.copy); err != nil && !errors.Is(err, fs.ErrNotExist) {
				fail(k.rel, err)
			}
		default:
			fail(k.rel, u.putBack(k))
		}
	}
	if len(failed) > 0 {
		return keptAside(errors.Join(failed...), u.dir, undoDirRel)
	}
	if err := u.discard(); err != nil {
		return pathless(err)
	}
	if slices.Contains(u.made, filepath.Dir(undoDirRel)) {
		_ = syscall.Rmdir(filepath.Join(u.dir, filepath.Dir(undoDirRel)))
	}
	return nil
}

// errTaken is why a file is not put back: what the app made stays.
var errTaken = errors.New("the app made another file there meanwhile")

// putBack makes a file what it was. One the save wrote into is written the
// same way, as a container may have that very file mounted and would not see
// another that takes its name; if that fails (a full disk), the copy takes its
// place, which needs no space.
func (u *saveUndo) putBack(k *keptFile) error {
	if k.gone {
		if _, err := os.Lstat(k.path); err == nil {
			if k.copy != "" && sameContent(k.path, k.copy) { // the lock, which sourceUndo put back
				return os.Remove(k.copy)
			}
			return errTaken
		}
		if err := os.MkdirAll(filepath.Dir(k.path), 0o755); err != nil {
			return err
		}
	}
	if k.link != "" {
		if err := os.Remove(k.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return os.Symlink(k.link, k.path)
	}
	if k.info.IsDir() {
		if err := os.Mkdir(k.path, 0o755); err != nil {
			return err
		}
		return ownAs(k.path, k.info)
	}
	if k.moved {
		return os.Rename(k.copy, k.path)
	}
	// The agent's own files are always replaced: they are read without a lock.
	own := strings.HasPrefix(k.rel, filepath.Dir(configRel)+"/") || k.rel == gitIndexRel
	now, err := os.Stat(k.path)
	if err == nil && now.Mode().IsRegular() && (sameContent(k.path, k.copy) || !own && overwriteFile(k.path, k.copy) == nil) {
		if now.Mode() != k.info.Mode() {
			if err := os.Chmod(k.path, k.info.Mode()); err != nil {
				return err
			}
		}
		return os.Remove(k.copy)
	}
	if err := ownAs(k.copy, k.info); err != nil {
		return err
	}
	if err := os.Rename(k.copy, k.path); !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := os.Remove(k.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	from, err := os.Open(k.copy)
	if err != nil {
		return err
	}
	defer from.Close()
	if err := writeCopy(k.path, from); err != nil {
		return err
	}
	if err := ownAs(k.path, k.info); err != nil {
		return err
	}
	return os.Remove(k.copy)
}

// ownAs gives a file made anew the mode of the one it stands for, and its
// owner as far as the agent may.
func ownAs(path string, was fs.FileInfo) error {
	if err := os.Chmod(path, was.Mode()); err != nil {
		return err
	}
	if st, ok := was.Sys().(*syscall.Stat_t); ok && os.Chown(path, int(st.Uid), int(st.Gid)) == nil {
		_ = os.Chmod(path, was.Mode()) // a change of owner can clear bits of it
	}
	return nil
}

// setAside moves the folder rel of files that were not put back to one of its
// own, which nothing deletes; "" when there are none.
func setAside(dir, rel string) (string, error) {
	from := filepath.Join(dir, rel)
	removeEmptyDirs(from)
	if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", nil
	}
	to := filepath.Join(filepath.Dir(undoDirRel), unsavedPrefix+time.Now().UTC().Format("20060102-150405.000000000")+unsavedSuffix)
	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(to)), 0o755); err != nil {
		return "", err
	}
	return to, os.Rename(from, filepath.Join(dir, to))
}

// keptAside sets the files of a failed undo aside and has its error say where.
func keptAside(err error, dir, rel string) error {
	to, serr := setAside(dir, rel)
	switch {
	case serr != nil:
		to = rel
	case to == "":
		return err
	}
	return fmt.Errorf("%w (kept in %s)", err, to)
}

// notUndone is the error of a save or rollback with that of its undo, which
// the user has to know about.
func (r *Repository) notUndone(appID string, err, undo error) error {
	if undo == nil {
		return err
	}
	r.log.Error("a failed change of an app could not be undone", "app_id", appID, "error", undo)
	sep := ". "
	if strings.HasSuffix(err.Error(), ".") {
		sep = " "
	}
	return fmt.Errorf("%w"+sep+"Not everything in the app's folder could be put back: %w", err, undo)
}

// errUnreadable is a file the save would change and can't keep a copy of.
func errUnreadable(rel string, err error) error {
	return fmt.Errorf("Winterflow can't read the app's file %s (%w), so nothing was changed. Let the agent's user read the file and try again.", rel, pathless(err))
}

// pathless is err without the host's path, which is nobody's business in the
// browser, when it is about one.
func pathless(err error) error {
	var path *fs.PathError
	var link *os.LinkError
	switch {
	case errors.As(err, &path):
		return path.Err
	case errors.As(err, &link):
		return link.Err
	}
	return err
}

// writeCopy makes the file path with what from holds, which only the agent can
// read and which is on the disk when it returns.
func writeCopy(path string, from io.Reader) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := fill(f, from); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// fill writes from to f and closes it, on the disk when it returns.
func fill(f *os.File, from io.Reader) error {
	_, err := io.Copy(f, from)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// overwriteFile writes what the file from holds into path, which exists. It is
// a variable for the tests.
var overwriteFile = func(path, from string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	return fill(f, src)
}

// sameContent reports whether two regular files hold the same.
func sameContent(a, b string) bool {
	fa, sizeA, err := openRegular(a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, sizeB, err := openRegular(b)
	if err != nil {
		return false
	}
	defer fb.Close()
	if sizeA != sizeB {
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

// openRegular opens path to read if it is a regular file; opening another
// kind (a named pipe) could wait forever.
func openRegular(path string) (*os.File, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fs.ErrInvalid
	}
	f, err := os.Open(path)
	return f, info.Size(), err
}

// removeEmptyDirs removes path if it is a folder with nothing but folders in
// it.
func removeEmptyDirs(path string) {
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		return
	}
	var dirs []string
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for _, d := range slices.Backward(dirs) {
		_ = os.Remove(d)
	}
}
