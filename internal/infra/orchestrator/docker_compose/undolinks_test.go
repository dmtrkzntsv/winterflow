package dockercompose

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// outsideFile is a file the app has no business with.
func outsideFile(t *testing.T) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("outside"), 0o640); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != "outside" {
			t.Errorf("the file outside is %q, %v", raw, err)
		}
		if info, err := os.Stat(path); err == nil && info.Mode() != 0o640 {
			t.Errorf("the file outside is %v", info.Mode())
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Errorf("the folder outside has %v", entries)
		}
	})
	return dir, path
}

// swap puts a link in the place of a file or folder, as a container that has
// the app's folder mounted can at any time.
func swap(t *testing.T, path, to string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(to, path); err != nil {
		t.Fatal(err)
	}
}

// A link swapped in between the save's write and the undo is not followed: the
// undo says so, keeps the file, and puts the others back.
func TestUndoFollowsNoLinkOutOfTheFolder(t *testing.T) {
	for _, c := range []struct{ name, at, file, was string }{
		{"written", "run.sh", "run.sh", "one"},
		{"removed", "old", "old/gone.conf", "one"},
		{"added", "new/deep", "new/deep/file", ""},
		{"agent's", envRel, envRel, "A=1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, dir, _ := liveApp(t)
			writeFileT(t, dir, envRel, "A=1")
			outDir, out := outsideFile(t)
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
			to := out
			if c.at != c.file {
				to = outDir
			}
			swap(t, filepath.Join(dir, c.at), to)
			if err := undo.restore(); err == nil || !strings.Contains(err.Error(), c.file) || strings.Contains(err.Error(), dir) {
				t.Errorf("err = %v", err)
			}
			if now, _ := os.Readlink(filepath.Join(dir, c.at)); now != to {
				t.Errorf("the link the app made leads to %q", now)
			}
			wantIn(t, dir, map[string]string{"compose.yml": plainCompose + "# by hand\n", "turned": "one"})
			if c.was != "" && !inUnsaved(dir, c.was) {
				t.Error("the file is gone")
			}
		})
	}
}

// Nor one that is swapped in while the undo writes.
func TestUndoWritesToTheFileItChecked(t *testing.T) {
	r, dir, _ := liveApp(t)
	_, out := outsideFile(t)
	overwrite := overwriteFile
	t.Cleanup(func() { overwriteFile = overwrite })
	overwriteFile = func(f, from *os.File) error {
		if filepath.Base(f.Name()) == "run.sh" {
			swap(t, filepath.Join(dir, "run.sh"), out)
		}
		return overwrite(f, from)
	}
	noCommits(t, dir)
	_, err := r.saveWithoutDeploy(edited(nil))
	if err == nil || !strings.Contains(err.Error(), "run.sh") || !inUnsaved(dir, "one") {
		t.Errorf("err = %v", err)
	}
}

// A file that is a link out of the app's folder is not written through: the
// save is refused, and nothing was changed.
func TestChangesRefuseALinkOutOfTheFolder(t *testing.T) {
	for _, name := range []string{"file", "folder", "missing"} {
		t.Run(name, func(t *testing.T) {
			r, dir, files := liveApp(t)
			first, _ := gitHead(dir)
			outDir, out := outsideFile(t)
			files["conf/file"] = "two"
			switch name {
			case "file":
				swap(t, filepath.Join(dir, "run.sh"), out)
				files["run.sh"] = "two"
			case "folder":
				swap(t, filepath.Join(dir, "conf"), outDir)
			case "missing":
				swap(t, filepath.Join(dir, "conf"), filepath.Join(outDir, "none"))
			}
			unchangedBy(t, dir, func() {
				if _, err := r.saveWithoutDeploy(plainPayload(files)); err == nil || !strings.Contains(err.Error(), "out of the app's folder") || strings.Contains(err.Error(), outDir) {
					t.Errorf("save: %v", err)
				}
			})
			if name == "file" { // a rollback puts the file in the place of the link
				if _, err := r.rollbackWithoutDeploy("git-app", first, false); err != nil {
					t.Errorf("rollback: %v", err)
				}
				wantIn(t, dir, map[string]string{"run.sh": "one"})
			}
		})
	}
}

