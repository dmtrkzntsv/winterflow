package dockercompose

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"

	"winterflow/internal/domain/command"
)

// unchangedBy checks that do leaves the app's folder, and the index of its
// repository, as it is now.
func unchangedBy(t *testing.T, dir string, do func()) {
	t.Helper()
	before := appState(t, dir)
	index, _ := os.ReadFile(filepath.Join(dir, gitIndexRel))
	do()
	after := appState(t, dir)
	if now, _ := os.ReadFile(filepath.Join(dir, gitIndexRel)); !bytes.Equal(now, index) {
		t.Error("the index of the app's repository changed")
	}
	for name := range before {
		if after[name] != before[name] {
			t.Errorf("%s was %q, is %q", name, before[name], after[name])
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Errorf("%s was not there", name)
		}
	}
}

// liveApp is an editor-made app whose commit has a database that the running
// app wrote to since, and a script made executable on the server.
func liveApp(t *testing.T) (r *Repository, dir string, files map[string]string) {
	t.Helper()
	r = newTestRepo(t)
	dir = r.appDataDir("git-app")
	files = map[string]string{"compose.yml": plainCompose, "run.sh": "one", "old/gone.conf": "one", "turned": "one"}
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "data/app.db", "old")
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "data/app.db", "new")
	writeFileT(t, dir, "compose.yml", plainCompose+"# by hand\n")
	_ = os.Chmod(filepath.Join(dir, "run.sh"), 0o755)
	_ = os.Chmod(filepath.Join(dir, "data/app.db"), 0o600)
	return r, dir, files
}

// edited is a save that writes, adds, removes and turns files of liveApp.
func edited(more map[string]string) command.AppPayload {
	files := map[string]string{"compose.yml": plainCompose + "# edited\n", "run.sh": "two", "new/deep/file": "two", "turned/file": "two"}
	maps.Copy(files, more)
	return plainPayload(files)
}

// A save that fails leaves every file as it was before it, not as the last
// commit has it.
func TestFailedSaveLeavesTheAppAsItWas(t *testing.T) {
	for name, c := range map[string]struct {
		payload command.AppPayload
		prepare func(t *testing.T, dir string) (undo func())
	}{
		"commit": {edited(nil), noCommits},
		"store":  {edited(map[string]string{"zz": "two"}), func(t *testing.T, dir string) func() { writeFileT(t, dir, "zz/own", "own"); return func() {} }},
		"path":   {edited(map[string]string{"../x": "two"}), func(*testing.T, string) func() { return func() {} }},
		"block":  {edited(map[string]string{"compose.yml": refusedCompose}), func(*testing.T, string) func() { return func() {} }},
		"ports": {edited(nil), func(t *testing.T, dir string) func() {
			writeFileT(t, dir, configRel, `{"ports": 1}`)
			return func() {}
		}},
		"no repository": {edited(map[string]string{"compose.yml": refusedCompose}), func(t *testing.T, dir string) func() {
			if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
				t.Fatal(err)
			}
			return func() {}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir, _ := liveApp(t)
			allow := c.prepare(t, dir)
			unchangedBy(t, dir, func() {
				if _, err := r.saveWithoutDeploy(c.payload); err == nil {
					t.Fatal("saved")
				}
			})
			allow()
			wantIn(t, dir, map[string]string{"data/app.db": "new"})
		})
	}
}

// A secret file the app has on the disk goes when a save writes it anew; when
// the save fails it is there again.
func TestFailedSavePutsASecretFileBack(t *testing.T) {
	r, pub := newSecretRepo(t)
	p := storePayload(pub, t)
	if _, err := r.saveWithoutDeploy(p); err != nil {
		t.Fatal(err)
	}
	p.Files[0].Content = []byte(refusedCompose)
	unchangedBy(t, r.appDataDir("app-1"), func() {
		if _, err := r.saveWithoutDeploy(p); err == nil {
			t.Fatal("saved")
		}
	})
	wantIn(t, r.appDataDir("app-1"), map[string]string{"certs/tls.key": "PRIVATE-KEY"})
}

