package dockercompose

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"winterflow/internal/domain/command"
)

// lockObjects makes the app's next commit fail, until the test ends or
// unlock.
func lockObjects(t *testing.T, dir string) (unlock func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	chmod := func(mode os.FileMode) {
		_ = filepath.WalkDir(filepath.Join(dir, ".git", "objects"), func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				return os.Chmod(path, mode)
			}
			return err
		})
	}
	chmod(0o500)
	t.Cleanup(func() { chmod(0o700) })
	return func() { chmod(0o700) }
}

func wantFile(t *testing.T, dir, rel, want string) {
	t.Helper()
	if got, err := os.ReadFile(filepath.Join(dir, rel)); err != nil || string(got) != want {
		t.Errorf("%s = %q (%v), want %q", rel, got, err, want)
	}
}

func invalidBlock(p command.AppPayload) command.AppPayload {
	p.Files[0].Content = []byte("services: {}\nx-winterflow: {nonsense: 1}\n")
	return p
}

// An app may write to its own folder, and a commit takes that in: a save that
// fails must not bring the committed copy back over what the app wrote since.
func TestFailedSaveLeavesWhatItDidNotWrite(t *testing.T) {
	for name, fail := range map[string]func(t *testing.T, r *Repository, dir string) error{
		"refused": func(t *testing.T, r *Repository, dir string) error {
			p := invalidBlock(filePayload("b"))
			p.Files = append(p.Files, command.ContentItem{Name: "new.txt", Content: []byte("x")},
				command.ContentItem{Name: "mine.txt", Content: []byte("x")})
			return checkedSave(r, command.SaveAppRequest{App: p})
		},
		"commit failed": func(t *testing.T, r *Repository, dir string) error {
			defer lockObjects(t, dir)()
			p := filePayload("b")
			p.Files = append(p.Files, command.ContentItem{Name: "new.txt", Content: []byte("x")},
				command.ContentItem{Name: "mine.txt", Content: []byte("x")},
				command.ContentItem{Name: "key.pem", Content: []byte("ct"), Encrypted: true})
			return checkedSave(r, command.SaveAppRequest{App: p})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := baseRepo(t)
			saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
			dir := r.appDataDir("app-1")
			writeFileT(t, dir, "data/app.db", "old")
			writeFileT(t, dir, "data/gone.db", "old")
			saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
			if !tracked(t, dir, "data/app.db") {
				t.Fatal("the app's data was not committed")
			}
			writeFileT(t, dir, "data/app.db", "live")
			if err := os.Remove(filepath.Join(dir, "data/gone.db")); err != nil {
				t.Fatal(err)
			}
			writeFileT(t, dir, "key.pem", "secret")
			writeFileT(t, dir, "mine.txt", "by hand") // no save knew it
			if err := os.Chmod(filepath.Join(dir, "a.txt"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := baseOf(t, r, "app-1")
			before, _ := os.Stat(filepath.Join(dir, "a.txt"))

			if err := fail(t, r, dir); err == nil {
				t.Fatal("the save went through")
			}
			for rel, want := range map[string]string{"a.txt": "a", "data/app.db": "live", "key.pem": "secret", "mine.txt": "by hand"} {
				wantFile(t, dir, rel, want)
			}
			for _, rel := range []string{"new.txt", "data/gone.db", undoDirRel} {
				if _, err := os.Lstat(filepath.Join(dir, rel)); err == nil {
					t.Errorf("%s is there", rel)
				}
			}
			if baseOf(t, r, "app-1") != old {
				t.Error("the app changed")
			}
			// The same file: a container has it mounted.
			after, err := os.Stat(filepath.Join(dir, "a.txt"))
			if err != nil || !os.SameFile(before, after) || after.Mode() != before.Mode() {
				t.Errorf("a.txt was replaced: %v, %v", after, err)
			}
		})
	}
}

// Without a commit that reads, the app's files are all there is of it.
func TestFailedSaveKeepsAnAppWithoutAReadableCommit(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	old := baseOf(t, r, "app-1")
	if err := os.RemoveAll(filepath.Join(dir, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	if _, err := gitHead(dir); !noCommit(err) {
		t.Fatalf("head: %v", err)
	}
	if err := checkedSave(r, command.SaveAppRequest{App: invalidBlock(filePayload("b")), Base: old}); err == nil {
		t.Fatal("an invalid block was saved")
	}
	wantFile(t, dir, "a.txt", "a")
	if baseOf(t, r, "app-1") != old {
		t.Fatal("the app changed")
	}
}

// What fails once the source was synced puts it back.
func TestFailedSavePutsTheSourceBack(t *testing.T) {
	for name, broken := range map[string][2]string{
		"repository": {".git/config", "[broken"},
		"ports":      {configRel, `"ports":"x",`},
		"config":     {configRel, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			up, commit := newUpstream(t)
			first := commit("marker.txt", "one\n")
			if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
				t.Fatal(err)
			}
			dir := r.appDataDir("git-app")
			content := broken[1]
			if name == "ports" {
				raw, _ := os.ReadFile(filepath.Join(dir, configRel))
				content = "{" + content + strings.TrimPrefix(string(raw), "{")
			}
			writeFileT(t, dir, broken[0], content)
			commit("marker.txt", "two\n")
			if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil {
				t.Fatal("the save went through")
			}
			lock, _ := readSourceLock(dir)
			head, _ := gitHead(filepath.Join(dir, sourceDirRel))
			if lock.SHA != first || head != first {
				t.Fatalf("lock %s, head %s, want %s", lock.SHA, head, first)
			}
			wantFile(t, dir, "source/marker.txt", "one\n")
			wantFile(t, dir, broken[0], content)
		})
	}
}

// An app that was not git-sourced is not left with a clone: the next commit
// would take it in.
func TestFailedSaveRemovesANewSource(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\nx-winterflow: {nonsense: 1}\n")
	p := sourcePayload(up, "")
	p.AppID = "app-1"
	if err := checkedSave(r, command.SaveAppRequest{App: p}); err == nil {
		t.Fatal("an invalid block was saved")
	}
	for _, rel := range []string{sourceDirRel, sourceLockRel} {
		if _, err := os.Lstat(filepath.Join(r.appDataDir("app-1"), rel)); err == nil {
			t.Errorf("%s is there", rel)
		}
	}
	wantFile(t, r.appDataDir("app-1"), "a.txt", "a")
}

// The stored token is for the host it was entered for: nothing is sent to
// another one.
func TestStoredTokenStaysWithItsHost(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		http.Error(w, "no", http.StatusNotFound)
	}))
	defer srv.Close()
	const text = "The repository address changed. Enter the access token again."
	for name, c := range map[string]struct {
		from, to, token, stored string
		refused                 bool
	}{
		"other host":       {"https://git.example.com/a/b", srv.URL + "/a/b", "<encrypted>", "ct", true},
		"other scheme":     {strings.Replace(srv.URL, "http:", "https:", 1) + "/a", srv.URL + "/a", "<encrypted>", "ct", true},
		"other port":       {"http://127.0.0.1:1/a", srv.URL + "/a", "<encrypted>", "ct", true},
		"same host":        {srv.URL + "/a", srv.URL + "/c", "<encrypted>", "ct", false},
		"new token":        {"https://git.example.com/a", srv.URL + "/a", "ct2", "ct", false},
		"no stored token":  {"https://git.example.com/a", srv.URL + "/a", "<encrypted>", "", false},
		"without a token":  {"https://git.example.com/a", srv.URL + "/a", "", "ct", false},
		"another app file": {"", srv.URL + "/a", "<encrypted>", "ct", true},
	} {
		t.Run(name, func(t *testing.T) {
			asked.Store(0)
			r := newTestRepo(t)
			up, commit := newUpstream(t)
			commit("compose.yml", "services: {}\n")
			if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
				t.Fatal(err)
			}
			dir := r.appDataDir("git-app")
			at := func(url string) command.AppPayload {
				p := sourcePayload(up, "")
				var cfg map[string]any
				_ = json.Unmarshal(p.Config, &cfg)
				cfg["source"].(map[string]any)["repo_url"] = url
				p.Config, _ = json.Marshal(cfg)
				p.Source.RepoURL, p.Source.Token = url, []byte(c.token)
				return p
			}
			writeFileT(t, dir, configRel, string(at(c.from).Config))
			writeFileT(t, dir, secretsRel, `{"source_token":"`+c.stored+`"}`)
			_, _, err := r.SaveAppChecked(context.Background(), command.SaveAppRequest{App: at(c.to), Draft: true})
			if err == nil || (err.Error() == text) != c.refused {
				t.Fatalf("err = %v, refused %v", err, c.refused)
			}
			if (asked.Load() == 0) != c.refused {
				t.Fatalf("%d requests", asked.Load())
			}
		})
	}
}

