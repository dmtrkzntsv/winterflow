package dockercompose

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// commitInfo is one entry of an app's git history, as reported to the API.
type commitInfo struct {
	Hash      string `json:"hash"`
	Subject   string `json:"subject"`
	Timestamp int64  `json:"timestamp"` // unix seconds
}

// gitAuthor is the fixed identity for agent-made commits. Apps repos are
// machine-managed; there is no meaningful per-user identity on the agent.
var gitAuthor = &object.Signature{Name: "WinterFlow Agent", Email: "agent@winterflow.local"}

// gitEnsure initializes a repository in dir if none exists yet.
func gitEnsure(dir string) error {
	_, err := git.PlainOpen(dir)
	if err == nil {
		return nil
	}
	if !errors.Is(err, git.ErrRepositoryNotExists) {
		return err
	}
	_, err = git.PlainInit(dir, false)
	return err
}

// derivedArtifacts are the files a deploy derives in the app folder (some
// hold plaintext secrets) and the agent's own notes about the app. They never
// belong in the app's history: the .gitignore lists them, and every commit
// excludes them (neverCommitted) whatever .gitignore says — a rollback
// restores an old .gitignore that may not list them.
var derivedArtifacts = []string{envSecretsRel, envSharedRel, envSharedSecretsRel, deployedRel, runRel, storageEnvRel, composeOverrideRel,
	lastSaveRel, baseRequiredRel}

// tempArtifacts are the temp files of the agent's own atomic writes in
// .winterflow/ (fsutil.WriteFile's config.json.tmp): a crash mid-write
// leaves one behind, and the next commit must not pick it up. App files
// can't live in .winterflow/ (safeRel), so the glob takes nothing of theirs.
const tempArtifacts = ".winterflow/*.tmp"

// neverCommitted are derivedArtifacts and tempArtifacts as go-git
// patterns. go-git does not read .git/info/exclude, so they ride on every
// commit's worktree.
var neverCommitted = func() []gitignore.Pattern {
	out := make([]gitignore.Pattern, 0, len(derivedArtifacts)+1)
	for _, rel := range append(slices.Clone(derivedArtifacts), tempArtifacts) {
		out = append(out, gitignore.ParsePattern("/"+rel, nil))
	}
	return out
}()

// isGitSourced reports whether the app in dir has its files from a repository.
func isGitSourced(dir string) bool {
	raw, _ := os.ReadFile(filepath.Join(dir, configRel))
	_, gitSourced := ownSource(raw)
	return gitSourced
}

// gitCommitAll stages everything (honoring .gitignore and neverCommitted)
// and commits; of source/ with a clone only the editor's files, and no folder
// that the agent can't read and that has no committed file (guardFiles).
// A clean worktree is a no-op that returns the current HEAD
// hash, so callers can commit unconditionally after a save.
func (r *Repository) gitCommitAll(dir, subject string) (string, error) {
	if err := ensureIgnored(dir); err != nil {
		return "", fmt.Errorf("guard .gitignore: %w", err)
	}
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return "", err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return "", err
	}
	wt.Excludes = append(wt.Excludes, neverCommitted...)
	files, err := guardFiles(repo, wt, dir)
	if err != nil {
		return "", err
	}
	defer func() {
		for folder := range files.unread {
			r.log.Warn("a folder of an app can't be read and is left out of its history", "dir", dir, "folder", folder)
		}
	}()
	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		return "", err
	}
	status, err := wt.Status()
	if err != nil {
		return "", err
	}
	if status.IsClean() {
		head, err := repo.Head()
		if err != nil {
			return "", fmt.Errorf("nothing to commit and no HEAD: %w", err)
		}
		return head.Hash().String(), nil
	}
	sig := *gitAuthor
	sig.When = time.Now()
	hash, err := wt.Commit(subject, &git.CommitOptions{Author: &sig})
	if err != nil {
		return "", err
	}
	return hash.String(), nil
}

// commitSubject is the subject of a commit: one asked for in the local UI of a
// server connected to the cloud says so in the app's history.
func commitSubject(subject string, local bool) string {
	if local {
		subject += " (local UI)"
	}
	return subject
}

// gitHead returns the hash HEAD points at.
func gitHead(dir string) (string, error) {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return "", err
	}
	head, err := repo.Head()
	if err != nil {
		return "", err
	}
	return head.Hash().String(), nil
}

// noCommit reports whether err, from gitHead, says that the folder has
// no repository or no commit yet, rather than that it could not be read.
func noCommit(err error) bool {
	return errors.Is(err, git.ErrRepositoryNotExists) || errors.Is(err, plumbing.ErrReferenceNotFound)
}

