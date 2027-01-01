package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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
	err = gitRestore(testLog(), dir, head)
	if err == nil || !strings.Contains(err.Error(), "a: ") || !strings.Contains(err.Error(), "c: ") {
		t.Errorf("err = %v, want both files", err)
	}
	wantFile(t, dir, "b", "old")
	wantFile(t, dir, "d", "old")
}

// fullDisk makes every write into a file that is there fail half-way.
func fullDisk(t *testing.T) {
	was := overwriteFile
	overwriteFile = func(path, from string) error {
		if info, err := os.Stat(from); err == nil {
			_ = os.Truncate(path, info.Size()/2)
		}
		return syscall.ENOSPC
	}
	t.Cleanup(func() { overwriteFile = was })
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
	if err := gitRestore(testLog(), dir, head); err != nil {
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
	was := overwriteFile
	overwriteFile = func(path, from string) error {
		written = append(written, filepath.Base(path))
		return was(path, from)
	}
	t.Cleanup(func() { overwriteFile = was })
	for range 2 {
		if err := gitRestore(testLog(), dir, head); err != nil {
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

// The stored token follows no chain of saves to another host: an address that
// takes none drops it, and one that takes it again never finds it.
func TestStoredTokenIsNotCarriedAlong(t *testing.T) {
	type step struct {
		to      string
		refused bool
		kept    bool
	}
	const good = "https://git.example.com/p"
	for name, c := range map[string]struct {
		from  string
		steps []step
	}{
		"upper case":    {good, []step{{"HTTPS://git.example.com/public", false, true}, {"HTTPS://evil.example.net/x", true, true}, {"https://evil.example.net/x", true, true}}},
		"from SSH":      {"git@git.example.com:a", []step{{"git@git.example.com:a", false, true}, {"HTTPS://evil.example.net/x", true, true}, {"https://evil.example.net/x", true, true}, {"https://git.example.com/a", true, true}}},
		"through SSH":   {good, []step{{"git@git.example.com:p", false, false}, {"HTTPS://evil.example.net/x", false, false}}},
		"through a dir": {good, []step{{"/srv/p", false, false}, {good, false, false}}},
		"SSH to SSH":    {"git@git.example.com:a", []step{{"git@evil.example.net:a", false, false}}},
		"no source":     {good, []step{{"", false, false}, {"https://evil.example.net/x", false, false}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			dir := r.appDataDir("git-app")
			config := func(url string) []byte {
				return []byte(`{"name":"x","source":{"repo_url":"` + url + `"}}`)
			}
			writeFileT(t, dir, secretsRel, `{"source_token":"ct"}`)
			writeFileT(t, dir, configRel, string(config(c.from)))
			for _, s := range c.steps {
				in := command.AppPayload{AppID: "git-app", Config: config(s.to), Source: &command.SourcePayload{Token: []byte("<encrypted>")}}
				out, err := r.checkStoredToken(dir, in, payloadSourceSpec(in.Config))
				if s.refused != (err == errTokenHost) || (err != nil) != s.refused {
					t.Fatalf("%s: %v, refused %v", s.to, err, s.refused)
				}
				if string(in.Source.Token) != "<encrypted>" {
					t.Fatal("the caller's payload was changed")
				}
				if err == nil {
					if _, err := r.writeAppStore(dir, out, removeIn(dir)); err != nil {
						t.Fatal(err)
					}
				}
				if kept := loadSecretStore(dir).SourceToken == "ct"; kept != s.kept {
					t.Fatalf("%s: token kept %v, want %v", s.to, kept, s.kept)
				}
			}
		})
	}
	for url, want := range map[string]bool{"HTTPS://a/b": true, "http://a/b": true, "httpx://a/b": false, "git@http:a": false, "http-repos/a": false} {
		if (sourceAuth(url, "t") != nil) != want {
			t.Errorf("%s takes a token: want %v", url, want)
		}
	}
}

// A whole save away from the host drops the token.
func TestSaveDropsTheStoredToken(t *testing.T) {
	r := newTestRepo(t)
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	dir := r.appDataDir("git-app")
	raw, _ := os.ReadFile(filepath.Join(dir, configRel))
	writeFileT(t, dir, configRel, strings.ReplaceAll(string(raw), up, "https://git.example.com/a"))
	writeFileT(t, dir, secretsRel, `{"source_token":"ct"}`)
	p := sourcePayload(up, "")
	p.Source.Token = []byte("<encrypted>")
	if _, err := r.saveWithoutDeploy(p); err != nil {
		t.Fatal(err)
	}
	if got := loadSecretStore(dir).SourceToken; got != "" {
		t.Fatalf("the token %q stayed", got)
	}
}

// unreadable makes a file one the agent can remove but not read, as an image
// does that takes over the file mounted into it.
func unreadable(t *testing.T, dir, rel string) fs.FileInfo {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root may read anything")
	}
	path := filepath.Join(dir, rel)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// A file the save only removes is not read: it is moved away, and back.
func TestSaveOverAnUnreadableSecretFile(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	secret := func(p command.AppPayload) command.AppPayload {
		p.Files = append(p.Files, command.ContentItem{Name: "db/password", Content: []byte("ct"), Encrypted: true})
		return p
	}
	writeFileT(t, dir, "db/password", "secret")
	before := unreadable(t, dir, "db/password")
	if err := checkedSave(r, command.SaveAppRequest{App: secret(invalidBlock(filePayload("b")))}); err == nil || strings.Contains(err.Error(), "denied") {
		t.Fatalf("err = %v, want the block refused", err)
	}
	after, err := os.Stat(filepath.Join(dir, "db/password"))
	if err != nil || !os.SameFile(before, after) || after.Mode() != before.Mode() {
		t.Fatalf("the file was not put back: %v, %v", after, err)
	}
	saveOK(t, r, command.SaveAppRequest{App: secret(filePayload("b"))})
	if _, err := os.Lstat(filepath.Join(dir, undoDirRel)); err == nil {
		t.Fatal("the moved file stayed")
	}
}

// A secret the save has no value for keeps its file.
func TestSaveKeepsTheFileOfAnUnknownSecret(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	writeFileT(t, dir, "key.pem", "mine")
	p := filePayload("b")
	p.Files = append(p.Files, command.ContentItem{Name: "key.pem", Content: []byte("<encrypted>"), Encrypted: true})
	saveOK(t, r, command.SaveAppRequest{App: p})
	wantFile(t, dir, "key.pem", "mine")
}

// One the save would change is refused, before anything is touched, and the
// user is told which, not where the server keeps it.
func TestSaveRefusesAnUnreadableFile(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	before := unreadable(t, dir, "a.txt")
	err := checkedSave(r, command.SaveAppRequest{App: filePayload("b")})
	if err == nil || err.Error() != "Winterflow can't read the app's file a.txt (permission denied), so nothing was saved. Let the agent's user read the file and try again." {
		t.Fatalf("err = %v", err)
	}
	if after, err := os.Stat(filepath.Join(dir, "a.txt")); err != nil || !os.SameFile(before, after) {
		t.Fatalf("a.txt: %v, %v", after, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, undoDirRel)); err == nil {
		t.Fatal("the copies stayed")
	}
	// Readable, but not to be written: the cause without the path.
	if err := os.Chmod(filepath.Join(dir, "a.txt"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := checkedSave(r, command.SaveAppRequest{App: filePayload("b")}); err == nil || strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "a.txt: permission denied") {
		t.Fatalf("err = %v", err)
	}
	wantFile(t, dir, "a.txt", "a")
}

// A source/ that was there stays, whether it opens as a clone or not.
func TestFailedSaveKeepsABrokenSource(t *testing.T) {
	for _, offline := range []bool{false, true} {
		r := newTestRepo(t)
		up, commit := newUpstream(t)
		first := commit("compose.yml", "services: {}\n")
		if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
			t.Fatal(err)
		}
		dir := r.appDataDir("git-app")
		if err := os.Remove(filepath.Join(dir, sourceDirRel, ".git", "HEAD")); err != nil {
			t.Fatal(err)
		}
		commit("compose.yml", "services: {}\nx-winterflow: {nonsense: 1}\n")
		if offline {
			if err := os.Rename(up, up+"-gone"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err == nil {
			t.Fatal("the save went through")
		}
		wantFile(t, dir, "source/compose.yml", "services: {}\n")
		if lock, _ := readSourceLock(dir); lock.SHA != first {
			t.Errorf("offline %v: lock %s, want %s", offline, lock.SHA, first)
		}
	}
}

// The owner matters less than the file: it comes back without it.
func TestUndoWithoutTheRightToChown(t *testing.T) {
	fullDisk(t)
	chown = func(string, int, int) error { return syscall.EPERM }
	t.Cleanup(func() { chown = os.Chown })
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("the old text")})
	dir := r.appDataDir("app-1")
	if err := checkedSave(r, command.SaveAppRequest{App: invalidBlock(filePayload("b"))}); err == nil {
		t.Fatal("an invalid block was saved")
	}
	wantFile(t, dir, "a.txt", "the old text")
	if _, err := os.Lstat(filepath.Join(dir, undoDirRel)); err == nil {
		t.Fatal("the copies stayed")
	}
}

// What an interrupted save did not put back is never deleted: the next one
// sets it aside, writes over nothing with it, and says where it is.
func TestInterruptedSaveIsSetAside(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	writeFileT(t, dir, "key.pem", "secret")
	p := filePayload("b")
	p.Files = append(p.Files, command.ContentItem{Name: "key.pem", Content: []byte("ct"), Encrypted: true})
	undo, err := r.newSaveUndo("app-1") // a save, up to its commit
	if err == nil {
		err = undo.keep(rewrittenPaths(p)...)
	}
	if err == nil {
		_, err = r.writeAppStore(dir, p, undo.remove)
	}
	if err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "a.txt", "newer")

	_, warnings, err := r.SaveAppResult(context.Background(), filePayload("c"), false)
	if err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".winterflow", "unsaved-*.tmp"))
	if len(left) != 1 {
		t.Fatalf("set aside: %v", left)
	}
	wantFile(t, left[0], "a.txt", "a")
	wantFile(t, left[0], "key.pem", "secret")
	if _, err := os.Lstat(filepath.Join(left[0], "compose.yml")); err == nil {
		t.Error("a file that is as it was has a copy")
	}
	wantFile(t, dir, "a.txt", "c")
	rel, _ := filepath.Rel(dir, left[0])
	if text := strings.Join(warnings, " "); !strings.Contains(text, "may not have finished") || !strings.Contains(text, rel) || strings.Contains(text, dir) {
		t.Errorf("warnings: %v", warnings)
	}
	if tracked(t, dir, rel+"/key.pem") {
		t.Error("it was committed")
	}
	if _, err := os.Lstat(filepath.Join(dir, undoDirRel)); err == nil {
		t.Error("the copies stayed")
	}
}

// A crash before the save changed anything leaves nothing to keep.
func TestInterruptedBeforeTheFirstChange(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	writeFileT(t, dir, undoDirRel+"/"+undoListName, `{"path":"a.txt","copy":".winterflow/undo.tmp/1"}`+"\n")
	writeFileT(t, dir, undoDirRel+"/1", "half a fi")
	_, warnings, err := r.SaveAppResult(context.Background(), filePayload("b"), false)
	if left, _ := filepath.Glob(filepath.Join(dir, ".winterflow", "*.tmp")); err != nil || len(left) != 0 || len(warnings) != 0 {
		t.Fatalf("left %v, warnings %v, %v", left, warnings, err)
	}
}

// An app that can write the list gets no other app's file moved to it.
func TestUnsavedListNamesOnlyCopies(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	writeFileT(t, dir, "../app-2/key.pem", "secret")
	writeFileT(t, dir, undoDirRel+"/"+undoListName, `{"path":"x","copy":"../app-2/key.pem","ready":true}`+"\n"+
		`{"path":"../y","copy":".winterflow/undo.tmp/1","ready":true}`+"\n")
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})
	wantFile(t, dir, "../app-2/key.pem", "secret")
	if left, _ := filepath.Glob(filepath.Join(dir, ".winterflow", "*.tmp")); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// A refused save is listed only once it is undone: the lists are read at the
