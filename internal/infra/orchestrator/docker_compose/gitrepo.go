package dockercompose

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/go-git/go-git/v5/plumbing/object"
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
func gitRestore(dir, hash string) error {
	repo, err := git.PlainOpen(dir)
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

	targetFiles := map[string]struct{}{}
	if err := targetTree.Files().ForEach(func(f *object.File) error {
		targetFiles[f.Name] = struct{}{}
		return nil
	}); err != nil {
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
				if err := headTree.Files().ForEach(func(f *object.File) error {
					if _, keep := targetFiles[f.Name]; !keep {
						fail(f.Name, os.Remove(filepath.Join(dir, f.Name)))
					}
					return nil
				}); err != nil {
					return err
				}
			}
		}
	}

	// Write the target tree's files.
	if err := targetTree.Files().ForEach(func(f *object.File) error {
		if err := restoreFile(dir, f); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", f.Name, err))
		}
		return nil
	}); err != nil {
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

// restoreFile writes one file of a commit, unless it is there already. Its
// content is on the disk before the file is touched (putFile), so a full disk
// leaves the file as it was.
func restoreFile(dir string, f *object.File) error {
	text, err := f.Contents()
	if err != nil {
		return err
	}
	content, path := []byte(text), filepath.Join(dir, f.Name)
	if f.Mode == filemode.Symlink { // its content is where it leads
		if to, err := os.Readlink(path); err == nil && to == text {
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.Symlink(text, path)
	}
	info, err := os.Stat(path)
	if err == nil {
		if now, err := os.ReadFile(path); err == nil && bytes.Equal(now, content) {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp := filepath.Join(dir, restoreDirRel)
	copy, err := writeCopy(tmp, content)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	mode := os.FileMode(0o644)
	if info != nil {
		mode = info.Mode().Perm()
	} else if f.Mode == filemode.Executable {
		mode = 0o755
	}
	return putFile(dir, path, copy, mode, info)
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
