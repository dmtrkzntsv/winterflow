package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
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
	sourceMadeRel = ".winterflow/source.tmp" // a clone in the making (tempArtifacts)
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

// sourceAuth builds transport credentials for http(s) upstreams. Tokens use
// the GitHub-compatible x-access-token convention, which GitLab/Gitea also
// accept.
func sourceAuth(repoURL, token string) *githttp.BasicAuth {
	if token == "" || !strings.HasPrefix(repoURL, "http") {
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
// branch head, writes the lock, and returns the checked-out SHA. When the
// worktree already sits at the target with the lock in place it returns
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
		if err := app.RemoveAll(sourceMadeRel); err != nil {
			return "", err
		}
		defer app.RemoveAll(sourceMadeRel)
		if _, err := git.PlainCloneContext(ctx, made, false, cloneOpts); err != nil {
			return "", fmt.Errorf("clone %s: %w", spec.RepoURL, err)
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
		err = writeCheckoutMark(root, mark)
		_ = root.Close()
		if err != nil {
			return "", err
		}
		if !fresh {
			if err := undo.takeClone(app); err != nil {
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
	} else {
		err = repo.FetchContext(ctx, &git.FetchOptions{
			RemoteURL: spec.RepoURL, // not the clone's: the app may have edited its config
			Auth:      auth,
			Force:     true,
			RefSpecs:  []config.RefSpec{branchRefSpec(spec.Branch)},
		})
		if err != nil && err != git.NoErrAlreadyUpToDate {
			return "", fmt.Errorf("fetch %s: %w", spec.RepoURL, err)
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
