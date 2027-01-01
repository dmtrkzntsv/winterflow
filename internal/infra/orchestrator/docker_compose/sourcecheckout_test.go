package dockercompose

import (
	"errors"
	"fmt"
	"io/fs"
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
	"github.com/go-git/go-git/v5/storage"
	"github.com/go-git/go-git/v5/storage/memory"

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
	if changed, _, err := r.refreshSourceWithoutDeploy("git-app", false); err != nil || !changed {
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
			_, _, err := r.refreshSourceWithoutDeploy("git-app", false)
			return err
		},
		"save": func(t *testing.T, r *Repository, up, _ string) error {
			_, err := r.saveWithoutDeploy(sourcePayload(up, ""))
			return err
		},
		"draft": func(t *testing.T, r *Repository, up, _ string) error {
			_, _, err := r.save(command.SaveAppRequest{App: sourcePayload(up, ""), Draft: true}, false)
			return err
		},
		"branch": func(t *testing.T, r *Repository, up, _ string) error {
			_, err := r.saveWithoutDeploy(branch(up, "other"))
			return err
		},
		"rollback": func(t *testing.T, r *Repository, _, first string) error {
			if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err != nil {
				return err
			}
			_, err := r.rollbackWithoutDeploy("git-app", first, false)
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
	if _, err := r.ensureSource(t.Context(), filepath.Dir(src), sourceSpec{RepoURL: up, Branch: "master"}, "", pin, nil); err != nil {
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
				"poll": func() error { _, _, err := r.refreshSourceWithoutDeploy("git-app", false); return err },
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
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err == nil || !strings.Contains(err.Error(), `"seed"`) {
		t.Fatalf("err = %v", err)
	}
	wantIn(t, src, map[string]string{"app.conf": "two", "seed": "live"})
	if now, _ := readSourceLock(dir); now != lock {
		t.Errorf("lock %s, want %s", now.SHA, lock.SHA)
	}
}

// Files of the repository the app changed: left alone where the commits
// agree, upstream's where it changed them, kept where it removed them. One
// the app removed comes back.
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
	wantIn(t, src, map[string]string{"same": "app", "deleted": "one", "changed": "two", "removed/a": "app", "removed/b": ""})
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
	if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err == nil || !strings.Contains(err.Error(), `"dir"`) {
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
	if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err == nil {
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
	before, _ := os.Lstat(filepath.Join(src, "link"))
	step(filemode.Regular, 0)
	// The same commit again after a cut: what is right is not written again.
	lock, _ := readSourceLock(filepath.Dir(src))
	if err := writeCheckoutMark(rootT(src), checkoutMark{Base: lock.SHA, Tries: []string{lock.SHA}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Lstat(filepath.Join(src, "link")); !os.SameFile(before, after) {
		t.Error("the link was written again")
	}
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
	if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err == nil {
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
			lock, _ := readSourceLock(dir)
			if _, err := r.ensureSource(t.Context(), dir, *r.appSourceSpec(dir), "", lock.SHA, nil); err != nil {
				t.Fatal(err)
			}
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
			if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err == nil {
				t.Fatal("the update went through")
			}
			wantIn(t, src, map[string]string{"a": "two", "b": "", "z/file": "one"}) // midway
			if now, _ := readSourceLock(dir); now != lock {
				t.Fatal("the lock moved")
			}
			_ = os.Chmod(z, 0o700)
			c.then(t, r, dir, lock.SHA, commit)
			wantIn(t, src, c.want)
			wantIn(t, src, map[string]string{"data/live.db": "live", checkoutMarkRel: ""})
			if left, _ := filepath.Glob(filepath.Join(src, "*", checkoutTmpPrefix+"*")); len(left) != 0 {
				t.Errorf("left: %v", left)
			}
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
	if changed, _, err := r.refreshSourceWithoutDeploy("git-app", false); err != nil || changed {
		t.Fatalf("changed %v, %v", changed, err)
	}
	for i, at := range stat() {
		if !at.Equal(before[i]) {
			t.Errorf("%d was written", i)
		}
	}
	wantIn(t, src, map[string]string{"a": "app", "b": ""})
}

func chmodT(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root may read and write anything")
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
}

// A database keeps its folder to itself (0700, a user of its own): the app is
// updated and saved all the same.
func TestSourceWithDataTheAgentCannotRead(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "data/.gitkeep": "x"})
	writeFileT(t, src, "data/live.db", "live")
	commit(map[string]string{"app.conf": "two"})
	chmodT(t, filepath.Join(src, "data"), 0)
	updateSource(t, r)
	if changed, _, err := r.refreshSourceWithoutDeploy("git-app", false); err != nil || changed {
		t.Fatalf("idle poll: changed %v, %v", changed, err)
	}
	commit(map[string]string{"app.conf": "three"})
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	wantIn(t, src, map[string]string{"app.conf": "three"})
}

// An update whose commit failed is not deployed, so the next poll has it
// again, though source/ and the lock on the disk are there already.
func TestSourceUpdateWhoseCommitFailedIsTriedAgain(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"app.conf": "one"})
	objects := filepath.Join(filepath.Dir(src), ".git", "objects")
	commit(map[string]string{"app.conf": "two"})
	_ = os.MkdirAll(filepath.Join(objects, "pack"), 0o755)
	chmodT(t, filepath.Join(objects, "pack"), 0o500)
	chmodT(t, objects, 0o500)
	if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err == nil {
		t.Fatal("committed")
	}
	_ = os.Chmod(objects, 0o700)
	_ = os.Chmod(filepath.Join(objects, "pack"), 0o700)
	updateSource(t, r)
	if changed, _, err := r.refreshSourceWithoutDeploy("git-app", false); err != nil || changed {
		t.Fatalf("idle poll: changed %v, %v", changed, err)
	}
}

// Only a git-sourced app's source/ is left out of its commits.
func TestOwnSourceFolderIsCommitted(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, configRel, `{"name":"x"}`)
	writeFileT(t, dir, "source/main.py", "x")
	head, err := gitCommitAll(dir, "save")
	if err != nil {
		t.Fatal(err)
	}
	if !gitTracked(dir, head, "source/main.py") {
		t.Error("source/main.py is not in the commit")
	}
}

// A file of the repository that is missing comes back with an update and with
// a save of the same commit, unless data of the app is in its place.
func TestMissingSourceFilesComeBack(t *testing.T) {
	files := map[string]string{"app.conf": "one", "compose.yml": "services: {}\n", "folder": "one", "gone/deep": "one", "mine": "one"}
	for name, move := range map[string]func(r *Repository, up string, commit func(map[string]string) string) error{
		"update": func(r *Repository, _ string, commit func(map[string]string) string) error {
			commit(map[string]string{"new": "two"})
			_, _, err := r.refreshSourceWithoutDeploy("git-app", false)
			return err
		},
		"save": func(r *Repository, up string, _ func(map[string]string) string) error {
			_, err := r.saveWithoutDeploy(sourcePayload(up, ""))
			return err
		},
		"draft": func(r *Repository, up string, _ func(map[string]string) string) error {
			_, _, err := r.save(command.SaveAppRequest{App: sourcePayload(up, ""), Draft: true}, false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, up, src, commit := sourceApp(t, files)
			for _, rel := range []string{"compose.yml", "folder", "gone", "mine"} {
				_ = os.RemoveAll(filepath.Join(src, rel))
			}
			_ = os.MkdirAll(filepath.Join(src, "folder", "empty"), 0o755)
			writeFileT(t, src, "mine/live.db", "live")
			writeFileT(t, src, "app.conf", "app")
			if err := move(r, up, commit); err != nil {
				t.Fatal(err)
			}
			wantIn(t, src, map[string]string{"app.conf": "app", "compose.yml": "services: {}\n", "folder": "one", "gone/deep": "one", "mine/live.db": "live"})
		})
	}
}

// An update that was cut off removed a file, and the app made its own in the
// place: no later commit takes it, and none says it is there when it is not.
func TestLiveFileAfterACutOffUpdateStays(t *testing.T) {
	for _, live := range []string{"data/app.db", "data/app.db/live", "data"} {
		t.Run(live, func(t *testing.T) {
			r, up, src, commit := sourceApp(t, map[string]string{"data/app.db": "seed", "z/file": "one"})
			dir := filepath.Dir(src)
			first, _ := readSourceLock(dir)
			commit(map[string]string{"data/app.db": "", "z/file": "two"})
			chmodT(t, filepath.Join(src, "z"), 0o500)
			if _, _, err := r.refreshSourceWithoutDeploy("git-app", false); err == nil {
				t.Fatal("the update went through")
			}
			_ = os.Chmod(filepath.Join(src, "z"), 0o700)
			writeFileT(t, src, live, "live")
			spec := sourceSpec{RepoURL: up, Branch: "master"}
			for what, pin := range map[string]string{"back": first.SHA, "forth": commit(map[string]string{"data/app.db": "new seed"})} {
				if _, err := r.ensureSource(t.Context(), dir, spec, "", pin, nil); err == nil || !strings.Contains(err.Error(), `"`+live+`"`) {
					t.Errorf("%s: err = %v", what, err)
				}
				wantIn(t, src, map[string]string{live: "live", "z/file": "one"})
			}
			_ = os.RemoveAll(filepath.Join(src, "data"))
			updateSource(t, r)
			wantIn(t, src, map[string]string{"data/app.db": "new seed", "z/file": "two"})
		})
	}
}

// What can't be looked at is not taken for missing: it is left alone where
// the commits agree, and refuses the move where they don't.
func TestSourceUpdateOfFilesItCannotRead(t *testing.T) {
	for name, c := range map[string]struct{ closed, change, to string }{
		"changed in a closed folder": {"data", "data/seed", "two"},
		"removed in a closed folder": {"data", "data/seed", ""},
		"new in a closed folder":     {"data", "data/new", "two"},
		"a closed file":              {"data/seed", "data/seed", "two"},
		"a closed file removed":      {"data/seed", "data/seed", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "data/seed": "one"})
			commit(map[string]string{"app.conf": "two", c.change: c.to})
			chmodT(t, filepath.Join(src, c.closed), 0)
			_, _, err := r.refreshSourceWithoutDeploy("git-app", false)
			if want := `Winterflow can't read "` + c.change + `" in the app's source folder, so nothing was changed. Check its owner and permissions and try again.`; err == nil || err.Error() != want {
				t.Errorf("err = %v", err)
			}
			wantIn(t, src, map[string]string{"app.conf": "one", checkoutMarkRel: ""})
			_ = os.Chmod(filepath.Join(src, c.closed), 0o700)
			updateSource(t, r)
			wantIn(t, src, map[string]string{"app.conf": "two", c.change: c.to})
		})
	}
}

