package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/go-git/go-billy/v5"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/index"
)

// source/ has two owners. An editor-made app may have a folder of that name,
// which is committed and restored like the rest. Once the agent cloned a
// repository into it, the live data of the app is there too, and the app's
// history must neither have it nor bring it back or remove it: then only the
// files the editor saved there (the config's files) are the history's. The
// clone stays when the app goes back to the editor.

const sourcePrefix = sourceDirRel + "/"

// ownSource reads from a config.json which files under source/ the editor
// saved there, and whether the app is git-sourced (then none).
func ownSource(raw []byte) (own map[string]bool, gitSourced bool) {
	var cfg map[string]any
	if json.Unmarshal(raw, &cfg) != nil {
		return nil, false
	}
	if sourceFromConfig(cfg) != nil {
		return nil, true
	}
	own = map[string]bool{}
	for _, rel := range plainFiles(cfg) {
		if rel = filepath.ToSlash(rel); strings.HasPrefix(rel, sourcePrefix) {
			own[rel] = true
		}
	}
	return own, false
}

// holdsClone reports whether the agent's clone is in source/.
func holdsClone(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, sourceDirRel, git.GitDirName))
	return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
}

// appRevision are the files of a commit of the app, and of whom those under
// source/ are. The zero value is a commit that can't be read.
type appRevision struct {
	files      sourceTree
	own        map[string]bool
	gitSourced bool
	// guarded: of source/, only own is the history's.
	guarded bool
}

func readRevision(repo *git.Repository, hash string) (rev appRevision, err error) {
	if rev.files, err = commitTree(repo, hash); err != nil {
		return appRevision{}, err
	}
	c, err := repo.CommitObject(plumbing.NewHash(hash))
	if err != nil {
		return appRevision{}, err
	}
	if f, err := c.File(configRel); err == nil {
		if raw, err := f.Contents(); err == nil {
			rev.own, rev.gitSourced = ownSource([]byte(raw))
		}
	}
	return rev, nil
}

// readRevisions reads the app's last commit, which may not be readable, and
// the one to restore.
func readRevisions(repo *git.Repository, dir, hash string) (now, then appRevision, err error) {
	if then, err = readRevision(repo, hash); err != nil {
		return now, then, err
	}
	if head, err := repo.Head(); err == nil {
		now, _ = readRevision(repo, head.Hash().String())
	}
	now.guarded = now.gitSourced || then.gitSourced || holdsClone(dir)
	then.guarded = now.guarded
	return now, then, nil
}

// lastRevision is the app's last commit, the zero value when it can't be read.
func lastRevision(dir string) (rev appRevision) {
	if repo, err := git.PlainOpen(dir); err == nil {
		if head, err := repo.Head(); err == nil {
			rev, _, _ = readRevisions(repo, dir, head.Hash().String())
		}
	}
	return rev
}

// has reports whether the history has a say on the file name of the commit.
func (rev appRevision) has(name string) bool {
	_, ok := rev.files[name]
	return ok && (!rev.guarded || !strings.HasPrefix(name, sourcePrefix) || rev.own[name])
}

// onlyOwn are the files under source/ that are the editor's in rev, and not
// in now, by their name in source/.
func (rev appRevision) onlyOwn(now appRevision) map[string]bool {
	out := map[string]bool{}
	for name := range rev.own {
		if rev.guarded && rev.has(name) && !now.own[name] {
			out[strings.TrimPrefix(name, sourcePrefix)] = true
		}
	}
	return out
}

// checkEditorFiles refuses to restore a revision whose own files under source/
// would take the place of the app's data.
func checkEditorFiles(repo *git.Repository, dir string, now, then appRevision) error {
	names := then.onlyOwn(now)
	if len(names) == 0 {
		return nil
	}
	root, err := os.OpenRoot(filepath.Join(dir, sourceDirRel))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	app := sourceCheckout{ctx: context.Background(), repo: repo, root: root}
	clone, closeClone := openClone(dir)
	defer closeClone()
	for name := range names {
		info, blocked, err := app.at(name)
		if err == nil && blocked == "" && info == nil {
			continue
		}
		same := false
		if err == nil && blocked == "" {
			same, err = app.holds(name, info, then.files[sourcePrefix+name])
			if err == nil && !same && clone != nil {
				same, err = clone.ours(name, info)
			}
		}
		switch {
		case err != nil:
			return unreadable(name)
		case blocked != "":
			return liveDataRevision(blocked)
		case !same:
			return liveDataRevision(name)
		}
	}
	return nil
}

// openClone is the clone in source/ with the commits whose files may be
// there; nil when there is none that opens.
func openClone(dir string) (*sourceCheckout, func()) {
	srcDir := filepath.Join(dir, sourceDirRel)
	repo, err := git.PlainOpen(srcDir)
	if err != nil {
		return nil, func() {}
	}
	root, err := os.OpenRoot(srcDir)
	if err != nil {
		return nil, func() {}
	}
	c := &sourceCheckout{ctx: context.Background(), repo: repo, root: root}
	mark, _ := readCheckoutMark(srcDir)
	shas := append([]string{mark.Base}, mark.Tries...)
	if head, err := repo.Head(); err == nil {
		shas = append(shas, head.Hash().String())
	}
	for _, sha := range shas {
		tree, _ := commitTree(repo, sha)
		c.known = append(c.known, tree)
	}
	return c, func() { _ = root.Close() }
}

