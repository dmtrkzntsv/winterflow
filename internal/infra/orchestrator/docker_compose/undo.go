package dockercompose

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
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

	"winterflow/internal/domain/command"
	"winterflow/pkg/logger"
)

const (
	// undoDirRel holds the files a save is about to change or remove as they
	// were, for as long as it may still fail before its commit; only the agent
	// reads it (they may be secrets). Its name is one of tempArtifacts, so no
	// commit takes it in.
	undoDirRel = ".winterflow/undo.tmp"
	// undoListName is the list, in undoDirRel, of what is kept (undoLine).
	undoListName = "list"
	// undoBesidePrefix starts the name of a copy that is kept beside its file,
	// because that is on another filesystem than undoDirRel. No commit
	// (neverCommitted) and no backup takes one in.
	undoBesidePrefix = ".winterflow-undo-"
	// unsavedPrefix and unsavedSuffix make the name, in .winterflow/, of a
	// folder with the files an interrupted save did not put back.
	unsavedPrefix, unsavedSuffix = "unsaved-", ".tmp"
	// restoreDirRel is where gitRestore prepares a file.
	restoreDirRel = ".winterflow/restore.tmp"
)

// saveUndo puts an app's folder back the way it was before a save that
// failed before its commit. It knows the files from before the save, not from
// the last commit: an app may have written to its own folder since, and a
// commit that can't be read doesn't matter. The copies are made before
// anything is written, so a full disk fails the save while nothing was
// touched, and can't keep the undo from finishing.
type saveUndo struct {
	r          *Repository
	appID, dir string
	realDir    string // dir without links: the data folder may be behind one
	created    bool   // the save makes the app's folder: it goes as a whole
	files      []keptFile
	hadSource  bool   // source/ was there
	origin     string // the address it was cloned from, when it reads
}

// keptFile is a file as it was; without a copy there was none.
type keptFile struct {
	path  string // in the app's folder
	real  string // the file itself: where path leads when it is a link
	copy  string
	moved bool // copy is the file itself, not a copy of it
	info  fs.FileInfo
}

// undoLine is a line of the list of what is kept: Copy is path's content from
// before the save, both relative to the app's folder. One that is not Ready
// says only that Copy is being made, so nothing of the app was touched yet.
type undoLine struct {
	Path  string `json:"path"`
	Copy  string `json:"copy"`
	Ready bool   `json:"ready,omitempty"`
}

// newSaveUndo starts the undo of a save to the app. The caller holds its
// operation lock.
func (r *Repository) newSaveUndo(appID string) (*saveUndo, error) {
	dir := r.appDataDir(appID)
	u := &saveUndo{r: r, appID: appID, dir: dir}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		u.created = true
		return u, nil
	}
	var err error
	if u.realDir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	if err := r.setAsideUnsaved(appID, dir); err != nil {
		return nil, fmt.Errorf("prepare the save: %w", pathless(err))
	}
	src := filepath.Join(dir, sourceDirRel)
	if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
		u.hadSource = true
	}
	if repo, err := git.PlainOpen(src); err == nil {
		if origin, err := repo.Remote(git.DefaultRemoteName); err == nil && len(origin.Config().URLs) > 0 {
			u.origin = origin.Config().URLs[0]
		}
	}
	if err := u.keep(sourceLockRel); err != nil {
		u.discard()
		return nil, err
	}
	return u, nil
}

// keep copies the files the save is about to write as they are now. One that
// can't be read refuses the save, which could not be undone (nor committed).
func (u *saveUndo) keep(rels ...string) error {
	if u.created {
		return nil
	}
	first := len(u.files)
	for _, rel := range rels {
		k := keptFile{path: filepath.Join(u.dir, rel)}
		if slices.ContainsFunc(u.files, func(f keptFile) bool { return f.path == k.path }) {
			continue
		}
		_, err := os.Lstat(k.path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			u.files = append(u.files, k)
			continue
		}
		if err != nil {
			return errUnreadable(rel, err)
		}
		if k.real, err = filepath.EvalSymlinks(k.path); err != nil {
			continue // a link that leads nowhere
		}
		if k.info, err = os.Stat(k.real); err != nil {
			return errUnreadable(rel, err)
		}
		if !k.info.Mode().IsRegular() {
			continue // a folder: no save replaces it
		}
		if k.real == filepath.Join(u.realDir, rel) {
			k.real = k.path // no link of the app's own
		}
		if err := u.copyOf(&k, rel); err != nil {
			return err
		}
		u.files = append(u.files, k)
	}
	var lines []undoLine
	for _, k := range u.files[first:] {
		if k.copy != "" {
			lines = append(lines, u.line(k, true))
		}
	}
	if err := u.list(lines...); err != nil {
		return fmt.Errorf("prepare the save: %w", pathless(err))
	}
	return nil
}

