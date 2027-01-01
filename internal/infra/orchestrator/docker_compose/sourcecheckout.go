package dockercompose

import (
	"context"
	"crypto/rand"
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
	// checkoutTmpPrefix starts the name of the file being written, in the
	// folder it is for.
	checkoutTmpPrefix = ".winterflow-checkout-"
)

// checkoutMark is there while source/ moves to another commit, and until the
// lock names it: Base is the commit it was at ("" for none that is known),
// Tries are those it was on the way to, whose files may be there too. Temp is
// the name of the files the checkout makes, its own alone: the next one removes
// what a crash left of them, and no file the app gave such a name.
type checkoutMark struct {
	Base  string   `json:"base"`
	Tries []string `json:"tries"`
	Temp  string   `json:"temp,omitempty"`
}

// errSource is a whole sentence for the user on why source/ did not move. The
// names in it are relative to source/.
type errSource string

func (e errSource) Error() string { return string(e) }

// liveData refuses a commit that wants the place of a file that is not the
// repository's.
func (c *sourceCheckout) liveData(name string) error {
	what := "The repository's new commit"
	if c.own != nil { // the first that the app gets
		what = "The repository"
	}
	return errSource(fmt.Sprintf("%s has a file where the app keeps its own %q, so nothing was changed. Move or rename that file in the app's source folder and try again.", what, name))
}

// liveDataRevision does so for an earlier revision of the app.
func liveDataRevision(name string) error {
	return errSource(fmt.Sprintf("The revision has a file where the app keeps its own %q, so nothing was changed. Move or rename that file in the app's source folder and try again.", name))
}

// unreadable refuses a commit that changes a file of which it can't be told
// whose it is.
func unreadable(name string) error {
	return errSource(fmt.Sprintf("Winterflow can't read %q in the app's source folder, so nothing was changed. Check its owner and permissions and try again.", name))
}

// madeMeanwhile stops a checkout midway.
func madeMeanwhile(name string) error {
	return errSource(fmt.Sprintf("The app made %q while the repository's file was being put there, so the update was stopped. Move or rename that file in the app's source folder and try again.", name))
}

// changedMeanwhile does so for a file that the checkout had already looked at.
func changedMeanwhile(name string) error {
	return errSource(fmt.Sprintf("The app changed %q while the repository's files were being put there, so the update was stopped. Try again.", name))
}