// One that stays inside is written through, as always, and a failed save puts
// the file it leads to back.
func TestSaveThroughALinkInTheFolder(t *testing.T) {
	r, dir, files := liveApp(t)
	writeFileT(t, dir, "real/run", "was")
	writeFileT(t, dir, "real/abs", "was")
	writeFileT(t, dir, "real/conf/c", "was")
	swap(t, filepath.Join(dir, "run.sh"), "real/run")
	swap(t, filepath.Join(dir, "abs"), filepath.Join(dir, "real/abs"))
	swap(t, filepath.Join(dir, "conf"), filepath.Join(dir, "real/conf"))
	swap(t, filepath.Join(dir, "late"), "real/late") // leads nowhere yet
	p := plainPayload(map[string]string{"compose.yml": files["compose.yml"], "run.sh": "two", "abs": "two", "conf/c": "two", "conf/d/e": "two", "late": "two"})
	allow := noCommits(t, dir)
	unchangedBy(t, dir, func() {
		if _, err := r.saveWithoutDeploy(p); err == nil {
			t.Fatal("saved")
		}
	})
	allow()
	if _, err := r.saveWithoutDeploy(p); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"real/run": "two", "real/abs": "two", "real/conf/c": "two", "real/conf/d/e": "two", "real/late": "two"})
	if to, _ := os.Readlink(filepath.Join(dir, "run.sh")); to != "real/run" {
		t.Errorf("run.sh leads to %q", to)
	}
}

// A rollback's own writes do not follow a link made after its check either.
func TestRollbackWritesInsideTheFolder(t *testing.T) {
	r, dir, _ := liveApp(t)
	_, out := outsideFile(t)
	undo, err := r.newSaveUndo("git-app", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := undo.keep("run.sh"); err != nil {
		t.Fatal(err)
	}
	swap(t, filepath.Join(dir, "run.sh"), out)
	if f, err := undo.create("run.sh", 0o755); err == nil {
		_ = f.Close()
		t.Error("opened")
	}
	if err := undo.restore(); err != nil {
		t.Error(err)
	}
}

// The lock, the kept files and the clone of a source/ stay in the folder too.
func TestSourceWritesInsideTheFolder(t *testing.T) {
	t.Run("lock", func(t *testing.T) {
		r, _, src, commit := sourceApp(t, map[string]string{"a": "one"})
		dir := filepath.Dir(src)
		_, out := outsideFile(t)
		swap(t, filepath.Join(dir, sourceLockRel+".tmp"), out)
		commit(map[string]string{"a": "two"})
		updateSource(t, r)
		wantIn(t, src, map[string]string{"a": "two"})
	})
	t.Run("source", func(t *testing.T) {
		r, up, src, commit := sourceApp(t, map[string]string{"a": "one"})
		dir := filepath.Dir(src)
		moved := filepath.Join(t.TempDir(), "moved")
		if err := os.Rename(src, moved); err != nil {
			t.Fatal(err)
		}
		swap(t, src, moved)
		commit(map[string]string{"a": "two"})
		if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil || !strings.Contains(err.Error(), "can't use the app's source folder") {
			t.Errorf("err = %v", err)
		}
		wantIn(t, moved, map[string]string{"a": "one"})
		if _, err := os.Lstat(filepath.Join(dir, "source")); err != nil {
			t.Error(err)
		}
	})
	t.Run("undo", func(t *testing.T) {
		r, up, src, commit := sourceApp(t, map[string]string{"a": "one"})
		dir := filepath.Dir(src)
		writeFileT(t, src, "a", "one")
		commit(map[string]string{"a": "two"})
		undo := newSourceUndo(dir)
		if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", "", undo); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(t.TempDir(), "moved")
		if err := os.Rename(src, moved); err != nil {
			t.Fatal(err)
		}
		writeFileT(t, moved, keptRel+"/x", "theirs")
		swap(t, src, moved)
		if err := undo.undo(); err == nil {
			t.Error("undone outside")
		}
		wantIn(t, moved, map[string]string{"a": "two", keptRel + "/x": "theirs"})
	})
}

// A source/.git that leads elsewhere, by a file as git makes for a worktree or
// by a link, is not used: what it leads to is somebody else's repository.
func TestCloneThatLeadsElsewhereIsRefused(t *testing.T) {
	for _, name := range []string{"file", "link"} {
		t.Run(name, func(t *testing.T) {
			r, up, src, commit := sourceApp(t, map[string]string{"a": "one"})
			dir := filepath.Dir(src)
			first, _ := readSourceLock(dir)
			commit(map[string]string{"a": "two"})
			undo := newSourceUndo(dir)
			if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", "", undo); err != nil {
				t.Fatal(err)
			}
			theirs := filepath.Join(t.TempDir(), "theirs")
			if err := os.Rename(filepath.Join(src, ".git"), theirs); err != nil {
				t.Fatal(err)
			}
			if name == "link" {
				swap(t, filepath.Join(src, ".git"), theirs)
			} else {
				writeFileT(t, src, ".git", "gitdir: "+theirs+"\n")
			}
			before := appState(t, theirs)
			commit(map[string]string{"a": "three"})
			for what, do := range map[string]func() error{
				"save": func() error { _, err := r.saveWithoutDeploy(sourcePayload(up, "")); return err },
				"update": func() error {
					_, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", "", nil)
					return err
				},
				"pin": func() error {
					_, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", first.SHA, nil)
					return err
				},
				"undo": undo.undo,
			} {
				if err := do(); err == nil || !strings.Contains(err.Error(), "can't use the app's source folder") {
					t.Errorf("%s: %v", what, err)
				}
			}
			if clone, done := openClone(dir); clone != nil {
				done()
				t.Error("opened")
			}
			after := appState(t, theirs)
			for rel := range after {
				if after[rel] != before[rel] {
					t.Errorf("%s was %q, is %q", rel, before[rel], after[rel])
				}
			}
			if len(after) != len(before) {
				t.Errorf("%d files, were %d", len(after), len(before))
			}
			wantIn(t, src, map[string]string{"a": "two"})
		})
	}
}