// copyOf makes k's copy. It is the file's stand-in when that can't be written
// (putFile), by a rename, which works only within one filesystem: for one
// that a link leads to, or that is on another device, it is made beside the
// file, if that folder can be written.
func (u *saveUndo) copyOf(k *keptFile, rel string) error {
	from, err := os.Open(k.real)
	if err != nil {
		return errUnreadable(rel, err)
	}
	defer from.Close()
	places := []string{filepath.Join(u.dir, undoDirRel, rand.Text())}
	if k.real != k.path || device(filepath.Dir(k.real)) != device(u.dir) {
		places = append([]string{filepath.Join(filepath.Dir(k.real), undoBesidePrefix+rand.Text())}, places...)
	}
	for _, place := range places {
		k.copy = place
		if err = u.list(u.line(*k, false)); err != nil {
			break
		}
		if _, err = from.Seek(0, io.SeekStart); err != nil {
			break
		}
		if err = writeCopy(place, from); err == nil {
			return nil
		}
	}
	return fmt.Errorf("prepare the save: copy %s: %w", rel, pathless(err))
}

// remove takes a file away for a save, as os.Remove does, but so that it can
// come back: by a rename, which needs no right to read it and keeps its owner
// (an app may have taken over a file that is mounted into it).
func (u *saveUndo) remove(rel string) error {
	k := keptFile{path: filepath.Join(u.dir, rel), moved: true}
	info, err := os.Lstat(k.path)
	if err != nil {
		return err
	}
	if u.created || info.IsDir() {
		return os.Remove(k.path)
	}
	k.real, k.info = k.path, info
	for _, place := range []string{
		filepath.Join(u.dir, undoDirRel, rand.Text()),
		filepath.Join(filepath.Dir(k.path), undoBesidePrefix+rand.Text()), // another filesystem
	} {
		k.copy = place
		if err = u.list(u.line(k, true)); err != nil {
			return err
		}
		if err = os.Rename(k.path, k.copy); err == nil {
			u.files = append(u.files, k)
			return nil
		}
	}
	return err
}

func (u *saveUndo) line(k keptFile, ready bool) undoLine {
	path, _ := filepath.Rel(u.dir, k.path)
	copy, _ := filepath.Rel(u.dir, k.copy)
	return undoLine{Path: path, Copy: copy, Ready: ready}
}

