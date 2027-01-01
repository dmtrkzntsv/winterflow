package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// Written by root, hub.json must be readable by the service that owns the
// folder: without reading it the service does not start.
func TestHubStoreMatchesTheOwner(t *testing.T) {
	match := matchOwner
	t.Cleanup(func() { matchOwner = match })
	var matched string
	matchOwner = func(f *os.File) error { matched = f.Name(); return nil }
	dir := t.TempDir()
	if err := NewHubStore(dir).Save("hub.example.com", "1", nil); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(matched) != dir {
		t.Errorf("the owner was set for %q", matched)
	}
	// Before it has its name, so that nobody finds it unreadable.
	if _, err := os.Stat(matched); err == nil || matched == HubFilePath(dir) {
		t.Errorf("%q is not the file that was renamed", matched)
	}
}
