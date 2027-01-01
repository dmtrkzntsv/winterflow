package dockercompose

import (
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
// save and the rollback are refused, and nothing was changed.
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
				if name == "file" {
					if _, err := r.rollbackWithoutDeploy("git-app", first); err == nil || !strings.Contains(err.Error(), "out of the app's folder") {
						t.Errorf("rollback: %v", err)
					}
				}
			})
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