// sourceErr adds what was done to an error of ensureSource, but for the one
// that is a whole sentence for the user.
func sourceErr(what string, err error) error {
	if whole := errSource(""); errors.As(err, &whole) {
		return whole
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
	repo *git.Repository
	root *os.Root
	// known are the commits whose files may be there, the mark's Base first.
	// One that is not in the clone is nil: its files are taken for the app's.
	known  []sourceTree
	target sourceTree
	// own are the files the repository's may replace (editorFiles). Not nil,
	// the app was the editor's until now: a file that is not as the clone
	// left from before has it is the app's, and not replaced. Known limit: one
	// for which the commit has nothing new is left without a word, though the
	// app may have made it itself since, and a later change upstream takes its
	// place.
	own map[string]bool
	// sync has each file on the disk before it takes its place; without, the
	// caller sees to it.
	sync bool
	temp string // checkoutMark.Temp
	ctx  context.Context
	undo *sourceUndo // nil for none

	remove []sourceChange
	write  []sourceChange
}

// sourceChange is a file to remove or to write. was is the one there when
// that was planned, nil for a free place, and sum the hash of a small one.
type sourceChange struct {
	name string
	was  fs.FileInfo
	sum  plumbing.Hash
}

// checkoutSource puts source/ at the commit target, all of it or, when it
// refuses to, nothing. Cut off or failed midway, it is finished by the next
// one, whatever its target. The caller then writes the lock and removes the
// mark. lock is the commit source/ was last known to be at ("" when unknown).
// The end of ctx cuts it off. undo records what it does (nil: nothing does).
func checkoutSource(ctx context.Context, repo *git.Repository, srcDir string, target plumbing.Hash, lock string, own map[string]bool, sync bool, undo *sourceUndo) error {
	files, err := commitTree(repo, target.String())
	if err != nil {
		return err
	}
	for name := range files {
		if !safeSourceName(name) {
			return fmt.Errorf("the repository has a file with the name %q, which is not allowed", name)
		}
	}
	c := sourceCheckout{ctx: ctx, repo: repo, target: files, own: own, sync: sync, temp: checkoutTmpPrefix + rand.Text(), undo: undo}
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
			}
		}
	}
	for _, sha := range append([]string{mark.Base}, mark.Tries...) {
		tree, _ := commitTree(repo, sha)
		c.known = append(c.known, tree)
	}
	if c.root, err = os.OpenRoot(srcDir); err != nil {
		return err
	}
	defer c.root.Close()
	if marked {
		c.removeTemps(mark.Temp)
	}
	mark.Temp = c.temp
	if err := c.plan(); err != nil {
		return err
	}
	if !slices.Contains(mark.Tries, target.String()) {
		mark.Tries = append(mark.Tries, target.String())
	}
	if err := undo.at(repo, srcDir, mark); err != nil {
		return err
	}
	if len(c.remove)+len(c.write) > 0 {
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
	old := sourceTree{}
	for _, tree := range c.known {
		maps.Copy(old, tree)
	}
	gone := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(old)) {
		if _, stays := c.target[name]; stays {
			continue
		}
		info, blocked, err := c.at(name)
		ours := false
		if err == nil && blocked == "" && info != nil {
			ours, err = c.ours(name, info)
		}
		if err != nil {
			return c.unreadable(name)
		}
		if ours { // one the app changed since stays
			c.remove = append(c.remove, c.seen(name, info))
			gone[name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.target)) {
		entry := c.target[name]
		if err := c.ctx.Err(); err != nil {
			return err
		}
		tracked := c.tracked(name, entry)
		// Nothing new: what the app did with it stays, but a missing one
		// comes back.
		alike := tracked && c.known[0][name].Hash == entry.Hash && c.known[0][name].Mode == entry.Mode
		info, blocked, err := c.at(name)
		switch {
		case err != nil:
			if !alike {
				return c.unreadable(name)
			}
		case blocked != "" && !gone[blocked]:
			if !alike {
				return c.liveData(blocked)
			}
		case info == nil: // or a file in the place of its folder, which goes
			c.write = append(c.write, sourceChange{name: name})
		case info.IsDir() && entry.Mode == filemode.Submodule:
		case info.IsDir():
			if live := c.liveIn(name, gone); live == "" {
				c.write = append(c.write, sourceChange{name: name})
			} else if !alike {
				return c.liveData(live)
			}
		case alike && len(c.known) == 1 && !c.own[name]: // not read: a database can be large
		default:
			same, err := c.holds(name, info, entry)
			if err == nil && same {
				if info.Mode().IsRegular() && (info.Mode().Perm()&0o100 != 0) != (entry.Mode == filemode.Executable) {
					c.write = append(c.write, c.seen(name, info))
				}
				continue
			}
			// Upstream's change wins over the app's.
			over := (tracked && !alike && c.own == nil || c.own[name]) && entry.Mode != filemode.Submodule
			if err == nil && !over {
				over, err = c.ours(name, info)
			}
			switch {
			case err == nil && over:
				c.write = append(c.write, c.seen(name, info))
			case alike:
			case err != nil:
				return c.unreadable(name)
			default:
				return c.liveData(name)
			}
		}
	}
	return c.ctx.Err()
}

// smallFile is how large a file is read again right before it goes.
const smallFile = 1 << 20

// seen is the change of the file at name, with what the plan saw there.
func (c *sourceCheckout) seen(name string, info fs.FileInfo) sourceChange {
	return sourceChange{name, info, c.sum(name, info)}
}

// sum is the hash of a small file, zero for another and for what can't be read.
func (c *sourceCheckout) sum(name string, info fs.FileInfo) (sum plumbing.Hash) {
	if info.Mode().IsRegular() && info.Size() <= smallFile {
		if raw, err := c.root.ReadFile(name); err == nil {
			sum = plumbing.ComputeHash(plumbing.BlobObject, raw)
		}
	}
	return sum
}

