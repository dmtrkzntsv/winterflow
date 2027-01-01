package dockercompose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"syscall"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// keptRel, in source/, has the files a checkout replaced or removed, until it
// is known whether they come back.
const keptRel = ".git/winterflow-kept"

// sourceUndo records what a sync does to source/ and the lock, step by step,
// so that a save or rollback that fails after it can take back that and
// nothing else: what the app writes in between stays. Each ends with undo or
// forget. It is in memory only: after a crash the next sync goes on from the
// mark. A nil one records nothing.
type sourceUndo struct {
	dir   string
	lock  []byte  // nil: there was none
	err   error   // the lock could not be read, and can't be put back
	moved bool    // the sync put a clone in source/, which was there
	made  bool    // or made source/ with it
	left  []error // the files that are not back as the app made others there
	old   bool    // the .git that was there is at sourceOldRel
	// config is set once the sync changed the clone's config (setOrigin).
	config *configChange
	mark   checkoutMark
	steps  []func(*sourceCheckout) error
	kept   int
}

// configChange is the config of the clone before and after setOrigin.
type configChange struct {
	was, now []byte
	info     fs.FileInfo // of before
}

// undo puts the config back, unless somebody else has changed it since.
func (c *configChange) undo(root *os.Root) error {
	rel := filepath.Join(sourceDirRel, git.GitDirName, "config")
	if c == nil {
		return nil
	}
	f, _, err := openRegular(root, rel, os.O_RDONLY)
	if err != nil {
		return nil
	}
	now, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || !bytes.Equal(now, c.now) {
		return nil
	}
	if err := replaceFile(root, rel, c.was, c.info.Mode().Perm()); err != nil {
		return err
	}
	return ownAs(root, rel, c.info)
}

// newSourceUndo is made before the save or rollback changes anything.
func newSourceUndo(dir string) *sourceUndo {
	u := &sourceUndo{dir: dir}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return u // there is no app yet
	}
	defer root.Close()
	if u.lock, err = root.ReadFile(sourceLockRel); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		u.err = errUnreadable(sourceLockRel, err)
	}
	return u
}

func (u *sourceUndo) add(step func(*sourceCheckout) error) {
	if u != nil {
		u.steps = append(u.steps, step)
	}
}