func TestSameHost(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"https://git.example.com/a", "https://GIT.example.com:443/b", true},
		{"https://git.example.com/a", "https://me:pw@git.example.com/a", true},
		{"https://git.example.com/a", "http://git.example.com/a", false},
		{"https://git.example.com/a", "https://git.example.com:8443/a", false},
		{"https://git.example.com/a", "https://git.example.com.evil.net/a", false},
		{"https://git.example.com/a", "https://git.example.com@evil.net/a", false},
		{"https://git.example.com/a", "https://evil.net\\@git.example.com/a", false},
		{"git@git.example.com:a", "git@git.example.com:a", true},
		{"/srv/a", "/srv/b", true},
	} {
		if sameHost(c.a, c.b) != c.same {
			t.Errorf("%s, %s: want %v", c.a, c.b, c.same)
		}
	}
}

// One file that can't be written does not keep the others back, and every
// failure is named.
func TestGitRestoreGoesOn(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	names := []string{"a", "b", "c", "d"}
	for _, n := range names {
		writeFileT(t, dir, n, "old")
	}
	head, err := gitCommitAll(dir, "one")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "c"} {
		_ = os.Remove(filepath.Join(dir, n))
		writeFileT(t, dir, n+"/keep", "x") // a folder in the file's place
	}
	writeFileT(t, dir, "b", "new")
	writeFileT(t, dir, "d", "new")
	err = gitRestore(dir, head)
	if err == nil || !strings.Contains(err.Error(), "a: ") || !strings.Contains(err.Error(), "c: ") {
		t.Errorf("err = %v, want both files", err)
	}
	wantFile(t, dir, "b", "old")
	wantFile(t, dir, "d", "old")
}

