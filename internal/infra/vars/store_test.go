package vars

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
)

func TestStoreAppliesAtomicallyWith0600(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vars")
	s := NewStore(dir)
	if got := s.Current(); got.Revision != 0 || len(got.Org) != 0 {
		t.Fatalf("empty store = %+v", got)
	}
	snap := command.SyncVarsRequest{Revision: 2, ServerID: "s1", Org: []command.SharedVar{
		{Name: "SMTP_HOST", Value: "mail"}, {Name: "SMTP_PASS", IsSecret: true, Ciphertext: "CIPHERTEXT"},
	}}
	ok, err := s.Apply(snap)
	if err != nil || !ok {
		t.Fatalf("apply = %v, %v", ok, err)
	}
	info, err := os.Stat(filepath.Join(dir, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot mode = %v, want 0600", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "snapshot.json"))
	if !strings.Contains(string(raw), "CIPHERTEXT") {
		t.Fatalf("snapshot lacks the ciphertext: %s", raw)
	}
	// A fresh store (agent restart) reads it back.
	if got := NewStore(dir).Current(); got.Revision != 2 || len(got.Org) != 2 {
		t.Fatalf("reloaded = %+v", got)
	}
}

func TestStoreIgnoresOlderRevision(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Apply(command.SyncVarsRequest{Revision: 5, Org: []command.SharedVar{{Name: "A", Value: "new"}}}); err != nil {
		t.Fatal(err)
	}
	ok, err := s.Apply(command.SyncVarsRequest{Revision: 4, Org: []command.SharedVar{{Name: "A", Value: "old"}}})
	if err != nil || ok {
		t.Fatalf("older snapshot applied: %v %v", ok, err)
	}
	if got := s.Current(); got.Revision != 5 || got.Org[0].Value != "new" {
		t.Fatalf("rolled back to %+v", got)
	}
	// The same revision again is accepted (an idempotent re-push).
	if ok, err := s.Apply(command.SyncVarsRequest{Revision: 5}); err != nil || !ok {
		t.Fatalf("same revision = %v %v", ok, err)
	}
}

// A server that is connected again has another id, and its variables' revisions
// start over.
func TestNewServersFirstSnapshotReplacesTheOld(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewStore(dir).Apply(command.SyncVarsRequest{Revision: 50, ServerID: "srv-1", Org: []command.SharedVar{{Name: "A", Value: "old"}}}); err != nil {
		t.Fatal(err)
	}
	s := NewStore(dir)
	if ok, err := s.Apply(command.SyncVarsRequest{Revision: 1, ServerID: "srv-2", Org: []command.SharedVar{{Name: "A", Value: "new"}}}); err != nil || !ok {
		t.Fatalf("the new server's first snapshot: %v, %v", ok, err)
	}
	if got := NewStore(dir).Current(); got.Revision != 1 || got.ServerID != "srv-2" || got.Org[0].Value != "new" {
		t.Errorf("stored %+v", got)
	}
	// Within one id an older one is still refused, as from a release that sent none.
	for _, id := range []string{"srv-2", ""} {
		if ok, err := s.Apply(command.SyncVarsRequest{Revision: 0, ServerID: id}); err != nil || ok {
			t.Errorf("an older one of %q: %v, %v", id, ok, err)
		}
	}
}

func TestStoreTreatsCorruptFileAsEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewStore(dir)
	if s.Current().Revision != 0 {
		t.Fatal("corrupt snapshot not treated as empty")
	}
	if ok, err := s.Apply(command.SyncVarsRequest{Revision: 1}); err != nil || !ok {
		t.Fatalf("apply over corrupt = %v %v", ok, err)
	}
}

// A secret entry that wrongly carries a plaintext Value must not reach
// disk or memory. The sanity check shows the search can match: a plain
// variable's value is found in the file.
func TestStoreNeverPersistsSecretPlaintext(t *testing.T) {
	const secretPlain = "s3cr3t-plaintext-value"
	const plainValue = "visible-plain-value"
	dir := t.TempDir()
	s := NewStore(dir)
	_, err := s.Apply(command.SyncVarsRequest{Revision: 1, Org: []command.SharedVar{
		{Name: "PLAIN", Value: plainValue},
		{Name: "SECRET", IsSecret: true, Value: secretPlain, Ciphertext: "ENC:opaque-blob"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), plainValue) {
		t.Fatalf("sanity: plain value should be stored verbatim, snapshot = %s", raw)
	}
	if strings.Contains(string(raw), secretPlain) {
		t.Fatalf("snapshot file holds secret plaintext: %s", raw)
	}
	if got := s.Current().Org[1]; got.Value != "" || got.Ciphertext != "ENC:opaque-blob" {
		t.Fatalf("cached secret = %+v", got)
	}
}

func TestStoreReturnsCopies(t *testing.T) {
	s := NewStore(t.TempDir())
	in := command.SyncVarsRequest{Revision: 1, Org: []command.SharedVar{{Name: "A", Value: "1"}}}
	if _, err := s.Apply(in); err != nil {
		t.Fatal(err)
	}
	in.Org[0].Value = "mutated-input"
	got := s.Current()
	got.Org[0].Value = "mutated-output"
	if v := s.Current().Org[0].Value; v != "1" {
		t.Fatalf("cached snapshot mutated through caller: %q", v)
	}
}

func TestStoreReadReportsAFailure(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	if _, err := s.Read(); err != nil {
		t.Errorf("before the first sync: %v", err)
	}
	path := filepath.Join(dir, "snapshot.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s = NewStore(dir)
	s.Current()
	if _, err := s.Read(); err == nil {
		t.Error("a damaged file reads as no variables")
	}
	if err := os.WriteFile(path, []byte(`{"revision":3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Read(); err != nil || got.Revision != 3 {
		t.Errorf("put right: %+v, %v", got, err)
	}
}

// ReadFile is for who must tell no snapshot from one that can't be read, and
// reads what is there now, not what the store remembers.
func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	s := NewStore(dir)
	if _, present, err := s.ReadFile(); present || err != nil {
		t.Fatalf("without a file: %v, %v", present, err)
	}
	want := command.SyncVarsRequest{Revision: 3, ServerID: "srv-1", Org: []command.SharedVar{{Name: "A", Value: "x"}}}
	if _, err := s.Apply(want); err != nil {
		t.Fatal(err)
	}
	if got, present, err := s.ReadFile(); !present || err != nil || got.Revision != 3 || got.ServerID != "srv-1" || len(got.Org) != 1 {
		t.Errorf("got %+v, %v, %v", got, present, err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, present, err := s.ReadFile(); !present || err == nil {
		t.Errorf("an empty file: %v, %v", present, err)
	}
	// Its disk may not be mounted.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "away", "snapshot.json"), path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReadFile(); err == nil {
		t.Error("a link that leads nowhere reads as no snapshot")
	}
}
