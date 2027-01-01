package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"

	"winterflow/internal/domain/command"
)

// plainPayload is an editor-made version of sourcePayload's app.
func plainPayload(files map[string]string) command.AppPayload {
	p := command.AppPayload{AppID: "git-app"}
	list := []any{}
	for name, content := range files {
		list = append(list, map[string]any{"filename": name, "is_encrypted": false})
		p.Files = append(p.Files, command.ContentItem{Name: name, Content: []byte(content)})
	}
	p.Config, _ = json.Marshal(map[string]any{"name": "git app", "files": list, "variables": []any{}})
	return p
}

func upstreamOf(t *testing.T, files map[string]string) string {
	t.Helper()
	up, _ := newUpstream(t)
	for rel, content := range files {
		writeFileT(t, up, rel, content)
	}
	if _, err := gitCommitAll(up, "upstream"); err != nil {
		t.Fatal(err)
	}
	return up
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

// sourceInHead lists the files under source/ in the app's last commit.
func sourceInHead(t *testing.T, dir string) []string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := gitHead(dir)
	tree, err := commitTree(repo, head)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for name := range tree {
		if strings.HasPrefix(name, "source/") {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// commitAsBefore commits all there is, as an earlier version did when the
// .gitignore had no source/.
func commitAsBefore(t *testing.T, dir string) string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	wt, _ := repo.Worktree()
	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	sig := *gitAuthor
	sig.When = time.Now()
	h, err := wt.Commit("as before", &git.CommitOptions{Author: &sig, AllowEmptyCommits: true})
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

const plainCompose = "services:\n  app:\n    image: nginx\n"

// takeOwnSource has saves take a source/ of the app's own for the repository,
// as earlier versions did: what they left has to keep working.
func takeOwnSource(t *testing.T) {
	takesOwnSource = true
	t.Cleanup(func() { takesOwnSource = false })
}

// The app's history has files under source/ from when the app was made in
// the editor: the saves of a git-sourced app go on.
func TestSavesAfterSourceWasInTheHistory(t *testing.T) {
	takeOwnSource(t)
	for _, closed := range []bool{false, true} {
		for _, name := range []string{"own source folder", "rolled back and on"} {
			t.Run(fmt.Sprintf("%s, closed %v", name, closed), func(t *testing.T) {
				r := newTestRepo(t)
				up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n"})
				save := func(p command.AppPayload) string {
					t.Helper()
					h, err := r.saveWithoutDeploy(p)
					if err != nil {
						t.Fatal(err)
					}
					return h
				}
				dir := r.appDataDir("git-app")
				files := map[string]string{"compose.yml": plainCompose}
				if name == "own source folder" {
					files["source/main.py"] = "own"
				}
				first := save(plainPayload(files))
				writeFileT(t, dir, "source/data/live.db", "live")
				if name == "own source folder" {
					save(plainPayload(files))
				}
				save(sourcePayload(up, ""))
				if name != "own source folder" {
					if _, err := r.rollbackWithoutDeploy("git-app", first, false); err != nil {
						t.Fatal(err)
					}
				}
				if closed {
					chmodT(t, filepath.Join(dir, "source/data"), 0)
				}
				head := save(sourcePayload(up, ""))
				for range 2 {
					if again := save(sourcePayload(up, "")); again != head {
						t.Errorf("a save that changes nothing made the commit %s", again)
					}
				}
				if got := sourceInHead(t, dir); len(got) != 0 {
					t.Errorf("in the history: %v", got)
				}
				_ = os.Chmod(filepath.Join(dir, "source/data"), 0o700)
				wantIn(t, dir, map[string]string{"source/data/live.db": "live", "source/main.py": ""})
			})
		}
	}
}

// Back to the editor's revision and on again: the data the app wrote in
// between stays.
func TestRollbackToTheEditorAndOnKeepsLiveData(t *testing.T) {
	r := newTestRepo(t)
	up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n"})
	dir := r.appDataDir("git-app")
	first, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose}))
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.saveWithoutDeploy(sourcePayload(up, ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{first, second, first} {
		writeFileT(t, dir, "source/data/live", "live "+hash)
		if _, err := r.rollbackWithoutDeploy("git-app", hash, false); err != nil {
			t.Fatal(err)
		}
		wantIn(t, dir, map[string]string{"source/data/live": "live " + hash})
		if got := sourceInHead(t, dir); len(got) != 0 {
			t.Errorf("in the history: %v", got)
		}
	}
}

// Every way between the kinds of revisions an app can have, each with a save
// after it: the live data in source/ is never touched, the files are those of
// the revision, and no commit has files of the clone.
func TestRollbacksBetweenSourceAndEditor(t *testing.T) {
	takeOwnSource(t)
	r := newTestRepo(t)
	up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n", "main.py": "upstream"})
	dir := r.appDataDir("git-app")
	kinds := []struct {
		name    string
		payload command.AppPayload
		files   map[string]string
		history []string
		hash    string
	}{
		{name: "editor with its own source folder",
			payload: plainPayload(map[string]string{"compose.yml": plainCompose, "source/main.py": "own", "source/lib/a.py": "own"}),
			files:   map[string]string{"compose.yml": plainCompose, "source/main.py": "own", "source/lib/a.py": "own"},
			history: []string{"source/lib/a.py", "source/main.py"}},
		{name: "git-sourced", payload: sourcePayload(up, ""),
			files: map[string]string{"compose.yml": "", "source/main.py": "upstream", "source/lib/a.py": ""}},
		{name: "editor with a clone left", payload: plainPayload(map[string]string{"compose.yml": plainCompose}),
			files: map[string]string{"compose.yml": plainCompose, "source/lib/a.py": ""}},
		{name: "editor with the clone in its history", payload: plainPayload(map[string]string{"compose.yml": plainCompose, "x": "x"}),
			files: map[string]string{"compose.yml": plainCompose, "x": "x", "source/lib/a.py": ""}},
		{name: "git-sourced with source in its history", payload: sourcePayload(up, ""),
			files: map[string]string{"compose.yml": "", "x": "", "source/main.py": "upstream", "source/lib/a.py": ""}},
	}
	live := map[string]string{"source/data/live.db": "live", "source/data/stays": "live", "source/own.txt": "live"}
	check := func(what string, kind int) {
		t.Helper()
		k := kinds[kind]
		wantIn(t, dir, live)
		wantIn(t, dir, k.files)
		if got := sourceInHead(t, dir); !slices.Equal(got, append([]string{}, k.history...)) {
			t.Errorf("in the history: %v, want %v", got, k.history)
		}
		if t.Failed() {
			t.Fatal(what)
		}
	}
	for i := range kinds {
		h, err := r.saveWithoutDeploy(kinds[i].payload)
		if err != nil {
			t.Fatalf("%s: %v", kinds[i].name, err)
		}
		if i == 0 {
			for rel := range live {
				writeFileT(t, dir, rel, "live")
			}
		}
		check("save "+kinds[i].name, i)
		if strings.Contains(kinds[i].name, "in its history") {
			ignore, _ := os.ReadFile(filepath.Join(dir, gitignoreRel))
			writeFileT(t, dir, gitignoreRel, strings.ReplaceAll(string(ignore), "source/\n", ""))
			h = commitAsBefore(t, dir)
			if got := sourceInHead(t, dir); !slices.Contains(got, "source/data/live.db") {
				t.Fatalf("the history has only %v", got)
			}
		}
		kinds[i].hash = h
	}
	n := 0
	for a := range kinds {
		for b := range kinds {
			if a == b {
				continue
			}
			for _, to := range []int{a, b} {
				n++
				// What the app writes, and what it removes, which must not come back.
				live["source/data/live.db"] = fmt.Sprint("newer ", n)
				writeFileT(t, dir, "source/data/live.db", live["source/data/live.db"])
				if n == 5 {
					_ = os.Remove(filepath.Join(dir, "source/own.txt"))
					live["source/own.txt"] = ""
				}
				what := fmt.Sprintf("%s -> %s", kinds[a].name, kinds[b].name)
				if _, err := r.rollbackWithoutDeploy("git-app", kinds[to].hash, false); err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				check("rollback "+what, to)
				if _, err := r.saveWithoutDeploy(kinds[to].payload); err != nil {
					t.Fatalf("%s: save: %v", what, err)
				}
				check("save "+what, to)
			}
			// The saves between them.
			for _, to := range []int{a, b} {
				if _, err := r.saveWithoutDeploy(kinds[to].payload); err != nil {
					t.Fatalf("save %s: %v", kinds[to].name, err)
				}
				check("save as "+kinds[to].name, to)
			}
		}
	}
}

// An editor app that never had a clone keeps all of its source folder in the
// history.
func TestOwnSourceFolderIsRestored(t *testing.T) {
	r := newTestRepo(t)
	dir := r.appDataDir("git-app")
	files := map[string]string{"compose.yml": plainCompose, "source/main.py": "one"}
	save := func() string {
		t.Helper()
		h, err := r.saveWithoutDeploy(plainPayload(files))
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	save()
	writeFileT(t, dir, "source/made", "one")
	first := save()
	files["source/main.py"], files["source/new.py"] = "two", "two"
	writeFileT(t, dir, "source/made", "two")
	save()
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/main.py": "one", "source/made": "one", "source/new.py": ""})
	if got := sourceInHead(t, dir); !slices.Equal(got, []string{"source/made", "source/main.py"}) {
		t.Errorf("in the history: %v", got)
	}
}

// The editor's revision has a file where the git-sourced app made its own.
func TestRollbackToOwnSourceRefusedByLiveData(t *testing.T) {
	takeOwnSource(t)
	r := newTestRepo(t)
	up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n"})
	dir := r.appDataDir("git-app")
	first, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose, "source/seed": "own"}))
	if err != nil {
		t.Fatal(err)
	}
	head, err := r.saveWithoutDeploy(sourcePayload(up, ""))
	if err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "source/seed", "live")
	_, err = r.rollbackWithoutDeploy("git-app", first, false)
	if want := `The revision has a file where the app keeps its own "seed", so nothing was changed. Move or rename that file in the app's source folder and try again.`; err == nil || err.Error() != want {
		t.Errorf("err = %v", err)
	}
	wantIn(t, dir, map[string]string{"source/seed": "live", "compose.yml": ""})
	if now, _ := gitHead(dir); now != head || !isGitSourced(dir) {
		t.Error("the app changed")
	}
}

