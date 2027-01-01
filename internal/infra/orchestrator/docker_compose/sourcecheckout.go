package dockercompose

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/go-git/go-git/v5/plumbing/object"

	"winterflow/pkg/fsutil"
)

const (
	// checkoutMarkRel, in source/, says that its files may not be those of
	// one commit yet (checkoutMark).
	checkoutMarkRel = ".git/winterflow-checkout"
	// checkoutTmpRel, in source/, is the file being written.
	checkoutTmpRel = ".git/winterflow-checkout.tmp"
)

// checkoutMark is there while source/ moves to another commit, and until the
// lock names it: Base is the commit it was at ("" for none that is known),
// Tries are those it was on the way to, whose files may be there too.
type checkoutMark struct {
	Base  string   `json:"base"`
	Tries []string `json:"tries"`
}

// errLiveData refuses a commit that wants the place of a file that is not the
// repository's; name is relative to source/.
type errLiveData struct{ name string }

func (e errLiveData) Error() string {
	return fmt.Sprintf("The repository's new commit has a file where the app keeps its own %q, so nothing was changed. Move or rename that file in the app's source folder and try again.", e.name)
}

// sourceErr adds what was done to an error of ensureSource, but for the one
// that is a whole sentence for the user.
func sourceErr(what string, err error) error {
	if live := (errLiveData{}); errors.As(err, &live) {
		return live
	}
	return fmt.Errorf("%s: %w", what, err)
}

// sourceTree are the files of a commit by name.
type sourceTree map[string]object.TreeEntry

// sourceCheckout moves the files in source/ from one commit to another. The
// app's live data is there too (a repository's ./data:/data), often ignored,
// so it touches only what differs between the two commits, and nothing that
// is not the repository's. go-git's own forced checkout deletes the rest.
type sourceCheckout struct {
	repo   *git.Repository
	root   *os.Root
	base   sourceTree
	tries  []sourceTree
	target sourceTree
	// refill: files both commits have may be missing because they were never
	// written, not because the app removed them.
	refill bool

	remove, write []string
}

// checkoutSource puts source/ at the commit target, all of it or, for
// errLiveData, nothing. Cut off or failed midway, it is finished by the next
// one, whatever its target. The caller then writes the lock and removes the
// mark. lock is the commit source/ was last known to be at ("" when unknown).
func checkoutSource(repo *git.Repository, srcDir string, target plumbing.Hash, lock string) error {
	files, err := commitTree(repo, target.String())
	if err != nil {
		return err
	}
	for name := range files {
		if !safeSourceName(name) {
			return fmt.Errorf("the repository has a file with the name %q, which is not allowed", name)
		}
	}
	c := sourceCheckout{repo: repo, target: files}
	mark, marked := readCheckoutMark(srcDir)
	if !marked {
		head, err := repo.Head()
		if err != nil {
			return err
		}
		mark.Base = head.Hash().String()
		// Before there was a mark, HEAD moved first and the lock last.
		if lock != "" && lock != mark.Base && lock != target.String() {
			if _, err := commitTree(repo, lock); err == nil {
				mark = checkoutMark{Base: lock, Tries: []string{mark.Base}}
				marked = true
			}
		}
	}
	c.refill = marked || lock == ""
	// One that is no longer in the clone counts as none: its files are then
	// taken for the app's.
	c.base, _ = commitTree(repo, mark.Base)
	for _, sha := range mark.Tries {
		if tree, err := commitTree(repo, sha); err == nil {
			c.tries = append(c.tries, tree)
		}
	}
	if c.root, err = os.OpenRoot(srcDir); err != nil {
		return err
	}
	defer c.root.Close()
	if err := c.plan(); err != nil {
		return err
	}
	if len(c.remove)+len(c.write) > 0 {
		if !slices.Contains(mark.Tries, target.String()) {
			mark.Tries = append(mark.Tries, target.String())
		}
		if err := writeCheckoutMark(srcDir, mark); err != nil {
			return err
		}
		if err := c.apply(); err != nil {
			return err
		}
	}
	// The index only for who looks with git: nothing here reads it.
	idx := &index.Index{Version: 2}
	for name, e := range files {
		idx.Entries = append(idx.Entries, &index.Entry{Name: name, Hash: e.Hash, Mode: e.Mode})
	}
	if err := repo.Storer.SetIndex(idx); err != nil {
		return err
	}
	return repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, target))
}

