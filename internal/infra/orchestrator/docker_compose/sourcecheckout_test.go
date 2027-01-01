package dockercompose

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"winterflow/internal/domain/command"
)

// sourceApp is a saved git-sourced app; commit changes files of its upstream
// ("" removes one) in one commit.
func sourceApp(t *testing.T, files map[string]string) (r *Repository, up, src string, commit func(files map[string]string) string) {
	t.Helper()
	r = newTestRepo(t)
	up, _ = newUpstream(t)
	commit = func(files map[string]string) string {
		t.Helper()
		for rel, content := range files {
			if content == "" {
				if err := os.Remove(filepath.Join(up, rel)); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if info, err := os.Stat(filepath.Join(up, rel)); err == nil && info.IsDir() {
				_ = os.RemoveAll(filepath.Join(up, rel)) // a file in the place of a folder
			}
			writeFileT(t, up, rel, content)
		}
		h, err := gitCommitAll(up, "upstream")
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	commit(map[string]string{"compose.yml": "services: {}\n"})
	commit(files)
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	return r, up, filepath.Join(r.appDataDir("git-app"), sourceDirRel), commit
}

func wantIn(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, rel))
		if want == "" {
			if _, err := os.Lstat(filepath.Join(dir, rel)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s is there (%v)", rel, err)
			}
		} else if err != nil || string(got) != want {
			t.Errorf("%s = %q (%v), want %q", rel, got, err, want)
		}
	}
}

func updateSource(t *testing.T, r *Repository) {
	t.Helper()
	if changed, _, err := r.refreshSourceWithoutDeploy("git-app"); err != nil || !changed {
		t.Fatalf("update: changed %v, %v", changed, err)
	}
}

// What an app keeps in its repository's folder (./data) is its live data: no
// way to move source/ to another commit takes it.
func TestSourceMovesKeepLiveData(t *testing.T) {
	branch := func(up, name string) command.AppPayload {
		p := sourcePayload(up, "")
		p.Config = []byte(strings.Replace(string(p.Config), `"master"`, `"`+name+`"`, 1))
		p.Source.Branch = name
		return p
	}
	for name, move := range map[string]func(t *testing.T, r *Repository, up, first string) error{
		"poll": func(t *testing.T, r *Repository, _, _ string) error {
			_, _, err := r.refreshSourceWithoutDeploy("git-app")
			return err
		},
		"save": func(t *testing.T, r *Repository, up, _ string) error {
			_, err := r.saveWithoutDeploy(sourcePayload(up, ""))
			return err
		},
		"draft": func(t *testing.T, r *Repository, up, _ string) error {
			_, _, err := r.save(sourcePayload(up, ""), false)
			return err
		},
		"branch": func(t *testing.T, r *Repository, up, _ string) error {
			_, err := r.saveWithoutDeploy(branch(up, "other"))
			return err
		},
		"rollback": func(t *testing.T, r *Repository, _, first string) error {
			if _, _, err := r.refreshSourceWithoutDeploy("git-app"); err != nil {
				return err
			}
			_, err := r.rollbackWithoutDeploy("git-app", first)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, up, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "data/.gitkeep": "x", ".gitignore": "ignored/\n"})
			first, _ := gitHead(r.appDataDir("git-app"))
			live := map[string]string{"live.db": "live", "data/live.db": "live", "ignored/live.db": "live"}
			for rel, content := range live {
				writeFileT(t, src, rel, content)
			}
			if name == "branch" {
				repo, err := git.PlainOpen(up)
				if err != nil {
					t.Fatal(err)
				}
				wt, _ := repo.Worktree()
				if err := wt.Checkout(&git.CheckoutOptions{Branch: "refs/heads/other", Create: true}); err != nil {
					t.Fatal(err)
				}
			}
			commit(map[string]string{"app.conf": "two", "new/file": "new", "data/.gitkeep": ""})
			if err := move(t, r, up, first); err != nil {
				t.Fatal(err)
			}
			wantIn(t, src, live)
			if name == "rollback" {
				wantIn(t, src, map[string]string{"app.conf": "one", "data/.gitkeep": "x", "new": ""})
			} else {
				wantIn(t, src, map[string]string{"app.conf": "two", "data/.gitkeep": "", "new/file": "new"})
			}
		})
	}
}