// So does a rollback that fails.
func TestFailedRollbackLeavesTheAppAsItWas(t *testing.T) {
	for _, name := range []string{"commit", "block", "midway"} {
		t.Run(name, func(t *testing.T) {
			r, dir, files := liveApp(t)
			if name == "block" {
				writeFileT(t, dir, "compose.yml", refusedCompose)
			}
			first, err := r.gitCommitAll(dir, "first")
			if err != nil {
				t.Fatal(err)
			}
			files["compose.yml"] = plainCompose + "# two\n"
			delete(files, "turned")
			files["added"] = "two"
			if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
				t.Fatal(err)
			}
			writeFileT(t, dir, "data/app.db", "newer")
			writeFileT(t, dir, "compose.yml", plainCompose+"# by hand\n")
			_ = os.Chmod(filepath.Join(dir, "compose.yml"), 0o755)
			allow := func() {}
			switch name {
			case "commit":
				allow = noCommits(t, dir)
			case "midway":
				if err := os.RemoveAll(filepath.Join(dir, "turned")); err != nil {
					t.Fatal(err)
				}
				writeFileT(t, dir, "turned/own", "own")
			}
			unchangedBy(t, dir, func() {
				if _, err := r.rollbackWithoutDeploy("git-app", first, false); err == nil {
					t.Fatal("rolled back")
				}
			})
			allow()
			wantIn(t, dir, map[string]string{"data/app.db": "newer"})
		})
	}
}

// A rollback adds the executable bit its revision has, and removes none.
func TestRollbackKeepsTheExecutableBit(t *testing.T) {
	r := newTestRepo(t)
	dir := r.appDataDir("git-app")
	files := map[string]string{"compose.yml": plainCompose, "a.sh": "one", "b.sh": "one"}
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(dir, "b.sh"), 0o755)
	first, err := r.saveWithoutDeploy(plainPayload(files))
	if err != nil {
		t.Fatal(err)
	}
	files["a.sh"] = "two"
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(dir, "a.sh"), 0o755)
	_ = os.Chmod(filepath.Join(dir, "b.sh"), 0o644)
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.sh", "b.sh"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, %v", name, info.Mode(), err)
		}
	}
	wantIn(t, dir, map[string]string{"a.sh": "one"})
}

// A rollback to a commit with a link brings back the link, and writes nothing
// where it leads.
func TestRollbackKeepsLinks(t *testing.T) {
	r := newTestRepo(t)
	dir := r.appDataDir("git-app")
	p := plainPayload(map[string]string{"compose.yml": plainCompose})
	if _, err := r.saveWithoutDeploy(p); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "real", "content")
	link := filepath.Join(dir, "link")
	if err := os.Symlink("real", link); err != nil {
		t.Fatal(err)
	}
	first, err := r.saveWithoutDeploy(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(link)
	_ = os.Symlink("other", link)
	if _, err := r.saveWithoutDeploy(p); err != nil {
		t.Fatal(err)
	}
	allow := noCommits(t, dir)
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err == nil {
		t.Fatal("rolled back")
	}
	allow()
	if to, err := os.Readlink(link); err != nil || to != "other" {
		t.Errorf("after the refused one: %q, %v", to, err)
	}
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err != nil {
		t.Fatal(err)
	}
	if to, err := os.Readlink(link); err != nil || to != "real" {
		t.Errorf("link: %q, %v", to, err)
	}
	wantIn(t, dir, map[string]string{"real": "content", "other": ""})
}

