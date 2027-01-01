package dockercompose

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
)

// replaceBy puts a file in the place of another in one step, as apps do that
// save their state.
func replaceBy(t *testing.T, dir, rel, content string) {
	t.Helper()
	writeFileT(t, dir, rel+".new", content)
	if err := os.Rename(filepath.Join(dir, rel+".new"), filepath.Join(dir, rel)); err != nil {
		t.Fatal(err)
	}
}

// writtenSave is a save of edited(nil) up to where it would be committed.
func writtenSave(t *testing.T, r *Repository, dir string) *saveUndo {
	t.Helper()
	undo, err := r.newSaveUndo("git-app", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(undo.close)
	p := edited(nil)
	if err := undo.keep(savedPaths(p)...); err != nil {
		t.Fatal(err)
	}
	if _, err := r.writeAppStore(dir, p, undo); err != nil {
		t.Fatal(err)
	}
	return undo
}

// What the app made of a file that the save had written stays. The one from
// before is kept and named, and the other files are put back.
func TestUndoLeavesWhatTheAppMadeOfAChangedFile(t *testing.T) {
	run := func(dir string) string { return filepath.Join(dir, "run.sh") }
	full := func(t *testing.T, before func()) {
		overwrite := overwriteFile
		t.Cleanup(func() { overwriteFile = overwrite })
		overwriteFile = func(f, _ *os.File) error {
			if filepath.Base(f.Name()) == "run.sh" {
				before()
			}
			_ = f.Truncate(0)
			return errors.New("no space left on device")
		}
	}
	for _, c := range []struct {
		name  string
		app   func(t *testing.T, dir string)
		want  string
		mode  os.FileMode
		taken bool
	}{
		{"replaced", func(t *testing.T, dir string) { replaceBy(t, dir, "run.sh", "app's") }, "app's", 0o644, true},
		{"replaced alike", func(t *testing.T, dir string) { replaceBy(t, dir, "run.sh", "two") }, "two", 0o644, true},
		{"written", func(t *testing.T, dir string) { writeFileT(t, dir, "run.sh", "app's") }, "app's", 0o755, true},
		{"written to the same size", func(t *testing.T, dir string) { writeFileT(t, dir, "run.sh", "app") }, "app", 0o755, true},
		{"put back", func(t *testing.T, dir string) { writeFileT(t, dir, "run.sh", "one") }, "one", 0o755, false},
		{"replaced by what it was", func(t *testing.T, dir string) { replaceBy(t, dir, "run.sh", "one") }, "one", 0o644, false},
		{"another mode", func(t *testing.T, dir string) { _ = os.Chmod(run(dir), 0o700) }, "one", 0o700, false},
		{"another mode on a full disk", func(t *testing.T, dir string) { _ = os.Chmod(run(dir), 0o700); full(t, func() {}) }, "one", 0o700, false},
		{"removed", func(t *testing.T, dir string) { _ = os.Remove(run(dir)) }, "one", 0o755, false},
		{"replaced during the undo", func(t *testing.T, dir string) { full(t, func() { replaceBy(t, dir, "run.sh", "app's") }) }, "app's", 0o644, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, dir, _ := liveApp(t)
			undo := writtenSave(t, r, dir)
			c.app(t, dir)
			err := undo.restore()
			if c.taken != errors.Is(err, errTaken) || c.taken != (err != nil) || c.taken && !strings.Contains(err.Error(), "run.sh") {
				t.Errorf("err = %v", err)
			}
			wantIn(t, dir, map[string]string{"run.sh": c.want, "compose.yml": plainCompose + "# by hand\n", "turned": "one", "new": ""})
			if info, err := os.Stat(run(dir)); err != nil || info.Mode().Perm() != c.mode {
				t.Errorf("mode %v, %v, want %v", info.Mode(), err, c.mode)
			}
			if inUnsaved(dir, "one") != c.taken {
				t.Errorf("the file from before is kept: %v", !c.taken)
			}
		})
	}
}

// A write that fails midway (a full disk) is the save's, not the app's.
func TestUndoOfAHalfWrittenFile(t *testing.T) {
	r, dir, _ := liveApp(t)
	undo, err := r.newSaveUndo("git-app", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := undo.keep("run.sh", "late"); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"run.sh", "late"} {
		if err := undo.write(rel, 0o644, &failingReader{"tw"}); err == nil {
			t.Fatal("written")
		}
		wantIn(t, dir, map[string]string{rel: "tw"})
	}
	if err := undo.restore(); err != nil {
		t.Fatal(err)
	}
	wantIn(t, dir, map[string]string{"run.sh": "one", "late": "", undoDirRel: ""})
}