// A commit only the other branches have is fetched, then checked out alike.
func TestSourcePinOnAnotherBranchKeepsLiveData(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"app.conf": "one"})
	repo, err := git.PlainOpen(up)
	if err != nil {
		t.Fatal(err)
	}
	wt, _ := repo.Worktree()
	if err := wt.Checkout(&git.CheckoutOptions{Branch: "refs/heads/other", Create: true}); err != nil {
		t.Fatal(err)
	}
	pin := commit(map[string]string{"app.conf": "other"})
	writeFileT(t, src, "data/live.db", "live")
	if _, err := r.ensureSource(t.Context(), filepath.Dir(src), sourceSpec{RepoURL: up, Branch: "master"}, "", pin); err != nil {
		t.Fatal(err)
	}
	wantIn(t, src, map[string]string{"app.conf": "other", "data/live.db": "live"})
}

// The commit wants a place the app's own file has: nothing moves, and the
// user is told which file it is. Once that is gone the update goes through.
func TestSourceUpdateRefusesToOverwriteLiveData(t *testing.T) {
	for name, c := range map[string]struct {
		live, added, named string
	}{
		"a file":                {"data/app.db", "data/app.db", "data/app.db"},
		"a folder for the file": {"data/app.db", "data", "data/app.db"},
		"a file for the folder": {"data", "data/seed.sql", "data"},
	} {
		t.Run(name, func(t *testing.T) {
			r, up, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "gone": "x"})
			dir := filepath.Dir(src)
			old, _ := readSourceLock(dir)
			writeFileT(t, src, c.live, "live")
			commit(map[string]string{"app.conf": "two", c.added: "seed", "gone": ""})
			text := `The repository's new commit has a file where the app keeps its own "` + c.named + `", so nothing was changed. Move or rename that file in the app's source folder and try again.`
			for what, move := range map[string]func() error{
				"poll": func() error { _, _, err := r.refreshSourceWithoutDeploy("git-app"); return err },
				"save": func() error { _, err := r.saveWithoutDeploy(sourcePayload(up, "")); return err },
			} {
				if err := move(); err == nil || err.Error() != text {
					t.Errorf("%s: err = %v", what, err)
				}
			}
			wantIn(t, src, map[string]string{"app.conf": "one", "gone": "x", c.live: "live"})
			lock, _ := readSourceLock(dir)
			if head, _ := gitHead(src); lock != old || head != old.SHA {
				t.Errorf("lock %s, head %s, want %s", lock.SHA, head, old.SHA)
			}
			if err := os.Remove(filepath.Join(src, c.live)); err != nil {
				t.Fatal(err)
			}
			updateSource(t, r)
			wantIn(t, src, map[string]string{"app.conf": "two", c.added: "seed", "gone": ""})
		})
	}
}

// A rollback that can't have its source/ leaves the app as it was.
func TestRollbackRefusedByLiveDataChangesNothing(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "seed": "x"})
	dir := filepath.Dir(src)
	first, _ := gitHead(dir)
	commit(map[string]string{"app.conf": "two", "seed": ""})
	updateSource(t, r)
	lock, _ := readSourceLock(dir)
	writeFileT(t, src, "seed", "live")
	if _, err := r.rollbackWithoutDeploy("git-app", first); err == nil || !strings.Contains(err.Error(), `"seed"`) {
		t.Fatalf("err = %v", err)
	}
	wantIn(t, src, map[string]string{"app.conf": "two", "seed": "live"})
	if now, _ := readSourceLock(dir); now != lock {
		t.Errorf("lock %s, want %s", now.SHA, lock.SHA)
	}
}