// A save that fails leaves the other apps' view of the app's ports too.
func TestFailedSaveKeepsThePorts(t *testing.T) {
	r, _ := portRepo(t)
	compose := "x-winterflow:\n  expose:\n    - container: app\n      port: 80\n" + plainCompose
	if _, err := r.saveWithoutDeploy(exposePayload("app-1", compose, "")); err != nil {
		t.Fatal(err)
	}
	before := maps.Clone(r.portIndex)
	if len(before) == 0 {
		t.Fatal("no ports")
	}
	noCommits(t, r.appDataDir("app-1"))
	if _, err := r.saveWithoutDeploy(exposePayload("app-1", plainCompose, "")); err == nil {
		t.Fatal("saved")
	}
	if !maps.Equal(before, r.portIndex) {
		t.Errorf("ports %v, were %v", r.portIndex, before)
	}
}

// A save back to the editor that is refused puts back what it wrote over in
// source/ of the clone left there: the clone's file, changed by the app or
// not, and the app's own.
func TestRefusedSaveOverALeftoverClone(t *testing.T) {
	r, _, src, _ := sourceApp(t, map[string]string{"main.py": "upstream", "conf": "upstream"})
	dir := filepath.Dir(src)
	if _, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose})); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, src, "conf", "changed by the app")
	writeFileT(t, src, "own", "the app's")
	p := plainPayload(map[string]string{"compose.yml": refusedCompose, "source/main.py": "x", "source/conf": "x", "source/own": "x", "source/new": "x"})
	unchangedBy(t, dir, func() {
		if _, err := r.saveWithoutDeploy(p); err == nil {
			t.Fatal("saved")
		}
	})
}

// A rollback whose source/ doesn't open knows from the lock of before the
// rollback what is the repository's there.
func TestRollbackWithABrokenClone(t *testing.T) {
	for _, refused := range []bool{false, true} {
		r, _, src, commit := sourceApp(t, map[string]string{"a": "one"})
		dir := filepath.Dir(src)
		first, _ := gitHead(dir)
		commit(map[string]string{"a": "two", "newer": "two"})
		updateSource(t, r)
		writeFileT(t, src, "live.db", "live")
		if err := os.Remove(filepath.Join(src, ".git/HEAD")); err != nil {
			t.Fatal(err)
		}
		if refused {
			noCommits(t, dir)
		}
		_, err := r.rollbackWithoutDeploy("git-app", first, false)
		if (err != nil) != refused {
			t.Fatal(err)
		}
		if !refused {
			wantIn(t, src, map[string]string{"a": "one", "newer": "", "live.db": "live"})
			continue
		}
		wantIn(t, src, map[string]string{"a": "two", "newer": "two", "live.db": "live", ".git/HEAD": ""})
		if _, err := os.Stat(filepath.Join(src, ".git/objects")); err != nil {
			t.Errorf("the clone that was there: %v", err)
		}
	}
}

// inUnsaved reports whether a file with this content is kept for the user.
func inUnsaved(dir, content string) bool {
	found := false
	_ = filepath.WalkDir(filepath.Join(dir, ".winterflow"), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.Contains(p, "unsaved-") {
			raw, _ := os.ReadFile(p)
			found = found || string(raw) == content
		}
		return nil
	})
	return found
}

// What an undo could not put back is never deleted, and what it could is back.
func TestUndoThatFailsKeepsTheFiles(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"a": "one", "sub/b": "one", "z": "one"})
	dir := filepath.Dir(src)
	writeFileT(t, src, "a", "a of the app")
	writeFileT(t, src, "sub/b", "b of the app")
	writeFileT(t, src, "z", "z of the app")
	lock, _ := os.ReadFile(filepath.Join(dir, sourceLockRel))
	commit(map[string]string{"a": "two", "sub/b": "two", "z": "two"})
	undo := newSourceUndo(dir)
	if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", "", undo); err != nil {
		t.Fatal(err)
	}
	chmodT(t, filepath.Join(src, "sub"), 0o500)
	if err := undo.undo(); err == nil || !strings.Contains(err.Error(), "unsaved-") {
		t.Fatalf("err = %v", err)
	}
	_ = os.Chmod(filepath.Join(src, "sub"), 0o755)
	wantIn(t, src, map[string]string{"a": "a of the app", "z": "z of the app"})
	wantIn(t, dir, map[string]string{sourceLockRel: string(lock)})
	for range 2 {
		if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
			t.Fatal(err)
		}
		if !inUnsaved(dir, "b of the app") {
			t.Fatal("the app's file is gone")
		}
	}
}