// gitLog returns the app's history, newest first.
func gitLog(dir string) ([]commitInfo, error) {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return nil, err
	}
	head, err := repo.Head()
	if err != nil {
		return nil, err
	}
	iter, err := repo.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var out []commitInfo
	err = iter.ForEach(func(c *object.Commit) error {
		out = append(out, commitInfo{
			Hash:      c.Hash.String(),
			Subject:   firstLine(c.Message),
			Timestamp: c.Author.When.Unix(),
		})
		return nil
	})
	return out, err
}

// gitCount returns the number of commits reachable from HEAD, walking without
// materializing the log.
func gitCount(dir string) (int, error) {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return 0, err
	}
	head, err := repo.Head()
	if err != nil {
		return 0, err
	}
	iter, err := repo.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		return 0, err
	}
	defer iter.Close()
	count := 0
	err = iter.ForEach(func(*object.Commit) error {
		count++
		return nil
	})
	return count, err
}

// gitHeadReads is nil when the repository has every file of its last commit.
func gitHeadReads(dir string) error {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return err
	}
	head, err := repo.Head()
	if err != nil {
		return err
	}
	files, err := commitTree(repo, head.Hash().String())
	if err != nil {
		return err
	}
	for name, entry := range files {
		if entry.Mode == filemode.Submodule {
			continue // never in this repository
		}
		if err := repo.Storer.HasEncodedObject(entry.Hash); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// commitCount is gitCount behind the per-app HEAD-keyed cache.
func (r *Repository) commitCount(appID, dir string) (int, error) {
	h, err := gitHead(dir)
	if err != nil {
		return 0, err
	}

	r.versionMu.Lock()
	if e, ok := r.versionCache[appID]; ok && e.head == h {
		r.versionMu.Unlock()
		return e.count, nil
	}
	r.versionMu.Unlock()

	count, err := gitCount(dir)
	if err != nil {
		return 0, err
	}
	r.versionMu.Lock()
	r.versionCache[appID] = versionEntry{head: h, count: count}
	r.versionMu.Unlock()
	return count, nil
}

// committedSource is the upstream commit named by the lock in the app's last
// commit, or by the one on the disk when that commit has none. It is cached by
// HEAD: every poll asks.
func (r *Repository) committedSource(appID, dir string) string {
	head, err := gitHead(dir)
	if err == nil {
		r.versionMu.Lock()
		e, ok := r.sourceCache[appID]
		r.versionMu.Unlock()
		if !ok || e.head != head {
			lock, _ := gitSourceLock(dir, head)
			e = sourceEntry{head: head, sha: lock.SHA}
			r.versionMu.Lock()
			r.sourceCache[appID] = e
			r.versionMu.Unlock()
		}
		if e.sha != "" {
			return e.sha
		}
	}
	lock, _ := readSourceLock(dir)
	return lock.SHA
}

// gitSourceLock reads the source lock commit hash has.
func gitSourceLock(dir, hash string) (sourceLock, bool) {
	var lock sourceLock
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return lock, false
	}
	c, err := repo.CommitObject(plumbing.NewHash(hash))
	if err != nil {
		return lock, false
	}
	f, err := c.File(sourceLockRel)
	if err != nil {
		return lock, false
	}
	raw, err := f.Contents()
	return lock, err == nil && json.Unmarshal([]byte(raw), &lock) == nil && lock.SHA != ""
}

