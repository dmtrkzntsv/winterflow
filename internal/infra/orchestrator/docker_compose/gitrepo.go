package dockercompose

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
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

	"winterflow/pkg/logger"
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

// besideArtifacts are the copies a save keeps beside a file, in any folder.
const besideArtifacts = undoBesidePrefix + "*"

// neverCommitted are derivedArtifacts, tempArtifacts and besideArtifacts as go-git
// patterns. go-git does not read .git/info/exclude, so they ride on every
// commit's worktree.
var neverCommitted = func() []gitignore.Pattern {
	out := make([]gitignore.Pattern, 0, len(derivedArtifacts)+2)
	for _, rel := range append(slices.Clone(derivedArtifacts), tempArtifacts) {
		out = append(out, gitignore.ParsePattern("/"+rel, nil))
	}
	return append(out, gitignore.ParsePattern(besideArtifacts, nil))
}()

// gitCommitAll stages everything (honoring .gitignore and neverCommitted)
// and commits. A clean worktree is a no-op that returns the current HEAD
// hash, so callers can commit unconditionally after a save.
func gitCommitAll(dir, subject string) (string, error) {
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
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return err
	}
	tree, err := commit.Tree()
	if err != nil {
		return err
	}
	files, err := treeFiles(tree)
	if err != nil {
		return err
	}
	for name, entry := range files {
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

// gitRestore makes the worktree match the tree of the given commit: files in
// the target tree are (re)written, and files tracked at HEAD but absent from
// the target are deleted. A file that fails doesn't keep the others back: the
// error names every one. Untracked/ignored files (e.g. .env.secrets) are left
// alone. It does NOT commit — the caller commits the restored tree so history
// stays linear.
func gitRestore(log *logger.Logger, dir, hash string) error {
	// Large files are read from the repository in pieces, never as a whole.
	repo, err := git.Open(filesystem.NewStorageWithOptions(osfs.New(filepath.Join(dir, git.GitDirName)), cache.NewObjectLRUDefault(),
		filesystem.Options{LargeObjectThreshold: 1 << 20}), osfs.New(dir))
	if err != nil {
		return err
	}
	target, err := repo.CommitObject(plumbing.NewHash(hash))
	if err != nil {
		return fmt.Errorf("resolve commit %s: %w", hash, err)
	}
	targetTree, err := target.Tree()
	if err != nil {
		return err
	}
	files, err := treeFiles(targetTree)
	if err != nil {
		return err
	}

	var failed []error
	fail := func(name string, err error) {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = append(failed, fmt.Errorf("%s: %w", name, err))
		}
	}

	// Delete files tracked at HEAD that the target tree doesn't have.
	if head, err := repo.Head(); err == nil {
		if headCommit, err := repo.CommitObject(head.Hash()); err == nil {
			if headTree, err := headCommit.Tree(); err == nil {
				tracked, err := treeFiles(headTree)
				if err != nil {
					return err
				}
				for name := range tracked {
					if _, keep := files[name]; !keep {
						fail(name, os.Remove(filepath.Join(dir, name)))
					}
				}
			}
		}
	}

	// Write the target tree's files.
	for name, entry := range files {
		if err := restoreFile(log, repo, dir, name, entry); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(failed...)
}

// treeFiles are the files of a commit's tree by name, without their content.
func treeFiles(tree *object.Tree) (map[string]object.TreeEntry, error) {
	out := map[string]object.TreeEntry{}
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		name, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if entry.Mode != filemode.Dir && entry.Mode != filemode.Submodule {
			out[name] = entry
		}
	}
}

// restoreFile writes one file of a commit, unless it is there already. Its
// content is on the disk before the file is touched (putFile), so a full disk
// leaves the file as it was.
func restoreFile(log *logger.Logger, repo *git.Repository, dir, name string, entry object.TreeEntry) error {
	path := filepath.Join(dir, name)
	if entry.Mode == filemode.Symlink { // its content is where it leads
		return restoreLink(repo, path, entry.Hash)
	}
	info, err := os.Stat(path)
	if err == nil {
		if hash, err := fileHash(path); err == nil && hash == entry.Hash {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	blob, err := repo.BlobObject(entry.Hash)
	if err != nil {
		return err
	}
	content, err := blob.Reader()
	if err != nil {
		return err
	}
	defer content.Close()
	tmp := filepath.Join(dir, restoreDirRel)
	defer func() { _ = os.RemoveAll(tmp) }()
	copy := filepath.Join(tmp, "file")
	if err := writeCopy(copy, content); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info != nil {
		mode = info.Mode().Perm()
	} else if entry.Mode == filemode.Executable {
		mode = 0o755
	}
	return putFile(log, dir, path, copy, mode, info)
}

// restoreLink makes path the symbolic link a commit has there.
func restoreLink(repo *git.Repository, path string, hash plumbing.Hash) error {
	blob, err := repo.BlobObject(hash)
	if err != nil {
		return err
	}
	content, err := blob.Reader()
	if err != nil {
		return err
	}
	defer content.Close()
	to, err := io.ReadAll(content)
	if err != nil {
		return err
	}
	if now, err := os.Readlink(path); err == nil && now == string(to) {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.Symlink(string(to), path)
}

// fileHash is the name git gives the content of a file.
func fileHash(path string) (plumbing.Hash, error) {
	f, size, err := openRegular(path)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	defer f.Close()
	h := plumbing.NewHasher(plumbing.BlobObject, size)
	if _, err := io.Copy(h, f); err != nil {
		return plumbing.ZeroHash, err
	}
	return h.Sum(), nil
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
