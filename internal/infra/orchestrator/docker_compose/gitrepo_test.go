package dockercompose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
)

func writeFileT(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGitEnsureCommitCount(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	// Idempotent on an existing repo.
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}

	writeFileT(t, dir, "compose.yml", "services: {}\n")
	h1, err := gitCommitAll(dir, "save one")
	if err != nil {
		t.Fatal(err)
	}
	if h1 == "" {
		t.Fatal("empty hash")
	}
	if n, _ := gitCount(dir); n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}

	writeFileT(t, dir, "compose.yml", "services:\n  app: {}\n")
	h2, err := gitCommitAll(dir, "save two")
	if err != nil {
		t.Fatal(err)
	}
	if h2 == h1 {
		t.Fatal("second commit should have a new hash")
	}
	if n, _ := gitCount(dir); n != 2 {
		t.Fatalf("count = %d, want 2", n)
	}
}

func TestGitCommitAllCleanWorktreeIsNoop(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "a.txt", "x")
	h1, err := gitCommitAll(dir, "first")
	if err != nil {
		t.Fatal(err)
	}
	h2, err := gitCommitAll(dir, "no changes")
	if err != nil {
		t.Fatal(err)
	}
	if h2 != h1 {
		t.Fatalf("clean worktree must not create a commit: %s != %s", h2, h1)
	}
	if n, _ := gitCount(dir); n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}
}

func TestGitIgnoredFilesStayOut(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, ".gitignore", ".env.secrets\n")
	writeFileT(t, dir, ".env.secrets", "DB_PASS=plaintext\n")
	writeFileT(t, dir, "compose.yml", "services: {}\n")
	if _, err := gitCommitAll(dir, "save"); err != nil {
		t.Fatal(err)
	}

	// Committing again with only the ignored file changed must be a no-op.
	h1, _ := gitCommitAll(dir, "noop")
	writeFileT(t, dir, ".env.secrets", "DB_PASS=changed\n")
	h2, err := gitCommitAll(dir, "still noop")
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Fatal("ignored file change produced a commit")
	}
}

func TestGitLogNewestFirst(t *testing.T) {
	dir := t.TempDir()
	_ = gitEnsure(dir)
	writeFileT(t, dir, "f", "1")
	h1, _ := gitCommitAll(dir, "one")
	writeFileT(t, dir, "f", "2")
	h2, _ := gitCommitAll(dir, "two")

	log, err := gitLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 2 {
		t.Fatalf("log len = %d", len(log))
	}
	if log[0].Hash != h2 || log[1].Hash != h1 {
		t.Fatalf("order wrong: %+v", log)
	}
	if log[0].Subject != "two" || log[1].Subject != "one" {
		t.Fatalf("subjects wrong: %+v", log)
	}
	now := time.Now().Unix()
	if log[0].Timestamp == 0 || log[0].Timestamp > now+60 {
		t.Fatalf("timestamp implausible: %d", log[0].Timestamp)
	}
}