// A refused rollback takes back the files only its revision has, and no
// others, so the next commit does not take them in.
func TestRefusedRollbackLeavesNoFilesOfItsRevision(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"app.conf": "one", "seed": "x"})
	dir := filepath.Dir(src)
	writeFileT(t, dir, "extra.txt", "old")
	writeFileT(t, dir, "deep/er/extra.txt", "old")
	writeFileT(t, dir, "turned/extra.txt", "old")
	writeFileT(t, dir, "user/extra.txt", "old")
	first, err := gitCommitAll(dir, "extra")
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"extra.txt", "deep", "turned", "user/extra.txt"} {
		_ = os.RemoveAll(filepath.Join(dir, rel))
	}
	if _, err := gitCommitAll(dir, "without"); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "turned", "a file now")
	commit(map[string]string{"app.conf": "two", "seed": ""})
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "user/own.txt", "own")
	writeFileT(t, src, "seed", "live")
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err == nil {
		t.Fatal("rolled back")
	}
	wantIn(t, dir, map[string]string{"extra.txt": "", "deep": "", "user/extra.txt": "", "user/own.txt": "own", "turned": "a file now"})
}

// The file being written is made beside its place, which can be on another
// disk than .git. What a crash left of it goes, and nothing that only has such
// a name.
func TestTempFileOfACutOffUpdateGoes(t *testing.T) {
	r, _, src, commit := sourceApp(t, map[string]string{"sub/a": "one", "gone/b": "one"})
	first, _ := readSourceLock(filepath.Dir(src))
	next := commit(map[string]string{"sub/a": "two", "gone/b": ""})
	temp := checkoutTmpPrefix + "MADE"
	if err := writeCheckoutMark(rootT(src), checkoutMark{Base: first.SHA, Tries: []string{next}, Temp: temp}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{temp, "sub/" + temp, "gone/" + temp, "sub/" + checkoutTmpPrefix + "OWN"} {
		writeFileT(t, src, rel, "tw")
	}
	updateSource(t, r)
	wantIn(t, src, map[string]string{temp: "", "sub/" + temp: "", "sub/a": "two", "gone": "", "sub/" + checkoutTmpPrefix + "OWN": "tw"})
}

// hookStorer calls blob before a file's content is read, which a checkout
// does as it writes the file.
type hookStorer struct {
	storage.Storer
	blob func() error
}

func (s *hookStorer) EncodedObject(typ plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	if typ == plumbing.BlobObject && s.blob != nil {
		if err := s.blob(); err != nil {
			return nil, err
		}
	}
	return s.Storer.EncodedObject(typ, h)
}

// memSource is a source/ whose clone is in memory; commit stores a tree of
// files, with no parents.
func memSource(t *testing.T) (repo *git.Repository, store *hookStorer, src string, commit func(files map[string]string) plumbing.Hash) {
	t.Helper()
	src = t.TempDir()
	if err := os.Mkdir(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	store = &hookStorer{Storer: memory.NewStorage()}
	repo, err := git.Init(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	put := func(o object.Object) plumbing.Hash {
		enc := store.NewEncodedObject()
		if err := o.Encode(enc); err != nil {
			t.Fatal(err)
		}
		h, err := store.SetEncodedObject(enc)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	var tree func(files map[string]string) plumbing.Hash
	tree = func(files map[string]string) plumbing.Hash {
		out, dirs := &object.Tree{}, map[string]map[string]string{}
		for name, content := range files {
			if dir, rest, ok := strings.Cut(name, "/"); ok {
				if dirs[dir] == nil {
					dirs[dir] = map[string]string{}
				}
				dirs[dir][rest] = content
				continue
			}
			enc := store.NewEncodedObject()
			enc.SetType(plumbing.BlobObject)
			w, _ := enc.Writer()
			_, _ = w.Write([]byte(content))
			_ = w.Close()
			h, err := store.SetEncodedObject(enc)
			if err != nil {
				t.Fatal(err)
			}
			out.Entries = append(out.Entries, object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: h})
		}
		for dir, files := range dirs {
			out.Entries = append(out.Entries, object.TreeEntry{Name: dir, Mode: filemode.Dir, Hash: tree(files)})
		}
		sortEntries(out)
		return put(out)
	}
	return repo, store, src, func(files map[string]string) plumbing.Hash {
		return put(&object.Commit{Author: *gitAuthor, Committer: *gitAuthor, Message: "x", TreeHash: tree(files)})
	}
}

// The app makes a file in the moment its place is to be written.
func TestSourceUpdateLosesTheRaceForAPlace(t *testing.T) {
	for _, live := range []string{"data/app.db", "data/app.db/live", "data"} {
		repo, store, src, commit := memSource(t)
		first := commit(map[string]string{"a": "one"})
		if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, first)); err != nil {
			t.Fatal(err)
		}
		writeFileT(t, src, "a", "one")
		store.blob = func() error { writeFileT(t, src, live, "live"); return nil }
		err := checkoutSource(t.Context(), repo, src, commit(map[string]string{"a": "one", "data/app.db": "seed"}), first.String(), nil, true, nil)
		if want := `The app made "` + live + `" while`; err == nil || !strings.HasPrefix(sourceErr("checkout", err).Error(), want) {
			t.Errorf("%s: err = %v", live, err)
		}
		wantIn(t, src, map[string]string{live: "live"})
		if left, _ := filepath.Glob(filepath.Join(src, "*", checkoutTmpPrefix+"*")); len(left) != 0 {
			t.Errorf("left: %v", left)
		}
	}
}

// The app changes a file between the look at it and its turn: the move stops,
// and the next one decides on the file as it is then.
func TestSourceUpdateStopsAtAFileChangedMeanwhile(t *testing.T) {
	for how, change := range map[string]func(t *testing.T, at string){
		"in place": func(t *testing.T, at string) {
			if err := os.WriteFile(at, []byte("live data"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"with its time and size": func(t *testing.T, at string) {
			info, _ := os.Stat(at)
			if os.WriteFile(at, []byte("new"), 0o644) != nil || os.Chtimes(at, info.ModTime(), info.ModTime()) != nil {
				t.Fatal("not written")
			}
		},
		"by another file": func(t *testing.T, at string) {
			if os.WriteFile(at+".new", []byte("one"), 0o644) != nil || os.Rename(at+".new", at) != nil {
				t.Fatal("not written")
			}
		},
	} {
		for _, goes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, goes %v", how, goes), func(t *testing.T) {
				repo, store, src, commit := memSource(t)
				first := commit(map[string]string{"a": "one", "b": "one"})
				if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, first)); err != nil {
					t.Fatal(err)
				}
				writeFileT(t, src, "a", "one")
				writeFileT(t, src, "b", "one")
				at, files := filepath.Join(src, "a"), map[string]string{"a": "two", "b": "two"}
				if goes {
					delete(files, "a")
				}
				second := commit(files)
				var err error
				if goes { // nothing of the repository is read before it is removed
					c := sourceCheckout{ctx: t.Context(), repo: repo}
					c.root, _ = os.OpenRoot(src)
					defer c.root.Close()
					tree, _ := commitTree(repo, first.String())
					c.known = []sourceTree{tree}
					c.target, _ = commitTree(repo, second.String())
					if err := c.plan(); err != nil {
						t.Fatal(err)
					}
					if err := writeCheckoutMark(rootT(src), checkoutMark{Base: first.String(), Tries: []string{second.String()}}); err != nil {
						t.Fatal(err)
					}
					change(t, at)
					err = c.apply()
				} else {
					store.blob = func() error { change(t, at); store.blob = nil; return nil }
					err = checkoutSource(t.Context(), repo, src, second, first.String(), nil, true, nil)
				}
				if want := `The app changed "a" while the repository's files were being put there, so the update was stopped. Try again.`; err == nil || sourceErr("x", err).Error() != want {
					t.Errorf("err = %v", err)
				}
				live, _ := os.ReadFile(at)
				if string(live) == "two" {
					t.Error("the app's change is gone")
				}
				if err := checkoutSource(t.Context(), repo, src, second, first.String(), nil, true, nil); err != nil {
					t.Fatal(err)
				}
				wantIn(t, src, map[string]string{"b": "two"})
				if goes && string(live) != "one" {
					wantIn(t, src, map[string]string{"a": string(live)})
				}
			})
		}
	}
}