// list adds to the list of what is kept; it is on the disk before the save
// touches a file, so an interrupted save's copies are never taken for waste.
func (u *saveUndo) list(lines ...undoLine) error {
	if len(lines) == 0 {
		return nil
	}
	dir := filepath.Join(u.dir, undoDirRel)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var raw []byte
	for _, l := range lines {
		line, _ := json.Marshal(l)
		raw = append(append(raw, line...), '\n')
	}
	f, err := os.OpenFile(filepath.Join(dir, undoListName), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil && lines[0].Ready {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// discard removes the copies: the save was committed, or is undone.
func (u *saveUndo) discard() {
	if u.created {
		return
	}
	for _, k := range u.files {
		if k.copy == "" {
			continue
		}
		if err := os.Remove(k.copy); err != nil && !errors.Is(err, fs.ErrNotExist) {
			u.r.log.Warn("remove a copy of a save", "file", k.copy, "error", err)
		}
	}
	if err := os.RemoveAll(filepath.Join(u.dir, undoDirRel)); err != nil {
		u.r.log.Warn("remove the copies of a save", "dir", u.dir, "error", err)
	}
}

// restoreFiles puts the files back, and the app's ports in the index with
// them. The caller holds the app's file lock.
func (u *saveUndo) restoreFiles() {
	defer u.r.reindexPorts(u.appID, u.dir)
	if u.created {
		// No half-saved app is ever listed.
		if err := os.RemoveAll(u.dir); err != nil {
			u.r.log.Warn("undo a failed save", "dir", u.dir, "error", err)
		}
		return
	}
	whole := true
	// What the save added goes first: it may be in the way of the others.
	for _, k := range u.files {
		if k.copy == "" {
			if err := os.Remove(k.path); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				u.r.log.Error("undo a failed save: a file could not be removed", "file", k.path, "error", err)
			}
		}
	}
	for _, k := range u.files {
		if k.copy == "" {
			continue
		}
		removeEmptyDirs(k.real)
		var err error
		if !k.moved {
			err = putFile(u.r.log, u.dir, k.real, k.copy, k.info.Mode().Perm(), k.info)
		} else if err = os.MkdirAll(filepath.Dir(k.path), 0o755); err == nil {
			err = os.Rename(k.copy, k.path)
		}
		if err != nil {
			whole = false
			u.r.log.Error("undo a failed save: a file could not be put back", "file", k.real, "copy", k.copy, "error", err)
		}
	}
	if whole {
		u.discard()
	}
}

// restoreSource puts source/ back at the commit of the restored lock, or
// removes it when the save made it. It may be network work, when that commit
// is no longer in the clone: the caller has released the app's file lock.
func (u *saveUndo) restoreSource() {
	if u.created {
		return
	}
	if u.hadSource || u.r.appSourceSpec(u.dir) != nil {
		u.r.restoreSource(u.appID, u.dir, u.origin)
		return
	}
	unlock, _ := u.r.lockSource(context.Background(), u.appID)
	defer unlock()
	src := filepath.Join(u.dir, sourceDirRel)
	if err := os.RemoveAll(src); err != nil {
		u.r.log.Warn("undo a failed save", "dir", src, "error", err)
	}
}

// setAsideUnsaved deals with what a save that was interrupted, or could not
// put every file back, left: it is moved to a folder of its own, which every
// save then names (unsavedWarnings) until someone removed it. It is not put
// back: since then another change, or the app itself, may have written the
// file. Only a copy its file still matches, or one of a save that had not
// begun to write, is removed.
func (r *Repository) setAsideUnsaved(appID, dir string) error {
	kept := filepath.Join(dir, undoDirRel)
	raw, err := os.ReadFile(filepath.Join(kept, undoListName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	ready := map[string]string{} // copy -> path
	var unfinished []string
	for line := range bytes.Lines(raw) {
		var l undoLine
		if json.Unmarshal(line, &l) != nil {
			continue // cut off: the save ended before it touched the file
		}
		// Only files an undo made: an app may be able to write the list.
		if !filepath.IsLocal(l.Path) || filepath.Dir(l.Copy) != undoDirRel && !strings.HasPrefix(filepath.Base(l.Copy), undoBesidePrefix) {
			continue
		}
		if l.Ready {
			ready[l.Copy] = l.Path
		} else {
			unfinished = append(unfinished, l.Copy)
		}
	}
	for _, rel := range unfinished {
		if _, ok := ready[rel]; !ok && strings.HasPrefix(filepath.Base(rel), undoBesidePrefix) {
			_ = os.Remove(filepath.Join(dir, rel))
		}
	}
	aside := ""
	for rel, path := range ready {
		copy := filepath.Join(dir, rel)
		if _, err := os.Lstat(copy); errors.Is(err, fs.ErrNotExist) {
			continue // it was put back, or never moved
		} else if err != nil {
			return err
		}
		if sameContent(copy, filepath.Join(dir, path)) {
			if err := os.Remove(copy); err != nil {
				return err
			}
			continue
		}
		if aside == "" {
			aside = filepath.Join(dir, filepath.Dir(undoDirRel), unsavedPrefix+time.Now().UTC().Format("20060102-150405.000")+unsavedSuffix)
			if err := os.Mkdir(aside, 0o700); err != nil {
				return err
			}
		}
		to := filepath.Join(aside, path)
		if err := moveFile(copy, to); err != nil {
			return err
		}
		r.log.Warn("an earlier save may not have finished; the file as it was before it is kept", "app_id", appID, "file", path, "kept", to)
	}
	return os.RemoveAll(kept)
}

// unsavedWarnings names the folders setAsideUnsaved made.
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

// rewrittenPaths are the files a save of app writes before its commit, in
// place of what is there; those it only removes go through saveUndo.remove.
func rewrittenPaths(app command.AppPayload) []string {
	out := []string{configRel, secretsRel, envRel, gitignoreRel}
	for _, f := range app.Files {
		if rel, err := safeRel(f.ItemName()); err == nil && !f.Encrypted {
			out = append(out, rel)
		}
	}
	return out
}

// errUnreadable is a file the save would change and can't keep a copy of.
func errUnreadable(rel string, err error) error {
	return fmt.Errorf("Winterflow can't read the app's file %s (%w), so nothing was saved. Let the agent's user read the file and try again.", rel, pathless(err))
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

// withoutDir is err with the files of the app folder dir named as the app's
// editor knows them, whatever wrote the message.
func withoutDir(err error, dir string) error {
	if err == nil || !strings.Contains(err.Error(), dir) {
		return err
	}
	text := strings.ReplaceAll(err.Error(), dir+string(filepath.Separator), "")
	return &dirlessError{text: strings.ReplaceAll(text, dir, "the app's folder"), err: err}
}

type dirlessError struct {
	text string
	err  error
}

func (e *dirlessError) Error() string { return e.text }
func (e *dirlessError) Unwrap() error { return e.err }

// device is the filesystem path is on; 0 when it can't be told.
func device(path string) uint64 {
	if info, err := os.Stat(path); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			return uint64(st.Dev)
		}
	}
	return 0
}

// writeCopy makes the file path (its folder too) with what from holds, which
// only the agent can read and which is on the disk when it returns.
func writeCopy(path string, from io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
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

// moveFile moves a file, to another filesystem too.
func moveFile(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	if os.Rename(from, to) == nil {
		return nil
	}
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := writeCopy(to, f); err != nil {
		return err
	}
	return os.Remove(from)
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

// Variables for the tests.
var (
	chown = os.Chown
	// overwriteFile writes what the file from holds into path, which exists.
	// It is on the disk when it returns: the caller then removes from.
	overwriteFile = func(path, from string) error {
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
)

// putFile makes path, in the app folder dir, what copy holds, and removes
// copy; mode is for a new file, which also gets the owner of was, if any. A
// file of the app that is there is written in place, as a save does: a
// container may have that very file mounted, and would not see another one
// that takes its name. If that fails (a full disk), the copy takes its place,
// which needs no space: the file is never left cut off. The agent's own files
// are always replaced: they are read without a lock.
func putFile(log *logger.Logger, dir, path, copy string, mode fs.FileMode, was fs.FileInfo) error {
	if sameContent(path, copy) {
		return os.Remove(copy)
	}
	own := strings.HasPrefix(path, filepath.Join(dir, filepath.Dir(configRel))+string(filepath.Separator))
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && !own && overwriteFile(path, copy) == nil {
		return os.Remove(copy)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if was != nil {
		// Before the mode: a change of owner can clear bits of it. The content
		// matters more than the owner, which only root may give away.
		if st, ok := was.Sys().(*syscall.Stat_t); ok {
			if err := chown(copy, int(st.Uid), int(st.Gid)); err != nil {
				log.Warn("a file is put back without its owner", "file", path, "uid", st.Uid, "gid", st.Gid, "error", err)
			}
		}
	}
	if err := os.Chmod(copy, mode); err != nil {
		return err
	}
	return os.Rename(copy, path)
}

// removeEmptyDirs removes path if it is a folder with nothing but folders in
// it: a save that fails may have made it in the place of a file.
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
	slices.Reverse(dirs)
	for _, d := range dirs {
		_ = os.Remove(d)
	}
}
