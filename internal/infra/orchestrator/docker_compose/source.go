package dockercompose

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"winterflow/pkg/crypto"
	"winterflow/pkg/fsutil"
)

// A git-sourced app keeps its upstream clone under source/ (gitignored from
// winterflow's own history) and records the deployed commit in a committed
// lock file, so rollbacks restore the exact source position too.
const (
	sourceDirRel  = "source"
	sourceLockRel = ".winterflow/source.lock"
	// A clone in the making, and a source/.git that did not open until it is
	// known whether it comes back: tempArtifacts.
	sourceMadeRel = ".winterflow/source.tmp"
	sourceOldRel  = ".winterflow/source-old.tmp"
	// sourceWastePrefix starts the name of a folder being removed (clearAway).
	sourceWastePrefix = "source-waste-"
	// sourceMarkRel, in a clone, says that the agent made it.
	sourceMarkRel = ".git/winterflow"
)

// sourceSpec is the source configuration carried in the committed config
// blob (minus the token, which lives encrypted in secrets.json).
type sourceSpec struct {
	RepoURL     string
	Branch      string
	ComposePath string
	AutoUpdate  bool
	PollSeconds int
}

// sourceFromConfig extracts the source configuration from a parsed config
// blob; nil when the app is not git-sourced.
func sourceFromConfig(cfg map[string]any) *sourceSpec {
	raw, _ := cfg["source"].(map[string]any)
	if raw == nil {
		return nil
	}
	spec := &sourceSpec{}
	spec.RepoURL, _ = raw["repo_url"].(string)
	spec.Branch, _ = raw["branch"].(string)
	spec.ComposePath, _ = raw["compose_path"].(string)
	spec.AutoUpdate, _ = raw["auto_update"].(bool)
	if v, ok := raw["poll_seconds"].(float64); ok {
		spec.PollSeconds = int(v)
	}
	if spec.RepoURL == "" {
		return nil
	}
	return spec
}

// sourceLock records the deployed upstream commit.
type sourceLock struct {
	SHA string `json:"sha"`
}

func readSourceLock(dir string) (sourceLock, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, sourceLockRel))
	if err != nil {
		return sourceLock{}, false
	}
	var l sourceLock
	if json.Unmarshal(raw, &l) != nil || l.SHA == "" {
		return sourceLock{}, false
	}
	return l, true
}

func writeSourceLock(root *os.Root, sha string) error {
	raw, _ := json.Marshal(sourceLock{SHA: sha})
	if err := root.MkdirAll(filepath.Dir(sourceLockRel), 0o755); err != nil {
		return err
	}
	return replaceFile(root, sourceLockRel, raw, 0o644)
}