// commitTree lists a commit's files, submodules included.
func commitTree(repo *git.Repository, sha string) (sourceTree, error) {
	commit, err := repo.CommitObject(plumbing.NewHash(sha))
	if err != nil {
		return nil, err
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, err
	}
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	out := sourceTree{}
	for {
		name, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if entry.Mode != filemode.Dir {
			out[name] = entry
		}
	}
}

// safeSourceName reports whether a name in a commit stays in source/ and out
// of its .git.
func safeSourceName(name string) bool {
	return filepath.IsLocal(name) && path.Clean(name) == name &&
		!slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool { return strings.EqualFold(part, git.GitDirName) })
}

// plan decides what to remove and to write; it changes nothing.
func (c *sourceCheckout) plan() error {
	old := maps.Clone(c.base)
	if old == nil {
		old = sourceTree{}
	}
	for _, tree := range c.tries {
		maps.Copy(old, tree)
	}
	gone := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(old)) {
		if _, stays := c.target[name]; stays {
			continue
		}
		// One the app changed since stays.
		if info, blocked := c.at(name); blocked == "" && info != nil && c.ours(name, info, true) {
			c.remove = append(c.remove, name)
			gone[name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.target)) {
		entry := c.target[name]
		base, tracked := c.base[name]
		alike := tracked && base.Hash == entry.Hash && base.Mode == entry.Mode
		if alike && !c.refill {
			continue // whatever the app did with it
		}
		info, blocked := c.at(name)
		switch {
		case blocked != "" && !gone[blocked]:
			if !alike {
				return errLiveData{blocked}
			}
		case info == nil: // or a file in the place of its folder, which goes
			c.write = append(c.write, name)
		case c.holds(name, info, entry):
			if entry.Mode.IsFile() && info.Mode().IsRegular() && (info.Mode().Perm()&0o100 != 0) != (entry.Mode == filemode.Executable) {
				c.write = append(c.write, name)
			}
		case info.IsDir():
			if live := c.liveIn(name, gone); live == "" {
				c.write = append(c.write, name)
			} else if !alike {
				return errLiveData{live}
			}
		case tracked && !alike && base.Mode != filemode.Submodule, c.ours(name, info, false):
			c.write = append(c.write, name) // upstream's change wins over the app's
		case !alike:
			return errLiveData{name}
		}
	}
	return nil
}

// at is what is at name, nil for nothing. blocked is the first of its folders
// that is none (a file, or a link, which could lead anywhere).
func (c *sourceCheckout) at(name string) (info fs.FileInfo, blocked string) {
	for i, r := range name {
		if r != '/' {
			continue
		}
		info, err := c.root.Lstat(name[:i])
		if err != nil {
			return nil, ""
		}
		if !info.IsDir() {
			return nil, name[:i]
		}
	}
	info, err := c.root.Lstat(name)
	if err != nil {
		return nil, ""
	}
	return info, ""
}

// ours reports whether what is at name is as a checkout that was cut off or,
// with base, the commit before put it there.
func (c *sourceCheckout) ours(name string, info fs.FileInfo, base bool) bool {
	trees := c.tries
	if base {
		trees = append([]sourceTree{c.base}, trees...)
	}
	return slices.ContainsFunc(trees, func(tree sourceTree) bool {
		entry, ok := tree[name]
		return ok && c.holds(name, info, entry)
	})
}