type failingReader struct{ rest string }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.rest == "" {
		return 0, errors.New("no space left on device")
	}
	n := copy(p, f.rest)
	f.rest = f.rest[n:]
	return n, nil
}

// A file that the save was about to write and could not open is the app's,
// whatever it does with it then.
func TestUndoOfAFileThatWasNotWritten(t *testing.T) {
	r, dir, _ := liveApp(t)
	undo, err := r.newSaveUndo("git-app", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := undo.keep("run.sh"); err != nil {
		t.Fatal(err)
	}
	chmodT(t, filepath.Join(dir, "run.sh"), 0o400)
	if err := undo.write("run.sh", 0o644, strings.NewReader("two")); err == nil {
		t.Fatal("written")
	}
	_ = os.Chmod(filepath.Join(dir, "run.sh"), 0o600)
	writeFileT(t, dir, "run.sh", "app's")
	if err := undo.restore(); err != nil {
		t.Error(err)
	}
	wantIn(t, dir, map[string]string{"run.sh": "app's", undoDirRel: ""})
}

// The app saves its state while a rollback syncs the repository, and then the
// sync fails.
func TestRefusedRollbackLeavesTheStateOfTheApp(t *testing.T) {
	r, up, src, _ := sourceApp(t, map[string]string{"a": "one"})
	dir := filepath.Dir(src)
	writeFileT(t, dir, "data/state.json", "first")
	first, err := r.gitCommitAll(dir, "as a save")
	if err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "data/state.json", "second")
	if _, err := r.gitCommitAll(dir, "as a save"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(src, ".git/HEAD")); err != nil { // it has to be cloned
		t.Fatal(err)
	}
	atFetch(t, func() {
		wantIn(t, dir, map[string]string{"data/state.json": "first"})
		replaceBy(t, dir, "data/state.json", "the app's newest")
		_ = os.Rename(up, up+"-gone")
	})
	_, err = r.rollbackWithoutDeploy("git-app", first, false)
	if err == nil || !strings.Contains(err.Error(), "data/state.json") || !strings.Contains(err.Error(), "unsaved-") {
		t.Errorf("err = %v", err)
	}
	wantIn(t, dir, map[string]string{"data/state.json": "the app's newest"})
	if !inUnsaved(dir, "second") {
		t.Error("what it was before the rollback is gone")
	}
}

// Files that a sync cut off by a crash had replaced are not for another save
// or rollback to delete, one that does not touch source/.
func TestOlderKeptFilesStay(t *testing.T) {
	for _, what := range []string{"save", "refused save", "rollback", "refused rollback"} {
		t.Run(what, func(t *testing.T) {
			r, up, src, _ := sourceApp(t, map[string]string{"a": "one"})
			dir := filepath.Dir(src)
			plain := plainPayload(map[string]string{"compose.yml": plainCompose})
			first, err := r.saveWithoutDeploy(plain)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
				t.Fatal(err)
			}
			lock, _ := readSourceLock(dir)
			if err := writeCheckoutMark(rootT(src), checkoutMark{Base: lock.SHA}); err != nil {
				t.Fatal(err)
			}
			writeFileT(t, src, keptRel+"/1/a", "the app's only copy")
			refused := strings.HasPrefix(what, "refused")
			allow := func() {}
			if refused {
				allow = noCommits(t, dir)
			}
			if strings.HasSuffix(what, "save") {
				_, err = r.saveWithoutDeploy(plain)
			} else {
				_, err = r.rollbackWithoutDeploy("git-app", first, false)
			}
			allow()
			if (err != nil) != refused {
				t.Fatal(err)
			}
			wantIn(t, src, map[string]string{keptRel + "/1/a": "the app's only copy"})
			if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
				t.Fatal(err)
			}
			wantIn(t, src, map[string]string{keptRel: ""})
			if !inUnsaved(dir, "the app's only copy") {
				t.Error("it is gone")
			}
		})
	}
}