// takesToken reports whether an access token is sent to the address. It reads
// the address as sameHost and the git client do, whatever its case.
func takesToken(repoURL string) bool {
	u, err := url.Parse(repoURL)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

// sourceAuth builds transport credentials for http(s) upstreams. Tokens use
// the GitHub-compatible x-access-token convention, which GitLab/Gitea also
// accept.
func sourceAuth(repoURL, token string) *githttp.BasicAuth {
	if token == "" || !takesToken(repoURL) {
		return nil
	}
	return &githttp.BasicAuth{Username: "x-access-token", Password: token}
}

// sourceSyncTimeout bounds every upstream git operation. A stalled remote
// (half-open connection, misbehaving proxy) must never wedge the agent's
// command pipeline — in standalone the whole request queue is drained by one
// goroutine, so an unbounded hang here would silently kill app management
// until restart. A first checkout has as long again: it starts over when it is
// cut off, so a slow clone must not use up its time.
var sourceSyncTimeout = 5 * time.Minute

// errSourceFetch marks an upstream that could not be fetched into a clone
// that is there: source/ and its lock are as they were.
var errSourceFetch = errors.New("fetch")

// sourceError is a failed clone or fetch. Its text never quotes the
// credentials of the repository's address, so the cause, which may, is only
// in the text and not unwrapped.
type sourceError struct {
	text string
	kind error // errSourceFetch, or nil
}

func (e *sourceError) Error() string { return e.text }
func (e *sourceError) Unwrap() error { return e.kind }

// newSourceError says what (clone or fetch) failed for the repository. go-git
// and net/url quote the address and pieces of it in their errors.
func newSourceError(what string, kind error, repoURL, token string, cause error) error {
	userinfo, shown := splitUserinfo(repoURL)
	e := &sourceError{text: what + " " + shown + ": ", kind: kind}
	if _, err := url.Parse(repoURL); err != nil && strings.Contains(repoURL, "://") {
		e.text += "the address is not a valid URL"
		return e
	}
	text := strings.ReplaceAll(cause.Error(), repoURL, shown)
	text = urlUserinfo.ReplaceAllString(text, "://")
	secrets := []string{token}
	if userinfo != "" {
		user, password, _ := strings.Cut(userinfo, ":")
		if user == "git" { // the usual SSH user, and part of many words
			user = ""
		}
		for _, v := range []string{password, user} { // the user can be a token
			plain, _ := url.PathUnescape(v)
			secrets = append(secrets, v, plain)
		}
	}
	for _, s := range secrets {
		if s != "" {
			text = strings.ReplaceAll(text, s, "***")
		}
	}
	e.text += text
	return e
}

// urlUserinfo is the credentials part of a URL within a text.
var urlUserinfo = regexp.MustCompile(`://[^\s"']*@`)

// redactedURL is a repository's address without its credentials: all up to
// the last @, so a password that was not escaped goes too.
func redactedURL(repoURL string) string {
	_, shown := splitUserinfo(repoURL)
	return shown
}

// splitUserinfo takes the credentials out of a repository's address; a path
// on this server has none.
func splitUserinfo(repoURL string) (userinfo, shown string) {
	scheme, rest := "", repoURL
	if i := strings.Index(repoURL, "://"); i >= 0 {
		scheme, rest = repoURL[:i+3], repoURL[i+3:]
	} else if strings.HasPrefix(repoURL, "/") || strings.HasPrefix(repoURL, ".") {
		return "", repoURL
	}
	i := strings.LastIndex(rest, "@")
	if i < 0 {
		return "", repoURL
	}
	return rest[:i], scheme + rest[i+1:]
}

// allHeadsRefSpec fetches every branch; used only as a fallback when a pinned
// commit isn't reachable from the configured branch alone.
const allHeadsRefSpec = config.RefSpec("+refs/heads/*:refs/remotes/origin/*")

// branchRefSpec narrows fetches to the configured branch — polling a big
// upstream must not pay for branches we never deploy.
func branchRefSpec(branch string) config.RefSpec {
	if branch == "" {
		return allHeadsRefSpec
	}
	return config.RefSpec(fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", branch, branch))
}

// ensureSource makes {dir}/source a checkout of the upstream: cloned on first
// use, fetched after. It checks out `pin` when given (rollback), else the
// branch head, writes the lock, and returns the checked-out SHA. A pin the
// clone already has needs no network: after the repository's address was
// changed, the earlier repository may be gone. When the worktree already sits at the target with the lock in place it returns
// without touching anything — the poller must be free on the idle path. With
// undo it records there what it does, for the caller to take back or forget,
// and also puts back the files that are missing.
func (r *Repository) ensureSource(ctx context.Context, dir string, spec sourceSpec, token, pin string, undo *sourceUndo) (string, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, sourceSyncTimeout)
	defer cancel()

	srcDir := filepath.Join(dir, sourceDirRel)
	auth := sourceAuth(spec.RepoURL, token)
	if undo != nil && undo.err != nil {
		return "", undo.err
	}
	app, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer app.Close()
	// The whole of source/, from a version that replaced it as such and was cut
	// off. Else there is only a .git at sourceOldRel (takeClone).
	if _, err := app.Lstat(sourceDirRel); errors.Is(err, fs.ErrNotExist) {
		if _, err := app.Lstat(filepath.Join(sourceOldRel, git.GitDirName)); err == nil {
			if err := app.Rename(sourceOldRel, sourceDirRel); err != nil {
				return "", err
			}
		}
	}
	if err := checkClone(app); err != nil {
		return "", err
	}
	if err := r.settleKept(app); err != nil {
		return "", fmt.Errorf("prepare %s: %w", sourceDirRel, err)
	}
	// Where source/ is: a rollback has written its revision's lock already.
	lock, _ := readSourceLock(dir)
	if undo != nil {
		lock = undo.lockWas()
	}

	// Without a source/ it is made whole beside its place, and has it only
	// when all of it is on the disk: one sync then does for all the files.
	fresh, at := false, srcDir
	repo, err := openRepo(dir)
	cloned := err != nil
	if cloned {
		cloneOpts := &git.CloneOptions{
			URL:        spec.RepoURL,
			Auth:       auth,
			NoCheckout: true,
		}
		if spec.Branch != "" {
			cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(spec.Branch)
			cloneOpts.SingleBranch = true
		}
		// Only the .git of a source/ that is there but does not open is
		// replaced: the app's live data may be next to it.
		made := filepath.Join(dir, sourceMadeRel)
		if err := r.clearAway(app, sourceMadeRel); err != nil {
			return "", err
		}
		defer app.RemoveAll(sourceMadeRel)
		if _, err := git.PlainCloneContext(ctx, made, false, cloneOpts); err != nil {
			return "", newSourceError("clone", nil, spec.RepoURL, token, err)
		}
		if _, err := app.Lstat(sourceDirRel); errors.Is(err, fs.ErrNotExist) {
			fresh, at = true, made
		}
		// The files there, if any, are those of the last lock, or of a
		// checkout that was cut off.
		mark, ok := readCheckoutMark(srcDir)
		if !ok && !fresh {
			mark.Base = lock.SHA
		}
		root, err := openSource(made)
		if err != nil {
			return "", err
		}
		// Before it is source/: a crash can come before the lock is written.
		err = errors.Join(writeCheckoutMark(root, mark), replaceFile(root, sourceMarkRel, nil, 0o644))
		_ = root.Close()
		if err != nil {
			return "", err
		}
		if !fresh {
			if err := r.takeClone(app, undo); err != nil {
				return "", err
			}
			if err := app.Rename(filepath.Join(sourceMadeRel, git.GitDirName), filepath.Join(sourceDirRel, git.GitDirName)); err != nil {
				return "", err
			}
			if undo != nil {
				undo.moved = true
			}
		}
		if repo, err = git.PlainOpen(at); err != nil {
			return "", err
		}
	} else if pin == "" || !hasCommit(repo, pin) {
		// A fetch that fails changes nothing here.
		err = repo.FetchContext(ctx, &git.FetchOptions{
			RemoteURL: spec.RepoURL, // not the clone's: the app may have edited its config
			Auth:      auth,
			Force:     true,
			RefSpecs:  []config.RefSpec{branchRefSpec(spec.Branch)},
		})
		if err != nil && err != git.NoErrAlreadyUpToDate {
			return "", newSourceError("fetch", errSourceFetch, spec.RepoURL, token, err)
		}
	}
	if !fresh {
		if err := setOrigin(app, spec.RepoURL, undo); err != nil {
			return "", fmt.Errorf("record the repository's address: %w", err)
		}
	}

	target := pin
	if target == "" {
		rev, err := repo.ResolveRevision(plumbing.Revision("refs/remotes/origin/" + spec.Branch))
		if err != nil {
			return "", fmt.Errorf("resolve branch %q: %w", spec.Branch, err)
		}
		target = rev.String()
	}

	// Idle fast path: nothing moved, worktree and lock already match — skip
	// the checkout and lock rewrite entirely.
	mark := filepath.Join(at, checkoutMarkRel)
	if head, err := repo.Head(); err == nil && undo == nil && head.Hash().String() == target && lock.SHA == target {
		if _, err := os.Lstat(mark); errors.Is(err, fs.ErrNotExist) {
			return target, nil
		}
	}

	hash := plumbing.NewHash(target)
	if _, err := repo.CommitObject(hash); err != nil {
		// A pinned commit (rollback) can predate the branch-narrowed history —
		// look for it once with a full fetch of all branches.
		ferr := repo.FetchContext(ctx, &git.FetchOptions{RemoteURL: spec.RepoURL, Auth: auth, Force: true, RefSpecs: []config.RefSpec{allHeadsRefSpec}})
		if ferr != nil && ferr != git.NoErrAlreadyUpToDate {
			return "", fmt.Errorf("checkout %s: %w", target, err)
		}
	}
	if cloned { // cut off for the time that took, it would start over each time
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, sourceSyncTimeout)
		defer cancel()
	}
	if err := checkoutSource(ctx, repo, at, hash, lock.SHA, editorFiles(ctx, dir), !fresh, undo); err != nil {
		return "", sourceErr("checkout "+target, err)
	}
	if fresh {
		if err := fsutil.SyncFS(at); err != nil {
			return "", fmt.Errorf("sync %s: %w", sourceDirRel, err)
		}
		if err := app.Rename(sourceMadeRel, sourceDirRel); err != nil {
			return "", err
		}
		if undo != nil {
			undo.made = true
		}
		fsutil.SyncDir(dir)
	}

	if err := writeSourceLock(app, target); err != nil {
		return "", err
	}
	if err := app.Remove(filepath.Join(sourceDirRel, checkoutMarkRel)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return target, nil
}

// clearAway frees the name of a folder in an app's folder and removes it. What
// can't be removed (a container may have left files of its own in it) is
// logged, stays under another name in .winterflow/ and is tried again with the
// next one.
func (r *Repository) clearAway(app *os.Root, rel string) error {
	own := filepath.Dir(sourceMadeRel)
	if err := app.Rename(rel, filepath.Join(own, sourceWastePrefix+rand.Text()+".tmp")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	entries, _ := fs.ReadDir(app.FS(), own)
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, sourceWastePrefix) && strings.HasSuffix(name, ".tmp") {
			if err := app.RemoveAll(filepath.Join(own, name)); err != nil {
				r.log.Warn("remove an earlier clone of an app's repository", "dir", app.Name(), "name", name, "error", err)
			}
		}
	}
	return nil
}