// A save back to the editor that is refused gives the clone its file back.
func TestRefusedSaveKeepsTheClonesFiles(t *testing.T) {
	r, _, src, _ := sourceApp(t, map[string]string{"main.py": "upstream"})
	writeFileT(t, src, "data/live.db", "live")
	p := plainPayload(map[string]string{"compose.yml": "x-winterflow: {nonsense: 1}\n" + plainCompose, "source/main.py": "own"})
	if _, err := r.saveWithoutDeploy(p); err == nil {
		t.Fatal("saved")
	}
	wantIn(t, src, map[string]string{"main.py": "upstream", "data/live.db": "live"})
}

// An app whose HEAD is lost can still be rolled back.
func TestRollbackWithoutAHead(t *testing.T) {
	r := newTestRepo(t)
	dir := r.appDataDir("git-app")
	first, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose}))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, ".git/refs/heads/master")); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, "compose.yml"))
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"compose.yml": plainCompose})
}

// A first clone is made beside source/, which is there whole or not at all.
func TestFirstCloneIsWholeOrNotThere(t *testing.T) {
	r, up, src, _ := sourceApp(t, map[string]string{"app.conf": "one"})
	dir := filepath.Dir(src)
	lock, _ := readSourceLock(dir)
	repo, err := git.PlainOpen(up)
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := commitTree(repo, lock.SHA)
	commitEntries(t, up, object.TreeEntry{Name: ".GIT", Mode: filemode.Regular, Hash: tree["app.conf"].Hash})
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	spec := sourceSpec{RepoURL: up, Branch: "master"}
	if _, err := r.ensureSource(t.Context(), dir, spec, "", "", nil); err == nil {
		t.Fatalf("err = %v", err)
	}
	wantIn(t, dir, map[string]string{"source": "", sourceMadeRel: ""})
	if _, err := r.ensureSource(t.Context(), dir, spec, "", lock.SHA, nil); err != nil {
		t.Fatal(err)
	}
	wantIn(t, src, map[string]string{"app.conf": "one", checkoutMarkRel: ""})
	wantIn(t, dir, map[string]string{sourceMadeRel: ""})
}