// unchanged refuses to go on when the app changed a file since the plan, which
// the next checkout then decides on anew. It is asked right before the file
// goes. What the app writes in the moment between is lost: no call removes or
// replaces a file only as long as it is a given one.
func (c *sourceCheckout) unchanged(w sourceChange, now fs.FileInfo) error {
	if !os.SameFile(now, w.was) || now.Size() != w.was.Size() || now.Mode() != w.was.Mode() || !now.ModTime().Equal(w.was.ModTime()) || c.sum(w.name, now) != w.sum {
		return changedMeanwhile(w.name)
	}
	return nil
}

// unreadable is the refusal, unless it was the time that ended the reading.
func (c *sourceCheckout) unreadable(name string) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	return unreadable(name)
}

// untilDone ends the reading of a large file with ctx.
type untilDone struct {
	ctx context.Context
	io.Reader
}

func (r untilDone) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// tracked reports whether all the known commits have a file at name (or, like
// entry, a submodule). Where one has not, a file there can be the app's own,
// made after a checkout that was cut off took the repository's away.
func (c *sourceCheckout) tracked(name string, entry object.TreeEntry) bool {
	return !slices.ContainsFunc(c.known, func(tree sourceTree) bool {
		was, ok := tree[name]
		return !ok || (was.Mode == filemode.Submodule) != (entry.Mode == filemode.Submodule)
	})
}

// at is what is at name, nil for nothing. blocked is the first of its folders
// that is none (a file, or a link, which could lead anywhere). An error means
// that it can't be told.
func (c *sourceCheckout) at(name string) (info fs.FileInfo, blocked string, err error) {
	for i, r := range name + "/" {
		if r != '/' {
			continue
		}
		info, err = c.root.Lstat(name[:i])
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", err
		}
		if i < len(name) && !info.IsDir() {
			return nil, name[:i], nil
		}
	}
	return info, "", nil
}

// ours reports whether what is at name is as one of the known commits has it.
func (c *sourceCheckout) ours(name string, info fs.FileInfo) (bool, error) {
	for _, tree := range c.known {
		if entry, ok := tree[name]; ok {
			if same, err := c.holds(name, info, entry); same || err != nil {
				return same, err
			}
		}
	}
	return false, nil
}