// A save's own writes stay in the folder: a link in the place of a temp file,
// or of a file after it was checked, is not followed.
func TestSaveWritesInsideTheFolder(t *testing.T) {
	r, dir, files := liveApp(t)
	_, out := outsideFile(t)
	swap(t, filepath.Join(dir, configRel+".tmp"), out)
	files["run.sh"] = "two"
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"run.sh", envRel, secretsRel, gitignoreRel} {
		swap(t, filepath.Join(dir, rel), out)
		if _, err := r.writeAppStore(dir, plainPayload(files), noUndo(dir)); err == nil || strings.Contains(err.Error(), dir) {
			t.Errorf("%s: %v", rel, err)
		}
		if err := os.Remove(filepath.Join(dir, rel)); err != nil {
			t.Error(err)
		}
	}
}

// The clone's own config, which a container may be able to edit, has no say on
// where the agent fetches from: the token goes to the app's address only.
func TestFetchGoesToTheAddressOfTheApp(t *testing.T) {
	r, up, src, commit := sourceApp(t, map[string]string{"a": "one"})
	dir := filepath.Dir(src)
	var theirs, ours atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		theirs.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer other.Close()
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, token, _ := req.BasicAuth(); token == "the-token" {
			ours.Add(1)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer own.Close()
	writeFileT(t, src, ".git/config", "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = "+other.URL+"/x.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[url \""+other.URL+"/\"]\n\tinsteadOf = "+own.URL+"/\n\tinsteadOf = "+up+"\n")

	commit(map[string]string{"a": "two"})
	if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "the-token", "", nil); err != nil {
		t.Error(err)
	}
	wantIn(t, src, map[string]string{"a": "two"})
	// A commit that is not there is looked for with a second fetch.
	if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "the-token", strings.Repeat("a", 40), nil); err == nil {
		t.Error("found a commit that is not there")
	}
	if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: own.URL + "/x.git", Branch: "master"}, "the-token", "", nil); err == nil {
		t.Error("fetched from a server that has nothing")
	}
	if theirs.Load() != 0 || ours.Load() == 0 {
		t.Errorf("%d requests to the other server, %d with the token to the app's", theirs.Load(), ours.Load())
	}
}

// An absolute link leads to the same place after a rollback, whether it
// changed since or not: go-git keeps it as a path from the app's folder.
func TestRollbackKeepsAbsoluteLinks(t *testing.T) {
	t.Run("absolute data folder", func(t *testing.T) { rollbackKeepsAbsoluteLinks(t, newTestRepo(t)) })
	t.Run("relative data folder", func(t *testing.T) {
		rollbackKeepsAbsoluteLinks(t, relativeTestRepo(t))
	})
}

// relativeTestRepo is newTestRepo with a data folder given as a relative path.
func relativeTestRepo(t *testing.T) *Repository {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("AGENT_DATA_DIR", "data")
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	return newTestRepoIn(t)
}