// The same for the files outside source/: the others come back, the error
// says so, and the next save keeps what is left.
func TestUndoOfASaveThatFailsKeepsTheFiles(t *testing.T) {
	r, dir, files := liveApp(t)
	writeFileT(t, dir, "old/gone.conf", "by hand")
	undo, err := r.newSaveUndo("git-app", false)
	if err != nil {
		t.Fatal(err)
	}
	p := edited(nil)
	if err := undo.keep(savedPaths(p)...); err != nil {
		t.Fatal(err)
	}
	if _, err := r.writeAppStore(dir, p, undo); err != nil {
		t.Fatal(err)
	}
	chmodT(t, filepath.Join(dir, "old"), 0o500)
	if err := undo.restore(); err == nil || !strings.Contains(err.Error(), "old/gone.conf") || !strings.Contains(err.Error(), "unsaved-") {
		t.Fatalf("err = %v", err)
	}
	wantIn(t, dir, map[string]string{"compose.yml": plainCompose + "# by hand\n", "run.sh": "one", "turned": "one", "new": ""})
	_ = os.Chmod(filepath.Join(dir, "old"), 0o755)
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	if !inUnsaved(dir, "by hand") {
		t.Error("the file is gone")
	}
	head, _ := gitHead(dir)
	for name := range filesIn(t, dir, head) {
		if strings.Contains(name, ".tmp") {
			t.Errorf("%s is in the history", name)
		}
	}
}

// filesIn are the files of a commit of the app.
func filesIn(t *testing.T, dir, head string) map[string]bool {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := commitTree(repo, head)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for name := range tree {
		out[name] = true
	}
	return out
}

// Files kept by a save that a crash ended are not in the way of the next.
func TestKeptFilesOfACrash(t *testing.T) {
	for _, marked := range []bool{false, true} {
		r, up, src, commit := sourceApp(t, map[string]string{"a": "one"})
		dir := filepath.Dir(src)
		for _, rel := range []string{"1", "1/a"} { // a file's or a folder's name
			_ = os.RemoveAll(filepath.Join(src, keptRel))
			writeFileT(t, src, keptRel+"/"+rel, "kept")
			if marked {
				lock, _ := readSourceLock(dir)
				if err := writeCheckoutMark(rootT(src), checkoutMark{Base: lock.SHA}); err != nil {
					t.Fatal(err)
				}
			}
			writeFileT(t, src, "a", "by the app"+rel)
			commit(map[string]string{"a": "two" + rel})
			if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
				t.Fatal(err)
			}
			wantIn(t, src, map[string]string{"a": "two" + rel, keptRel: ""})
			if inUnsaved(dir, "kept") != marked {
				t.Errorf("marked %v: kept for the user: %v", marked, !marked)
			}
		}
	}
}

// A file of the app that is named as a temp file of a checkout could be stays.
func TestCheckoutLeavesAFileNamedLikeItsOwn(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"a": "one", "sub/b": "one"})
	own := map[string]string{".winterflow-checkout.tmp": "own", "sub/.winterflow-checkout.tmp": "own", "sub/.winterflow-checkout-1.tmp": "own"}
	for rel, content := range own {
		writeFileT(t, src, rel, content)
	}
	commit(map[string]string{"a": "two", "sub/b": "two"})
	updateSource(t, r)
	wantIn(t, src, map[string]string{"a": "two", "sub/b": "two"})
	wantIn(t, src, own)
}