// A checkout ends with its operation's time, and the next one finishes it.
func TestCheckoutEndsWithItsContext(t *testing.T) {
	repo, store, src, commit := memSource(t)
	files := map[string]string{"a": "one", "b": "one", "c": "one"}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, commit(files))); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		writeFileT(t, src, rel, content)
	}
	writeFileT(t, src, "live.db", "live")
	two := map[string]string{"a": "two", "b": "two", "c": "two"}
	target := commit(two)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := checkoutSource(ctx, repo, src, target, "", nil, true, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	wantIn(t, src, files)
	wantIn(t, src, map[string]string{checkoutMarkRel: ""})

	ctx, cancel = context.WithCancel(t.Context())
	n := 0
	store.blob = func() error {
		if n++; n == 2 {
			cancel()
		}
		return nil
	}
	if err := checkoutSource(ctx, repo, src, target, "", nil, true, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	wantIn(t, src, map[string]string{"a": "two", "b": "one", "c": "one", "live.db": "live"})
	if _, ok := readCheckoutMark(src); !ok {
		t.Error("no mark")
	}
	if err := checkoutSource(t.Context(), repo, src, target, "", nil, true, nil); err != nil {
		t.Fatal(err)
	}
	wantIn(t, src, two)
	wantIn(t, src, map[string]string{"live.db": "live"})
}

// A save that ends before it is committed, or a rollback that is refused,
// leaves each file under source/ as it was: the editor's or the clone's.
func TestRefusedChangesPutSourceFilesBack(t *testing.T) {
	takeOwnSource(t)
	r := newTestRepo(t)
	up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n", "a.py": "upstream", "z/file": "upstream"})
	dir := r.appDataDir("git-app")
	first, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose, "source/a.py": "own"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "source/z"), 0o755); err != nil {
		t.Fatal(err)
	}
	chmodT(t, filepath.Join(dir, "source/z"), 0o500)
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil {
		t.Fatal("saved")
	}
	wantIn(t, dir, map[string]string{"source/a.py": "own", "compose.yml": plainCompose})
	_ = os.Chmod(filepath.Join(dir, "source/z"), 0o700)
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/a.py": "upstream", "source/z/file": "upstream"})

	noCommits(t, dir)
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err == nil {
		t.Fatal("rolled back")
	}
	wantIn(t, dir, map[string]string{"source/a.py": "upstream", "compose.yml": ""})
}