// The app goes on between the steps of a save, a rollback or a sync and the
// undo of it, and during that. Its last content of each file is at its place,
// or kept with the error naming the file; a file that it let alone is as
// before.
func TestUndoKeepsTheAppsLastContentAtRandom(t *testing.T) {
	names := []string{"a", "b/x", "b/y", "link", "hard", "source/s", "source/t", "source/u", ".env"}
	overwrite := overwriteFile
	t.Cleanup(func() { overwriteFile = overwrite })
	count := map[string]int{}
	for seed := range uint64(300) {
		rnd := rand.New(rand.NewPCG(seed, 9))
		overwriteFile = overwrite
		var log []string
		r, up, src, commit := sourceApp(t, map[string]string{"s": "one", "t": "one", "u": "one"})
		dir := filepath.Dir(src)
		at := func(name string) string { return filepath.Join(dir, name) }
		kind := []string{"save", "rollback", "sync"}[rnd.IntN(3)]
		p := plainPayload(map[string]string{"compose.yml": plainCompose, "a": "save a", "b/x": "save x", "link": "save link", "hard": "save hard"})
		if rnd.IntN(2) == 0 { // .env is a file of the app's, too
			p.Files = append(p.Files, command.ContentItem{Name: ".env", Encrypted: true, Content: []byte("sealed")})
		}
		for _, name := range []string{"a", "b/x", "b/y"} {
			if rnd.IntN(5) > 0 {
				writeFileT(t, dir, name, "first "+name)
			}
		}
		// Others are another name of a.
		if rnd.IntN(2) == 0 {
			_ = os.Symlink("a", at("link"))
		}
		if rnd.IntN(2) == 0 {
			_ = os.Link(at("a"), at("hard"))
		}
		first, err := r.gitCommitAll(dir, "first")
		if err != nil {
			t.Fatal(err)
		}

		last := map[string]string{} // the app's, where it must be found again
		during := false
		edited := map[string]bool{}
		n := 0
		// has notes what name holds now. It is a's if name is a link to that, which
		// the change itself may have made.
		has := func(name, content string) {
			last[name], edited[name] = content, during
			if _, err := os.Readlink(at("link")); name == "a" && err == nil {
				delete(last, "link")
			}
		}
		edit := func(name string) {
			n++
			content := fmt.Sprintf("live %d", n)
			was, _ := os.Stat(at(name))
			how := "replace"
			if rnd.IntN(2) == 0 {
				how = "write"
			}
			log = append(log, fmt.Sprintf("%s %s: %s", how, name, content))
			if how == "write" {
				for _, other := range names { // the same file has it too
					if info, err := os.Stat(at(other)); err == nil && was != nil && os.SameFile(info, was) {
						has(other, content)
					}
				}
				writeFileT(t, dir, name, content)
				if _, err := os.Readlink(at(name)); err == nil {
					name = "a"
				}
			} else {
				replaceBy(t, dir, name, content)
			}
			has(name, content)
			if _, err := os.Readlink(at("link")); err == nil && during {
				delete(last, "link")
			}
		}
		for range rnd.IntN(5) {
			edit(names[rnd.IntN(len(names))])
		}
		clear(last)
		for _, name := range names {
			if raw, err := os.ReadFile(at(name)); err == nil {
				last[name] = string(raw)
			}
		}
		clear(edited)
		during = true

		log = append(log, kind)
		var restore func() error
		if kind == "sync" {
			commit(map[string]string{"s": "two", "t": "two", "u": ""})
			undo := newSourceUndo(dir)
			if _, err := r.ensureSource(t.Context(), dir, sourceSpec{RepoURL: up, Branch: "master"}, "", "", undo); err != nil {
				t.Fatal(err)
			}
			restore = undo.undo
		} else {
			undo, err := r.newSaveUndo("git-app", false)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "save" {
				if err := undo.keep(savedPaths(p)...); err != nil {
					t.Fatal(err)
				}
				if rnd.IntN(2) == 0 {
					edit(names[rnd.IntN(5)])
				}
				_, err = r.writeAppStore(dir, p, undo)
			} else {
				err = gitRestore(dir, first, undo)
			}
			if err != nil {
				t.Fatalf("seed %d: %v\n%s", seed, err, strings.Join(log, "\n"))
			}
			restore = func() error { defer undo.close(); return undo.restore() }
		}
		for range rnd.IntN(4) {
			edit(names[rnd.IntN(len(names))])
		}
		if rnd.IntN(3) == 0 {
			name := names[rnd.IntN(3)]
			if _, err := os.Lstat(at(name)); err == nil {
				log = append(log, "chmod "+name)
				_ = os.Chmod(at(name), 0o700)
			}
		}
		full, late := rnd.IntN(3) == 0, rnd.IntN(3) == 0
		overwriteFile = func(f, from *os.File) error {
			if late {
				late = false
				name, _ := filepath.Rel(dir, f.Name())
				if slices.Contains(names, name) { // while the undo writes it
					n++
					content := fmt.Sprintf("live %d", n)
					log = append(log, "during the undo: "+name+": "+content)
					replaceBy(t, dir, name, content)
					has(name, content)
				}
			}
			if full {
				_ = f.Truncate(0)
				return errors.New("no space left on device")
			}
			return overwrite(f, from)
		}
		err = restore()
		log = append(log, fmt.Sprintf("full %v, undo: %v", full, err))
		for name, want := range last {
			raw, _ := os.ReadFile(at(name))
			switch {
			case string(raw) == want:
				count["at its place"]++
			case edited[name] && inUnsaved(dir, want) && err != nil && strings.Contains(err.Error(), name):
				count["kept"]++
			default:
				t.Fatalf("seed %d: %s has %q, want %q\n%s", seed, name, raw, want, strings.Join(log, "\n"))
			}
		}
		if err != nil {
			count["told"]++
		}
	}
	t.Logf("%v", count)
	if count["told"] == 0 {
		t.Error("the undo was never in the way of the app")
	}
}

