package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
)

// newUpstream creates a local git repo acting as the remote, returning its
// path and a commit function that writes a file and commits.
func newUpstream(t *testing.T) (string, func(rel, content string) string) {
	t.Helper()
	up := t.TempDir()
	if err := gitEnsure(up); err != nil {
		t.Fatal(err)
	}
	commit := func(rel, content string) string {
		writeFileT(t, up, rel, content)
		h, err := gitCommitAll(up, "upstream: "+rel)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	return up, commit
}

func TestSourceFromConfig(t *testing.T) {
	if got := sourceFromConfig(map[string]any{"name": "x"}); got != nil {
		t.Fatalf("no source key -> nil, got %+v", got)
	}
	cfg := map[string]any{
		"source": map[string]any{
			"repo_url":     "https://example.com/repo.git",
			"branch":       "main",
			"compose_path": "deploy/compose.yml",
			"auto_update":  true,
			"poll_seconds": float64(60), // JSON numbers decode as float64
		},
	}
	got := sourceFromConfig(cfg)
	if got == nil || got.RepoURL != "https://example.com/repo.git" || got.Branch != "main" ||
		got.ComposePath != "deploy/compose.yml" || !got.AutoUpdate || got.PollSeconds != 60 {
		t.Fatalf("sourceFromConfig = %+v", got)
	}
}

func TestEnsureSourceClonesAndFollowsHead(t *testing.T) {
	r := newTestRepo(t)
	up, commit := newUpstream(t)
	c1 := commit("compose.yml", "one\n")

	dir := filepath.Join(r.cfg.GetAppsDataDir(), "app-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	spec := sourceSpec{RepoURL: up, Branch: "master"}

	sha, err := r.ensureSource(context.Background(), dir, spec, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if sha != c1 {
		t.Fatalf("sha = %s, want %s", sha, c1)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "source", "compose.yml")); string(got) != "one\n" {
		t.Fatalf("source content = %q", got)
	}
	lock, ok := readSourceLock(dir)
	if !ok || lock.SHA != c1 {
		t.Fatalf("lock = %+v ok=%v", lock, ok)
	}

	// No upstream change: same SHA.
	again, err := r.ensureSource(context.Background(), dir, spec, "", "", nil)
	if err != nil || again != c1 {
		t.Fatalf("second ensure = %s, %v", again, err)
	}

	// Upstream advances: follow head.
	c2 := commit("compose.yml", "two\n")
	sha2, err := r.ensureSource(context.Background(), dir, spec, "", "", nil)
	if err != nil || sha2 != c2 {
		t.Fatalf("after advance = %s, %v (want %s)", sha2, err, c2)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "source", "compose.yml")); string(got) != "two\n" {
		t.Fatalf("source content after advance = %q", got)
	}
}

func TestEnsureSourcePinWinsOverHead(t *testing.T) {
	r := newTestRepo(t)
	up, commit := newUpstream(t)
	c1 := commit("f", "v1\n")
	commit("f", "v2\n") // head moves on

	dir := filepath.Join(r.cfg.GetAppsDataDir(), "app-1")
	_ = os.MkdirAll(dir, 0o755)
	spec := sourceSpec{RepoURL: up, Branch: "master"}

	sha, err := r.ensureSource(context.Background(), dir, spec, "", c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sha != c1 {
		t.Fatalf("pinned sha = %s, want %s", sha, c1)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "source", "f")); string(got) != "v1\n" {
		t.Fatalf("pinned content = %q", got)
	}
}

func TestEnsureSourceMissingBranchErrors(t *testing.T) {
	r := newTestRepo(t)
	up, commit := newUpstream(t)
	commit("f", "x\n")

	dir := filepath.Join(r.cfg.GetAppsDataDir(), "app-1")
	_ = os.MkdirAll(dir, 0o755)
	if _, err := r.ensureSource(context.Background(), dir, sourceSpec{RepoURL: up, Branch: "nope"}, "", "", nil); err == nil {
		t.Fatal("expected error for missing branch")
	}
}

// The address of a private repository may hold a password or a token: no
// error, warning or wrapped cause quotes it.
func TestSourceErrorsHideCredentials(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	hidden := func(t *testing.T, text string) {
		t.Helper()
		for _, s := range []string{"hunter", "jane", "@"} {
			if strings.Contains(text, s) {
				t.Errorf("%q quotes %q", text, s)
			}
		}
	}
	for name, url := range map[string]string{
		"refused":     "http://jane:hunter%402@" + host + "/org/app.git",
		"unreachable": "http://jane:hunter2@127.0.0.1:1/org/app.git",
		"token only":  "http://hunter2@127.0.0.1:1/org/app.git",
		"broken":      "http://jane:hunter%zz2@127.0.0.1:1/org/app.git",
		"broken port": "http://jane:hunter/2@127.0.0.1:1/org/app.git",
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			up, commit := newUpstream(t)
			commit("compose.yml", "services: {}\n")
			if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
				t.Fatal(err)
			}
			check := func(err error) {
				t.Helper()
				if err == nil {
					t.Fatal("no error")
				}
				if !strings.Contains(err.Error(), "/org/app.git") {
					t.Errorf("the address is missing: %v", err)
				}
				for ; err != nil; err = errors.Unwrap(err) {
					hidden(t, err.Error())
				}
			}
			spec := sourceSpec{RepoURL: url, Branch: "master"}
			_, err := r.ensureSource(ctx, t.TempDir(), spec, "", "", nil)
			check(err)
			_, err = r.ensureSource(ctx, r.appDataDir("git-app"), spec, "", "", nil)
			check(err)

			// The app was saved with this address, and is saved again.
			p := sourcePayload(up, "")
			var cfg map[string]any
			_ = json.Unmarshal(p.Config, &cfg)
			cfg["source"].(map[string]any)["repo_url"] = url
			p.Config, _ = json.Marshal(cfg)
			writeFileT(t, r.appDataDir("git-app"), configRel, string(p.Config))
			_, warnings, err := r.SaveAppChecked(ctx, command.SaveAppRequest{App: p, Draft: true})
			if err != nil || len(warnings) != 1 {
				t.Fatalf("%q, %v", warnings, err)
			}
			hidden(t, warnings[0])
		})
	}
}

