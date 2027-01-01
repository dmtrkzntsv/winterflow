package dockercompose

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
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
)

// A git-sourced app keeps its upstream clone under source/ (gitignored from
// winterflow's own history) and records the deployed commit in a committed
// lock file, so rollbacks restore the exact source position too.
const (
	sourceDirRel  = "source"
	sourceLockRel = ".winterflow/source.lock"
	// A clone in the making, and the folder it replaces: tempArtifacts.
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

func writeSourceLock(dir, sha string) error {
	raw, _ := json.Marshal(sourceLock{SHA: sha})
	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(sourceLockRel)), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, sourceLockRel), raw, 0o644)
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
// until restart.
const sourceSyncTimeout = 5 * time.Minute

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
// changed, the earlier repository may be gone. When the worktree already sits
// at the target with the lock in place it returns without touching anything —
// the poller must be free on the idle path.
func (r *Repository) ensureSource(ctx context.Context, dir string, spec sourceSpec, token, pin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, sourceSyncTimeout)
	defer cancel()

	srcDir := filepath.Join(dir, sourceDirRel)
	auth := sourceAuth(spec.RepoURL, token)

	// A crash while a clone took the place of source/.
	if _, err := os.Lstat(srcDir); errors.Is(err, fs.ErrNotExist) {
		if err := os.Rename(filepath.Join(dir, sourceOldRel), srcDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}

	repo, err := git.PlainOpen(srcDir)
	if err != nil {
		cloneOpts := &git.CloneOptions{
			URL:  spec.RepoURL,
			Auth: auth,
		}
		if spec.Branch != "" {
			cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(spec.Branch)
			cloneOpts.SingleBranch = true
		}
		// Cloned beside it: a source/ that is there but does not open stays
		// until there is another one to take its place.
		made := filepath.Join(dir, sourceMadeRel)
		if err := r.clearAway(made); err != nil {
			return "", err
		}
		if _, err = git.PlainCloneContext(ctx, made, false, cloneOpts); err != nil {
			_ = os.RemoveAll(made)
			return "", newSourceError("clone", nil, spec.RepoURL, token, err)
		}
		// Before it is source/: a crash can come before the lock is written.
		if err := os.WriteFile(filepath.Join(made, sourceMarkRel), nil, 0o644); err != nil {
			return "", err
		}
		if err := r.replaceSource(dir); err != nil {
			return "", err
		}
		if repo, err = git.PlainOpen(srcDir); err != nil {
			return "", err
		}
	} else if pin == "" || !hasCommit(repo, pin) {
		// From the configured address, which a save may have changed since
		// the clone was made. A fetch that fails changes nothing here.
		err = repo.FetchContext(ctx, &git.FetchOptions{
			RemoteURL: spec.RepoURL,
			Auth:      auth,
			Force:     true,
			RefSpecs:  []config.RefSpec{branchRefSpec(spec.Branch)},
		})
		if err != nil && err != git.NoErrAlreadyUpToDate {
			return "", newSourceError("fetch", errSourceFetch, spec.RepoURL, token, err)
		}
	}
	if err := setOrigin(repo, spec.RepoURL); err != nil {
		return "", fmt.Errorf("record the repository's address: %w", err)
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
	// the (expensive) forced checkout and lock rewrite entirely.
	if head, err := repo.Head(); err == nil && head.Hash().String() == target {
		if lock, ok := readSourceLock(dir); ok && lock.SHA == target {
			return target, nil
		}
	}

	wt, err := repo.Worktree()
	if err != nil {
		return "", err
	}
	if err := wt.Checkout(&git.CheckoutOptions{Hash: plumbing.NewHash(target), Force: true}); err != nil {
		// A pinned commit (rollback) can predate the branch-narrowed history —
		// retry once after a full fetch of all branches.
		ferr := repo.FetchContext(ctx, &git.FetchOptions{RemoteURL: spec.RepoURL, Auth: auth, Force: true, RefSpecs: []config.RefSpec{allHeadsRefSpec}})
		if ferr != nil && ferr != git.NoErrAlreadyUpToDate {
			return "", fmt.Errorf("checkout %s: %w", target, err)
		}
		if err := wt.Checkout(&git.CheckoutOptions{Hash: plumbing.NewHash(target), Force: true}); err != nil {
			return "", fmt.Errorf("checkout %s: %w", target, err)
		}
	}

	if err := writeSourceLock(dir, target); err != nil {
		return "", err
	}
	return target, nil
}

// replaceSource puts the clone at sourceMadeRel in the place of source/. A
// crash in between leaves the earlier one at sourceOldRel (ensureSource).
func (r *Repository) replaceSource(dir string) error {
	src, old := filepath.Join(dir, sourceDirRel), filepath.Join(dir, sourceOldRel)
	if err := r.clearAway(old); err != nil {
		return err
	}
	if err := os.Rename(src, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(filepath.Join(dir, sourceMadeRel), src); err != nil {
		_ = os.Rename(old, src)
		return err
	}
	if err := r.clearAway(old); err != nil {
		r.log.Warn("remove the earlier clone", "dir", old, "error", err)
	}
	return nil
}

// clearAway frees the name of a folder in .winterflow/ and removes it. What
// can't be removed (a container may have left files of its own in it) is
// logged, stays under another name and is tried again with the next one.
func (r *Repository) clearAway(path string) error {
	waste := filepath.Join(filepath.Dir(path), sourceWastePrefix)
	if err := os.Rename(path, waste+rand.Text()+".tmp"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	left, _ := filepath.Glob(waste + "*.tmp")
	for _, p := range left {
		if err := os.RemoveAll(p); err != nil {
			r.log.Warn("remove an earlier clone of an app's repository", "dir", p, "error", err)
		}
	}
	return nil
}

// errOwnSource refuses to take an app's own folder for the repository.
var errOwnSource = errors.New("This app already has a folder named source, which Winterflow needs for the repository. Rename it and try again.")

// checkOwnSource refuses a save that makes an app git-sourced while it has a
// source/ of its own, which the clone would replace.
func (r *Repository) checkOwnSource(dir string) error {
	src := filepath.Join(dir, sourceDirRel)
	if _, err := os.Lstat(src); err != nil || r.appSourceSpec(dir) != nil || agentClone(dir) {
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
	src := filepath.Join(dir, sourceDirRel)
	head, err := gitHead(src)
	if err != nil {
		return false
	}
	if _, err := os.Lstat(filepath.Join(src, sourceMarkRel)); err == nil {
		return true
	}
	if lock, ok := readSourceLock(dir); ok && lock.SHA == head {
		return true
	}
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return false
	}
	commits, err := repo.Log(&git.LogOptions{})
	if err != nil {
		return false
	}
	defer commits.Close()
	found := false
	_ = commits.ForEach(func(c *object.Commit) error {
		file, err := c.File(sourceLockRel)
		if err != nil {
			return nil // no repository then
		}
		raw, err := file.Contents()
		var lock sourceLock
		if err == nil && json.Unmarshal([]byte(raw), &lock) == nil && lock.SHA == head {
			found = true
			return storer.ErrStop
		}
		return nil
	})
	return found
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

// setOrigin keeps the clone's own remote at the address it is fetched from.
func setOrigin(repo *git.Repository, repoURL string) error {
	cfg, err := repo.Config()
	if err != nil {
		return err
	}
	origin := cfg.Remotes[git.DefaultRemoteName]
	if origin == nil || slices.Equal(origin.URLs, []string{repoURL}) {
		return nil
	}
	origin.URLs = []string{repoURL}
	return repo.SetConfig(cfg)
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
