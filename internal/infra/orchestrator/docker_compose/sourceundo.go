package dockercompose

import (
	"context"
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

	"winterflow/pkg/fsutil"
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
	lock  []byte // nil: there was none
	clone bool   // source/.git was there
	made  bool   // source/ was not, and now is
	mark  checkoutMark
	steps []func(*sourceCheckout) error
	kept  int
}

// newSourceUndo is made before the save or rollback changes anything.
func newSourceUndo(dir string) *sourceUndo {
	lock, _ := os.ReadFile(filepath.Join(dir, sourceLockRel))
	return &sourceUndo{dir: dir, lock: lock, clone: holdsClone(dir)}
}

func (u *sourceUndo) add(step func(*sourceCheckout) error) {
	if u != nil {
		u.steps = append(u.steps, step)
	}
}

// forget drops the files kept: the sync stays.
func (u *sourceUndo) forget() error {
	return os.RemoveAll(filepath.Join(u.dir, sourceDirRel, keptRel))
}

// undo takes the steps back, the last one first. When one fails the others
// are still taken back, and the clone stays with its mark: the next sync
// finishes it.
func (u *sourceUndo) undo() error {
	srcDir := filepath.Join(u.dir, sourceDirRel)
	if len(u.steps) > 0 && holdsClone(u.dir) { // else a new clone did not get to its place
		repo, err := git.PlainOpen(srcDir)
		if err != nil {
			return err
		}
		root, err := os.OpenRoot(srcDir)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := writeCheckoutMark(srcDir, u.mark); err != nil {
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
		if err != nil {
			return err
		}
	}
	lock := filepath.Join(u.dir, sourceLockRel)
	if u.lock != nil {
		if err := fsutil.WriteFile(lock, u.lock, 0o644); err != nil {
			return err
		}
	} else if err := os.Remove(lock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if u.clone {
		return u.forget()
	}
	// In one step: a part of it would still be a clone.
	made := filepath.Join(u.dir, sourceMadeRel)
	if err := os.Rename(filepath.Join(srcDir, git.GitDirName), made); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	if u.made {
		_ = os.Remove(srcDir) // not with the app's files in it
	}
	return os.RemoveAll(made)
}

// at records where the clone is before a checkout, as the first step.
func (u *sourceUndo) at(repo *git.Repository, srcDir string, mark checkoutMark) error {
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
	old, _ := os.ReadFile(filepath.Join(srcDir, checkoutMarkRel))
	u.mark = mark
	u.add(func(c *sourceCheckout) error {
		if err := errors.Join(c.repo.Storer.SetIndex(idx), c.repo.Storer.SetReference(head)); err != nil {
			return err
		}
		if old != nil {
			return c.root.WriteFile(checkoutMarkRel, old, 0o644)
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
	kept := path.Join(keptRel, fmt.Sprint(c.undo.kept))
	if err := c.root.MkdirAll(keptRel, 0o700); err != nil {
		return err
	}
	if err := c.copy(name, kept); err != nil {
		return err
	}
	c.undo.add(func(c *sourceCheckout) error {
		// What the app put there since stays.
		if info, blocked, err := c.at(name); err != nil || blocked != "" || info != nil {
			return err
		}
		if err := c.copy(kept, name); !errors.Is(err, fs.ErrExist) {
			return err
		}
		return nil
	})
	return nil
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