// Files of the repository the app changed: left alone where the commits
// agree, upstream's where it changed them, kept where it removed them.
func TestSourceUpdateAndFilesTheAppChanged(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"same": "one", "deleted": "one", "changed": "one", "removed/a": "one", "removed/b": "one"})
	for _, rel := range []string{"same", "changed", "removed/a"} {
		writeFileT(t, src, rel, "app")
	}
	if err := os.Remove(filepath.Join(src, "deleted")); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(filepath.Join(src, "same"))
	commit(map[string]string{"changed": "two", "removed/a": "", "removed/b": ""})
	updateSource(t, r)
	wantIn(t, src, map[string]string{"same": "app", "deleted": "", "changed": "two", "removed/a": "app", "removed/b": ""})
	if after, err := os.Stat(filepath.Join(src, "same")); err != nil || !os.SameFile(before, after) {
		t.Error("a file both commits have alike was written again")
	}
}

// A folder goes with its last file, and not before.
func TestSourceUpdateRemovesEmptyFolders(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"a/b/c": "x", "d/e": "x", "f": "x"})
	writeFileT(t, src, "d/live", "live")
	commit(map[string]string{"a/b/c": "", "d/e": "", "f": ""})
	commit(map[string]string{"a": "a file now", "f/g": "a folder now"})
	updateSource(t, r)
	wantIn(t, src, map[string]string{"a": "a file now", "d/e": "", "d/live": "live", "f/g": "a folder now"})
}

// The app put a link where the repository has a folder: nothing behind it is
// written or removed.
func TestSourceUpdateFollowsNoLink(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "dir/gone": "x", "dir/kept": "x"})
	outside := t.TempDir()
	writeFileT(t, outside, "gone", "x")
	writeFileT(t, outside, "kept", "x")
	if err := os.RemoveAll(filepath.Join(src, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(src, "dir")); err != nil {
		t.Fatal(err)
	}
	commit(map[string]string{"app.conf": "two", "dir/gone": ""})
	updateSource(t, r)
	wantIn(t, outside, map[string]string{"gone": "x", "kept": "x"})
	commit(map[string]string{"dir/kept": "two"})
	if _, _, err := r.refreshSourceWithoutDeploy("git-app"); err == nil || !strings.Contains(err.Error(), `"dir"`) {
		t.Errorf("err = %v", err)
	}
	wantIn(t, outside, map[string]string{"gone": "x", "kept": "x"})
}

// A file that is a link on the disk is replaced, not written through.
func TestSourceUpdateReplacesALink(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"file": "one"})
	outside := t.TempDir()
	writeFileT(t, outside, "file", "theirs")
	_ = os.Remove(filepath.Join(src, "file"))
	if err := os.Symlink(filepath.Join(outside, "file"), filepath.Join(src, "file")); err != nil {
		t.Fatal(err)
	}
	commit(map[string]string{"file": "two"})
	updateSource(t, r)
	wantIn(t, outside, map[string]string{"file": "theirs"})
	wantIn(t, src, map[string]string{"file": "two"})
}

// A source/ that does not open as a clone gets a new one around the data.
func TestCloneAroundLiveData(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "gone": "x", "same": "x"})
	writeFileT(t, src, "data/live.db", "live")
	if err := os.Remove(filepath.Join(src, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	commit(map[string]string{"app.conf": "two", "gone": ""})
	if err := os.Rename(up, up+"-away"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.refreshSourceWithoutDeploy("git-app"); err == nil {
		t.Fatal("cloned from nowhere")
	}
	wantIn(t, src, map[string]string{"app.conf": "one", "data/live.db": "live"})
	if err := os.Rename(up+"-away", up); err != nil {
		t.Fatal(err)
	}
	updateSource(t, r)
	wantIn(t, src, map[string]string{"app.conf": "two", "gone": "", "same": "x", "data/live.db": "live"})
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(src), ".winterflow", "*.tmp")); len(left) != 0 {
		t.Errorf("left: %v", left)
	}

	// The app's own file is in the way of the first clone.
	_ = os.RemoveAll(src)
	_ = os.Remove(filepath.Join(filepath.Dir(src), sourceLockRel))
	writeFileT(t, src, "app.conf", "mine")
	for range 2 {
		if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil || !strings.Contains(err.Error(), `"app.conf"`) {
			t.Errorf("err = %v", err)
		}
	}
	wantIn(t, src, map[string]string{"app.conf": "mine"})
}

