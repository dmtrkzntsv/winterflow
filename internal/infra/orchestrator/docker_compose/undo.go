package dockercompose

import (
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
	// undoPartRel is a copy in the making: what is in undoDirRel is whole.
	undoPartRel = ".winterflow/undo-part.tmp"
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
	root    *os.Root    // dir, nil until there is one
	created bool        // the save makes the app's folder: it goes as a whole
	files   []*keptFile // one of each rel, and each with a copy of its own
	// made are the folders that were not there.
	made  []string
	noGit bool // nor was .git
}

// keptFile is a file as it was.
type keptFile struct {
	rel  string
	path string      // the file itself: where rel leads when it is a link (inFolder)
	info fs.FileInfo // nil: there was none
	copy string
	// moved: copy is the file itself (another name of it, or it was moved
	// there), not a copy of it.
	moved bool
	link  string // where the link at path led; it has no copy, as an empty folder
	// touched says that the save wrote or removed it. Until then whatever is
	// there is the app's.
	touched bool
	gone    bool        // it was removed; something else may be there since (made)
	made    fs.FileInfo // what the save put there, as it left it; nil: it did not get to that
}

// newSaveUndo is made before the save or rollback changes anything outside
// source/. The caller holds the app's file lock.
func (r *Repository) newSaveUndo(appID string, created bool) (*saveUndo, error) {
	u := &saveUndo{dir: r.appDataDir(appID), created: created}
	// Absolute, as links are compared with it, and the data folder may not be.
	dir, err := filepath.Abs(u.dir)
	if err == nil {
		u.dir = dir
		u.root, err = os.OpenRoot(dir)
	}
	if err != nil {
		if !created {
			u = nil
		}
		return u, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	if created {
		return u, nil
	}
	kept, err := u.settle()
	if err != nil {
		u.close()
		return nil, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	if kept != "" {
		r.log.Warn("an earlier save did not finish; the files as they were before it are kept", "app_id", appID, "kept", kept)
	}
	_, err = u.root.Lstat(git.GitDirName)
	u.noGit = errors.Is(err, fs.ErrNotExist)
	u.folders(configRel)
	if u.noGit {
		return u, nil
	}
	// A commit that fails has changed the index.
	if err := u.own(gitIndexRel); err != nil {
		_ = u.discard()
		u.close()
		return nil, err
	}
	return u, nil
}

func (u *saveUndo) close() {
	if u != nil && u.root != nil {
		_ = u.root.Close()
	}
}

// folders records which of the folders rel is in are not there (a file in the
// place of one goes before).
func (u *saveUndo) folders(rel string) {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		at, err := inFolder(u.dir, dir)
		if err != nil {
			continue // the save is refused (copyOf)
		}
		if info, err := u.root.Lstat(at); err != nil || !info.IsDir() {
			u.made = append(u.made, at)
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
	// With the copies, the folder is on the disk before a file is written.
	if dir, err := u.root.Open(undoDirRel); err == nil {
		_ = dir.Sync() // best effort, as fsutil.SyncDir
		_ = dir.Close()
	}
	return nil
}

// settle deals with the copies an interrupted save or rollback left. Those its
// files still match go: it had not written them, or wrote nothing new. The
// others are set aside and not put back, as since then another change, or the
// app itself, may have written the file.
func (u *saveUndo) settle() (kept string, err error) {
	// git's index is no file of the app's, and the next commit makes it anew.
	for _, rel := range []string{undoPartRel, filepath.Join(undoDirRel, gitIndexRel)} {
		if err := u.root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", err
		}
	}
	var same []string
	_ = fs.WalkDir(u.root.FS(), undoDirRel, func(copy string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(undoDirRel, copy)
		if err != nil {
			return nil
		}
		path, err := inFolder(u.dir, rel)
		if err != nil {
			return nil
		}
		was, err := u.root.Lstat(copy)
		now, nerr := u.root.Lstat(path)
		if err == nil && nerr == nil && (os.SameFile(was, now) || sameContent(u.root, copy, path)) {
			same = append(same, copy)
		}
		return nil
	})
	for _, copy := range same {
		if err := u.root.Remove(copy); err != nil {
			return "", err
		}
	}
	return setAside(u.root, undoDirRel)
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

// drop forgets k, as another entry takes its place.
func (u *saveUndo) drop(k *keptFile) {
	u.files = slices.DeleteFunc(u.files, func(other *keptFile) bool { return other == k })
}

// copyRel is where the copy of the file rel goes: the same place each time,
// and none that the copy of another file has, also where the filesystem takes
// two spellings of a name for one.
func (u *saveUndo) copyRel(rel string) string {
	if k := u.find(rel); k != nil && k.copy != "" {
		return k.copy
	}
	name := filepath.Join(undoDirRel, rel)
	at := name
	for n := 2; slices.ContainsFunc(u.files, func(k *keptFile) bool { return strings.EqualFold(k.copy, at) }); n++ {
		at = fmt.Sprintf("%s~%d", name, n)
	}
	return at
}

// writing is called right before the save writes the file rel: it has what the
// app wrote there since keep, too.
func (u *saveUndo) writing(rel string) error {
	if u.created {
		return nil
	}
	k := u.find(rel)
	if k == nil { // it was a folder, or a link (gitRestore)
		if err := u.keep(rel); err != nil {
			return err
		}
		if k = u.find(rel); k == nil {
			return nil // a folder, which the save can't write
		}
	}
	if k.touched {
		// It is the app's again if the app made one since the save removed it, or
		// wrote to the save's.
		if k.made == nil && !k.gone || k.made != nil && k.own() {
			return nil
		}
		now, err := u.root.Lstat(k.path)
		if err != nil || !now.Mode().IsRegular() || k.made != nil && sameWrite(now, k.made) {
			return nil
		}
	}
	if ok, err := u.refresh(k); !ok || err != nil {
		return err
	}
	// Another name of the same file, by a link or a hard link, is written with
	// it: what it has after this is not the app's any more. Only those seen as
	// such are looked at again, as a save can have many files; one that became
	// another name since is found when its turn comes (refresh).
	for _, other := range u.files {
		if other == k || other.touched || !k.sameAs(other.path, other.info) {
			continue
		}
		if ok, err := u.refresh(other); err != nil {
			return err
		} else if ok && k.sameAs(other.path, other.info) {
			other.touched = true
		}
	}
	if k.moved { // writing into it would change what is kept
		if err := u.root.Remove(k.path); err != nil {
			return err
		}
	}
	k.touched = true
	// In the order they were written: of two copies of one file, the later one
	// has the app's last content and is to be put back last.
	u.drop(k)
	u.files = append(u.files, k)
	return nil
}

// sameAs reports whether writing k writes the file info at path too.
func (k *keptFile) sameAs(path string, info fs.FileInfo) bool {
	return path == k.path || info != nil && (!k.moved && !k.gone && k.info != nil && os.SameFile(info, k.info) || k.made != nil && os.SameFile(info, k.made))
}

// refresh copies the file again if the app changed it since. It is not ok when
// there is a folder now, or a file that the save wrote by another name: the
// copy of that one is the app's.
func (u *saveUndo) refresh(k *keptFile) (ok bool, err error) {
	path, err := inFolder(u.dir, k.rel)
	if err != nil {
		return false, errUnreadable(k.rel, err)
	}
	now, _ := u.root.Lstat(path)
	if path == k.path && (now == nil) == (k.info == nil) && (now == nil || sameFile(now, k.info)) {
		return true, nil
	}
	for _, other := range u.files {
		// As the save left it, or it is the app's.
		if other.touched && now != nil && (other.made != nil && sameWrite(now, other.made) || other.own() && path == other.path) {
			k.path = path
			return false, nil
		}
	}
	fresh, err := u.copyOf(k.rel)
	if err != nil || fresh == nil {
		return false, err
	}
	*k = *fresh
	return true, nil
}

// write makes the file rel with what from holds.
func (u *saveUndo) write(rel string, perm fs.FileMode, from io.Reader) error {
	f, err := u.create(rel, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, from)
	// Writing leaves a file that was there its mode. The executable bit is
	// added, but one set on the server is not taken away.
	info, serr := f.Stat()
	if serr == nil && perm&0o100 != 0 && info.Mode()&0o100 == 0 && f.Chmod(info.Mode()|0o111) == nil {
		info, serr = f.Stat()
	}
	if k := u.find(rel); k != nil && serr == nil {
		u.record(k.path, info)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// record notes what the save, or the undo, put at path. Other names of that
// file have it too.
func (u *saveUndo) record(path string, info fs.FileInfo) {
	for _, k := range u.files {
		if k.touched && (k.path == path || k.made != nil && os.SameFile(k.made, info) ||
			k.info != nil && !k.gone && !k.moved && os.SameFile(k.info, info)) {
			k.made = info
		}
	}
}

// own reports whether k is one of the agent's own files: they are written in
// more than one place, and the app has no say on them.
func (k *keptFile) own() bool {
	return strings.HasPrefix(k.rel, filepath.Dir(configRel)+"/") || k.rel == gitignoreRel || k.rel == gitIndexRel
}

// isMade reports whether what is at the place of k is what the save put there,
// and the app did not change it.
func (k *keptFile) isMade(now fs.FileInfo) bool {
	return k.own() && now.Mode().IsRegular() || k.made != nil && sameFile(now, k.made)
}

// isLink reports whether there is a link at rel.
func (u *saveUndo) isLink(rel string) bool {
	info, err := os.Lstat(filepath.Join(u.dir, rel))
	return err == nil && info.Mode().Type() == fs.ModeSymlink
}

// create opens the file rel, emptied, for the save to write. A file that is
// there keeps its mode, as a container may have that very file mounted. All
// that is done to the file is done to what this returns, not to its path.
func (u *saveUndo) create(rel string, perm fs.FileMode) (*os.File, error) {
	if err := u.writing(rel); err != nil {
		return nil, err
	}
	var path string
	if k := u.find(rel); k != nil {
		path = k.path
	} else {
		var err error
		if path, err = inFolder(u.dir, rel); err != nil {
			return nil, fmt.Errorf("%s: %w", rel, pathless(err))
		}
	}
	if err := u.root.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if _, err := u.root.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		f, err := u.root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err != nil {
			return nil, err
		}
		if info, err := f.Stat(); err == nil {
			u.record(path, info)
		}
		return f, nil
	}
	f, info, err := openRegular(u.root, path, os.O_WRONLY)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel, pathless(err))
	}
	u.record(path, info) // from here on it is the save's, also if that fails
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// sameFile reports whether a file is as it was seen.
func sameFile(now, was fs.FileInfo) bool {
	return sameWrite(now, was) && now.Mode() == was.Mode()
}

// sameWrite is sameFile for what is in the file: its mode may be another.
func sameWrite(now, was fs.FileInfo) bool {
	return os.SameFile(now, was) && now.Size() == was.Size() && now.ModTime().Equal(was.ModTime())
}

// linkFile is a variable for the tests.
var linkFile = (*os.Root).Link

// copyOf copies the file rel, nil for what is none (a folder). One that can't
// be read gets a second name.
func (u *saveUndo) copyOf(rel string) (*keptFile, error) {
	path, err := inFolder(u.dir, rel)
	if err != nil {
		return nil, errUnreadable(rel, err)
	}
	k := &keptFile{rel: rel, path: path} // writing to a link that leads nowhere makes the file there
	info, err := u.root.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return k, nil
	}
	if err != nil {
		return nil, errUnreadable(rel, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	k.info, k.copy = info, u.copyRel(rel)
	if err := u.root.MkdirAll(filepath.Dir(k.copy), 0o700); err != nil {
		return nil, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	if err := u.root.Remove(k.copy); err != nil && !errors.Is(err, fs.ErrNotExist) { // an older one
		return nil, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	from, opened, err := openRegular(u.root, path, os.O_RDONLY)
	if err != nil {
		if linkFile(u.root, path, k.copy) != nil {
			return nil, errUnreadable(rel, err)
		}
		if kept, lerr := u.root.Lstat(k.copy); lerr != nil || !os.SameFile(kept, info) {
			return nil, errUnreadable(rel, err)
		}
		k.moved = true
		return k, nil
	}
	defer from.Close()
	k.info = opened
	err = u.root.Remove(undoPartRel)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		err = writeCopy(u.root, undoPartRel, from)
	}
	if err == nil {
		err = u.root.Rename(undoPartRel, k.copy)
	}
	if err != nil {
		return nil, fmt.Errorf("prepare the save: copy %s: %w", rel, pathless(err))
	}
	return k, nil
}

// remove takes a file away for a save, as os.Remove does, but so that it can
// come back: by a rename, which needs no right to read it and keeps its owner.
// What undo has of the file already is replaced, unless what goes is the
// save's own.
func (u *saveUndo) remove(rel string) error {
	// A link itself goes, not what it leads to.
	dir, err := inFolder(u.dir, filepath.Dir(rel))
	if err != nil {
		return fmt.Errorf("%s: %w", rel, pathless(err))
	}
	path := filepath.Join(dir, filepath.Base(rel))
	info, err := u.root.Lstat(path)
	if err != nil {
		return err
	}
	if u.created {
		return u.root.Remove(path)
	}
	had := u.find(rel)
	if had != nil && had.touched {
		if !had.gone && had.path != path { // it was written by a link, which the app made since
			return fmt.Errorf("%s: %w", rel, errTaken)
		}
		if had.isMade(info) {
			if err := u.root.Remove(path); err != nil {
				return err
			}
			had.gone, had.made = true, nil
			return nil
		}
	}
	k := &keptFile{rel: rel, path: path, info: info, moved: true, touched: true, gone: true}
	if info.IsDir() { // only an empty one goes
		if err := u.root.Remove(path); err != nil {
			return err
		}
	} else if info.Mode().Type() == fs.ModeSymlink {
		if k.link, err = u.root.Readlink(path); err != nil {
			return err
		}
		if err := u.root.Remove(path); err != nil {
			return err
		}
	} else {
		k.copy = u.copyRel(rel)
		if err := u.root.MkdirAll(filepath.Dir(k.copy), 0o700); err != nil {
			return err
		}
		if err := u.root.Rename(path, k.copy); err != nil { // the file may be on another disk
			if k, err = u.copyOf(rel); err != nil {
				return err
			}
			if k == nil {
				return u.root.Remove(path)
			}
			if err := u.root.Remove(path); err != nil {
				_ = u.root.Remove(k.copy)
				return err
			}
			k.touched, k.gone = true, true
		}
	}
	if had != nil {
		if had.copy != "" && had.copy != k.copy {
			_ = u.root.Remove(had.copy)
		}
		u.drop(had)
	}
	u.files = append(u.files, k)
	return nil
}

// symlink makes rel the link to, in the place of a file or link that is there.
func (u *saveUndo) symlink(to, rel string) error {
	u.folders(rel)
	dir, err := inFolder(u.dir, filepath.Dir(rel))
	if err != nil {
		return fmt.Errorf("%s: %w", rel, pathless(err))
	}
	path := filepath.Join(dir, filepath.Base(rel))
	if err := u.remove(rel); errors.Is(err, fs.ErrNotExist) {
		had := u.find(rel)
		if had != nil && had.touched && !had.gone {
			return fmt.Errorf("%s: %w", rel, errTaken) // the app took away what the save wrote
		}
		if had == nil || !had.touched {
			u.drop(had)
			u.files = append(u.files, &keptFile{rel: rel, path: path, touched: true})
		}
	} else if err != nil {
		return err
	}
	if err := u.root.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := u.root.Symlink(to, path); err != nil {
		return err
	}
	if info, err := u.root.Lstat(path); err == nil {
		u.record(path, info)
	}
	return nil
}

// discard removes the copies: the save was committed, or is undone.
func (u *saveUndo) discard() error {
	if u.created {
		return nil
	}
	return u.root.RemoveAll(undoDirRel)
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
		if k.touched && k.info == nil && (k.made != nil || k.own()) {
			info, err := u.root.Lstat(k.path)
			if err == nil && !k.isMade(info) {
				err = errTaken
			} else if err == nil {
				err = u.root.Remove(k.path)
			}
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				fail(k.rel, err)
			}
		}
	}
	if u.noGit {
		fail(git.GitDirName, u.root.RemoveAll(git.GitDirName))
	}
	slices.SortFunc(u.made, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, rel := range u.made {
		if rel != filepath.Dir(undoDirRel) { // until the copies are gone
			removeDir(u.root, rel) // not with the app's files in it, nor a file
		}
	}
	// Folders go back before what was in them, the outer ones, which went
	// last, first.
	var folders, files []*keptFile
	for _, k := range u.files {
		if k.gone && k.info != nil && k.info.IsDir() {
			folders = append(folders, k)
		} else {
			files = append(files, k)
		}
	}
	slices.Reverse(folders)
	for _, k := range append(folders, files...) {
		switch {
		case k.info == nil:
		case !k.touched:
			if err := u.root.Remove(k.copy); err != nil && !errors.Is(err, fs.ErrNotExist) {
				fail(k.rel, err)
			}
		default:
			err := u.putBack(k)
			fail(k.rel, err)
			// Another name of the file has it now too.
			if info, lerr := u.root.Lstat(k.path); err == nil && lerr == nil && k.made != nil {
				u.record(k.path, info)
			}
		}
	}
	if len(failed) > 0 {
		return keptAside(errors.Join(failed...), u.root, undoDirRel)
	}
	if err := u.discard(); err != nil {
		return pathless(err)
	}
	if slices.Contains(u.made, filepath.Dir(undoDirRel)) {
		removeDir(u.root, filepath.Dir(undoDirRel))
	}
	return nil
}

// putBack makes a file what it was, unless the app changed it after the save
// did. One the save wrote into is written the same way, as a container may
// have that very file mounted and would not see another that takes its name;
// if that fails (a full disk), the copy takes its place, which needs no space.
func (u *saveUndo) putBack(k *keptFile) error {
	now, err := u.root.Lstat(k.path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		now = nil
	} else if err != nil {
		return err
	}
	if k.gone {
		if now != nil {
			if !k.isMade(now) {
				if k.link == "" && !k.info.IsDir() && sameContent(u.root, k.path, k.copy) {
					return u.root.Remove(k.copy)
				}
				return errTaken
			}
			if err := u.root.Remove(k.path); err != nil {
				return err
			}
			now = nil
		}
		if err := u.root.MkdirAll(filepath.Dir(k.path), 0o755); err != nil {
			return err
		}
	} else if now != nil && !now.Mode().IsRegular() {
		return errTaken
	}
	if k.link != "" {
		return taken(u.root.Symlink(k.link, k.path))
	}
	if k.info.IsDir() {
		if err := u.root.Mkdir(k.path, 0o755); err != nil {
			return taken(err)
		}
		return ownAs(u.root, k.path, k.info)
	}
	was := k.info
	if now != nil && !k.own() {
		if k.made == nil && !k.moved { // the save never wrote it
			return u.root.Remove(k.copy)
		}
		if k.made == nil || !sameWrite(now, k.made) && !sameContent(u.root, k.path, k.copy) {
			return errTaken
		}
		if now.Mode() != k.made.Mode() {
			was = withMode{k.info, now.Mode()} // that is the app's
		}
	}
	if !k.moved {
		// The agent's own files are always replaced: they are read without a lock.
		own := k.own() && k.rel != gitignoreRel
		if now != nil && (os.SameFile(now, k.info) || own || sameContent(u.root, k.path, k.copy)) {
			done, left, err := u.writeBack(k, now, was, !own)
			if done {
				return err
			}
			now = left
			if !own {
				u.record(k.path, left) // half written, by its other names too
			}
		}
		if err := ownAs(u.root, k.copy, was); err != nil {
			return err
		}
	}
	return u.place(k, now, was)
}

// place moves the copy of k to its place, where now is, or nothing if that is
// nil.
func (u *saveUndo) place(k *keptFile, now, was fs.FileInfo) error {
	at, err := u.root.Lstat(k.path)
	var replaced error
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		// A link, unlike a rename, replaces nothing. Some filesystems have none.
		err := u.root.Link(k.copy, k.path)
		if err == nil {
			return u.root.Remove(k.copy)
		}
		if errors.Is(err, fs.ErrExist) {
			return errTaken
		}
		replaced = u.root.Rename(k.copy, k.path)
	case err != nil:
		return err
	case !k.own() && (now == nil || !sameFile(at, now)):
		return errTaken
	default:
		replaced = u.root.Rename(k.copy, k.path)
	}
	if !errors.Is(replaced, syscall.EXDEV) {
		return replaced
	}
	if err := u.root.Remove(k.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	from, _, err := openRegular(u.root, k.copy, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer from.Close()
	if err := writeCopy(u.root, k.path, from); err != nil {
		return taken(err)
	}
	if err := ownAs(u.root, k.path, was); err != nil {
		return err
	}
	return u.root.Remove(k.copy)
}

// taken is err, errTaken when something was there already.
func taken(err error) error {
	if errors.Is(err, fs.ErrExist) {
		return errTaken
	}
	return err
}

// withMode is a file as it was but for its mode.
type withMode struct {
	fs.FileInfo
	mode fs.FileMode
}

func (w withMode) Mode() fs.FileMode { return w.mode }

// writeBack gives the file that is at its place, as now has it, its content,
// when it has not got it and write allows that, and its mode, all on the file
// it opened. It is not done when the copy is to take the place of the file,
// which is then as left has it.
func (u *saveUndo) writeBack(k *keptFile, now, was fs.FileInfo, write bool) (done bool, left fs.FileInfo, err error) {
	same, flag := sameContent(u.root, k.path, k.copy), os.O_RDONLY
	if !same {
		if !write {
			return false, now, nil
		}
		flag = os.O_WRONLY
	}
	f, opened, err := openRegular(u.root, k.path, flag)
	if err != nil {
		return false, now, nil
	}
	defer f.Close()
	if !same {
		if !sameFile(opened, now) {
			return true, nil, errTaken // just now
		}
		from, _, err := openRegular(u.root, k.copy, os.O_RDONLY)
		if err != nil {
			return true, nil, err
		}
		defer from.Close()
		werr := overwriteFile(f, from)
		if opened, err = f.Stat(); err != nil {
			return true, nil, err
		}
		if werr != nil {
			return false, opened, nil
		}
	}
	if opened.Mode() != was.Mode() {
		if err := f.Chmod(was.Mode()); err != nil {
			return true, nil, err
		}
	}
	// Else the content is in a file that is not there any more.
	if at, err := u.root.Lstat(k.path); err != nil || !os.SameFile(at, opened) {
		return true, nil, errTaken
	}
	return true, nil, u.root.Remove(k.copy)
}

// setAside moves the folder rel of files that were not put back to one of its
// own, which nothing deletes; "" when there are none.
func setAside(root *os.Root, rel string) (string, error) {
	removeEmptyDirs(root, rel)
	if _, err := root.Lstat(rel); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	to := filepath.Join(filepath.Dir(undoDirRel), unsavedPrefix+time.Now().UTC().Format("20060102-150405.000000000")+unsavedSuffix)
	if err := root.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return "", err
	}
	return to, root.Rename(rel, to)
}

// keptAside sets the files of a failed undo aside and has its error say where.
func keptAside(err error, root *os.Root, rel string) error {
	to, serr := setAside(root, rel)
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
	if errors.Is(err, errOutside) {
		return fmt.Errorf("Winterflow doesn't change the app's file %s: %w. Put a file in the place of the link and try again.", rel, err)
	}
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

// unsavedWarnings names the folders setAside made.
func unsavedWarnings(dir string) []string {
	own := filepath.Dir(undoDirRel)
	entries, _ := os.ReadDir(filepath.Join(dir, own))
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), unsavedPrefix) && strings.HasSuffix(e.Name(), unsavedSuffix) {
			out = append(out, fmt.Sprintf("An earlier save of this app may not have finished. The files as they were before it are in %s in the app's folder on the server. Take what you need from there, then remove that folder.",
				filepath.Join(own, e.Name())))
		}
	}
	return out
}

// withoutDir is err with the files of the app folder dir named as the app's
// editor knows them, whatever wrote the message.
func withoutDir(err error, dir string) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if abs, aerr := filepath.Abs(dir); aerr == nil { // the undo's
		text = strings.ReplaceAll(text, abs+string(filepath.Separator), "")
		text = strings.ReplaceAll(text, abs, "the app's folder")
	}
	text = strings.ReplaceAll(text, dir+string(filepath.Separator), "")
	text = strings.ReplaceAll(text, dir, "the app's folder")
	if text == err.Error() {
		return err
	}
	return &dirlessError{text: text, err: err}
}

type dirlessError struct {
	text string
	err  error
}

func (e *dirlessError) Error() string { return e.text }
func (e *dirlessError) Unwrap() error { return e.err }
