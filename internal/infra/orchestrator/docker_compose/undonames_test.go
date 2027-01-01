package dockercompose

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
)

// listing is an app whose files are named like the ones the agent writes.
func listing(names []string, encrypted bool) command.AppPayload {
	p := plainPayload(map[string]string{"compose.yml": plainCompose})
	list := []any{map[string]any{"filename": "compose.yml"}}
	for _, name := range names {
		list = append(list, map[string]any{"filename": name, "is_encrypted": encrypted})
		p.Files = append(p.Files, command.ContentItem{Name: name, Encrypted: encrypted, Content: []byte("listed")})
	}
	p.Config, _ = json.Marshal(map[string]any{"name": "git app", "files": list, "variables": []any{}})
	return p
}

// An app may list .env or .gitignore as a file of its own, which a save takes
// away and writes again. One that fails at any step has the live file back.
func TestFailedSaveOfAFileNamedLikeTheAgents(t *testing.T) {
	names := []string{"./.env", ".gitignore"}
	for name, c := range map[string]struct{ before, save command.AppPayload }{
		"no longer listed": {listing(names, false), listing(nil, false)},
		"turned secret":    {listing(names, false), listing(names, true)},
		"secret":           {listing(nil, false), listing(names, true)},
		"listed twice":     {listing([]string{".env", "./.env", ".gitignore"}, false), listing(names, true)},
	} {
		for _, fails := range []string{"store", "commit"} {
			t.Run(name+" "+fails, func(t *testing.T) {
				r := newTestRepo(t)
				dir := r.appDataDir("git-app")
				if _, err := r.saveWithoutDeploy(c.before); err != nil {
					t.Fatal(err)
				}
				for _, name := range names {
					writeFileT(t, dir, name, "live")
					if err := os.Chmod(filepath.Join(dir, name), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				allow := func() {}
				if fails == "commit" {
					allow = noCommits(t, dir)
				} else {
					writeFileT(t, dir, "zz/own", "own")
					c.save.Files = append(c.save.Files, command.ContentItem{Name: "zz", Content: []byte("two")})
				}
				unchangedBy(t, dir, func() {
					_, err := r.saveWithoutDeploy(c.save)
					if err == nil {
						t.Fatal("saved")
					}
					if strings.Contains(err.Error(), "could be put back") {
						t.Error(err)
					}
				})
				allow()
			})
		}
	}
}

// Whatever a save does to one file, and in whatever spelling, there is one
// copy of it, which has the app's last content.
func TestUndoHasOneCopyOfAFile(t *testing.T) {
	write := func(u *saveUndo, rel string) error { return u.write(rel, 0o644, strings.NewReader("save's")) }
	for name, c := range map[string]struct {
		do   func(t *testing.T, u *saveUndo, dir string) error
		want map[string]string
	}{
		"kept and removed": {func(t *testing.T, u *saveUndo, dir string) error {
			return errors.Join(u.keep("f"), u.remove("f"))
		}, map[string]string{"f": "first"}},
		"kept, removed and written": {func(t *testing.T, u *saveUndo, dir string) error {
			return errors.Join(u.keep("f"), u.remove("f"), write(u, "f"))
		}, map[string]string{"f": "first"}},
		"removed twice": {func(t *testing.T, u *saveUndo, dir string) error {
			err := errors.Join(u.keep("f"), u.remove("f"))
			writeFileT(t, dir, "f", "last")
			return errors.Join(err, u.remove("f"))
		}, map[string]string{"f": "last"}},
		"written and removed": {func(t *testing.T, u *saveUndo, dir string) error {
			return errors.Join(u.keep("f"), write(u, "f"), u.remove("f"))
		}, map[string]string{"f": "first"}},
		"written, removed and written": {func(t *testing.T, u *saveUndo, dir string) error {
			return errors.Join(u.keep("f"), write(u, "f"), u.remove("f"), write(u, "f"))
		}, map[string]string{"f": "first"}},
		"new, written and removed": {func(t *testing.T, u *saveUndo, dir string) error {
			return errors.Join(u.keep("n"), write(u, "n"), u.remove("n"))
		}, map[string]string{"n": ""}},
		"made again before it is written": {func(t *testing.T, u *saveUndo, dir string) error {
			err := errors.Join(u.keep("f"), u.remove("f"))
			writeFileT(t, dir, "f", "last")
			return errors.Join(err, write(u, "f"))
		}, map[string]string{"f": "last"}},
		"a link": {func(t *testing.T, u *saveUndo, dir string) error {
			swap(t, filepath.Join(dir, "l"), "f")
			return errors.Join(u.keep("l"), u.remove("l"), write(u, "l"))
		}, map[string]string{"l": "first", "f": "first"}},
		"a link that was written through": {func(t *testing.T, u *saveUndo, dir string) error {
			swap(t, filepath.Join(dir, "l"), "f")
			if err := errors.Join(u.keep("l"), write(u, "l")); err != nil {
				return err
			}
			if err := u.remove("l"); !errors.Is(err, errTaken) {
				t.Errorf("removed: %v", err)
			}
			return nil
		}, map[string]string{"l": "first", "f": "first"}},
		"kept, and the app took it away before a link": {func(t *testing.T, u *saveUndo, dir string) error {
			err := u.keep("f", "n")
			if rerr := os.Remove(filepath.Join(dir, "f")); rerr != nil {
				t.Fatal(rerr)
			}
			return errors.Join(err, u.symlink("run.sh", "f"), u.symlink("run.sh", "n"))
		}, map[string]string{"f": "", "n": ""}},
		"removed, and a link": {func(t *testing.T, u *saveUndo, dir string) error {
			return errors.Join(u.keep("f"), u.remove("f"), u.symlink("run.sh", "f"))
		}, map[string]string{"f": "first"}},
		"another case": {func(t *testing.T, u *saveUndo, dir string) error {
			writeFileT(t, dir, "F", "other")
			return errors.Join(u.keep("f"), u.remove("F"), u.remove("f"))
		}, map[string]string{"f": "first", "F": "other"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir, _ := liveApp(t)
			writeFileT(t, dir, "f", "first")
			u, err := r.newSaveUndo("git-app", false)
			if err != nil {
				t.Fatal(err)
			}
			defer u.close()
			if err := c.do(t, u, dir); err != nil {
				t.Fatal(err)
			}
			rels, copies := map[string]bool{}, map[string]bool{}
			for _, k := range u.files {
				copy := strings.ToLower(k.copy) // as some filesystems have it
				if rels[k.rel] || copy != "" && copies[copy] {
					t.Errorf("%s (%s) is there twice", k.rel, k.copy)
				}
				rels[k.rel], copies[copy] = true, true
			}
			if err := u.restore(); err != nil {
				t.Error(err)
			}
			c.want[undoDirRel] = ""
			wantIn(t, dir, c.want)
		})
	}
}

// A folder that a save emptied and took away, as a file is to have its name,
// is back with its mode, and the files in it too.
func TestUndoOfAFolderInTheWayOfAFile(t *testing.T) {
	r, dir, _ := liveApp(t)
	writeFileT(t, dir, "d/e/f", "own")
	for _, rel := range []string{"d", "d/e"} {
		if err := os.Chmod(filepath.Join(dir, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	unchangedBy(t, dir, func() {
		u, err := r.newSaveUndo("git-app", false)
		if err != nil {
			t.Fatal(err)
		}
		defer u.close()
		if err := errors.Join(u.remove("d/e/f"), u.remove("d/e"), u.remove("d"), u.write("d", 0o644, strings.NewReader("save's"))); err != nil {
			t.Fatal(err)
		}
		if err := u.restore(); err != nil {
			t.Error(err)
		}
	})
}