// forget drops the files kept: the sync stays.
func (u *sourceUndo) forget() error {
	root, err := os.OpenRoot(u.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	old := root.RemoveAll(sourceOldRel)
	// Only its own: what a crash left of an earlier sync can be all there is of
	// the app's changes (settleKept).
	if u.kept == 0 || checkClone(root) != nil { // not the one that has them
		return old
	}
	return errors.Join(root.RemoveAll(filepath.Join(sourceDirRel, keptRel)), old)
}

// lockWas is the lock of before the save or rollback.
func (u *sourceUndo) lockWas() (lock sourceLock) {
	_ = json.Unmarshal(u.lock, &lock)
	return lock
}

// takeClone takes a source/.git that does not open away.
func (r *Repository) takeClone(root *os.Root, u *sourceUndo) error {
	clone := filepath.Join(sourceDirRel, git.GitDirName)
	if u == nil {
		return r.clearAway(root, clone)
	}
	if err := r.clearAway(root, sourceOldRel); err != nil { // a crash left it
		return err
	}
	if err := root.Rename(clone, sourceOldRel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	u.old = true
	return nil
}

// settleKept deals with the files an undo left: of a sync that a crash cut off
// midway (it has its mark still) they may be all there is of what the app had
// changed, so they are set aside. After a whole one they are waste.
func (r *Repository) settleKept(root *os.Root) error {
	rel := filepath.Join(sourceDirRel, keptRel)
	if _, err := root.Lstat(rel); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if _, marked := readCheckoutMark(filepath.Join(root.Name(), sourceDirRel)); !marked {
		return root.RemoveAll(rel)
	}
	kept, err := setAside(root, rel)
	if kept != "" && err == nil {
		r.log.Warn("an earlier sync of source did not finish; the files it replaced are kept", "dir", root.Name(), "kept", kept)
	}
	return err
}

// undo takes the steps back, the last one first. When one fails the others
// are still taken back, the clone stays with its mark for the next sync to
// finish, and the files that were not put back are set aside.
func (u *sourceUndo) undo() error {
	root, err := os.OpenRoot(u.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	srcDir := filepath.Join(u.dir, sourceDirRel)
	var undone error
	if len(u.steps) > 0 && holdsClone(u.dir) { // else a new clone did not get to its place
		undone = u.undoSteps(srcDir)
	}
	var locked error
	if now, err := root.ReadFile(sourceLockRel); u.err != nil {
		// No sync ran.
	} else if err == nil && u.lock != nil && bytes.Equal(now, u.lock) {
		// The sync did not get to it.
	} else if u.lock != nil {
		locked = replaceFile(root, sourceLockRel, u.lock, 0o644)
	} else if err := root.Remove(sourceLockRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		locked = err
	}
	locked = errors.Join(locked, u.config.undo(root))
	if undone != nil {
		undone = errors.Join(append(u.left, undone)...)
		return errors.Join(keptAside(undone, root, filepath.Join(sourceDirRel, keptRel)), locked)
	}
	var left error
	if len(u.left) > 0 {
		left = keptAside(errors.Join(u.left...), root, filepath.Join(sourceDirRel, keptRel))
	}
	return errors.Join(left, locked, u.undoClone(root))
}

// undoClone puts the source/.git of before back, or none.
func (u *sourceUndo) undoClone(root *os.Root) error {
	if !u.moved && !u.made && !u.old {
		return u.forget()
	}
	// In one step: a part of it would still be a clone.
	clone := filepath.Join(sourceDirRel, git.GitDirName)
	if u.moved || u.made {
		if err := root.Rename(clone, sourceMadeRel); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return err
		}
	}
	if u.old {
		if err := root.Rename(sourceOldRel, clone); err != nil {
			return err
		}
	}
	if u.made {
		removeDir(root, sourceDirRel) // not with the app's files in it
	}
	return root.RemoveAll(sourceMadeRel)
}

func (u *sourceUndo) undoSteps(srcDir string) error {
	repo, err := openRepo(u.dir)
	if err != nil {
		return err
	}
	root, err := openSource(srcDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := writeCheckoutMark(root, u.mark); err != nil {
		return err
	}
	// Not with the sync's context: that it ended can be why this is here.
	c := &sourceCheckout{ctx: context.Background(), repo: repo, root: root}
	for i, step := range slices.Backward(u.steps) {
		if i == 0 && err != nil {
			break // the clone is not where it was
		}
		err = errors.Join(err, step(c))
	}
	return err
}

// at records where the clone is before a checkout, as the first step.
func (u *sourceUndo) at(repo *git.Repository, root *os.Root, mark checkoutMark) error {
	if u == nil {
		return nil
	}
	head, err := repo.Reference(plumbing.HEAD, false)
	if err != nil {
		return err
	}
	idx, err := repo.Storer.Index()
	if err != nil {
		return err
	}
	old, _ := root.ReadFile(checkoutMarkRel)
	u.mark = mark
	u.add(func(c *sourceCheckout) error {
		if err := errors.Join(c.repo.Storer.SetIndex(idx), c.repo.Storer.SetReference(head)); err != nil {
			return err
		}
		if old != nil {
			return replaceFile(c.root, checkoutMarkRel, old, 0o644)
		}
		return c.root.Remove(checkoutMarkRel)
	})
	return nil
}

// keep records the file at name, which is about to go, and keeps it: it can
// have changes of the app that are nowhere else.
func (c *sourceCheckout) keep(name string) error {
	if c.undo == nil {
		return nil
	}
	c.undo.kept++
	kept := path.Join(keptRel, fmt.Sprint(c.undo.kept), name) // with its name, for who has to look for it
	if err := c.root.MkdirAll(path.Dir(kept), 0o700); err != nil {
		return err
	}
	if err := c.copy(name, kept); err != nil {
		return err
	}
	u := c.undo
	u.add(func(c *sourceCheckout) error {
		info, blocked, err := c.at(name)
		if err == nil && blocked == "" && info == nil {
			err = c.copy(kept, name)
		}
		if err == nil && blocked == "" && info != nil && c.isKept(kept, name, info) {
			return c.root.Remove(kept) // it did not go
		}
		if err == nil && (blocked != "" || info != nil) || errors.Is(err, fs.ErrExist) {
			// What the app put there since stays, and so does this one.
			u.left = append(u.left, fmt.Errorf("%s/%s: %w", sourceDirRel, name, errTaken))
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s/%s: %w", sourceDirRel, name, pathless(err))
		}
		return c.root.Remove(kept)
	})
	return nil
}

// isKept reports whether the file at name is the one kept, or just like it.
func (c *sourceCheckout) isKept(kept, name string, info fs.FileInfo) bool {
	was, err := c.root.Lstat(kept)
	return err == nil && (os.SameFile(was, info) || was.Mode() == info.Mode() && sameContent(c.root, kept, name))
}

// placed records that the repository's file is now at name.
func (c *sourceCheckout) placed(name string, entry object.TreeEntry) {
	c.undo.add(func(c *sourceCheckout) error {
		info, blocked, err := c.at(name)
		if err != nil || blocked != "" || info == nil {
			return err
		}
		// Only as it was written: one that is not, or can't be read, is the app's.
		if same, err := c.holds(name, info, entry); err != nil || !same {
			return nil
		}
		return c.root.Remove(name)
	})
}

// mkdirs makes the folder name and those it is in.
func (c *sourceCheckout) mkdirs(name string) error {
	for i, r := range name + "/" {
		if r != '/' {
			continue
		}
		dir := name[:i]
		err := c.root.Mkdir(dir, 0o755)
		if err == nil {
			c.undo.add(func(c *sourceCheckout) error {
				_ = c.root.Remove(dir) // not with the app's files in it
				return nil
			})
		} else if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// rmdir removes the folder name if it is empty.
func (c *sourceCheckout) rmdir(name string) bool {
	info, err := c.root.Lstat(name)
	if err != nil || !info.IsDir() || c.root.Remove(name) != nil {
		return false
	}
	c.undo.add(func(c *sourceCheckout) error {
		if err := c.root.Mkdir(name, 0o755); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return nil
			}
			return err
		}
		c.ownAs(name, info)
		return nil
	})
	return true
}

// ownAs gives a file or folder made anew the owner and mode of the one it
// stands for, as far as the agent may: the app may have to write there.
func (c *sourceCheckout) ownAs(name string, was fs.FileInfo) {
	if st, ok := was.Sys().(*syscall.Stat_t); ok {
		_ = c.root.Lchown(name, int(st.Uid), int(st.Gid))
	}
	_ = c.root.Chmod(name, was.Mode().Perm())
}

// copy gives the file or link from a second name, or where that can't be (on
// another disk) a copy. It replaces nothing.
func (c *sourceCheckout) copy(from, to string) error {
	if err := c.root.Link(from, to); err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := c.root.Lstat(from)
	if err != nil {
		return err
	}
	if info.Mode().Type() == fs.ModeSymlink {
		target, err := c.root.Readlink(from)
		if err != nil {
			return err
		}
		return c.root.Symlink(target, to)
	}
	in, err := c.root.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := c.root.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, untilDone{c.ctx, in})
	if err = errors.Join(err, out.Close()); err != nil {
		_ = c.root.Remove(to)
		return err
	}
	c.ownAs(to, info)
	return nil
}
