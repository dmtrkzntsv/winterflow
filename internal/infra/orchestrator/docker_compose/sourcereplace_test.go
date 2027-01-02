package dockercompose

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"

	"winterflow/internal/domain/command"
)

// A clone that does not open is made anew, and its address follows the app's.
// Each step of that can fail, in each change that gets there: the app is then
// as it was, with its live data and the clone that does not open, and the next
// try goes through.
func TestReplacedCloneIsTakenBack(t *testing.T) {
	takeOwnSource(t) // a clone that does not open can't be told from the app's own
	hook := func() {}
	atFetch(t, func() { hook() })
	shut := func(rel string, back os.FileMode) func(*testing.T, string) func() {
		return func(t *testing.T, dir string) func() {
			chmodT(t, filepath.Join(dir, rel), 0o500)
			return func() { _ = os.Chmod(filepath.Join(dir, rel), back) }
		}
	}
	steps := map[string]func(t *testing.T, dir string) (allow func()){
		"old clone away": shut("source/.git", 0o755),
		"new clone in": func(t *testing.T, dir string) func() {
			made := filepath.Join(dir, sourceMadeRel)
			hook = func() { chmodT(t, made, 0o500) }
			return func() {
				hook = func() {}
				_ = os.Chmod(made, 0o755)
				_ = os.RemoveAll(made)
			}
		},
		"checkout": shut("source/z", 0o755),
		"lock": func(t *testing.T, dir string) func() {
			writeFileT(t, dir, sourceLockRel+".tmp/x", "x")
			return func() { _ = os.RemoveAll(filepath.Join(dir, sourceLockRel+".tmp")) }
		},
		"commit": noCommits,
	}
	for _, change := range []string{"save", "draft", "switch", "rollback", "poll"} {
		for _, broken := range []bool{true, false} {
			for step, fail := range steps {
				if !broken && strings.Contains(step, "clone") {
					continue // it opens, and only its address changes
				}
				name := change + ", address, " + step
				if broken {
					name = change + ", broken, " + step
				}
				t.Run(name, func(t *testing.T) {
					r, up, src, commit := sourceApp(t, map[string]string{"a.py": "one", "z/file": "one"})
					dir := filepath.Dir(src)
					moved := filepath.Join(t.TempDir(), "moved")
					if err := os.Symlink(up, moved); err != nil {
						t.Fatal(err)
					}
					to := sourcePayload(moved, "")
					if change == "rollback" || change == "poll" {
						if _, err := r.saveWithoutDeploy(to); err != nil {
							t.Fatal(err)
						}
					}
					first, _ := gitHead(dir)
					commit(map[string]string{"a.py": "two", "z/file": "two", "z/new": "two"})
					switch change {
					case "switch":
						if _, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose})); err != nil {
							t.Fatal(err)
						}
					case "rollback":
						if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
							t.Fatal(err)
						}
					case "poll":
						if err := setOrigin(rootT(dir), up, nil); err != nil {
							t.Fatal(err)
						}
					}
					live := map[string]string{"data/live.db": "live", "z/live": "live", "own.txt": "live"}
					for rel, content := range live {
						writeFileT(t, src, rel, content)
					}
					if broken {
						writeFileT(t, src, ".git/config", "[broken")
					} else {
						chmodT(t, filepath.Join(src, ".git/config"), 0o600)
					}
					run := func() error {
						switch change {
						case "rollback":
							_, err := r.rollbackWithoutDeploy("git-app", first, false)
							return err
						case "poll":
							_, _, err := r.refreshSourceWithoutDeploy("git-app", false)
							return err
						}
						_, _, err := r.save(command.SaveAppRequest{App: to, Draft: change == "draft"}, false)
						return err
					}
					before := appState(t, dir)
					allow := fail(t, dir)
					err := run()
					allow()
					if err == nil {
						t.Fatal("it went through")
					}
					wantIn(t, src, live)
					if change != "poll" { // that one goes on from where it was
						if after := appState(t, dir); !maps.Equal(before, after) {
							t.Errorf("%v\nwas %v\nis  %v", err, before, after)
						}
						if !broken {
							if info, err := os.Stat(filepath.Join(src, ".git/config")); err != nil || info.Mode().Perm() != 0o600 {
								t.Errorf("the config: %v, %v", info, err)
							}
						}
					}
					if left, _ := filepath.Glob(filepath.Join(dir, ".winterflow/*.tmp")); len(left) > 0 {
						t.Errorf("left: %v", left)
					}

					if err := run(); err != nil {
						t.Fatal(err)
					}
					wantIn(t, src, live)
					want := "two"
					if change == "rollback" {
						want = "one"
					}
					wantIn(t, src, map[string]string{"a.py": want, "z/file": want, checkoutMarkRel: "", keptRel: ""})
					wantIn(t, dir, map[string]string{sourceOldRel: "", sourceMadeRel: ""})
					if got := originOf(t, src); got != moved {
						t.Errorf("origin = %s, want %s", got, moved)
					}
					if got := sourceInHead(t, dir); len(got) != 0 {
						t.Errorf("in the history: %v", got)
					}
				})
			}
		}
	}
}