// Hiding the clone's .gitignore must not switch off the app's own: it is what
// keeps the decrypted secret files out of the history.
func TestCommitBesideACloneHonorsGitignore(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	for rel, content := range map[string]string{
		configRel:    string(plainPayload(map[string]string{"source/main.py": "own"}).Config),
		gitignoreRel: "secret.key\n", "secret.key": "plaintext",
		"source/.git/HEAD": "ref: refs/heads/master\n", "source/.gitignore": "*.py\n", "source/main.py": "own",
	} {
		writeFileT(t, dir, rel, content)
	}
	head, err := gitCommitAll(dir, "save")
	if err != nil {
		t.Fatal(err)
	}
	if gitTracked(dir, head, "secret.key") || !gitTracked(dir, head, "source/main.py") {
		t.Error("the secret file is in the commit, or the editor's file is not")
	}
}

const refusedCompose = "x-winterflow: {nonsense: 1}\n" + plainCompose

// The history of a git-sourced app can have the clone's files, from an
// earlier version: a refused save takes its own away all the same.
func TestRefusedSaveOverAClonesFileInTheHistory(t *testing.T) {
	r, _, src, _ := sourceApp(t, map[string]string{"main.py": "upstream"})
	dir := filepath.Dir(src)
	writeFileT(t, dir, gitignoreRel, "")
	commitAsBefore(t, dir)
	if got := sourceInHead(t, dir); !slices.Contains(got, "source/main.py") {
		t.Fatalf("the history has only %v", got)
	}
	p := plainPayload(map[string]string{"compose.yml": refusedCompose, "source/main.py": "own"})
	if _, err := r.saveWithoutDeploy(p); err == nil {
		t.Fatal("saved")
	}
	wantIn(t, src, map[string]string{"main.py": "upstream"})
}

// A refused switch to a repository takes back the clone it made, so that the
// app's own source/ stays in its history; a clone from before stays.
func TestRefusedSwitchTakesItsCloneBack(t *testing.T) {
	refused := upstreamOf(t, map[string]string{"compose.yml": refusedCompose})
	inTheWay := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n", "made": "upstream"})
	for name, c := range map[string]struct {
		up        string
		ownSource bool
	}{
		"after the checkout":      {refused, true},
		"at the checkout":         {inTheWay, true},
		"without a source folder": {refused, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			dir := r.appDataDir("git-app")
			files := map[string]string{"compose.yml": plainCompose}
			if c.ownSource {
				files["source/main.py"] = "own"
			}
			if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
				t.Fatal(err)
			}
			if c.ownSource {
				writeFileT(t, dir, "source/made", "live")
			}
			if _, err := r.saveWithoutDeploy(sourcePayload(c.up, "")); err == nil {
				t.Fatal("saved")
			}
			wantIn(t, dir, map[string]string{"source/.git": "", sourceLockRel: ""})
			if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
				t.Fatal(err)
			}
			if !c.ownSource {
				wantIn(t, dir, map[string]string{"source": ""})
				return
			}
			wantIn(t, dir, map[string]string{"source/main.py": "own", "source/made": "live"})
			if got := sourceInHead(t, dir); !slices.Contains(got, "source/main.py") || !slices.Contains(got, "source/made") {
				t.Errorf("in the history: %v", got)
			}
		})
	}

	r, up, src, commit := sourceApp(t, map[string]string{"main.py": "upstream"})
	if _, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose})); err != nil {
		t.Fatal(err)
	}
	commit(map[string]string{"compose.yml": refusedCompose})
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil {
		t.Fatal("saved")
	}
	if !holdsClone(filepath.Dir(src)) {
		t.Error("the clone from before is gone")
	}
}

// A clone left from before names files the app changed since. Where the commit
// has nothing new for one it stays, as in any update; else the switch is
// refused.
func TestSwitchBackAndTheAppsChanges(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"a.py": "upstream", "seed.db": "seed", "data/.gitkeep": "x"})
	dir := filepath.Dir(src)
	writeFileT(t, src, "seed.db", "live")
	if _, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose})); err != nil {
		t.Fatal(err)
	}
	chmodT(t, filepath.Join(src, "data"), 0) // which does not hold it up
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	wantIn(t, src, map[string]string{"seed.db": "live"})

	if _, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose})); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, src, "a.py", "live")
	commit(map[string]string{"a.py": "newer"})
	_, err := r.saveWithoutDeploy(sourcePayload(up, ""))
	if want := `The repository has a file where the app keeps its own "a.py", so nothing was changed. Move or rename that file in the app's source folder and try again.`; err == nil || err.Error() != want {
		t.Errorf("err = %v", err)
	}
	wantIn(t, src, map[string]string{"a.py": "live", "seed.db": "live"})
	if err := os.Remove(filepath.Join(src, "a.py")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	wantIn(t, src, map[string]string{"a.py": "newer", "seed.db": "live"})
	wantIn(t, dir, map[string]string{"compose.yml": ""})
}