// revision, and not again.
func TestFailedSaveIsListedOnceUndone(t *testing.T) {
	for _, created := range []bool{false, true} {
		r, _ := baseRepo(t)
		if !created {
			saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
		}
		dir := r.appDataDir("app-1")
		was := r.IndexRev().Seq
		r.index.mu.Lock() // IndexChanged waits
		done := make(chan error, 1)
		go func() { done <- checkedSave(r, command.SaveAppRequest{App: invalidBlock(filePayload("b"))}) }()
		buf := make([]byte, 1<<20)
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(string(buf[:runtime.Stack(buf, true)]), ".IndexChanged("); {
			if time.Now().After(deadline) {
				t.Fatal("the lists did not change")
			}
			time.Sleep(time.Millisecond)
		}
		got, err := os.ReadFile(filepath.Join(dir, "a.txt"))
		if created != errors.Is(err, fs.ErrNotExist) || (!created && string(got) != "a") {
			t.Errorf("created %v: a.txt is %q (%v) when the lists change", created, got, err)
		}
		r.index.mu.Unlock()
		if err := <-done; err == nil {
			t.Fatal("an invalid block was saved")
		}
		if r.IndexRev().Seq == was {
			t.Error("the lists' revision stayed")
		}
	}
}

// The copy of a file on another filesystem is made there, where a rename can
// put it back, and a commit never takes one in.
func TestUndoAcrossFilesystems(t *testing.T) {
	other, err := os.MkdirTemp("/dev/shm", "wf-test-*")
	if err != nil {
		t.Skip("no second filesystem")
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("the old text")})
	dir := r.appDataDir("app-1")
	a, b := devOf(t, dir), devOf(t, other)
	if a == b {
		t.Skip("one filesystem")
	}
	writeFileT(t, other, "real.txt", "the old text")
	if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "real.txt"), filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	fullDisk(t)
	if err := checkedSave(r, command.SaveAppRequest{App: invalidBlock(filePayload("b"))}); err == nil {
		t.Fatal("an invalid block was saved")
	}
	wantFile(t, other, "real.txt", "the old text")
	saveOK(t, r, command.SaveAppRequest{App: filePayload("c")})
	wantFile(t, other, "real.txt", "c")
	if left, _ := os.ReadDir(other); len(left) != 1 {
		t.Errorf("left: %v", left)
	}
	writeFileT(t, dir, "data/"+undoBesidePrefix+"1", "secret")
	if _, err := gitCommitAll(dir, "after a crash"); err != nil {
		t.Fatal(err)
	}
	if tracked(t, dir, "data/"+undoBesidePrefix+"1") {
		t.Error("a copy was committed")
	}
}

func devOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(info.Sys().(*syscall.Stat_t).Dev)
}

// A large file never goes through memory as a whole.
func TestLargeFilesAreStreamed(t *testing.T) {
	const size = 48 << 20
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	large := filepath.Join(dir, "a.txt")
	if err := os.Truncate(large, size); err != nil {
		t.Fatal(err)
	}
	head, err := gitCommitAll(dir, "large")
	if err != nil {
		t.Fatal(err)
	}
	memory := func(what string, f func()) {
		t.Helper()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		if used := after.TotalAlloc - before.TotalAlloc; used > size/3 {
			t.Errorf("%s took %d MiB", what, used>>20)
		}
	}
	memory("the undo", func() {
		undo, err := r.newSaveUndo("app-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := undo.keep("a.txt"); err != nil {
			t.Fatal(err)
		}
		writeFileT(t, dir, "a.txt", "b")
		undo.restoreFiles()
	})
	restore := func() {
		if err := gitRestore(testLog(), dir, head); err != nil {
			t.Fatal(err)
		}
	}
	memory("a rollback that changes nothing", restore)
	writeFileT(t, dir, "a.txt", "b")
	memory("a rollback", restore)
	if info, err := os.Stat(large); err != nil || info.Size() != size {
		t.Fatalf("a.txt: %v, %v", info, err)
	}
}