func originOf(t *testing.T, src string) string {
	t.Helper()
	repo, err := git.PlainOpen(src)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := repo.Remote(git.DefaultRemoteName)
	if err != nil {
		t.Fatal(err)
	}
	return origin.Config().URLs[0]
}

// The config of the clone is the app's to edit too: what it writes there after
// the sync stays when that is taken back, and a link there is not followed.
func TestOriginLeavesTheAppsConfig(t *testing.T) {
	r, up, src, _ := sourceApp(t, map[string]string{"a.py": "one"})
	dir := filepath.Dir(src)
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Symlink(up, moved); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(src, ".git/config")
	was, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sync := func() *sourceUndo {
		t.Helper()
		undo := newSourceUndo(dir)
		if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: moved, Branch: "master"}, "", "", undo); err != nil {
			t.Fatal(err)
		}
		return undo
	}
	undo := sync()
	if got := originOf(t, src); got != moved {
		t.Errorf("origin = %s", got)
	}
	now, _ := os.ReadFile(cfg)
	edited := string(now) + "[user]\n\tname = app\n"
	writeFileT(t, src, ".git/config", edited)
	if err := undo.undo(); err != nil {
		t.Fatal(err)
	}
	wantIn(t, src, map[string]string{".git/config": edited})

	outside := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(outside, was, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(cfg), os.Symlink(outside, cfg)); err != nil {
		t.Fatal(err)
	}
	if err := sync().undo(); err != nil {
		t.Fatal(err)
	}
	if to, err := os.Readlink(cfg); err != nil || to != outside {
		t.Errorf("the link: %s, %v", to, err)
	}
	wantIn(t, filepath.Dir(outside), map[string]string{"config": string(was)})
}

// An update that was cut off has the clone's files half at its commit: a save
// without the repository puts them where the lock says, or is refused.
func TestOfflineSaveFinishesACutOffUpdate(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"a.py": "one", "b.py": "one", "z/file": "one"})
	writeFileT(t, src, "data/live.db", "live")
	commit(map[string]string{"a.py": "two", "b.py": "two", "z/file": "two", "z/new": "two"})
	chmodT(t, filepath.Join(src, "z"), 0o500)
	if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err == nil {
		t.Fatal("updated")
	}
	if raw, _ := os.ReadFile(filepath.Join(src, "a.py")); string(raw) != "two" {
		t.Fatalf("the update got nowhere: %q", raw)
	}
	if err := os.Rename(up, up+"-gone"); err != nil {
		t.Fatal(err)
	}
	lock, _ := readSourceLock(filepath.Dir(src))
	_ = os.Chmod(filepath.Join(src, "z"), 0o755)
	chmodT(t, src, 0o500) // a.py can't go back
	if _, _, err := r.save(command.SaveAppRequest{App: sourcePayload(up, "")}, false); err == nil {
		t.Error("saved with half an update")
	}
	wantIn(t, src, map[string]string{"a.py": "two", "data/live.db": "live"})
	_ = os.Chmod(src, 0o755)
	_, warnings, err := r.save(command.SaveAppRequest{App: sourcePayload(up, "")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "could not be fetched") }) {
		t.Errorf("warnings = %v", warnings)
	}
	wantIn(t, src, map[string]string{"a.py": "one", "b.py": "one", "z/file": "one", "z/new": "", "data/live.db": "live", checkoutMarkRel: ""})
	if head, _ := gitHead(src); head != lock.SHA {
		t.Errorf("the clone is at %s, not %s", head, lock.SHA)
	}
}