// commitEntries commits entries on top of the upstream's tree.
func commitEntries(t *testing.T, up string, entries ...object.TreeEntry) {
	t.Helper()
	repo, err := git.PlainOpen(up)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := repo.Head()
	parent, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := parent.Tree()
	for _, e := range tree.Entries {
		if !strings.Contains(" sub run.sh link .git ", " "+e.Name+" ") {
			entries = append(entries, e)
		}
	}
	store := func(o object.Object) plumbing.Hash {
		enc := repo.Storer.NewEncodedObject()
		if err := o.Encode(enc); err != nil {
			t.Fatal(err)
		}
		h, err := repo.Storer.SetEncodedObject(enc)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	next := &object.Tree{Entries: entries}
	sortEntries(next)
	sig := *gitAuthor
	sig.When = time.Now()
	h := store(&object.Commit{Author: sig, Committer: sig, Message: "tree", TreeHash: store(next), ParentHashes: []plumbing.Hash{parent.Hash}})
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/master", h)); err != nil {
		t.Fatal(err)
	}
}

func sortEntries(t *object.Tree) {
	for i := range t.Entries {
		for j := i; j > 0 && t.Entries[j].Name < t.Entries[j-1].Name; j-- {
			t.Entries[j], t.Entries[j-1] = t.Entries[j-1], t.Entries[j]
		}
	}
}