// Random commits, moves cut off at any file, and an app that makes, changes
// and removes files in between: none of its own files is lost or changed, a
// refused move changes nothing, and one that went through left the commit.
func TestSourceMovesAtRandom(t *testing.T) {
	names := []string{"a", "a/x", "a/y", "a/y/z", "b", "b/x", "c", "c/d/e", "c/d/f", "g"}
	disk := func(src string) map[string]string {
		out := map[string]string{}
		_ = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			rel, _ := filepath.Rel(src, p)
			switch {
			case err != nil:
				t.Fatal(err)
			case rel == ".git":
				return fs.SkipDir
			case d.IsDir():
				out[rel+"/"] = ""
			default:
				raw, _ := os.ReadFile(p)
				out[rel] = string(raw)
			}
			return nil
		})
		return out
	}
	cut := errors.New("cut off")
	var done, refused, cuts int
	for seed := range uint64(150) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		repo, store, src, commit := memSource(t)
		random := func() map[string]string {
			files := map[string]string{}
			for _, i := range rnd.Perm(len(names)) {
				name := names[i]
				if rnd.IntN(2) == 0 || slices.ContainsFunc(slices.Collect(maps.Keys(files)), func(other string) bool {
					return strings.HasPrefix(other, name+"/") || strings.HasPrefix(name, other+"/")
				}) {
					continue
				}
				files[name] = []string{"one", "two", "six"}[rnd.IntN(3)]
			}
			return files
		}
		lock := ""
		commits := []map[string]string{{}} // those whose files may be there
		if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, commit(nil))); err != nil {
			t.Fatal(err)
		}
		own := map[string]string{} // the files that are, or may be, only the app's
		var log []string
		for step := range 12 {
			for _, name := range slices.Sorted(maps.Keys(own)) { // which the user moves away
				if rnd.IntN(2) == 0 {
					_ = os.Remove(filepath.Join(src, name))
					delete(own, name)
					log = append(log, "user moves "+name)
				}
			}
			for range rnd.IntN(3) {
				name := names[rnd.IntN(len(names))]
				at := filepath.Join(src, name)
				_, mine := own[name]
				if info, err := os.Lstat(at); err == nil && (info.IsDir() || mine) {
					continue
				} else if err == nil && rnd.IntN(2) == 0 {
					_ = os.Remove(at)
					log = append(log, "app removes "+name)
					continue
				}
				content := fmt.Sprintf("live %d", step)
				if os.MkdirAll(filepath.Dir(at), 0o755) != nil || os.WriteFile(at, []byte(content), 0o644) != nil {
					continue
				}
				log = append(log, "app writes "+name)
				// Where one commit has no such file, the app may have made it.
				if slices.ContainsFunc(commits, func(files map[string]string) bool { _, ok := files[name]; return !ok }) {
					own[name] = content
				}
			}
			target := random()
			if rnd.IntN(3) == 0 {
				target = commits[rnd.IntN(len(commits))]
			}
			left := rnd.IntN(6)
			store.blob = func() error {
				if left--; left < 0 {
					return cut
				}
				return nil
			}
			before, hash := disk(src), commit(target)
			err := checkoutSource(t.Context(), repo, src, hash, lock, nil, true, nil)
			after := disk(src)
			log = append(log, fmt.Sprintf("move to %v: %v", target, err))
			fail := func(format string, args ...any) {
				t.Helper()
				t.Fatalf("seed %d: %s\n%s\nbefore %v\nafter  %v", seed, fmt.Sprintf(format, args...), strings.Join(log, "\n"), before, after)
			}
			for name, content := range own {
				if after[name] != content {
					fail("lost %s", name)
				}
			}
			switch {
			case err == nil:
				done++
				for name, content := range target {
					same := !slices.ContainsFunc(commits, func(files map[string]string) bool { _, ok := files[name]; return !ok }) && commits[0][name] == content
					if after[name] != content && (!same || after[name] == "" && !slices.ContainsFunc(slices.Collect(maps.Keys(after)), func(other string) bool {
						return after[other] != "" && (strings.HasPrefix(other, name+"/") || strings.HasPrefix(name, other+"/"))
					})) {
						fail("%s is %q, want %q", name, after[name], content)
					}
				}
				for name, content := range after {
					if _, ok := target[name]; !ok && content != "" {
						if !strings.HasPrefix(content, "live") {
							fail("%s is not in the commit", name)
						}
						own[name] = content // the app's change of a file that is gone upstream
					}
				}
				lock, commits = hash.String(), []map[string]string{target}
				_ = os.Remove(filepath.Join(src, checkoutMarkRel))
			case errors.Is(err, cut):
				cuts++
				if !slices.ContainsFunc(commits, func(files map[string]string) bool { return maps.Equal(files, target) }) {
					commits = append(commits, target)
				}
			default:
				refused++
				if !strings.Contains(err.Error(), "so nothing was changed") || !maps.Equal(before, after) {
					fail("a refusal changed something")
				}
				if !slices.ContainsFunc(slices.Collect(maps.Values(after)), func(content string) bool { return strings.HasPrefix(content, "live") }) {
					fail("refused with nothing of the app's there")
				}
			}
		}
	}
	t.Logf("%d moves done, %d refused, %d cut off", done, refused, cuts)
	if min(done, refused, cuts) < 100 {
		t.Error("the moves are not mixed")
	}
}