// An app's own folder named source is not taken for the repository's clone.
func TestSaveRefusesToReplaceTheAppsOwnSource(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	p := sourcePayload(up, "")
	p.AppID = "app-1"
	const text = "This app already has a folder named source, which Winterflow needs for the repository. Rename it and try again."
	refused := func(what string) {
		t.Helper()
		if err := checkedSave(r, command.SaveAppRequest{App: p}); err == nil || err.Error() != text {
			t.Errorf("%s: %v", what, err)
		}
		wantFile(t, dir, "source/mine.txt", "mine")
	}
	writeFileT(t, dir, "source/mine.txt", "mine")
	refused("a folder")
	if err := gitEnsure(filepath.Join(dir, sourceDirRel)); err != nil {
		t.Fatal(err)
	}
	refused("the app's own clone")

	// The agent's own clone, left when the app stopped using a repository.
	if err := os.RemoveAll(filepath.Join(dir, sourceDirRel)); err != nil {
		t.Fatal(err)
	}
	saveOK(t, r, command.SaveAppRequest{App: p})
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	if _, err := os.Stat(filepath.Join(dir, sourceDirRel)); err != nil {
		t.Logf("the clone went: %v", err)
	}
	saveOK(t, r, command.SaveAppRequest{App: p})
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
		if err := gitRestore(testLog(), dir, head); err != nil {
			t.Fatal(err)
		}
		if to, err := os.Readlink(link); err != nil || to != "real" {
			t.Fatalf("link = %q, %v", to, err)
		}
		wantFile(t, dir, "real", "content")
	}
}