// fullDisk makes every write into a file that is there fail half-way.
func fullDisk(t *testing.T) {
	overwriteFile = func(name string, data []byte, _ os.FileMode) error {
		_ = os.WriteFile(name, data[:len(data)/2], 0o644)
		return syscall.ENOSPC
	}
	t.Cleanup(func() { overwriteFile = os.WriteFile })
}

// No file is left cut off: the copy made before it was touched takes over,
// with the file's mode.
func TestRestoreOnAFullDisk(t *testing.T) {
	fullDisk(t)
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("the old text")})
	dir := r.appDataDir("app-1")
	a := filepath.Join(dir, "a.txt")
	if err := os.Chmod(a, 0o640); err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		wantFile(t, dir, "a.txt", "the old text")
		if info, err := os.Stat(a); err != nil || info.Mode().Perm() != 0o640 {
			t.Errorf("%s: %v, %v", what, info, err)
		}
	}
	if err := checkedSave(r, command.SaveAppRequest{App: invalidBlock(filePayload("b"))}); err == nil {
		t.Fatal("an invalid block was saved")
	}
	check("failed save")
	head, _ := gitHead(dir)
	writeFileT(t, dir, "a.txt", "newer")
	if err := gitRestore(dir, head); err != nil {
		t.Fatal(err)
	}
	check("rollback")
}

// Files that match are not written again.
func TestGitRestoreSkipsWhatMatches(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	head, _ := gitHead(dir)
	writeFileT(t, dir, "a.txt", "newer")
	var written []string
	overwriteFile = func(name string, data []byte, mode os.FileMode) error {
		written = append(written, filepath.Base(name))
		return os.WriteFile(name, data, mode)
	}
	t.Cleanup(func() { overwriteFile = os.WriteFile })
	for range 2 {
		if err := gitRestore(dir, head); err != nil {
			t.Fatal(err)
		}
	}
	if len(written) != 1 || written[0] != "a.txt" {
		t.Fatalf("written: %v", written)
	}
	if _, err := os.Lstat(filepath.Join(dir, restoreDirRel)); err == nil {
		t.Fatal("the copies stayed")
	}
}

