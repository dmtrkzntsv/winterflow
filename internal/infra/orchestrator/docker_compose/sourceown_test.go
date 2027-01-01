package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// The app's history has files under source/ from when the app was made in
// the editor: the saves of a git-sourced app go on.
func TestSavesAfterSourceWasInTheHistory(t *testing.T) {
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
					if _, err := r.rollbackWithoutDeploy("git-app", first); err != nil {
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
		if _, err := r.rollbackWithoutDeploy("git-app", hash); err != nil {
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
				if _, err := r.rollbackWithoutDeploy("git-app", kinds[to].hash); err != nil {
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
	if _, err := r.rollbackWithoutDeploy("git-app", first); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/main.py": "one", "source/made": "one", "source/new.py": ""})
	if got := sourceInHead(t, dir); !slices.Equal(got, []string{"source/made", "source/main.py"}) {
		t.Errorf("in the history: %v", got)
	}
}

// The editor's revision has a file where the git-sourced app made its own.
func TestRollbackToOwnSourceRefusedByLiveData(t *testing.T) {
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
	_, err = r.rollbackWithoutDeploy("git-app", first)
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
	if _, err := r.rollbackWithoutDeploy("git-app", first); err != nil {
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
	commitEntries(t, up, object.TreeEntry{Name: checkoutTmpName, Mode: filemode.Regular, Hash: tree["app.conf"].Hash})
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	spec := sourceSpec{RepoURL: up, Branch: "master"}
	if _, err := r.ensureSource(t.Context(), dir, spec, "", "", false); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("err = %v", err)
	}
	wantIn(t, dir, map[string]string{"source": "", sourceMadeRel: ""})
	if _, err := r.ensureSource(t.Context(), dir, spec, "", lock.SHA, false); err != nil {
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
	if err := checkoutSource(ctx, repo, src, target, "", nil, true); !errors.Is(err, context.Canceled) {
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
	if err := checkoutSource(ctx, repo, src, target, "", nil, true); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	wantIn(t, src, map[string]string{"a": "two", "b": "one", "c": "one", "live.db": "live"})
	if _, ok := readCheckoutMark(src); !ok {
		t.Error("no mark")
	}
	if err := checkoutSource(t.Context(), repo, src, target, "", nil, true); err != nil {
		t.Fatal(err)
	}
	wantIn(t, src, two)
	wantIn(t, src, map[string]string{"live.db": "live"})
}

// A save that ends before it is committed, or a rollback that is refused,
// leaves each file under source/ as it was: the editor's or the clone's.
func TestRefusedChangesPutSourceFilesBack(t *testing.T) {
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

	added := restoreAdds(dir, first)
	if err := gitRestore(dir, first); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/a.py": "own"})
	r.undoRollback("git-app", dir, added)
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

// What the app made while it was the editor's is not taken for the
// repository's because a clone left there names it.
func TestSwitchBackDoesNotTakeTheAppsFile(t *testing.T) {
	r := newTestRepo(t)
	up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n", "a.py": "upstream", "data/.gitkeep": "x"})
	dir := r.appDataDir("git-app")
	for _, p := range []command.AppPayload{sourcePayload(up, ""),
		plainPayload(map[string]string{"compose.yml": plainCompose, "source/a.py": "own"}),
		plainPayload(map[string]string{"compose.yml": plainCompose})} {
		if _, err := r.saveWithoutDeploy(p); err != nil {
			t.Fatal(err)
		}
	}
	writeFileT(t, dir, "source/a.py", "live")
	chmodT(t, filepath.Join(dir, "source/data"), 0) // which does not hold it up
	_, err := r.saveWithoutDeploy(sourcePayload(up, ""))
	if want := `The repository has a file where the app keeps its own "a.py", so nothing was changed. Move or rename that file in the app's source folder and try again.`; err == nil || err.Error() != want {
		t.Errorf("err = %v", err)
	}
	wantIn(t, dir, map[string]string{"source/a.py": "live"})
	if err := os.Remove(filepath.Join(dir, "source/a.py")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"source/a.py": "upstream"})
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

// A first clone that took long leaves its checkout a limit of its own: cut
// off, it would start over each time. Here that one is over at once.
func TestFirstCheckoutHasItsOwnLimit(t *testing.T) {
	r := newTestRepo(t)
	up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n"})
	limit, file := sourceSyncTimeout, client.Protocols["file"]
	defer func() { sourceSyncTimeout = limit; client.InstallProtocol("file", file) }()
	client.InstallProtocol("file", hookTransport{file, func() { sourceSyncTimeout = time.Nanosecond }})
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "checkout") {
		t.Errorf("err = %v", err)
	}
}