// cloneHas reports whether what is at name, a file under source/, is as the
// clone has it.
func (c *sourceCheckout) cloneHas(name string) bool {
	if c == nil {
		return false
	}
	name = strings.TrimPrefix(name, sourcePrefix)
	info, blocked, err := c.at(name)
	if err != nil || blocked != "" || info == nil {
		return false
	}
	same, err := c.ours(name, info)
	return err == nil && same
}

// editorFiles are the files in source/ (by their name there) that are as the
// editor saved them: the app's history has them, so the repository's may take
// their place when the app becomes git-sourced. nil for an app that is.
func editorFiles(ctx context.Context, dir string) map[string]bool {
	out := map[string]bool{}
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return out
	}
	head, err := repo.Head()
	if err != nil {
		return out
	}
	rev, err := readRevision(repo, head.Hash().String())
	if rev.gitSourced {
		return nil
	}
	if err != nil || len(rev.own) == 0 {
		return out
	}
	root, err := os.OpenRoot(filepath.Join(dir, sourceDirRel))
	if err != nil {
		return out
	}
	defer root.Close()
	c := sourceCheckout{ctx: ctx, repo: repo, root: root}
	for name := range rev.own {
		rel := strings.TrimPrefix(name, sourcePrefix)
		entry, ok := rev.files[name]
		if info, blocked, err := c.at(rel); ok && err == nil && blocked == "" && info != nil {
			if same, err := c.holds(rel, info, entry); err == nil && same {
				out[rel] = true
			}
		}
	}
	return out
}

// dropAddedClone takes back the clone of a save that was refused, when the app
// stays the editor's and had none: with one, its source/ would leave its
// history. hadSource says that there was a source/, whose files then stay.
func dropAddedClone(dir string, hadSource bool) error {
	if isGitSourced(dir) {
		return nil
	}
	added := filepath.Join(dir, sourceDirRel)
	if hadSource {
		added = filepath.Join(added, git.GitDirName)
	}
	// The lock too: it would say that the files there are the repository's.
	return errors.Join(os.RemoveAll(added), os.RemoveAll(filepath.Join(dir, sourceLockRel)))
}

// restoreEditorFiles puts back the editor's files whose place the repository's
// took, when the app stays the editor's after all.
func restoreEditorFiles(dir string) error {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return err
	}
	head, err := repo.Head()
	if err != nil {
		return err
	}
	rev, err := readRevision(repo, head.Hash().String())
	if err != nil || len(rev.own) == 0 {
		return err
	}
	c, err := repo.CommitObject(head.Hash())
	if err != nil {
		return err
	}
	clone, closeClone := openClone(dir)
	defer closeClone()
	for name := range rev.own {
		if _, ok := rev.files[name]; !ok || !clone.cloneHas(name) {
			continue
		}
		f, err := c.File(name)
		if err != nil {
			return err
		}
		if err := writeCommitted(dir, f); err != nil {
			return err
		}
	}
	return nil
}

// appFiles is an app's folder without what its history must not have of
// source/. Ignoring that is not enough: go-git reads ignored folders too, and
// fails on one it can't read (a database's 0700 folder in source/data).
type appFiles struct {
	billy.Filesystem
	shown map[string]bool // files and folders under source/, itself included
}

func (a appFiles) hides(name string) bool {
	name = filepath.ToSlash(filepath.Clean(name))
	return (name == sourceDirRel || strings.HasPrefix(name, sourcePrefix)) && !a.shown[name]
}

func (a appFiles) ReadDir(name string) ([]os.FileInfo, error) {
	entries, err := a.Filesystem.ReadDir(name)
	return slices.DeleteFunc(entries, func(e os.FileInfo) bool { return a.hides(filepath.Join(name, e.Name())) }), err
}

// Open is how go-git reads a folder's .gitignore: the repository's has no say
// on the editor's files.
func (a appFiles) Open(name string) (billy.File, error) {
	if a.hides(name) {
		// Not wrapped: go-git asks with os.IsNotExist.
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return a.Filesystem.Open(name)
}

// guardSource keeps the clone in source/ and the app's data in it out of the
// next commit, and takes out what earlier ones have of them. The files on the
// disk are not touched.
func guardSource(repo *git.Repository, wt *git.Worktree, dir string) error {
	raw, _ := os.ReadFile(filepath.Join(dir, configRel))
	own, gitSourced := ownSource(raw)
	if !gitSourced && !holdsClone(dir) {
		return nil
	}
	fsys := appFiles{Filesystem: wt.Filesystem, shown: map[string]bool{}}
	for name := range own {
		fsys.shown[name] = true
		for folder := range foldersOf([]string{name}) {
			fsys.shown[folder] = true
		}
	}
	wt.Filesystem = fsys
	idx, err := repo.Storer.Index()
	if err != nil {
		return err
	}
	n := len(idx.Entries)
	idx.Entries = slices.DeleteFunc(idx.Entries, func(e *index.Entry) bool {
		return strings.HasPrefix(e.Name, sourcePrefix) && !own[e.Name]
	})
	if len(idx.Entries) == n {
		return nil
	}
	return repo.Storer.SetIndex(idx)
}
