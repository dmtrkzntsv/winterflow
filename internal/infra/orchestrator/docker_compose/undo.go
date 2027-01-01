package dockercompose

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	git "github.com/go-git/go-git/v5"

	"winterflow/internal/domain/command"
)

// undoDirRel holds the files a save is about to change as they were, for as
// long as it may still fail before its commit; only the agent reads it (they
// may be secrets), and the next save removes one a crash left. Its name is
// one of tempArtifacts, so no commit takes it in.
const undoDirRel = ".winterflow/undo.tmp"

// restoreDirRel is where gitRestore prepares a file.
const restoreDirRel = ".winterflow/restore.tmp"

// saveUndo puts an app's folder back the way it was before a save that
// failed before its commit. It knows the files from before the save, not from
// the last commit: an app may have written to its own folder since, and a
// commit that can't be read doesn't matter. The copies are made before
// anything is written, so a full disk fails the save while nothing was
// touched, and can't keep the undo from finishing.
type saveUndo struct {
	r          *Repository
	appID, dir string
	created    bool // the save makes the app's folder: it goes as a whole
	files      []keptFile
	hadSource  bool   // source/ was a clone
	origin     string // its address
}

// keptFile is a file as it was; neither link nor copy: there was none.
type keptFile struct {
	path string
	link string // its target, when it was a symbolic link
	real string // the file itself, the link's target if it was one
	copy string // the copy of real
	info fs.FileInfo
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
	if err := os.RemoveAll(filepath.Join(dir, undoDirRel)); err != nil {
		return nil, err
	}
	if repo, err := git.PlainOpen(filepath.Join(dir, sourceDirRel)); err == nil {
		u.hadSource = true
		if origin, err := repo.Remote(git.DefaultRemoteName); err == nil && len(origin.Config().URLs) > 0 {
			u.origin = origin.Config().URLs[0]
		}
	}
	return u, u.keep(sourceLockRel)
}

// keep notes the files as they are now.
func (u *saveUndo) keep(rels ...string) error {
	if u.created {
		return nil
	}
	for _, rel := range rels {
		k := keptFile{path: filepath.Join(u.dir, rel)}
		if slices.ContainsFunc(u.files, func(f keptFile) bool { return f.path == k.path }) {
			continue
		}
		info, err := os.Lstat(k.path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			u.files = append(u.files, k)
			continue
		}
		if err != nil {
			return err
		}
		k.real = k.path
		if info.Mode()&fs.ModeSymlink != 0 {
			if k.link, err = os.Readlink(k.path); err != nil {
				return err
			}
			if k.real, err = filepath.EvalSymlinks(k.path); err == nil {
				info, err = os.Stat(k.real)
			}
			if err != nil { // it leads nowhere
				u.files = append(u.files, k)
				continue
			}
		}
		if !info.Mode().IsRegular() {
			if k.link != "" {
				u.files = append(u.files, k)
			}
			continue // a folder: no save removes or replaces it
		}
		k.info = info
		content, err := os.ReadFile(k.real)
		if err != nil {
			return err
		}
		if k.copy, err = writeCopy(filepath.Join(u.dir, undoDirRel), content); err != nil {
			return err
		}
		u.files = append(u.files, k)
	}
	return nil
}

// discard removes the copies: the save was committed.
func (u *saveUndo) discard() {
	if u.created {
		return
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
	failed := func(path string, err error) {
		whole = false
		u.r.log.Error("undo a failed save: a file could not be put back", "file", path, "copies", filepath.Join(u.dir, undoDirRel), "error", err)
	}
	// What the save added goes first: it may be in the way of the others.
	for _, k := range u.files {
		if k.link == "" && k.copy == "" {
			if err := os.Remove(k.path); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				failed(k.path, err)
			}
		}
	}
	for _, k := range u.files {
		if k.link != "" {
			if now, err := os.Readlink(k.path); err != nil || now != k.link {
				_ = os.Remove(k.path)
				if err := os.Symlink(k.link, k.path); err != nil {
					failed(k.path, err)
					continue
				}
			}
		}
		if k.copy == "" {
			continue
		}
		removeEmptyDirs(k.real)
		if err := putFile(u.dir, k.real, k.copy, k.info.Mode().Perm(), k.info); err != nil {
			failed(k.real, err)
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
	if u.hadSource {
		u.r.restoreSource(u.appID, u.dir, u.origin)
		return
	}
	unlock, _ := u.r.lockSource(context.Background(), u.appID)
	defer unlock()
	// Only a clone: an app may have a folder of that name.
	src := filepath.Join(u.dir, sourceDirRel)
	if _, err := git.PlainOpen(src); err != nil {
		return
	}
	if err := os.RemoveAll(src); err != nil {
		u.r.log.Warn("undo a failed save", "dir", src, "error", err)
	}
}

// changedPaths are the files a save of app may write or remove before its
// commit, next to those of the current config (managedPlainFiles): a file
// that is a secret has its copy on the disk removed.
func changedPaths(app command.AppPayload) []string {
	out := []string{configRel, secretsRel, envRel, gitignoreRel}
	for _, f := range app.Files {
		if rel, err := safeRel(f.ItemName()); err == nil {
			out = append(out, rel)
		}
	}
	return out
}

// writeCopy writes content to a new file in dir (made when missing) that
// only the agent can read, on the disk when it returns.
func writeCopy(dir string, content []byte) (path string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// overwriteFile writes into a file that exists; a variable for the tests.
var overwriteFile = os.WriteFile

// putFile makes path, in the app folder dir, what copy holds, and removes
// copy; mode is for a new file, which also gets the owner of was, if any. A file of the app that is there is written in place, as a
// save does: a container may have that very file mounted, and would not see
// another one that takes its name. If that fails (a full disk), the copy
// takes its place, which needs no space: the file is never left cut off. The
// agent's own files are always replaced: they are read without a lock.
func putFile(dir, path, copy string, mode fs.FileMode, was fs.FileInfo) error {
	content, err := os.ReadFile(copy)
	if err != nil {
		return err
	}
	now, err := os.ReadFile(path)
	if err == nil && bytes.Equal(now, content) {
		return os.Remove(copy)
	}
	own := strings.HasPrefix(path, filepath.Join(dir, filepath.Dir(configRel))+string(filepath.Separator))
	if err == nil && !own && overwriteFile(path, content, mode) == nil {
		return os.Remove(copy)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.Chmod(copy, mode); err != nil {
		return err
	}
	if was != nil {
		if st, ok := was.Sys().(*syscall.Stat_t); ok {
			if err := os.Chown(copy, int(st.Uid), int(st.Gid)); err != nil {
				return fmt.Errorf("keep the owner: %w", err)
			}
		}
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