// holds reports whether what is at name has the content of entry. A file that
// can't be read has not.
func (c *sourceCheckout) holds(name string, info fs.FileInfo, entry object.TreeEntry) bool {
	switch {
	case entry.Mode == filemode.Submodule:
		return info.IsDir()
	case entry.Mode == filemode.Symlink:
		to, err := c.root.Readlink(name)
		return err == nil && plumbing.ComputeHash(plumbing.BlobObject, []byte(to)) == entry.Hash
	case !info.Mode().IsRegular():
		return false
	}
	// The size first: a database can be large.
	if size, err := c.repo.Storer.EncodedObjectSize(entry.Hash); err != nil || size != info.Size() {
		return false
	}
	f, err := c.root.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	h := plumbing.NewHasher(plumbing.BlobObject, info.Size())
	_, err = io.Copy(h, f)
	return err == nil && h.Sum() == entry.Hash
}

// liveIn is a file in the folder name that does not go, "" for none.
func (c *sourceCheckout) liveIn(name string, gone map[string]bool) string {
	live := ""
	err := fs.WalkDir(c.root.FS(), name, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && !gone[p] {
			live = p
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return name // it can't be told
	}
	return live
}

func (c *sourceCheckout) apply() error {
	for _, name := range c.remove {
		if _, blocked := c.at(name); blocked != "" {
			continue
		}
		// A submodule's folder that is not empty stays.
		if err := c.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) && !c.isDir(name) {
			return fmt.Errorf("remove %s: %w", name, err)
		}
		for dir := path.Dir(name); dir != "." && c.root.Remove(dir) == nil; dir = path.Dir(dir) {
		}
	}
	for _, name := range c.write {
		if err := c.put(name, c.target[name]); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

func (c *sourceCheckout) isDir(name string) bool {
	info, err := c.root.Lstat(name)
	return err == nil && info.IsDir()
}

// put writes one file, whole or not at all.
func (c *sourceCheckout) put(name string, entry object.TreeEntry) error {
	info, blocked := c.at(name)
	if blocked != "" {
		return errLiveData{blocked}
	}
	if info != nil && info.IsDir() != (entry.Mode == filemode.Submodule) {
		if info.IsDir() {
			c.removeEmpty(name)
		} else if err := c.root.Remove(name); err != nil {
			return err
		}
	}
	if entry.Mode == filemode.Submodule { // not fetched: an empty folder
		return c.root.MkdirAll(name, 0o755)
	}
	if err := c.root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	blob, err := c.repo.BlobObject(entry.Hash)
	if err != nil {
		return err
	}
	content, err := blob.Reader()
	if err != nil {
		return err
	}
	defer content.Close()
	if err := c.root.Remove(checkoutTmpRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if entry.Mode == filemode.Symlink {
		var to bytes.Buffer
		if _, err = io.Copy(&to, content); err == nil {
			err = c.root.Symlink(to.String(), checkoutTmpRel)
		}
	} else {
		mode := fs.FileMode(0o644)
		if entry.Mode == filemode.Executable {
			mode = 0o755
		}
		var f *os.File
		if f, err = c.root.OpenFile(checkoutTmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode); err != nil {
			return err
		}
		_, err = io.Copy(f, content)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err == nil {
		err = c.root.Rename(checkoutTmpRel, name)
	}
	if err != nil {
		_ = c.root.Remove(checkoutTmpRel)
	}
	return err
}

// removeEmpty removes the folder name if there are only folders in it.
func (c *sourceCheckout) removeEmpty(name string) {
	var dirs []string
	_ = fs.WalkDir(c.root.FS(), name, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for _, dir := range slices.Backward(dirs) {
		_ = c.root.Remove(dir)
	}
}

func readCheckoutMark(srcDir string) (mark checkoutMark, ok bool) {
	raw, err := os.ReadFile(filepath.Join(srcDir, checkoutMarkRel))
	if errors.Is(err, fs.ErrNotExist) {
		return mark, false
	}
	_ = json.Unmarshal(raw, &mark) // unreadable: nothing is known
	return mark, true
}

func writeCheckoutMark(srcDir string, mark checkoutMark) error {
	raw, _ := json.Marshal(mark)
	return fsutil.WriteFileAtomic(filepath.Join(srcDir, checkoutMarkRel), raw, 0o644, ".winterflow-checkout-*")
}