// hookTransport calls fetch before each fetch.
type hookTransport struct {
	transport.Transport
	fetch func()
}

func (h hookTransport) NewUploadPackSession(e *transport.Endpoint, a transport.AuthMethod) (transport.UploadPackSession, error) {
	h.fetch()
	return h.Transport.NewUploadPackSession(e, a)
}

// atFetch has do called before each fetch and clone until the test ends.
func atFetch(t *testing.T, do func()) {
	file := client.Protocols["file"]
	client.InstallProtocol("file", hookTransport{file, do})
	t.Cleanup(func() { client.InstallProtocol("file", file) })
}

// A clone that took long leaves its checkout a limit of its own: cut off, it
// would start over each time. Here that one is over at once. What the checkout
// has not done then is no reason to keep the clone.
func TestCheckoutOfACloneHasItsOwnLimit(t *testing.T) {
	takeOwnSource(t)
	for _, live := range []bool{false, true} {
		r := newTestRepo(t)
		up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n"})
		dir := r.appDataDir("git-app")
		if _, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose})); err != nil {
			t.Fatal(err)
		}
		if live {
			writeFileT(t, dir, "source/live", "live")
		}
		limit := sourceSyncTimeout
		atFetch(t, func() { sourceSyncTimeout = time.Nanosecond })
		_, err := r.saveWithoutDeploy(sourcePayload(up, ""))
		sourceSyncTimeout = limit
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "checkout") {
			t.Errorf("live %v: err = %v", live, err)
		}
		wantIn(t, dir, map[string]string{"source/.git": "", "source/compose.yml": ""})
	}
}

// noCommits has every commit of the app fail until allow.
func noCommits(t *testing.T, dir string) (allow func()) {
	t.Helper()
	var shut []string
	_ = filepath.WalkDir(filepath.Join(dir, ".git/objects"), func(p string, d os.DirEntry, _ error) error {
		if d.IsDir() {
			shut = append(shut, p)
		}
		return nil
	})
	for _, p := range shut {
		chmodT(t, p, 0o500)
	}
	return func() {
		for _, p := range shut {
			_ = os.Chmod(p, 0o755)
		}
	}
}

// A refused switch to a repository leaves the app as if it had not been tried:
// its folder, its next commit and the switch that follows.
func TestRefusedSwitchLeavesNothing(t *testing.T) {
	takeOwnSource(t)
	good := map[string]string{"compose.yml": "services: {}\n", "a.py": "upstream", "lib/b.py": "upstream", "z/file": "upstream"}
	for name, c := range map[string]struct {
		refuse func(t *testing.T, dir string, p *command.AppPayload) (undo func())
		up     map[string]string
		edited string // config.json, by hand
	}{
		"refused after the checkout": {up: map[string]string{"compose.yml": refusedCompose}},
		"cut off at the checkout": {refuse: func(t *testing.T, dir string, _ *command.AppPayload) func() {
			z := filepath.Join(dir, "source/z")
			chmodT(t, z, 0o500)
			return func() { _ = os.Chmod(z, 0o755) }
		}},
		"ports that do not read": {refuse: func(t *testing.T, dir string, _ *command.AppPayload) func() {
			raw, _ := os.ReadFile(filepath.Join(dir, configRel))
			writeFileT(t, dir, configRel, `{"ports": 1}`)
			return func() {
				wantIn(t, dir, map[string]string{configRel: `{"ports": 1}`})
				writeFileT(t, dir, configRel, string(raw))
			}
		}},
		"a file name that is not allowed": {refuse: func(_ *testing.T, _ string, p *command.AppPayload) func() {
			p.Files = append(p.Files, command.ContentItem{Name: "../x", Content: []byte("x")})
			return func() {}
		}},
		"no commit": {refuse: func(t *testing.T, dir string, _ *command.AppPayload) func() {
			return noCommits(t, dir)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			up := upstreamOf(t, good)
			for rel, content := range c.up {
				writeFileT(t, up, rel, content)
			}
			if _, err := gitCommitAll(up, "upstream"); err != nil {
				t.Fatal(err)
			}
			dir := r.appDataDir("git-app")
			files := map[string]string{"compose.yml": plainCompose, "source/a.py": "own"}
			if err := os.MkdirAll(filepath.Join(dir, "source/z"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFileT(t, dir, "source/made", "one")
			if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
				t.Fatal(err)
			}
			writeFileT(t, dir, "source/made", "live") // the history has an older one
			p, allow := sourcePayload(up, ""), func() {}
			if c.refuse != nil {
				allow = c.refuse(t, dir, &p)
			}
			atFetch(t, func() { writeFileT(t, dir, "source/data/live", "live") })
			if _, err := r.saveWithoutDeploy(p); err == nil {
				t.Fatal("saved")
			}
			allow()
			live := map[string]string{"source/made": "live", "source/data/live": "live"}
			wantIn(t, dir, live)
			wantIn(t, dir, map[string]string{"compose.yml": plainCompose, "source/a.py": "own",
				"source/.git": "", sourceLockRel: "", "source/compose.yml": "", "source/lib": "", "source/z/file": ""})
			if t.Failed() {
				return
			}
			if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
				t.Fatal(err)
			}
			if got := sourceInHead(t, dir); !slices.Equal(got, []string{"source/a.py", "source/data/live", "source/made"}) {
				t.Errorf("in the history: %v", got)
			}
			for rel, content := range good {
				writeFileT(t, up, rel, content)
			}
			if _, err := gitCommitAll(up, "corrected"); err != nil {
				t.Fatal(err)
			}
			if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
				t.Fatal(err)
			}
			wantIn(t, dir, live)
			wantIn(t, dir, map[string]string{"compose.yml": "", "source/a.py": "upstream", "source/z/file": "upstream"})
		})
	}
}