// errOwnSource refuses to take an app's own folder for the repository.
var errOwnSource = errors.New("This app already has a folder named source, which Winterflow needs for the repository. Rename it and try again.")

// takesOwnSource is set by tests only: earlier versions did take the folder, and
// the apps they did so for have it in their history.
var takesOwnSource = false

// checkOwnSource refuses a save that makes an app git-sourced while it has a
// source/ of its own, which the clone would replace.
func (r *Repository) checkOwnSource(dir string) error {
	src := filepath.Join(dir, sourceDirRel)
	if _, err := os.Lstat(src); err != nil || takesOwnSource || r.appSourceSpec(dir) != nil || agentClone(dir) {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(dir, configRel)); errors.Is(err, fs.ErrNotExist) {
		if _, err := gitHead(dir); noCommit(err) {
			return nil // no app yet: what a first save left when it was cut off
		}
	}
	return errOwnSource
}

// agentClone reports whether the agent cloned the source/ of an app that uses
// no repository now: it carries the agent's mark or, when it is older than
// that, its commit is one that a source.lock names. The lock itself may be
// gone (a rollback to a revision without a repository), so the app's history
// is searched too: only for a save that is otherwise refused.
func agentClone(dir string) bool {
	repo, err := openRepo(dir)
	if err != nil {
		return false
	}
	head, err := repo.Head()
	if err != nil {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dir, sourceDirRel, sourceMarkRel)); err == nil {
		return true
	}
	sha := head.Hash().String()
	if lock, ok := readSourceLock(dir); ok && lock.SHA == sha {
		return true
	}
	found, err := lockInHistory(dir, func(lock sourceLock) bool { return lock.SHA == sha })
	return err == nil && found
}