// The agent's own clone is known without the lock: a rollback to a revision
// without a repository takes that away, and a crash can come before it.
func TestSaveKnowsTheAgentsOwnClone(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	plain, err := gitHead(dir)
	if err != nil {
		t.Fatal(err)
	}
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	p := sourcePayload(up, "")
	p.AppID = "app-1"
	mark := filepath.Join(dir, sourceDirRel, ".git", "winterflow")
	for _, c := range []struct {
		name string
		then func()
	}{
		{"a rollback", func() {}},
		{"a clone made before the mark", func() { _ = os.Remove(mark) }},
	} {
		saveOK(t, r, command.SaveAppRequest{App: p})
		if _, err := r.rollbackWithoutDeploy("app-1", plain, false); err != nil {
			t.Fatal(err)
		}
		if _, ok := readSourceLock(dir); ok {
			t.Fatal("the lock is there")
		}
		c.then()
		if err := checkedSave(r, command.SaveAppRequest{App: p}); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	// A clone of the user's in its place is not the agent's.
	if _, err := r.rollbackWithoutDeploy("app-1", plain, false); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, sourceDirRel)
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, src, "mine.txt", "mine")
	if err := gitEnsure(src); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCommitAll(src, "mine"); err != nil {
		t.Fatal(err)
	}
	if err := checkedSave(r, command.SaveAppRequest{App: p}); err != errOwnSource {
		t.Errorf("the user's clone: %v", err)
	}
	wantFile(t, src, "mine.txt", "mine")
}

// A crash before the first lock: the history knows nothing of the clone.
func TestSaveKnowsACloneWithoutALock(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	p := sourcePayload(up, "")
	p.AppID = "app-1"
	if _, err := r.ensureSource(context.Background(), dir, *payloadSourceSpec(p.Config), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, sourceLockRel)); err != nil {
		t.Fatal(err)
	}
	saveOK(t, r, command.SaveAppRequest{App: p})
}

// A crash while a clone took the place of source/ loses nothing, without the
// upstream too.
func TestSourceComesBackAfterACrash(t *testing.T) {
	r := newTestRepo(t)
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	dir := r.appDataDir("git-app")
	if err := os.Rename(filepath.Join(dir, sourceDirRel), filepath.Join(dir, sourceOldRel)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(up, up+"-gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	wantFile(t, dir, "source/compose.yml", "services: {}\n")
}

// What can't be removed (a container's files) is not in the way of a clone.
func TestCloneBesideWhatCannotBeRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may remove anything")
	}
	r := newTestRepo(t)
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
		t.Fatal(err)
	}
	dir := r.appDataDir("git-app")
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	for _, rel := range []string{sourceOldRel, sourceMadeRel, sourceDirRel} {
		writeFileT(t, dir, rel+"/theirs/file", "x")
		if err := os.Chmod(filepath.Join(dir, rel, "theirs"), 0o500); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := os.Remove(filepath.Join(dir, sourceDirRel, ".git", "HEAD")); err != nil {
			t.Fatal(err)
		}
		if _, err := r.saveWithoutDeploy(sourcePayload(up, "")); err != nil {
			t.Fatal(err)
		}
		wantFile(t, dir, "source/compose.yml", "services: {}\n")
		for _, rel := range []string{sourceOldRel, sourceMadeRel, "source/theirs"} {
			if _, err := os.Lstat(filepath.Join(dir, rel)); err == nil {
				t.Errorf("%s is there", rel)
			}
		}
	}
}

// A data folder behind a link is no other place: the copies stay in the
// agent's folder, and its own files are replaced, not written into.
func TestUndoInALinkedDataFolder(t *testing.T) {
	r, _ := baseRepo(t)
	link := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(os.Getenv("AGENT_DATA_DIR"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_DATA_DIR", link)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	dir := r.appDataDir("app-1")
	if !strings.HasPrefix(dir, link) {
		t.Fatalf("the app is in %s", dir)
	}
	var written []string
	was := overwriteFile
	overwriteFile = func(path, from string) error {
		written = append(written, filepath.Base(path))
		return was(path, from)
	}
	t.Cleanup(func() { overwriteFile = was })
	undo, err := r.newSaveUndo("app-1")
	if err == nil {
		err = undo.keep("a.txt", configRel)
	}
	if err != nil {
		t.Fatal(err)
	}
	if beside, _ := filepath.Glob(filepath.Join(dir, undoBesidePrefix+"*")); len(beside) != 0 {
		t.Errorf("copies beside the files: %v", beside)
	}
	writeFileT(t, dir, "a.txt", "b")
	writeFileT(t, dir, configRel, "{}")
	undo.restoreFiles()
	wantFile(t, dir, "a.txt", "a")
	if len(written) != 1 || written[0] != "a.txt" {
		t.Errorf("written in place: %v", written)
	}
}