func TestGitRestoreBringsBackOldTree(t *testing.T) {
	dir := t.TempDir()
	_ = gitEnsure(dir)
	writeFileT(t, dir, ".gitignore", ".env.secrets\n")
	writeFileT(t, dir, "compose.yml", "version-one\n")
	writeFileT(t, dir, "sub/keep.txt", "keep\n")
	h1, _ := gitCommitAll(dir, "one")

	// Second commit: modify, delete, add — and put an ignored file on disk.
	writeFileT(t, dir, "compose.yml", "version-two\n")
	if err := os.Remove(filepath.Join(dir, "sub", "keep.txt")); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "added-later.txt", "later\n")
	writeFileT(t, dir, ".env.secrets", "SECRET=1\n")
	if _, err := gitCommitAll(dir, "two"); err != nil {
		t.Fatal(err)
	}

	if err := gitRestore(dir, h1, noUndo(dir)); err != nil {
		t.Fatal(err)
	}

	if got, _ := os.ReadFile(filepath.Join(dir, "compose.yml")); string(got) != "version-one\n" {
		t.Fatalf("compose.yml = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "sub", "keep.txt")); string(got) != "keep\n" {
		t.Fatalf("deleted file not restored: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "added-later.txt")); !os.IsNotExist(err) {
		t.Fatal("file added after h1 should be removed by restore")
	}
	// Ignored (unmanaged) files are left alone.
	if got, _ := os.ReadFile(filepath.Join(dir, ".env.secrets")); string(got) != "SECRET=1\n" {
		t.Fatalf("ignored file touched by restore: %q", got)
	}

	// Restore does not commit by itself; committing the restored tree works.
	h3, err := gitCommitAll(dir, "rollback to one")
	if err != nil {
		t.Fatal(err)
	}
	if h3 == h1 {
		t.Fatal("rollback must be a NEW commit")
	}
	if n, _ := gitCount(dir); n != 3 {
		t.Fatalf("count = %d, want 3 (linear history)", n)
	}
}

func TestGitRestoreUnknownHashErrors(t *testing.T) {
	dir := t.TempDir()
	_ = gitEnsure(dir)
	writeFileT(t, dir, "f", "1")
	_, _ = gitCommitAll(dir, "one")
	if err := gitRestore(dir, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", noUndo(dir)); err == nil {
		t.Fatal("expected error for unknown hash")
	}
}

// TestCommitNeverRecordsSharedEnvFiles: a rollback restores a .gitignore
// written before shared variables existed; the next commit must still keep
// the rendered plaintext out of history.
func TestCommitNeverRecordsSharedEnvFiles(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, ".gitignore", ".env.secrets\n") // an old agent's .gitignore
	writeFileT(t, dir, "compose.yml", "services: {}\n")
	writeFileT(t, dir, ".env.shared", "SMTP_HOST=\"mail\"\n")
	writeFileT(t, dir, ".env.shared.secrets", "SMTP_PASS=\"plaintext\"\n")
	if _, err := gitCommitAll(dir, "rollback to old"); err != nil {
		t.Fatal(err)
	}
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := repo.Head()
	commit, _ := repo.CommitObject(head.Hash())
	tree, _ := commit.Tree()
	for _, f := range []string{".env.shared", ".env.shared.secrets"} {
		if _, err := tree.File(f); err == nil {
			t.Fatalf("%s was committed", f)
		}
	}
	gi, _ := os.ReadFile(filepath.Join(dir, ".gitignore"))
	for _, want := range []string{".env.secrets", ".env.shared", ".env.shared.secrets"} {
		if !strings.Contains(string(gi), want+"\n") {
			t.Fatalf(".gitignore lacks %s: %q", want, gi)
		}
	}
	// Idempotent: a second commit does not append the lines again.
	if _, err := gitCommitAll(dir, "noop"); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(filepath.Join(dir, ".gitignore")); string(again) != string(gi) {
		t.Fatalf(".gitignore grew: %q", again)
	}
	if h, err := gitHead(dir); err != nil || h != head.Hash().String() {
		t.Fatalf("gitHead = %q, %v; want %s", h, err, head.Hash())
	}
}

// The derived artifacts never enter an app's history, whatever its
// .gitignore says (a rollback can restore one that lists none of them).
func TestGitCommitAllExcludesDerivedArtifacts(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "compose.yml", "services: {}\n")
	for _, rel := range derivedArtifacts {
		writeFileT(t, dir, rel, "derived\n")
	}
	if _, err := gitCommitAll(dir, "no gitignore"); err != nil {
		t.Fatal(err)
	}
	if !tracked(t, dir, "compose.yml") {
		t.Fatal("compose.yml was not committed")
	}
	for _, rel := range derivedArtifacts {
		if tracked(t, dir, rel) {
			t.Errorf("%s was committed", rel)
		}
	}
}

// The temp file of an atomic write a crash left in .winterflow/ is never
// committed; a .tmp file of the app's own is.
func TestGitCommitAllExcludesAtomicWriteLeftovers(t *testing.T) {
	dir := t.TempDir()
	if err := gitEnsure(dir); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, ".winterflow/config.json", "{}\n")
	writeFileT(t, dir, ".winterflow/config.json.tmp", "{\"half\n")
	writeFileT(t, dir, "data/cache.tmp", "the app's\n")
	if _, err := gitCommitAll(dir, "crashed write"); err != nil {
		t.Fatal(err)
	}
	if tracked(t, dir, ".winterflow/config.json.tmp") || !tracked(t, dir, ".winterflow/config.json") || !tracked(t, dir, "data/cache.tmp") {
		t.Fatal("wrong files committed")
	}
}