// clonedByHand reports whether the clone in source/ is surely not the agent's:
// it opens, has no mark, and the app never used a repository. What can't be
// told is no such clone. It can search the app's whole history, so it is asked
// only for a clone without the mark in an app that uses no repository.
func clonedByHand(dir string) bool {
	if _, err := openRepo(dir); err != nil {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dir, sourceDirRel, sourceMarkRel)); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dir, sourceLockRel)); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	found, err := lockInHistory(dir, func(sourceLock) bool { return true })
	return err == nil && !found
}

// lockInHistory reports whether a commit of the app in dir has a source.lock
// that is.
func lockInHistory(dir string, is func(sourceLock) bool) (found bool, err error) {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return false, err
	}
	commits, err := repo.Log(&git.LogOptions{})
	if err != nil {
		return false, err
	}
	defer commits.Close()
	err = commits.ForEach(func(c *object.Commit) error {
		file, err := c.File(sourceLockRel)
		if errors.Is(err, object.ErrFileNotFound) {
			return nil // no repository then
		}
		if err != nil {
			return err
		}
		raw, err := file.Contents()
		if err != nil {
			return err
		}
		var lock sourceLock
		if json.Unmarshal([]byte(raw), &lock) == nil && is(lock) {
			found = true
			return storer.ErrStop
		}
		return nil
	})
	return found, err
}