func rollbackKeepsAbsoluteLinks(t *testing.T, r *Repository) {
	t.Helper()
	dir, err := filepath.Abs(r.appDataDir("git-app"))
	if err != nil {
		t.Fatal(err)
	}
	p := plainPayload(map[string]string{"compose.yml": plainCompose})
	if _, err := r.saveWithoutDeploy(p); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "store/x", "x")
	writeFileT(t, dir, "other/x", "x")
	outDir, _ := outsideFile(t)
	was := map[string]string{"same-in": filepath.Join(dir, "store"), "in": filepath.Join(dir, "store"), "same-out": outDir, "out": outDir}
	now := map[string]string{"same-in": was["same-in"], "in": filepath.Join(dir, "other"), "same-out": outDir, "out": filepath.Dir(outDir)}
	var heads []string
	for _, links := range []map[string]string{was, now} {
		for name, to := range links {
			swap(t, filepath.Join(dir, name), to)
		}
		head, err := r.saveWithoutDeploy(p)
		if err != nil {
			t.Fatal(err)
		}
		heads = append(heads, head)
	}
	before, _ := os.Lstat(filepath.Join(dir, "same-in"))
	for i, want := range []map[string]string{was, now} {
		if _, err := r.rollbackWithoutDeploy("git-app", heads[i], false); err != nil {
			t.Fatal(err)
		}
		for name, to := range want {
			if got, _ := os.Readlink(filepath.Join(dir, name)); got != to {
				t.Errorf("%d: %s leads to %q, want %q", i, name, got, to)
			}
		}
	}
	if after, _ := os.Lstat(filepath.Join(dir, "same-in")); !os.SameFile(before, after) {
		t.Error("a link that did not change was made anew")
	}
}

// A file of the revision that is a link now takes the place of the link, not
// of what that leads to; a rollback that fails brings the link back.
func TestRollbackReplacesALinkByTheFile(t *testing.T) {
	r, dir, files := liveApp(t)
	writeFileT(t, dir, "shared.conf", "shared")
	files["app.conf"], files["same.conf"] = "app's", "shared"
	first, err := r.saveWithoutDeploy(plainPayload(files))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app.conf", "same.conf"} {
		swap(t, filepath.Join(dir, name), "shared.conf")
	}
	if _, err := r.gitCommitAll(dir, "links"); err != nil {
		t.Fatal(err)
	}
	allow := noCommits(t, dir)
	unchangedBy(t, dir, func() {
		if _, err := r.rollbackWithoutDeploy("git-app", first, false); err == nil || strings.Contains(err.Error(), "Not everything") {
			t.Errorf("err = %v", err)
		}
	})
	allow()
	if _, err := r.rollbackWithoutDeploy("git-app", first, false); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"shared.conf": "shared", "app.conf": "app's", "same.conf": "shared"})
	for _, name := range []string{"app.conf", "same.conf"} {
		if to, err := os.Readlink(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s leads to %q still", name, to)
		}
	}
}

// Two names of one file come back with what it had before the first was
// written.
func TestUndoOfTwoNamesOfOneFile(t *testing.T) {
	for _, name := range []string{"link", "hard link", "missing"} {
		for i := range 4 {
			full, kept := i%2 == 1, []string{"a", "b"}
			if i > 1 {
				kept = []string{"b", "a"}
			}
			t.Run(name, func(t *testing.T) {
				r, dir, _ := liveApp(t)
				a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
				if name != "missing" {
					writeFileT(t, dir, "a", "old")
				}
				if name == "hard link" {
					if err := os.Link(a, b); err != nil {
						t.Fatal(err)
					}
				} else {
					swap(t, b, "a")
				}
				if full {
					overwrite := overwriteFile
					t.Cleanup(func() { overwriteFile = overwrite })
					overwriteFile = func(*os.File, *os.File) error { return os.ErrPermission }
				}
				undo, err := r.newSaveUndo("git-app", false)
				if err != nil {
					t.Fatal(err)
				}
				if err := undo.keep(kept...); err != nil {
					t.Fatal(err)
				}
				if name != "missing" {
					writeFileT(t, dir, "a", "newest") // after the copies
				}
				for _, rel := range []string{"b", "a"} {
					if err := undo.write(rel, 0o644, strings.NewReader("save's "+rel)); err != nil {
						t.Fatal(err)
					}
				}
				if err := undo.restore(); err != nil {
					t.Fatal(err)
				}
				want := map[string]string{"a": "newest", "b": "newest"}
				if name == "missing" { // b leads there still
					want = map[string]string{"a": ""}
				}
				wantIn(t, dir, want)
			})
		}
	}
}