// The repository no longer has a file of the editor's that the clone from
// before has alike: a switch that fails once it is removed puts it back.
func TestFailedSwitchPutsARemovedFileBack(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"b.py": "same", "lib/b.py": "same"})
	files := map[string]string{"compose.yml": plainCompose, "source/b.py": "same", "source/lib/b.py": "same"}
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	commit(map[string]string{"b.py": "", "lib/b.py": "", "z/file": "upstream"})
	if err := os.Mkdir(filepath.Join(src, "z"), 0o755); err != nil {
		t.Fatal(err)
	}
	chmodT(t, filepath.Join(src, "z"), 0o500)
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil {
		t.Fatal("saved")
	}
	wantIn(t, filepath.Dir(src), files)
}

// A refused update of a git-sourced app puts back what the app changed of the
// repository's files too, and the clone is at the commit of its lock again.
func TestRefusedUpdatePutsTheAppsChangeBack(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "gone.txt": "one", "seed": "one"})
	lock, _ := readSourceLock(filepath.Dir(src))
	writeFileT(t, src, "app.conf", "live")
	if err := os.Remove(filepath.Join(src, "seed")); err != nil {
		t.Fatal(err)
	}
	commit(map[string]string{"app.conf": "two", "gone.txt": "", "new.txt": "two", "compose.yml": refusedCompose})
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil {
		t.Fatal("saved")
	}
	wantIn(t, src, map[string]string{"app.conf": "live", "gone.txt": "one", "new.txt": "", "seed": "", checkoutMarkRel: "", ".git/winterflow-kept": ""})
	if now, _ := readSourceLock(filepath.Dir(src)); now != lock {
		t.Errorf("lock = %v, want %v", now, lock)
	}
	if head, err := gitHead(src); err != nil || head != lock.SHA {
		t.Errorf("the clone is at %s (%v), want %s", head, err, lock.SHA)
	}
}

// The app, or Docker for a folder it mounts, makes source/ while it is cloned,
// or writes there once it is in its place: a refused switch leaves that.
func TestRefusedSwitchLeavesWhatTheAppMade(t *testing.T) {
	up := upstreamOf(t, map[string]string{"compose.yml": refusedCompose, "data/.gitkeep": "x"})
	r := newTestRepo(t)
	dir := r.appDataDir("git-app")
	files := map[string]string{"compose.yml": plainCompose}
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	undo := newSourceUndo(dir)
	if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", "", undo); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/data/.gitkeep": "x"})
	writeFileT(t, dir, "source/data/live", "live")
	writeFileT(t, dir, "source/compose.yml", "live")
	if err := undo.undo(); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/data/live": "live", "source/compose.yml": "live",
		"source/data/.gitkeep": "", "source/.git": "", sourceLockRel: ""})
	if err := os.RemoveAll(filepath.Join(dir, "source")); err != nil {
		t.Fatal(err)
	}

	atFetch(t, func() { writeFileT(t, dir, "source/data/live", "live") })
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil {
		t.Fatal("saved")
	}
	wantIn(t, dir, map[string]string{"source/data/live": "live", "source/data/.gitkeep": "", "source/.git": "", sourceLockRel: ""})
}

