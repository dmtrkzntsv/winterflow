package serverstate

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testHash = "$argon2id$v=19$the-hash"

func testDisconnected() Disconnected {
	return Disconnected{ID: "d-1", ServerID: "srv-1", Email: "owner@example.com", PasswordHash: testHash, At: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)}
}

// noHash fails when any file in dir has the password's hash.
func noHash(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if raw, _ := os.ReadFile(filepath.Join(dir, e.Name())); strings.Contains(string(raw), "the-hash") {
			t.Errorf("%s still has the hash", e.Name())
		}
	}
}

func commitTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(t.TempDir(), "agent.key")
	if err := os.WriteFile(key, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Commit(dir, testDisconnected(), key); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCommitDisconnected(t *testing.T) {
	dir := t.TempDir()
	if d, err := ReadDisconnected(dir); d != nil || err != nil {
		t.Fatalf("without a file: %v, %v", d, err)
	}
	dir = commitTest(t)
	fi, err := os.Stat(filepath.Join(dir, DisconnectedFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", fi, err)
	}
	d, err := ReadDisconnected(dir)
	if err != nil || *d != testDisconnected() {
		t.Fatalf("read %+v, %v", d, err)
	}
	other := testDisconnected()
	other.ID = "d-2"
	if err := Commit(dir, other, filepath.Join(dir, DisconnectedFile)); !errors.Is(err, fs.ErrExist) {
		t.Errorf("a second disconnect: %v, want ErrExist", err)
	}
	if d, _ := ReadDisconnected(dir); d.ID != "d-1" {
		t.Errorf("it was replaced by %s", d.ID)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
}

func TestCommitNeedsEverything(t *testing.T) {
	for name, change := range map[string]func(*Disconnected){
		"id": func(d *Disconnected) { d.ID = "" }, "server": func(d *Disconnected) { d.ServerID = "" },
		"email": func(d *Disconnected) { d.Email = "" }, "hash": func(d *Disconnected) { d.PasswordHash = "" },
		"finished": func(d *Disconnected) { d.Finished = true },
	} {
		d, dir := testDisconnected(), t.TempDir()
		change(&d)
		if Commit(dir, d, dir) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFinishDisconnected(t *testing.T) {
	dir := commitTest(t)
	// What a crash while it was written leaves.
	if err := os.WriteFile(filepath.Join(dir, ".disconnected-1.tmp"), []byte(testHash), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MarkConverted(dir); err != nil {
		t.Fatal(err)
	}
	if d, _ := ReadDisconnected(dir); !d.Converted || d.PasswordHash != testHash || d.Finished {
		t.Fatalf("converted: %+v", d)
	}
	for range 2 {
		if err := Finish(dir); err != nil {
			t.Fatal(err)
		}
	}
	d, err := ReadDisconnected(dir)
	if err != nil || !d.Finished || d.PasswordHash != "" || d.ID != "d-1" || d.ServerID != "srv-1" {
		t.Fatalf("finished: %+v, %v", d, err)
	}
	noHash(t, dir)
}

func TestGiveUpDisconnected(t *testing.T) {
	dir := commitTest(t)
	if err := os.WriteFile(filepath.Join(dir, ".disconnected-1.tmp"), []byte(testHash), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GiveUp(dir, "The disk is full."); err != nil {
		t.Fatal(err)
	}
	if d, err := ReadDisconnected(dir); d != nil || err != nil {
		t.Fatalf("still disconnected: %+v, %v", d, err)
	}
	d, err := ReadGivenUp(dir)
	if err != nil || d.ID != "d-1" || d.Reason != "The disk is full." || d.Finished {
		t.Fatalf("given up: %+v, %v", d, err)
	}
	noHash(t, dir)
	// A new try that can't be written down leaves why the last one failed.
	if err := os.Mkdir(filepath.Join(dir, DisconnectedFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Commit(dir, testDisconnected(), dir); err == nil {
		t.Error("a folder is in the file's place, and no error")
	}
	if d, err := ReadGivenUp(dir); d == nil || err != nil {
		t.Errorf("why the last one failed is gone: %+v, %v", d, err)
	}
	if err := os.Remove(filepath.Join(dir, DisconnectedFile)); err != nil {
		t.Fatal(err)
	}
	// A new try starts afresh.
	if err := Commit(dir, testDisconnected(), dir); err != nil {
		t.Fatal(err)
	}
	if d, err := ReadGivenUp(dir); d != nil || err != nil {
		t.Errorf("the old failure is still there: %+v, %v", d, err)
	}
	// Once the cloud may know, there is no way back.
	if err := MarkConverted(dir); err != nil {
		t.Fatal(err)
	}
	if err := GiveUp(dir, "no"); err == nil {
		t.Error("given up after the database was converted")
	}
	if d, _ := ReadDisconnected(dir); d == nil {
		t.Error("the file is gone")
	}
}

func TestUnreadableDisconnected(t *testing.T) {
	for name, make := range map[string]func(path string) error{
		"cut":     func(p string) error { return os.WriteFile(p, []byte(`{"id":"d-1","ser`), 0o600) },
		"empty":   func(p string) error { return os.WriteFile(p, nil, 0o600) },
		"no id":   func(p string) error { return os.WriteFile(p, []byte(`{"server_id":"s","finished":true}`), 0o600) },
		"no hash": func(p string) error { return os.WriteFile(p, []byte(`{"id":"d","server_id":"s"}`), 0o600) },
		"folder":  func(p string) error { return os.Mkdir(p, 0o700) },
		"link":    func(p string) error { return os.Symlink("/nowhere/at/all", p) },
	} {
		dir := t.TempDir()
		if err := make(filepath.Join(dir, DisconnectedFile)); err != nil {
			t.Fatal(err)
		}
		if d, err := ReadDisconnected(dir); err == nil {
			t.Errorf("%s: read as %+v", name, d)
		}
	}
}

// That there was a database is known until the end.
func TestHadDatabaseIsKept(t *testing.T) {
	dir, d := t.TempDir(), testDisconnected()
	d.HadDatabase = true
	if err := Commit(dir, d, dir); err != nil {
		t.Fatal(err)
	}
	for _, step := range []func(string) error{func(string) error { return nil }, MarkConverted} {
		if err := step(dir); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadDisconnected(dir); err != nil || !got.HadDatabase {
			t.Errorf("read %+v, %v", got, err)
		}
	}
	// A file without it says nothing.
	if got, err := ReadDisconnected(commitTest(t)); err != nil || got.HadDatabase {
		t.Errorf("without it: %+v, %v", got, err)
	}
}

// A commit that was cut leaves the hash on a server that is still connected.
func TestForgetCutCommit(t *testing.T) {
	dir := t.TempDir()
	cut := filepath.Join(dir, ".disconnected-123.tmp")
	others := []string{".disconnected-.tmp", ".disconnected-1x.tmp", ".disconnected-1.tmp.old", "disconnected-1.tmp", DisconnectedFile, GivenUpFile}
	for _, name := range append([]string{filepath.Base(cut)}, others...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	folder := filepath.Join(dir, ".disconnected-7.tmp")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	// It is another command's while that runs.
	release, err := ChangeLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := ForgetCutCommit(dir); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(cut); err != nil {
		t.Errorf("a file that is being written was removed: %v", err)
	}
	release()
	for range 2 {
		if err := ForgetCutCommit(dir); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(cut); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("it is still there: %v", err)
	}
	for _, name := range append(others, filepath.Base(folder)) {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("another file was removed: %v", err)
		}
	}
	// With nothing to remove it makes no lock file either.
	empty := t.TempDir()
	if err := ForgetCutCommit(empty); err != nil {
		t.Error(err)
	}
	if left, _ := os.ReadDir(empty); len(left) != 0 {
		t.Errorf("made %v", left)
	}
}