// A folder the agent can't read, of a database that runs as another user,
// stays out of the history and holds no commit up. The .gitignore counts all
// the same, and a tracked file that can't be read still fails.
func TestCommitBesideAFolderTheAgentCannotRead(t *testing.T) {
	r, dir, files := liveApp(t)
	writeFileT(t, dir, "pgdata/base", "live")
	writeFileT(t, dir, "deep/pgdata/base", "live")
	writeFileT(t, dir, "listed/base", "live")
	chmodT(t, filepath.Join(dir, "pgdata"), 0)
	chmodT(t, filepath.Join(dir, "deep/pgdata"), 0)
	chmodT(t, filepath.Join(dir, "listed"), 0o400)
	head, err := r.saveWithoutDeploy(plainPayload(files))
	if err != nil {
		t.Fatal(err)
	}
	// Ignored by the app's own .gitignore only.
	writeFileT(t, dir, gitignoreRel, "secret.key\n")
	writeFileT(t, dir, "secret.key", "plaintext")
	writeFileT(t, dir, "zz", "new")
	if head, err = r.gitCommitAll(dir, "next"); err != nil {
		t.Fatal(err)
	}
	got := filesIn(t, dir, head)
	if got["pgdata/base"] || got["deep/pgdata/base"] || got["listed/base"] || got["secret.key"] || !got["zz"] || !got["data/app.db"] {
		t.Errorf("committed: %v", got)
	}

	chmodT(t, filepath.Join(dir, "data"), 0)
	writeFileT(t, dir, "zz", "newer")
	if _, err := r.gitCommitAll(dir, "next"); err == nil || !strings.Contains(err.Error(), "data") {
		t.Errorf("a folder with a tracked file: %v", err)
	}
	_ = os.Chmod(filepath.Join(dir, "data"), 0o755)
	writeFileT(t, dir, "data/app.db", "newest") // its mode is 0600 still
	chmodT(t, filepath.Join(dir, "data/app.db"), 0)
	if _, err := r.gitCommitAll(dir, "next"); err == nil {
		t.Error("committed without a tracked file")
	}
}

// A file that can't be kept for the undo is not replaced: nothing is written.
func TestSaveOverAFileTheAgentCannotRead(t *testing.T) {
	r, dir, files := liveApp(t)
	run := filepath.Join(dir, "run.sh")
	files["compose.yml"] += "# edited\n"
	files["run.sh"] = "two"
	allow := noCommits(t, dir)

	_ = os.Chmod(run, 0)
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err == nil {
		t.Fatal("saved")
	}
	if info, err := os.Stat(run); err != nil || info.Mode().Perm() != 0 {
		t.Errorf("mode %v, %v", info.Mode(), err)
	}
	link := linkFile
	t.Cleanup(func() { linkFile = link })
	linkFile = func(*os.Root, string, string) error { return os.ErrPermission }
	_, err := r.saveWithoutDeploy(plainPayload(files))
	if err == nil || !strings.Contains(err.Error(), "can't read the app's file run.sh") || strings.Contains(err.Error(), dir) {
		t.Errorf("err = %v", err)
	}
	linkFile = link
	_ = os.Chmod(run, 0o755)
	wantIn(t, dir, map[string]string{"run.sh": "one", "compose.yml": plainCompose + "# by hand\n"})
	allow()
	_ = os.Chmod(run, 0)
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil { // a second name keeps it
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"run.sh": "two", undoDirRel: ""})
}

// What the app writes between the copy of a file and the moment the save
// replaces it is not lost either.
func TestUndoHasTheLastContent(t *testing.T) {
	r, dir, _ := liveApp(t)
	undo, err := r.newSaveUndo("git-app", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := undo.keep("data/app.db", "run.sh", "late"); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "data/app.db", "newest")
	writeFileT(t, dir, "run.sh", "never touched by the save")
	writeFileT(t, dir, "late", "made meanwhile")
	for _, rel := range []string{"data/app.db", "late"} {
		if err := undo.write(rel, 0o644, strings.NewReader("the save's")); err != nil {
			t.Fatal(err)
		}
	}
	if err := undo.restore(); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"data/app.db": "newest", "run.sh": "never touched by the save", "late": "made meanwhile", undoDirRel: ""})
}