// A checkout cut off by its time limit midway is taken back all the same.
func TestUndoOfACutOffCheckout(t *testing.T) {
	up := upstreamOf(t, map[string]string{"a": "one", "lib/b": "one", "z": "one"})
	r := newTestRepo(t)
	dir := t.TempDir()
	writeFileT(t, dir, "source/live", "live")
	undo := newSourceUndo(dir)
	if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", "", undo); err != nil {
		t.Fatal(err)
	}
	if err := undo.undo(); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/live": "live", "source/.git": "", "source/a": "", "source/lib": "", "source/z": ""})

	src := filepath.Join(dir, "source")
	clone, err := git.PlainClone(src+"/.git", true, &git.CloneOptions{URL: up})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	n := 0
	repo, err := git.Open(&hookStorer{Storer: clone.Storer, blob: func() error {
		if n++; n == 4 {
			cancel()
		}
		return nil
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	undo = newSourceUndo(dir)
	undo.moved = true // as if this had put it there
	head, _ := repo.Head()
	if err := writeCheckoutMark(rootT(src), checkoutMark{}); err != nil {
		t.Fatal(err)
	}
	if err := checkoutSource(ctx, repo, src, head.Hash(), "", nil, true, undo); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	wantIn(t, src, map[string]string{"a": "one", "lib/b": "one", "z": ""})
	if err := undo.undo(); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/live": "live", "source/.git": "", "source/a": "", "source/lib": ""})
}

// A refused rollback to a git-sourced revision takes back what it put into
// source/ too.
func TestRefusedRollbackTakesItsCheckoutBack(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"a.py": "one"})
	dir := filepath.Dir(src)
	first, _ := gitHead(dir)
	commit(map[string]string{"a.py": "two", "b.py": "two"})
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"compose.yml": plainCompose, "source/b.py": "own"}
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	noCommits(t, dir)
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err == nil {
		t.Fatal("rolled back")
	}
	wantIn(t, dir, files)
	wantIn(t, src, map[string]string{"a.py": "two", "compose.yml": "services: {}\n"})
}