// An SSH address never gets the token, so it can move within SSH.
func TestStoredTokenOfAnSSHAddress(t *testing.T) {
	r := newTestRepo(t)
	dir := r.appDataDir("git-app")
	writeFileT(t, dir, secretsRel, `{"source_token":"ct"}`)
	writeFileT(t, dir, configRel, `{"source":{"repo_url":"git@git.example.com:a"}}`)
	app := command.AppPayload{AppID: "git-app", Source: &command.SourcePayload{Token: []byte("<encrypted>")}}
	for to, want := range map[string]error{"git@git.example.com:b": nil, "https://git.example.com/a": errTokenHost} {
		if err := r.checkStoredToken(dir, app, sourceSpec{RepoURL: to}); err != want {
			t.Errorf("%s: %v, want %v", to, err, want)
		}
	}
}

// Without space for the copies nothing is touched.
func TestSaveThatCannotKeepCopies(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	old := baseOf(t, r, "app-1")
	own := filepath.Join(dir, ".winterflow")
	if err := os.Chmod(own, 0o500); err != nil {
		t.Fatal(err)
	}
	err := checkedSave(r, command.SaveAppRequest{App: filePayload("b")})
	_ = os.Chmod(own, 0o700)
	if err == nil || !strings.Contains(err.Error(), "prepare the save") {
		t.Fatalf("err = %v", err)
	}
	wantFile(t, dir, "a.txt", "a")
	if baseOf(t, r, "app-1") != old {
		t.Fatal("the app changed")
	}
}

// A managed file can be a link: the link and the file it leads to come back.
func TestUndoKeepsALink(t *testing.T) {
	for _, encrypted := range []bool{false, true} { // written through, removed
		r, _ := baseRepo(t)
		saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
		dir := r.appDataDir("app-1")
		writeFileT(t, dir, "data/real.txt", "a")
		if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("data/real.txt", filepath.Join(dir, "a.txt")); err != nil {
			t.Fatal(err)
		}
		p := invalidBlock(filePayload("b"))
		p.Files[1].Encrypted = encrypted
		if err := checkedSave(r, command.SaveAppRequest{App: p}); err == nil {
			t.Fatal("an invalid block was saved")
		}
		if link, err := os.Readlink(filepath.Join(dir, "a.txt")); err != nil || link != "data/real.txt" {
			t.Errorf("link = %q, %v", link, err)
		}
		wantFile(t, dir, "data/real.txt", "a")
	}
}

// The copies may hold secrets: none stays after a save, and those of a crash
// are never committed and go with the next save.
func TestSaveCopiesDoNotStay(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	writeFileT(t, dir, undoDirRel+"/123", "secret")
	if _, err := gitCommitAll(dir, "after a crash"); err != nil {
		t.Fatal(err)
	}
	if tracked(t, dir, undoDirRel+"/123") {
		t.Fatal("a copy was committed")
	}
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})
	if _, err := os.Lstat(filepath.Join(dir, undoDirRel)); err == nil {
		t.Fatal("the copies stayed")
	}
}

// A committed link is a link again, and what it leads to is not written.
func TestGitRestoreKeepsLinks(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	writeFileT(t, dir, "real", "content")
	if err := os.Symlink("real", link); err != nil {
		t.Fatal(err)
	}
	head, err := gitCommitAll(dir, "one")
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(){
		func() {},
		func() { _ = os.Remove(link) },
		func() { _ = os.Remove(link); _ = os.Symlink("other", link) },
	} {
		change()
		if err := gitRestore(dir, head); err != nil {
			t.Fatal(err)
		}
		if to, err := os.Readlink(link); err != nil || to != "real" {
			t.Fatalf("link = %q, %v", to, err)
		}
		wantFile(t, dir, "real", "content")
	}
}