// The user can be the secret, and a cause can quote it outside a URL.
func TestSourceErrorHidesTheUser(t *testing.T) {
	err := newSourceError("clone", nil, "https://tok%40en:x-oauth-basic@example.com/a.git", "stored",
		errors.New("denied for tok@en (tok%40en), x-oauth-basic, stored"))
	if got, want := err.Error(), "clone https://example.com/a.git: denied for *** (***), ***, ***"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

// A changed repository address is the one fetched from; the clone stays until
// it answers, and keeps the earlier repository's commits for a rollback.
func TestSourceFollowsAChangedAddress(t *testing.T) {
	r := newTestRepo(t)
	one, commitOne := newUpstream(t)
	two, commitTwo := newUpstream(t)
	first := commitOne("marker.txt", "one\n")
	second := commitTwo("marker.txt", "two\n")
	dir := r.appDataDir("git-app")
	at := func(what, sha, text string) {
		t.Helper()
		lock, _ := readSourceLock(dir)
		head, _ := gitHead(filepath.Join(dir, sourceDirRel))
		got, _ := os.ReadFile(filepath.Join(dir, sourceDirRel, "marker.txt"))
		if lock.SHA != sha || head != sha || string(got) != text {
			t.Fatalf("%s: lock %s, head %s, text %q; want %s %q", what, lock.SHA, head, got, sha, text)
		}
	}
	h1, err := r.saveWithoutDeploy(sourcePayload(one, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.saveWithoutDeploy(sourcePayload(two+"-gone", "")); err == nil {
		t.Fatal("an address that does not answer was saved")
	}
	at("refused address", first, "one\n")

	h2, err := r.saveWithoutDeploy(sourcePayload(two, ""))
	if err != nil {
		t.Fatal(err)
	}
	at("changed address", second, "two\n")
	third := commitTwo("marker.txt", "three\n")
	commitOne("marker.txt", "one again\n")
	if changed, _, err := r.refreshSourceWithoutDeploy("git-app", false); err != nil || !changed {
		t.Fatalf("poll: %v, %v", changed, err)
	}
	at("poll", third, "three\n")

	// Back to the earlier repository, and forward again.
	if _, err := r.rollbackWithoutDeploy("git-app", h1, false); err != nil {
		t.Fatal(err)
	}
	at("rollback", first, "one\n")
	if _, err := r.rollbackWithoutDeploy("git-app", h2, false); err != nil {
		t.Fatal(err)
	}
	at("rollback to the second", second, "two\n")

	// The earlier repository is often gone by then: its commit is here.
	if err := os.Rename(one, one+"-away"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Rename(one+"-away", one) }()
	if _, err := r.rollbackWithoutDeploy("git-app", h1, false); err != nil {
		t.Fatal(err)
	}
	at("rollback without the earlier repository", first, "one\n")
}