// A repository the user cloned into source/ of an app that never used one is
// the app's own folder, in its history as any other. The agent's is not, with
// its mark or without.
func TestHistoryOfAUsersClone(t *testing.T) {
	r := newTestRepo(t)
	up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n", "a.py": "up"})
	dir := r.appDataDir("git-app")
	src := filepath.Join(dir, sourceDirRel)
	files := map[string]string{"compose.yml": plainCompose}
	save := func(p command.AppPayload) {
		t.Helper()
		if _, err := r.saveWithoutDeploy(p); err != nil {
			t.Fatal(err)
		}
	}
	save(plainPayload(files))
	if _, err := git.PlainClone(src, false, &git.CloneOptions{URL: up}); err != nil {
		t.Fatal(err)
	}
	save(plainPayload(files))
	if got := sourceInHead(t, dir); !slices.Equal(got, []string{"source/.gitignore", "source/a.py", "source/compose.yml"}) {
		t.Errorf("of the user's clone: %v", got)
	}
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != errOwnSource {
		t.Errorf("err = %v", err)
	}
	wantIn(t, src, map[string]string{"a.py": "up"})

	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	save(sourcePayload(up, ""))
	save(plainPayload(files))
	for _, rel := range []string{sourceMarkRel, sourceLockRel} {
		save(plainPayload(files))
		if got := sourceInHead(t, dir); len(got) != 0 {
			t.Errorf("of the agent's clone: %v", got)
		}
		at := filepath.Join(src, rel)
		if rel == sourceLockRel {
			at = filepath.Join(dir, rel)
		}
		if err := os.Remove(at); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	save(plainPayload(files))
	if got := sourceInHead(t, dir); len(got) != 0 {
		t.Errorf("of the agent's clone without its mark and lock: %v", got)
	}
}

// What the agent notes of a save in .winterflow/ is not written through a link
// the app put there.
func TestOwnFilesAreNotWrittenOutside(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a"), SaveID: save1})
	dir := r.appDataDir("app-1")
	outside := t.TempDir()
	for _, rel := range []string{lastSaveRel, lastSaveRel + ".tmp", baseRequiredRel} {
		writeFileT(t, outside, filepath.Base(rel), "theirs")
		at := filepath.Join(dir, rel)
		_ = os.Remove(at)
		if err := os.Symlink(filepath.Join(outside, filepath.Base(rel)), at); err != nil {
			t.Fatal(err)
		}
	}
	in := command.SaveAppRequest{App: filePayload("b"), SaveID: save2}
	r.recordSave(dir, in)
	_ = os.Remove(filepath.Join(dir, baseRequiredRel))
	if err := os.Symlink(filepath.Join(outside, "nothing"), filepath.Join(dir, baseRequiredRel)); err != nil {
		t.Fatal(err)
	}
	if err := r.requireBase("app-1"); err != nil {
		t.Fatal(err)
	}
	wantIn(t, outside, map[string]string{filepath.Base(lastSaveRel): "theirs", filepath.Base(lastSaveRel) + ".tmp": "theirs", "nothing": ""})
	for _, rel := range []string{lastSaveRel, baseRequiredRel} {
		if info, err := os.Lstat(filepath.Join(dir, rel)); err != nil || !info.Mode().IsRegular() {
			t.Errorf("%s: %v, %v", rel, info, err)
		}
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, lastSaveRel)); !strings.Contains(string(raw), save2) {
		t.Errorf("the save is not noted: %s", raw)
	}
}