// Two apps go the same random way, but one of them has a switch or an update
// on it that is refused, at any place it can be: from then on they are still
// the same, in their folders, their history and the corrected try. What the app
// writes meanwhile it writes in both.
func TestRefusedSavesAtRandom(t *testing.T) {
	names := []string{"a", "b/x", "b/y", "c/d/e", "g"}
	lives := []string{"b/live", "c/live", "c/d/live", "data/live", "live", "a", "a/live", "b", "b/x", "c/d/e", "g"}
	kinds := []string{"refused", "in the way", "cut off", "ports", "file name", "commit"}
	takeOwnSource(t)
	hook := func() {}
	atFetch(t, func() { hook() })
	refusals, broken := map[string]int{}, 0
	for seed := range uint64(120) {
		// As earlier versions did, and with the app's own folder refused.
		takesOwnSource = seed < 80
		rnd := rand.New(rand.NewPCG(seed, 2))
		var log []string
		note := func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) }
		up, _ := newUpstream(t)
		upstream := func(compose string, more ...string) {
			t.Helper()
			for _, name := range names {
				_ = os.Remove(filepath.Join(up, name))
			}
			files := slices.Clone(more)
			for _, name := range names {
				if rnd.IntN(3) > 0 {
					files = append(files, name)
				}
			}
			for _, name := range files {
				writeFileT(t, up, name, []string{"one", "two"}[rnd.IntN(2)])
				_ = os.Chmod(filepath.Join(up, name), []os.FileMode{0o644, 0o755}[rnd.IntN(2)])
			}
			writeFileT(t, up, "compose.yml", compose)
			if _, err := gitCommitAll(up, "upstream"); err != nil {
				t.Fatal(err)
			}
			note("upstream has %v", files)
		}
		upstream("services: {}\n")
		r, apps := newTestRepo(t), []string{"app-0", "app-1"}
		dirs := []string{r.appDataDir(apps[0]), r.appDataDir(apps[1])}
		state := rnd.IntN(4)
		note("state %d", state)
		// The app's own changes, the same in both; some can't be made.
		write := func(n int) func(dir string) {
			type change struct {
				name    string
				removes bool
			}
			var changes []change
			for range n {
				c := change{lives[rnd.IntN(5)], rnd.IntN(4) == 0}
				if state > 1 || rnd.IntN(8) == 0 { // elsewhere most are in the way
					c.name = lives[rnd.IntN(len(lives))]
				}
				changes = append(changes, c)
			}
			note("app: %v", changes)
			return func(dir string) {
				for i, c := range changes {
					at := filepath.Join(dir, "source", c.name)
					if info, err := os.Lstat(at); err == nil && c.removes && !info.IsDir() {
						_ = os.Remove(at)
					} else if os.MkdirAll(filepath.Dir(at), 0o755) == nil {
						_ = os.WriteFile(at, fmt.Appendf(nil, "live %d", i), 0o644)
					}
				}
			}
		}
		save := func(i int, p command.AppPayload) error {
			p.AppID = apps[i]
			_, err := r.saveWithoutDeploy(p)
			return err
		}
		both := func(what string, p command.AppPayload) {
			t.Helper()
			a, b := save(0, p), save(1, p)
			note("%s: %v", what, a)
			if fmt.Sprint(a) != fmt.Sprint(b) {
				t.Fatalf("seed %d: %s: %v, without the refusal %v\n%s", seed, what, a, b, strings.Join(log, "\n"))
			}
		}
		same := func(what string) {
			t.Helper()
			a, b := appState(t, dirs[0]), appState(t, dirs[1])
			if !maps.Equal(a, b) {
				t.Fatalf("seed %d: %s:\n%s\nwith    %v\nwithout %v", seed, what, strings.Join(log, "\n"), a, b)
			}
		}

		editor := map[string]string{"compose.yml": plainCompose}
		switch state {
		case 0, 1: // the editor's, without and with files of its own in source/
			if state == 1 {
				editor["source/own.py"], editor["source/g"] = "own", "own"
			}
			if state == 1 || rnd.IntN(2) == 0 {
				first := write(2)
				first(dirs[0])
				first(dirs[1])
			}
			both("editor", plainPayload(editor))
		default: // git-sourced, and the editor's again
			both("git", sourcePayload(up, ""))
			if state == 3 {
				both("editor", plainPayload(editor))
			}
		}
		change := write(rnd.IntN(4))
		change(dirs[0])
		change(dirs[1])
		if rnd.IntN(3) == 0 { // the clone, if any, does not open
			for _, dir := range dirs {
				if holdsClone(dir) {
					note("broken clone")
					broken++
					writeFileT(t, dir, "source/.git/config", "[broken")
				}
			}
		}
		addr := up
		if rnd.IntN(3) == 0 {
			note("the repository moved")
			addr = filepath.Join(t.TempDir(), "moved")
			if err := os.Symlink(up, addr); err != nil {
				t.Fatal(err)
			}
		}

		kind, compose, more := kinds[rnd.IntN(len(kinds))], "services: {}\n", []string{}
		p, allow := sourcePayload(addr, ""), func() {}
		note("refusal: %s", kind)
		switch kind {
		case "refused":
			compose = refusedCompose
		case "in the way", "cut off":
			for _, dir := range dirs {
				if err := os.MkdirAll(filepath.Join(dir, "source/z"), 0o755); err != nil {
					t.Fatal(err)
				}
				if kind == "in the way" {
					writeFileT(t, dir, "source/z/file", "live")
				}
			}
			more = []string{"z/file"}
			if z := filepath.Join(dirs[0], "source/z"); kind == "cut off" {
				chmodT(t, z, 0o500)
				allow = func() { _ = os.Chmod(z, 0o755) }
			}
		case "ports":
			raw, _ := os.ReadFile(filepath.Join(dirs[0], configRel))
			writeFileT(t, dirs[0], configRel, `{"ports": 1}`)
			allow = func() { writeFileT(t, dirs[0], configRel, string(raw)) }
		case "file name":
			p.Files = append(p.Files, command.ContentItem{Name: "../x", Content: []byte("x")})
		case "commit":
			allow = noCommits(t, dirs[0])
		}
		upstream(compose, more...)
		during := write(rnd.IntN(3))
		hook = func() { hook = func() {}; during(dirs[0]) }
		err := save(0, p)
		allow()
		hook() // refused before the fetch, the app wrote all the same
		hook = func() {}
		during(dirs[1])
		note("refused: %v", err)
		if err == nil {
			t.Fatalf("seed %d: saved\n%s", seed, strings.Join(log, "\n"))
		}
		if strings.Contains(err.Error(), "so nothing was changed") {
			kind = "in the way"
		}
		if errors.Is(err, errOwnSource) {
			kind = "own folder"
		}
		refusals[kind]++
		same("after the refused save")

		if rnd.IntN(2) == 0 {
			both("the editor's next save", plainPayload(editor))
			same("after the editor's next save")
		}
		upstream("services: {}\n")
		both("the corrected save", sourcePayload(addr, ""))
		same("after the corrected save")
	}
	t.Logf("refusals: %v, broken clones: %d", refusals, broken)
	if len(refusals) != len(kinds)+1 || broken == 0 {
		t.Error("the refusals are not mixed")
	}
}

// appState is all there is of an app but the insides of its repositories, for
// which their commits stand.
func appState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.Name() == ".git":
			if rel == "source/.git" {
				raw, _ := os.ReadFile(filepath.Join(p, "config"))
				out[rel+"/config"] = string(raw)
			}
			repo, err := git.PlainOpen(filepath.Dir(p))
			if err != nil {
				out[rel] = err.Error()
			} else if head, err := repo.Head(); err == nil {
				c, err := repo.CommitObject(head.Hash())
				if err != nil {
					return err
				}
				out[rel] = c.TreeHash.String()
			}
			for _, left := range []string{"winterflow-checkout", "winterflow-kept"} {
				if _, err := os.Lstat(filepath.Join(p, left)); err == nil {
					t.Errorf("%s has %s", rel, left)
				}
			}
			return filepath.SkipDir
		case rel == ".env.shared": // names the app
		case d.IsDir():
			out[rel+"/"] = info.Mode().String()
		case d.Type() == os.ModeSymlink:
			out[rel], _ = os.Readlink(p)
		default:
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = info.Mode().String() + " " + string(raw)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