// The app replaces a file after the save wrote it, and the save then writes it
// again by another name: the app's is the one to put back, in whatever order
// the files were kept.
func TestUndoOfAFileTheAppReplacedBetweenTwoNames(t *testing.T) {
	for _, kept := range [][]string{{"a", "b"}, {"b", "a"}} {
		r, dir, _ := liveApp(t)
		writeFileT(t, dir, "a", "a's")
		writeFileT(t, dir, "real", "b's")
		swap(t, filepath.Join(dir, "b"), "real")
		undo, err := r.newSaveUndo("git-app", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(undo.keep(kept...), undo.write("a", 0o644, strings.NewReader("save's a"))); err != nil {
			t.Fatal(err)
		}
		replaceBy(t, dir, "a", "the app's")
		swap(t, filepath.Join(dir, "b"), "a")
		if err := undo.write("b", 0o644, strings.NewReader("save's b")); err != nil {
			t.Fatal(err)
		}
		if err := undo.restore(); err != nil {
			t.Errorf("%v: %v", kept, err)
		}
		wantIn(t, dir, map[string]string{"a": "the app's", "b": "the app's", "real": "b's", undoDirRel: ""})
	}
}

// The app writes into a file that the save wrote, before the save writes it
// again by another name: that is the content to put back.
func TestUndoOfAFileTheAppWroteBetweenTwoNames(t *testing.T) {
	for name, link := range map[string]func(from, to string) error{"link": os.Symlink, "hard link": os.Link} {
		for _, there := range []bool{true, false} {
			t.Run(fmt.Sprint(name, " there ", there), func(t *testing.T) {
				r, dir, _ := liveApp(t)
				at := func(name string) string { return filepath.Join(dir, name) }
				if there {
					writeFileT(t, dir, "a", "first")
					if err := link(at("a"), at("b")); err != nil {
						t.Fatal(err)
					}
				}
				undo, err := r.newSaveUndo("git-app", false)
				if err != nil {
					t.Fatal(err)
				}
				defer undo.close()
				if err := errors.Join(undo.keep("a", "b"), undo.write("a", 0o644, strings.NewReader("save's a"))); err != nil {
					t.Fatal(err)
				}
				writeFileT(t, dir, "a", "the app's text")
				if !there {
					if err := link(at("a"), at("b")); err != nil {
						t.Fatal(err)
					}
				}
				if err := undo.write("b", 0o644, strings.NewReader("save's b")); err != nil {
					t.Fatal(err)
				}
				if err := undo.restore(); err != nil {
					t.Error(err)
				}
				want := map[string]string{"b": "the app's text", undoDirRel: ""}
				if there || name == "link" {
					want["a"] = "the app's text"
				} // else the save made a, and the app has its text at b
				wantIn(t, dir, want)
			})
		}
	}
}

// A rollback keeps no copy of a link. When the app puts a file in its place
// before the rollback writes it, that file is kept then.
func TestUndoOfALinkTheAppReplaced(t *testing.T) {
	r, dir, _ := liveApp(t)
	swap(t, filepath.Join(dir, "l"), "run.sh")
	undo, err := r.newSaveUndo("git-app", false)
	if err != nil {
		t.Fatal(err)
	}
	defer undo.close()
	replaceBy(t, dir, "l", "the app's") // gitRestore saw the link
	if err := undo.write("l", 0o644, strings.NewReader("the commit's")); err != nil {
		t.Fatal(err)
	}
	if err := undo.restore(); err != nil {
		t.Error(err)
	}
	wantIn(t, dir, map[string]string{"l": "the app's", "run.sh": "one", undoDirRel: ""})
}