// holds reports whether what is at name has the content of entry.
func (c *sourceCheckout) holds(name string, info fs.FileInfo, entry object.TreeEntry) (bool, error) {
	switch {
	case entry.Mode == filemode.Submodule:
		return info.IsDir(), nil
	case entry.Mode == filemode.Symlink:
		if info.Mode().Type() != fs.ModeSymlink {
			return false, nil
		}
		to, err := c.root.Readlink(name)
		return err == nil && plumbing.ComputeHash(plumbing.BlobObject, []byte(to)) == entry.Hash, err
	case !info.Mode().IsRegular():
		return false, nil
	}
	// The size first: a database can be large.
	if size, err := c.repo.Storer.EncodedObjectSize(entry.Hash); err != nil || size != info.Size() {
		return false, nil
	}
	f, err := c.root.Open(name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := plumbing.NewHasher(plumbing.BlobObject, info.Size())
	_, err = io.Copy(h, untilDone{c.ctx, f})
	return err == nil && h.Sum() == entry.Hash, err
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

// apply does what was planned and, with sync, has it on the disk when it returns: the
// lock that is written next must not outlive a power cut without the files.
func (c *sourceCheckout) apply() error {
	for _, old := range c.remove {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		info, blocked, err := c.at(old.name)
		if err != nil || blocked != "" || info == nil {
			continue
		}
		if info.IsDir() && old.was.IsDir() { // a submodule's, which stays when it is not empty
			c.rmdir(old.name)
		} else if err := c.take(old, info); err != nil {
			return fmt.Errorf("remove %s: %w", old.name, err)
		}
		for dir := path.Dir(old.name); dir != "." && c.rmdir(dir); dir = path.Dir(dir) {
		}
	}
	for _, w := range c.write {
		if err := c.put(w, c.target[w.name]); err != nil {
			return fmt.Errorf("write %s: %w", w.name, err)
		}
	}
	if !c.sync {
		return nil
	}
	var names []string
	for _, w := range slices.Concat(c.remove, c.write) {
		names = append(names, w.name)
	}
	for dir := range foldersOf(names) {
		if f, err := c.root.Open(dir); err == nil {
			_ = f.Sync() // best effort, as in fsutil.SyncDir
			_ = f.Close()
		}
	}
	return nil
}

// take removes a file, which info is, as it was planned.
func (c *sourceCheckout) take(old sourceChange, info fs.FileInfo) error {
	if err := c.unchanged(old, info); err != nil {
		return err
	}
	if err := c.keep(old.name); err != nil {
		return err
	}
	return c.root.Remove(old.name)
}

// foldersOf are all the folders on the way to names, "." included.
func foldersOf(names []string) map[string]bool {
	out := map[string]bool{".": true}
	for _, name := range names {
		for dir := path.Dir(name); !out[dir]; dir = path.Dir(dir) {
			out[dir] = true
		}
	}
	return out
}

// removeTemps removes the file temp a crash left half-written: it is in one of
// the folders of the commits known and wanted.
func (c *sourceCheckout) removeTemps(temp string) {
	if !strings.HasPrefix(temp, checkoutTmpPrefix) || path.Base(temp) != temp {
		return
	}
	var names []string
	for _, tree := range append([]sourceTree{c.target}, c.known...) {
		names = slices.AppendSeq(names, maps.Keys(tree))
	}
	for dir := range foldersOf(names) {
		tmp := path.Join(dir, temp)
		if info, _, err := c.at(tmp); err == nil && info != nil {
			_ = c.root.Remove(tmp)
		}
	}
}

// put writes one file, whole or not at all. It is made beside its place,
// which can be on another disk than .git.
func (c *sourceCheckout) put(w sourceChange, entry object.TreeEntry) error {
	var content io.ReadCloser
	if entry.Mode != filemode.Submodule {
		blob, err := c.repo.BlobObject(entry.Hash)
		if err != nil {
			return err
		}
		if content, err = blob.Reader(); err != nil {
			return err
		}
		defer content.Close()
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	info, blocked, err := c.at(w.name)
	switch {
	case err != nil:
		return err
	case blocked != "":
		return madeMeanwhile(blocked)
	case info != nil && info.IsDir() && entry.Mode != filemode.Submodule:
		c.removeEmpty(w.name)
	case info != nil && !info.IsDir() && w.was == nil:
		return madeMeanwhile(w.name)
	case entry.Mode == filemode.Submodule && info != nil && !info.IsDir():
		if err := c.take(w, info); err != nil {
			return err
		}
	}
	if entry.Mode == filemode.Submodule { // not fetched: an empty folder
		return c.mkdirs(w.name)
	}
	dir := path.Dir(w.name)
	if dir != "." {
		if err := c.mkdirs(dir); err != nil {
			return err
		}
	}
	tmp := path.Join(dir, c.temp)
	if err := c.fill(tmp, untilDone{c.ctx, content}, entry.Mode); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			_ = c.root.Remove(tmp)
		}
		return err
	}
	defer c.root.Remove(tmp) // gone already where it was renamed
	if now, err := c.root.Lstat(w.name); w.was != nil && err == nil {
		if err := c.unchanged(w, now); err != nil {
			return err
		}
		if err := c.keep(w.name); err != nil {
			return err
		}
		if err := c.root.Rename(tmp, w.name); err != nil {
			return err
		}
		c.placed(w.name, entry)
		return nil
	}
	// A link, unlike a rename, does not replace what the app may have put
	// there since the plan. Some filesystems have none.
	err = c.root.Link(tmp, w.name)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		if _, serr := c.root.Lstat(w.name); errors.Is(serr, fs.ErrNotExist) {
			err = c.root.Rename(tmp, w.name)
		}
	}
	if err != nil {
		if live := c.liveIn(w.name, nil); live != "" {
			return madeMeanwhile(live)
		}
		return err
	}
	c.placed(w.name, entry)
	return nil
}

// fill makes the file or link tmp.
func (c *sourceCheckout) fill(tmp string, content io.Reader, mode filemode.FileMode) error {
	if mode == filemode.Symlink {
		to, err := io.ReadAll(content)
		if err != nil {
			return err
		}
		return c.root.Symlink(string(to), tmp)
	}
	perm := fs.FileMode(0o644)
	if mode == filemode.Executable {
		perm = 0o755
	}
	f, err := c.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err = io.Copy(f, content); err == nil && c.sync {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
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
		c.rmdir(dir)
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