// sameHost reports whether two repository addresses are on one server: the
// same scheme, host and port. One that does not parse is on none but its own.
func sameHost(a, b string) bool {
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		return map[string]string{"https": "443", "http": "80"}[u.Scheme]
	}
	return ua.Scheme == ub.Scheme && strings.EqualFold(ua.Hostname(), ub.Hostname()) && port(ua) == port(ub)
}

// hasCommit reports whether the clone has the commit.
func hasCommit(repo *git.Repository, sha string) bool {
	_, err := repo.CommitObject(plumbing.NewHash(sha))
	return err == nil
}

// setOrigin keeps the clone's own remote at the address it is fetched from. Its
// config is only for who looks with git (a fetch names the address), so one
// that is not a plain file, or does not read, is left alone.
func setOrigin(app *os.Root, repoURL string, undo *sourceUndo) error {
	rel := filepath.Join(sourceDirRel, git.GitDirName, "config")
	f, info, err := openRegular(app, rel, os.O_RDONLY)
	if err != nil {
		return nil
	}
	raw, err := io.ReadAll(f)
	_ = f.Close()
	cfg := config.NewConfig()
	if err != nil || cfg.Unmarshal(raw) != nil {
		return nil
	}
	origin := cfg.Remotes[git.DefaultRemoteName]
	if origin == nil || slices.Equal(origin.URLs, []string{repoURL}) {
		return nil
	}
	origin.URLs = []string{repoURL}
	next, err := cfg.Marshal()
	if err != nil || bytes.Equal(next, raw) {
		return err
	}
	if undo != nil {
		undo.config = &configChange{was: raw, info: info, now: next}
	}
	if err := replaceFile(app, rel, next, info.Mode().Perm()); err != nil {
		return err
	}
	return ownAs(app, rel, info)
}

// sourceTokenPlaintext decrypts the stored repo token; empty when absent or
// undecryptable (anonymous access is attempted then).
func (r *Repository) sourceTokenPlaintext(dir string) string {
	return r.decryptSourceToken(loadSecretStore(dir).SourceToken)
}

// decryptSourceToken decrypts a repo token's ciphertext; empty when there is
// none or it can't be decrypted (anonymous access is attempted then).
func (r *Repository) decryptSourceToken(ciphertext string) string {
	if ciphertext == "" {
		return ""
	}
	plaintext, err := crypto.DecryptWithPrivateKey(r.cfg.GetAgentKeyPath(), ciphertext)
	if err != nil {
		r.log.Warn("failed to decrypt source token, trying anonymous", "error", err)
		return ""
	}
	return plaintext
}