// A file on a full disk takes the place of its copy whole.
func TestUndoOnAFullDisk(t *testing.T) {
	overwrite := overwriteFile
	t.Cleanup(func() { overwriteFile = overwrite })
	overwriteFile = func(f, _ *os.File) error {
		_ = f.Truncate(0)
		return errors.New("no space left on device")
	}
	r, dir, _ := liveApp(t)
	noCommits(t, dir)
	unchangedBy(t, dir, func() {
		if _, err := r.saveWithoutDeploy(edited(nil)); err == nil {
			t.Fatal("saved")
		}
	})
}

// A save that made the app's folder leaves nothing of it.
func TestFailedCreateLeavesNothing(t *testing.T) {
	r := newTestRepo(t)
	up := upstreamOf(t, map[string]string{"compose.yml": refusedCompose})
	for _, p := range []command.AppPayload{plainPayload(map[string]string{"compose.yml": refusedCompose}), sourcePayload(up, "")} {
		if _, err := r.saveWithoutDeploy(p); err == nil {
			t.Fatal("saved")
		}
		if _, err := os.Lstat(r.appDataDir("git-app")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("err = %v", err)
		}
	}
}

// Any save or rollback that fails, at any place, leaves the app's folder as it
// was right before it, whatever the app did there since its last commit.
func TestFailedChangesAtRandom(t *testing.T) {
	names := []string{"a", "b/x", "b/y", "c", "c/d", "source/a", "source/own", "data/live", "b", ".env", ".gitignore"}
	failed := map[string]int{}
	for seed := range uint64(60) {
		rnd := rand.New(rand.NewPCG(seed, 5))
		r := newTestRepo(t)
		dir := r.appDataDir("git-app")
		up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n", "a": "up", "b/x": "up"})
		payload := func() (command.AppPayload, string) {
			if rnd.IntN(4) == 0 {
				return sourcePayload(up, ""), "git"
			}
			files := map[string]string{"compose.yml": plainCompose}
			for _, name := range names {
				if rnd.IntN(3) == 0 {
					files[name] = fmt.Sprint("save ", rnd.IntN(4))
				}
			}
			for name := range files { // none that is in the way of another
				if dir := filepath.Dir(name); dir != "." {
					delete(files, dir)
				}
			}
			p, list, what := plainPayload(files), []any{}, fmt.Sprint(files)
			for i, f := range p.Files { // some secret, and in another spelling
				if f.Name != "compose.yml" && rnd.IntN(4) == 0 {
					p.Files[i].Encrypted = true
					what += " secret " + f.Name
				}
				if rnd.IntN(4) == 0 {
					p.Files[i].Name = "./" + f.Name
				}
				list = append(list, map[string]any{"filename": p.Files[i].Name, "is_encrypted": p.Files[i].Encrypted})
			}
			p.Config, _ = json.Marshal(map[string]any{"name": "git app", "files": list, "variables": []any{}})
			return p, what
		}
		var log, commits []string
		live := func() {
			for range rnd.IntN(4) {
				name := names[rnd.IntN(len(names))]
				at := filepath.Join(dir, name)
				switch rnd.IntN(4) {
				case 0:
					if info, err := os.Lstat(at); err == nil && !info.IsDir() {
						_ = os.Remove(at)
					}
				case 1:
					_ = os.Chmod(at, 0o700) // of a file or a folder
				default:
					if os.MkdirAll(filepath.Dir(at), 0o755) == nil {
						_ = os.WriteFile(at, fmt.Appendf(nil, "live %d", rnd.IntN(9)), 0o640)
					}
				}
				log = append(log, "app: "+name)
			}
		}
		for range 8 {
			p, what := payload()
			fail := rnd.IntN(2) == 0 && len(commits) > 0
			allow := func() {}
			if fail && rnd.IntN(2) == 0 {
				what += " no commit"
				allow = noCommits(t, dir)
			} else if fail {
				what += " no store"
				name := ".winterflow/x" // refused before a file is changed
				if rnd.IntN(2) == 0 {   // or after that
					name = "zz"
					writeFileT(t, dir, "zz/own", "own")
				}
				p.Files = append(p.Files, command.ContentItem{Name: name, Content: []byte("x")})
			}
			back := ""
			if len(commits) > 1 && rnd.IntN(3) == 0 {
				back = commits[rnd.IntN(len(commits))]
				what = "rollback to " + back
			}
			var before map[string]string
			if holdsClone(dir) && rnd.IntN(4) == 0 {
				log = append(log, "broken clone")
				writeFileT(t, dir, "source/.git/config", "[broken")
			}
			if len(commits) > 0 {
				before = appState(t, dir)
			}
			var hash string
			var err error
			if back != "" {
				hash, err = r.rollbackWithoutDeploy("git-app", back, false)
			} else {
				hash, err = r.saveWithoutDeploy(p)
			}
			allow()
			log = append(log, fmt.Sprintf("%s: %v", what, err))
			if err == nil {
				commits = append(commits, hash)
			} else if len(commits) > 0 {
				failed[strings.Fields(what)[0]]++
				if after := appState(t, dir); !maps.Equal(before, after) {
					t.Fatalf("seed %d:\n%s\nwas %v\nis  %v", seed, strings.Join(log, "\n"), before, after)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(dir, ".winterflow/*.tmp")); len(left) > 0 {
				t.Fatalf("seed %d: left %v\n%s", seed, left, strings.Join(log, "\n"))
			}
			if len(commits) > 0 {
				live()
			}
		}
	}
	t.Logf("failed: %v", failed)
	if failed["rollback"] == 0 || failed["git"] == 0 {
		t.Error("the failures are not mixed")
	}
}

// The app writes a file anew that the sync had replaced: that stays, and what
// it had there before is kept and named.
func TestUndoKeepsWhatTheAppWroteOver(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"a": "one", "b": "one"})
	dir := filepath.Dir(src)
	writeFileT(t, src, "a", "first")
	writeFileT(t, src, "b", "first b")
	commit(map[string]string{"a": "two", "b": "two"})
	undo := newSourceUndo(dir)
	if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", "", undo); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, src, "a", "second")
	if err := undo.undo(); err == nil || !strings.Contains(err.Error(), "source/a") {
		t.Fatalf("err = %v", err)
	}
	wantIn(t, src, map[string]string{"a": "second", "b": "first b", checkoutMarkRel: "", keptRel: ""})
	if !inUnsaved(dir, "first") || inUnsaved(dir, "first b") {
		t.Error("not the one file is kept")
	}
}

// A switch to a repository that fails at its commit has taken the editor's
// files out of the index already.
func TestFailedSwitchLeavesTheIndex(t *testing.T) {
	r := newTestRepo(t)
	dir := r.appDataDir("git-app")
	if _, err := r.saveWithoutDeploy(plainPayload(map[string]string{"compose.yml": plainCompose, "source/own.py": "own"})); err != nil {
		t.Fatal(err)
	}
	up := upstreamOf(t, map[string]string{"compose.yml": "services: {}\n"})
	noCommits(t, dir)
	unchangedBy(t, dir, func() {
		if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil {
			t.Fatal("saved")
		}
	})
}

// Docker makes an empty folder in the place of a missing file it mounts: a
// save that drops the file removes that, and one that fails puts it back.
func TestFailedSavePutsAnEmptyFolderBack(t *testing.T) {
	r, dir, _ := liveApp(t)
	old := filepath.Join(dir, "old/gone.conf")
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(old, 0o750); err != nil {
		t.Fatal(err)
	}
	noCommits(t, dir)
	unchangedBy(t, dir, func() {
		if _, err := r.saveWithoutDeploy(edited(nil)); err == nil {
			t.Fatal("saved")
		}
	})
}