// gitRestore makes the worktree match the tree of the given commit: files in
// the target tree are (re)written, and files tracked at HEAD but absent from
// the target are deleted. A file that has the commit's content already, and
// untracked/ignored ones (e.g. .env.secrets) are left alone, and so is what is
// in source/ with a clone, whatever the commits have of it (sourceown.go).
// What it changes is in undo, for the caller to take back. It does NOT commit:
// the caller commits the restored tree so history stays linear.
func gitRestore(dir, hash string, undo *saveUndo) error {
	// Large files are read from the repository in pieces, never as a whole.
	repo, err := git.Open(filesystem.NewStorageWithOptions(osfs.New(filepath.Join(dir, git.GitDirName)), cache.NewObjectLRUDefault(),
		filesystem.Options{LargeObjectThreshold: 1 << 20}), osfs.New(dir))
	if err != nil {
		return err
	}
	now, then, err := readRevisions(repo, dir, hash)
	if err != nil {
		return fmt.Errorf("resolve commit %s: %w", hash, err)
	}
	if err := checkEditorFiles(repo, dir, now, then); err != nil {
		return err
	}

	// Delete files tracked at HEAD that the target tree doesn't have.
	for _, name := range slices.Sorted(maps.Keys(now.files)) {
		if now.has(name) && !then.has(name) && now.files[name].Mode != filemode.Submodule {
			if err := undo.remove(name); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	// Then, as a link that went can have led to a folder's files.
	var write []string
	for _, name := range slices.Sorted(maps.Keys(then.files)) {
		if entry := then.files[name]; then.has(name) && entry.Mode != filemode.Submodule && !undo.committedAt(repo, name, entry) {
			write = append(write, name)
			if entry.Mode == filemode.Symlink || undo.isLink(name) {
				continue // it takes the place of what is there (undo.remove)
			}
			if err := undo.keep(name); err != nil {
				return err
			}
		}
	}
	for _, name := range write { // not what a link leads to
		if then.files[name].Mode != filemode.Symlink && undo.isLink(name) {
			if err := undo.remove(name); err != nil {
				return err
			}
		}
	}
	// Written after this too, by the ports and the commit.
	if err := undo.own(configRel, gitignoreRel); err != nil {
		return err
	}
	var failed []error
	for _, name := range write { // all, so that the error names each that fails
		if err := writeCommitted(repo, name, then.files[name], undo); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// committedAt reports whether the file name is as a commit has it. A file may
// be executable where the commit's is not.
func (u *saveUndo) committedAt(repo *git.Repository, name string, entry object.TreeEntry) bool {
	if entry.Mode == filemode.Symlink {
		to, err := os.Readlink(filepath.Join(u.dir, name))
		if err == nil && filepath.IsAbs(to) { // as go-git commits it
			to, err = filepath.Rel(u.dir, to)
			to = "/" + to
		}
		return err == nil && plumbing.ComputeHash(plumbing.BlobObject, []byte(to)) == entry.Hash
	}
	if u.isLink(name) {
		return false
	}
	path, err := inFolder(u.dir, name)
	if err != nil {
		return false
	}
	f, info, err := openRegular(u.root, path, os.O_RDONLY)
	if err != nil {
		return false
	}
	defer f.Close()
	// The size first: a database can be large.
	if want, err := repo.Storer.EncodedObjectSize(entry.Hash); err != nil || want != info.Size() {
		return false
	}
	h := plumbing.NewHasher(plumbing.BlobObject, info.Size())
	if _, err := io.Copy(h, f); err != nil || h.Sum() != entry.Hash {
		return false
	}
	return entry.Mode != filemode.Executable || info.Mode()&0o100 != 0
}

// writeCommitted writes a file of one of the app's commits into its folder.
func writeCommitted(repo *git.Repository, name string, entry object.TreeEntry, undo *saveUndo) error {
	blob, err := repo.BlobObject(entry.Hash)
	if err != nil {
		return err
	}
	content, err := blob.Reader()
	if err != nil {
		return err
	}
	defer content.Close()
	if entry.Mode == filemode.Symlink {
		to, err := io.ReadAll(content)
		if err != nil {
			return err
		}
		if filepath.IsAbs(string(to)) { // go-git commits it as from the app's folder
			return undo.symlink(filepath.Join(undo.dir, string(to)), name)
		}
		return undo.symlink(string(to), name)
	}
	mode := os.FileMode(0o644)
	if entry.Mode == filemode.Executable {
		mode = 0o755
	}
	return undo.write(name, mode, content)
}

func firstLine(s string) string {
	for i, r := range s {
		if r == '\n' {
			return s[:i]
		}
	}
	return s
}

// alwaysIgnored are deploy artifacts holding plaintext. They must never be
// committed, whatever the worktree's .gitignore says: a rollback restores
// a .gitignore written before some of them existed. neverCommitted already
// keeps them (and every other derived artifact) out of each commit; listing
// them in .gitignore too keeps a manual `git add -A` in the folder honest.
var alwaysIgnored = []string{envSecretsRel, envSharedRel, envSharedSecretsRel}

// ensureIgnored appends any of alwaysIgnored missing from dir/.gitignore.
func ensureIgnored(dir string) error {
	path := filepath.Join(dir, gitignoreRel)
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	have := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		have[strings.TrimSpace(line)] = true
	}
	var add []string
	for _, p := range alwaysIgnored {
		if !have[p] {
			add = append(add, p)
		}
	}
	if len(add) == 0 {
		return nil
	}
	out := string(raw)
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return os.WriteFile(path, []byte(out+strings.Join(add, "\n")+"\n"), 0o644)
}