// A submodule is an empty folder, as before; an executable file and a link
// are what they are in the repository.
func TestSourceUpdateModesAndSubmodules(t *testing.T) {
	r, up, src, _ := sourceApp(t, map[string]string{"app.conf": "one"})
	repo, err := git.PlainOpen(up)
	if err != nil {
		t.Fatal(err)
	}
	blob := func(text string) plumbing.Hash {
		o := repo.Storer.NewEncodedObject()
		o.SetType(plumbing.BlobObject)
		w, _ := o.Writer()
		_, _ = w.Write([]byte(text))
		_ = w.Close()
		h, err := repo.Storer.SetEncodedObject(o)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	script, link := blob("#!/bin/sh\n"), blob("app.conf")
	sub := plumbing.NewHash("1111111111111111111111111111111111111111")
	step := func(mode filemode.FileMode, perm fs.FileMode) {
		t.Helper()
		commitEntries(t, up, object.TreeEntry{Name: "run.sh", Mode: mode, Hash: script}, object.TreeEntry{Name: "link", Mode: filemode.Symlink, Hash: link},
			object.TreeEntry{Name: "sub", Mode: filemode.Submodule, Hash: sub})
		updateSource(t, r)
		if info, err := os.Stat(filepath.Join(src, "run.sh")); err != nil || info.Mode().Perm()&0o100 != perm {
			t.Errorf("run.sh: %v, %v", info, err)
		}
		if to, err := os.Readlink(filepath.Join(src, "link")); err != nil || to != "app.conf" {
			t.Errorf("link = %q, %v", to, err)
		}
		if info, err := os.Stat(filepath.Join(src, "sub")); err != nil || !info.IsDir() {
			t.Errorf("sub: %v, %v", info, err)
		}
	}
	step(filemode.Executable, 0o100)
	step(filemode.Regular, 0)
	// The index is the commit's: git sees no change in the files.
	clone, err := git.PlainOpen(src)
	if err != nil {
		t.Fatal(err)
	}
	wt, _ := clone.Worktree()
	status, err := wt.Status()
	if delete(status, "sub"); err != nil || !status.IsClean() { // go-git reads an empty submodule as deleted
		t.Errorf("status: %v, %v", status, err)
	}
	commitEntries(t, up)
	updateSource(t, r)
	wantIn(t, src, map[string]string{"run.sh": "", "link": "", "sub": ""})

	// Nothing of a commit is written into the clone's own .git.
	commitEntries(t, up, object.TreeEntry{Name: ".git", Mode: filemode.Regular, Hash: script})
	if _, _, err := r.refreshSourceWithoutDeploy("git-app"); err == nil {
		t.Error("a file named .git was checked out")
	}
}

// A checkout that ended midway is finished by the next one, be it to the same
// commit, a later one, or back; the app's own files stay.
func TestCutOffSourceUpdateIsFinished(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	for name, c := range map[string]struct {
		then func(t *testing.T, r *Repository, dir, first string, commit func(map[string]string) string)
		want map[string]string
	}{
		"the same": {func(t *testing.T, r *Repository, _, _ string, _ func(map[string]string) string) {
			updateSource(t, r)
		}, map[string]string{"a": "two", "b": "", "m/new": "two", "same": "one", "z/file": "two"}},
		"a later one": {func(t *testing.T, r *Repository, _, _ string, commit func(map[string]string) string) {
			commit(map[string]string{"a": "three", "m/new": "", "z/file": "three", "b": "three"})
			updateSource(t, r)
		}, map[string]string{"a": "three", "b": "three", "m": "", "same": "one", "z/file": "three"}},
		"back": {func(t *testing.T, r *Repository, dir, first string, _ func(map[string]string) string) {
			r.restoreSource("git-app", dir)
		}, map[string]string{"a": "one", "b": "one", "m": "", "same": "one", "z/file": "one"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, src, commit := sourceApp(t, map[string]string{"a": "one", "b": "one", "same": "one", "z/file": "one"})
			dir := filepath.Dir(src)
			lock, _ := readSourceLock(dir)
			writeFileT(t, src, "data/live.db", "live")
			commit(map[string]string{"a": "two", "b": "", "m/new": "two", "z/file": "two"})
			z := filepath.Join(src, "z")
			if err := os.Chmod(z, 0o500); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(z, 0o700)
			if _, _, err := r.refreshSourceWithoutDeploy("git-app"); err == nil {
				t.Fatal("the update went through")
			}
			wantIn(t, src, map[string]string{"a": "two", "b": "", "z/file": "one"}) // midway
			if now, _ := readSourceLock(dir); now != lock {
				t.Fatal("the lock moved")
			}
			_ = os.Chmod(z, 0o700)
			c.then(t, r, dir, lock.SHA, commit)
			wantIn(t, src, c.want)
			wantIn(t, src, map[string]string{"data/live.db": "live", checkoutMarkRel: "", checkoutTmpRel: ""})
			now, _ := readSourceLock(dir)
			if head, _ := gitHead(src); head != now.SHA {
				t.Errorf("head %s, lock %s", head, now.SHA)
			}
		})
	}
}

// An earlier version moved HEAD first: what it left midway is finished too.
func TestCutOffUpdateOfAnEarlierVersionIsFinished(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"a": "one", "b": "one", "gone": "one"})
	next := commit(map[string]string{"a": "two", "b": "two", "gone": "", "new": "two"})
	repo, err := git.PlainOpen(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Fetch(&git.FetchOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, plumbing.NewHash(next))); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, src, "a", "two")
	writeFileT(t, src, "live.db", "live")
	updateSource(t, r)
	wantIn(t, src, map[string]string{"a": "two", "b": "two", "gone": "", "new": "two", "live.db": "live"})
}

// Nothing new upstream: no file is looked at or written.
func TestIdleSourcePollTouchesNothing(t *testing.T) {
	r, _, src, _ := sourceApp(t, map[string]string{"a": "one", "b": "one"})
	writeFileT(t, src, "a", "app")
	_ = os.Remove(filepath.Join(src, "b"))
	stat := func() (out []time.Time) {
		for _, p := range []string{src, filepath.Join(src, ".git"), filepath.Join(src, ".git/index"), filepath.Join(filepath.Dir(src), sourceLockRel)} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, info.ModTime())
		}
		return out
	}
	before := stat()
	if changed, _, err := r.refreshSourceWithoutDeploy("git-app"); err != nil || changed {
		t.Fatalf("changed %v, %v", changed, err)
	}
	for i, at := range stat() {
		if !at.Equal(before[i]) {
			t.Errorf("%d was written", i)
		}
	}
	wantIn(t, src, map[string]string{"a": "app", "b": ""})
}
