package dockercompose

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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
// hold plaintext secrets). They never belong in the app's history: the
// .gitignore lists them, and every commit excludes them (neverCommitted)
// whatever .gitignore says — a rollback restores an old .gitignore that may
// not list them.
var derivedArtifacts = []string{envSecretsRel, envSharedRel, envSharedSecretsRel, deployedRel, runRel, storageEnvRel, composeOverrideRel}

// tempArtifacts are the temp files of the agent's own atomic writes in
// .winterflow/ (fsutil.WriteFile's config.json.tmp): a crash mid-write
// leaves one behind, and the next commit must not pick it up. App files
// can't live in .winterflow/ (safeRel), so the glob takes nothing of theirs.
const tempArtifacts = ".winterflow/*.tmp"

// neverCommitted are derivedArtifacts, tempArtifacts and the temp file of a
// source checkout as go-git patterns. go-git does not read
// .git/info/exclude, so they ride on every commit's worktree.
var neverCommitted = func() []gitignore.Pattern {
	out := make([]gitignore.Pattern, 0, len(derivedArtifacts)+2)
	for _, rel := range append(slices.Clone(derivedArtifacts), tempArtifacts) {
		out = append(out, gitignore.ParsePattern("/"+rel, nil))
	}
	return append(out, gitignore.ParsePattern(checkoutTmpName, nil))
}()

// isGitSourced reports whether the app in dir has its files from a repository.
func isGitSourced(dir string) bool {
	raw, _ := os.ReadFile(filepath.Join(dir, configRel))
	_, gitSourced := ownSource(raw)
	return gitSourced
}

// gitCommitAll stages everything (honoring .gitignore and neverCommitted)
// and commits; of source/ with a clone only the editor's files (guardSource).
// A clean worktree is a no-op that returns the current HEAD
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
	if err := guardSource(repo, wt, dir); err != nil {
		return "", err
	}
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

// gitTracked reports whether commit hash has the file rel.
func gitTracked(dir, hash, rel string) bool {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return false
	}
	c, err := repo.CommitObject(plumbing.NewHash(hash))
	if err != nil {
		return false
	}
	_, err = c.File(filepath.ToSlash(rel))
	return err == nil
}

// gitRestore makes the worktree match the tree of the given commit: files in
// the target tree are (re)written, and files tracked at HEAD but absent from
// the target are deleted. Untracked/ignored files (e.g. .env.secrets) are left
// alone, and so is what is in source/ with a clone, whatever the commits have
// of it (sourceown.go). It does NOT commit — the caller commits the restored
// tree so history stays linear.
func gitRestore(dir, hash string) error {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return err
	}
	target, err := repo.CommitObject(plumbing.NewHash(hash))
	if err != nil {
		return fmt.Errorf("resolve commit %s: %w", hash, err)
	}
	now, then, err := readRevisions(repo, dir, hash)
	if err != nil {
		return err
	}
	if err := checkEditorFiles(repo, dir, now, then); err != nil {
		return err
	}

	// Delete files tracked at HEAD that the target tree doesn't have.
	for name := range now.files {
		if now.has(name) && !then.has(name) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}

	// Write the target tree's files.
	files, err := target.Files()
	if err != nil {
		return err
	}
	return files.ForEach(func(f *object.File) error {
		if !then.has(f.Name) {
			return nil
		}
		return writeCommitted(dir, f)
	})
}

// writeCommitted writes a file of one of the app's commits into its folder.
func writeCommitted(dir string, f *object.File) error {
	content, err := f.Contents()
	if err != nil {
		return err
	}
	dst := filepath.Join(dir, f.Name)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if f.Mode == filemode.Executable {
		mode = 0o755
	}
	return os.WriteFile(dst, []byte(content), mode)
}

// restoreAdds lists what gitRestore(dir, hash) is going to add: the files only
// that commit has, and the folders made for them, a folder before what is in
// it. One that is there already is not listed, but for a file of the clone
// that the editor's takes the place of (restoreSource brings that back). With
// a HEAD that can't be read nothing is known to be added.
func restoreAdds(dir, hash string) []string {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return nil
	}
	now, then, err := readRevisions(repo, dir, hash)
	if err != nil || now.files == nil {
		return nil
	}
	clone, closeClone := openClone(dir)
	defer closeClone()
	var out []string
	seen := map[string]bool{}
	for name := range then.files {
		if !then.has(name) || now.has(name) {
			continue
		}
		for i, c := range name + "/" {
			if c != '/' || seen[name[:i]] {
				continue
			}
			seen[name[:i]] = true
			// A file of HEAD in the place of a folder goes.
			goes := now.has(name[:i])
			taken := i == len(name) && strings.HasPrefix(name, sourcePrefix) && clone.cloneHas(name)
			if _, err := os.Lstat(filepath.Join(dir, name[:i])); goes || taken || errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				out = append(out, name[:i])
			}
		}
	}
	return out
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
