package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	if err := WriteFile(path, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	info, _ := os.Stat(path)
	if string(raw) != "two" || info.Mode().Perm() != 0o600 {
		t.Fatalf("content %q, mode %v", raw, info.Mode())
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
	// A failed write names the file and leaves no temp file.
	err := WriteFile(filepath.Join(dir, "missing", "b.json"), []byte("x"), 0o600)
	if err == nil || !strings.HasPrefix(err.Error(), "write b.json: ") {
		t.Fatalf("err = %v", err)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestWriteReader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "obj")
	if err := WriteReader(path, ".tmp-*", strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "data" {
		t.Fatalf("content %q", raw)
	}
	// A reader that fails leaves the old content and no temp file.
	if err := WriteReader(path, ".tmp-*", failing{}); err == nil {
		t.Fatal("a failing reader must fail the write")
	}
	if raw, _ := os.ReadFile(path); string(raw) != "data" {
		t.Fatalf("content %q", raw)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
	if err := WriteReader(filepath.Join(dir, "missing", "obj"), ".tmp-*", strings.NewReader("x")); err == nil {
		t.Fatal("a missing folder must fail the write")
	}
	SyncDir(filepath.Join(dir, "missing")) // best effort: no panic
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "settings.json") // folder made on demand
	if err := WriteFileAtomic(path, []byte("one"), 0o600, ".settings-*.tmp"); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("two"), 0o640, ".settings-*.tmp"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	info, _ := os.Stat(path)
	if string(raw) != "two" || info.Mode().Perm() != 0o640 {
		t.Fatalf("content %q, mode %v", raw, info.Mode())
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
	// A failed write leaves the old file and no temp file: a folder in the
	// file's place cannot be replaced by a rename.
	blocked := filepath.Join(dir, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(blocked, []byte("x"), 0o600, ".b-*.tmp"); err == nil {
		t.Fatal("renaming over a non-empty folder must fail")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestMoveNew(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, []byte(path), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := MoveNew(a, b); !errors.Is(err, fs.ErrExist) {
		t.Errorf("onto a file: %v", err)
	}
	for _, path := range []string{a, b} {
		if raw, err := os.ReadFile(path); err != nil || string(raw) != path {
			t.Errorf("%s: %q, %v", path, raw, err)
		}
	}
	c := filepath.Join(dir, "c")
	if err := MoveNew(a, c); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(c); err != nil || string(raw) != a {
		t.Errorf("moved: %q, %v", raw, err)
	}
	if _, err := os.Lstat(a); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the old name is still there: %v", err)
	}
	// A link whose target is gone is a file too, and moves as it is.
	link := filepath.Join(dir, "link")
	if err := os.Symlink("gone", link); err != nil {
		t.Fatal(err)
	}
	if err := MoveNew(b, link); !errors.Is(err, fs.ErrExist) {
		t.Errorf("onto a link: %v", err)
	}
	if err := MoveNew(link, link+"2"); err != nil {
		t.Errorf("a link: %v", err)
	}
}

// Not every filesystem can rename without replacing, or has hard links.
func TestMoveNewWithoutTheSystemsHelp(t *testing.T) {
	oldMove, oldLink := moveNoReplace, link
	t.Cleanup(func() { moveNoReplace, link = oldMove, oldLink })
	refused := func(string, string) error { return syscall.EINVAL }
	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	check := func(name string, wantErr error, atFrom, atTo string) {
		t.Helper()
		if err := os.WriteFile(from, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := MoveNew(from, to); !errors.Is(err, wantErr) {
			t.Errorf("%s: err = %v, want %v", name, err, wantErr)
		}
		a, _ := os.ReadFile(from)
		b, _ := os.ReadFile(to)
		if string(a) != atFrom || string(b) != atTo {
			t.Errorf("%s: from %q, to %q", name, a, b)
		}
	}
	moveNoReplace = refused
	check("links only", nil, "", "new")
	check("links only, onto a file", fs.ErrExist, "new", "new")
	_ = os.Remove(to)
	link = func(string, string) error {
		// Somebody makes the file just then.
		if err := os.WriteFile(to, []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
		return syscall.EPERM
	}
	check("neither", syscall.EPERM, "new", "theirs")
}

func TestRewrite(t *testing.T) {
	dir := t.TempDir()
	path, link := filepath.Join(dir, "file"), filepath.Join(dir, "link")
	if err := errors.Join(os.WriteFile(path, []byte("a"), 0o600), os.Chmod(path, 0o640), os.Symlink(path, link)); err != nil {
		t.Fatal(err)
	}
	add := func(raw []byte) ([]byte, error) { return append(slices.Clone(raw), 'b'), nil }
	check := func(name, want string, err error, wantErr bool) {
		t.Helper()
		raw, _ := os.ReadFile(path)
		fi, statErr := os.Stat(path)
		if (err != nil) != wantErr || string(raw) != want || statErr != nil || fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: %v, content %q, %v", name, err, raw, fi.Mode())
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 2 {
			t.Errorf("%s: left behind: %v", name, entries)
		}
	}
	check("only checked", "a", CheckRewrite(path, add), false)
	check("written", "ab", Rewrite(path, add), false)
	check("a link", "ab", Rewrite(link, add), true)
	check("a link, only checked", "ab", CheckRewrite(link, add), true)
	refuse := func([]byte) ([]byte, error) { return nil, errors.New("no") }
	check("refused", "ab", CheckRewrite(path, refuse), true)
	chown := fchown
	t.Cleanup(func() { fchown = chown })
	fchown = func(*os.File, int, int) error { return syscall.EPERM }
	check("the owner can't be kept", "ab", CheckRewrite(path, add), true)
	same := func(raw []byte) ([]byte, error) { return raw, nil }
	check("nothing to change", "ab", CheckRewrite(path, same), false)
}

func TestMatchOwner(t *testing.T) {
	euid, chown := geteuid, fchown
	t.Cleanup(func() { geteuid, fchown = euid, chown })
	var got []string
	fchown = func(f *os.File, uid, gid int) error {
		got = append(got, fmt.Sprintf("%s %d", f.Name(), uid))
		return nil
	}
	dir := t.TempDir()
	geteuid = func() int { return 1000 }
	if err := MkdirAll(filepath.Join(dir, "x", "y"), 0o700); err != nil || len(got) != 0 {
		t.Errorf("not root: %v, %v", got, err)
	}
	geteuid = func() int { return 0 }
	deep := filepath.Join(dir, "a", "b")
	for range 2 { // the second time nothing is made
		if err := MkdirAll(deep, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if fi, err := os.Stat(deep); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Errorf("%v, %v", fi, err)
	}
	me := os.Getuid()
	want := []string{fmt.Sprintf("%s %d", filepath.Dir(deep), me), fmt.Sprintf("%s %d", deep, me)}
	if !slices.Equal(got, want) {
		t.Errorf("owners given: %v, want %v", got, want)
	}
	f, err := os.Create(filepath.Join(deep, "file"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := MatchOwner(f); err != nil || len(got) != 3 || got[2] != fmt.Sprintf("%s %d", f.Name(), me) {
		t.Errorf("a file: %v, %v", got, err)
	}
	// The temporary file has the owner before it takes the name.
	owned := filepath.Join(dir, "owned")
	if err := WriteFileOwned(owned, []byte("x"), 0o600, ".owned-*"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || !strings.HasPrefix(got[3], filepath.Join(dir, ".owned-")) {
		t.Errorf("an owned write: %v", got)
	}
	if err := WriteFileAtomic(owned, []byte("y"), 0o600, ".owned-*"); err != nil || len(got) != 4 {
		t.Errorf("a plain write: %v, %v", got, err)
	}
}

func TestOpenRegular(t *testing.T) {
	dir := t.TempDir()
	file, link, pipe := filepath.Join(dir, "file"), filepath.Join(dir, "link"), filepath.Join(dir, "pipe")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Symlink(file, link), syscall.Mkfifo(pipe, 0o600)); err != nil {
		t.Fatal(err)
	}
	f, err := OpenRegular(file)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, path := range []string{link, pipe, dir} {
		if f, err := OpenRegular(path); err == nil {
			f.Close()
			t.Errorf("%s was opened", path)
		}
	}
}

// What a killed check left goes with the next one, and nothing that is like it.
func TestCheckWritableRemovesWhatWasLeft(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{".check-123": "", ".check-45": "x", ".check-a1": "", ".check-": "", "check-1": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, ".check-7"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(dir, ".check-8")); err != nil {
		t.Fatal(err)
	}
	if err := CheckWritable(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{".check-", ".check-45", ".check-7", ".check-8", ".check-a1", "check-1"}; !slices.Equal(left, want) {
		t.Errorf("left: %q, want %q", left, want)
	}
}