// What the app did to a file that the save had made stays, and is reported.
func TestUndoLeavesWhatTheAppMadeOfANewFile(t *testing.T) {
	for _, name := range []string{"written", "replaced", "untouched"} {
		t.Run(name, func(t *testing.T) {
			r, dir, _ := liveApp(t)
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
			at := "new/deep/file"
			want := "by the app"
			switch name {
			case "written":
				writeFileT(t, dir, at, want)
			case "replaced":
				writeFileT(t, dir, at+".new", "two") // alike, but not the same file
				if err := os.Rename(filepath.Join(dir, at+".new"), filepath.Join(dir, at)); err != nil {
					t.Fatal(err)
				}
				want = "two"
			default:
				want = ""
			}
			err = undo.restore()
			if (err != nil) != (want != "") || err != nil && !strings.Contains(err.Error(), at) {
				t.Errorf("err = %v", err)
			}
			wantIn(t, dir, map[string]string{at: want, "run.sh": "one", "turned": "one"})
		})
	}
}

// A refused source/ was not touched, so nothing is left to put back.
func TestRefusedSourceHasNothingToPutBack(t *testing.T) {
	r, dir, _ := liveApp(t)
	outDir, _ := outsideFile(t)
	swap(t, filepath.Join(dir, "source"), outDir)
	up := upstreamOf(t, map[string]string{"compose.yml": plainCompose})
	unchangedBy(t, dir, func() {
		if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil || strings.Contains(err.Error(), "Not everything") {
			t.Errorf("err = %v", err)
		}
	})
}

// A save writes through an absolute link inside the folder also when the data
// folder is given as a relative path.
func TestSaveThroughAnAbsoluteLinkInARelativeDataFolder(t *testing.T) {
	r := relativeTestRepo(t)
	files := map[string]string{"compose.yml": plainCompose, "run.sh": "one"}
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	dir, _ := filepath.Abs(r.appDataDir("git-app"))
	writeFileT(t, dir, "real/run", "one")
	swap(t, filepath.Join(dir, "run.sh"), filepath.Join(dir, "real/run"))
	files["run.sh"] = "two"
	if _, err := r.saveWithoutDeploy(plainPayload(files)); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"real/run": "two"})
}

// A name that the app makes one of another file of the save, before or after
// that one is written, comes back as the app left it.
func TestUndoOfANameThatMoved(t *testing.T) {
	for _, hard := range []bool{false, true} {
		for _, after := range []bool{false, true} {
			r, dir, _ := liveApp(t)
			a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
			writeFileT(t, dir, "a", "a's")
			writeFileT(t, dir, "real", "b's")
			swap(t, b, "real")
			undo, err := r.newSaveUndo("git-app", false)
			if err != nil {
				t.Fatal(err)
			}
			if err := undo.keep("a", "b"); err != nil {
				t.Fatal(err)
			}
			write := func(rel string) {
				if err := undo.write(rel, 0o644, strings.NewReader("save's "+rel)); err != nil {
					t.Fatal(err)
				}
			}
			move := func() {
				swap(t, b, "a")
				if hard {
					if err := errors.Join(os.Remove(b), os.Link(a, b)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !after {
				move()
			}
			write("a")
			if after {
				move()
			}
			write("b")
			if err := undo.restore(); err != nil {
				t.Errorf("hard %v, after %v: %v", hard, after, err)
			}
			wantIn(t, dir, map[string]string{"a": "a's", "b": "a's", "real": "b's", undoDirRel: ""})
		}
	}
}

// What the app puts in the place of a file that the save removed is the app's,
// also when the save writes it by another name.
func TestUndoOfANameOfARemovedFile(t *testing.T) {
	r, dir, _ := liveApp(t)
	writeFileT(t, dir, "a", "a's")
	swap(t, filepath.Join(dir, "b"), "a")
	undo, err := r.newSaveUndo("git-app", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(undo.keep("b"), undo.remove("a")); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "a", "new")
	if err := undo.writing("b"); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{undo.find("b").copy: "new"})
}
