package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// storedID is the server id in the hub.json of a's store, as it is there.
func storedID(t *testing.T, path string) any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f["server_id"]
}

// enrolledFile writes the hub.json that enrolling as id leaves.
func enrolledFile(t *testing.T, path, id string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(`{"host":"env-hub","port":"50051","fingerprints":["`+fpA+`"],"pinned":true,"server_id":"`+id+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The server id is enrolling's, and whatever the agent writes later keeps it:
// without the certificate it is the only place that has it.
func TestHubMoveKeepsTheServerID(t *testing.T) {
	a, _, ctx, cancel := migrating(t, "hub-b:50051", true)
	enrolledFile(t, a.hubStore.path, "srv-1")
	dials := 0
	a.bringUp = func(context.Context) (<-chan struct{}, func() error, error) {
		if dials++; dials > 1 {
			cancel()
			return nil, nil, errors.New("script over")
		}
		return nil, nil, status.Error(codes.FailedPrecondition, "draining")
	}
	if err := a.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if host, _, _, _ := NewHubStore(filepath.Dir(a.hubStore.path)).Load(); host != "hub-b" {
		t.Fatalf("not moved: %q", host)
	}
	if id := storedID(t, a.hubStore.path); id != "srv-1" {
		t.Errorf("server id after a move: %v", id)
	}
}

func TestPinRefreshKeepsTheServerID(t *testing.T) {
	a, api, ctx, cancel := migrating(t, "env-hub:50051", false)
	enrolledFile(t, a.hubStore.path, "srv-1")
	a.seenFP = fpA
	api.setFingerprints([]string{fpA, fpB})
	refreshing(t, a, api, ctx, cancel, 2, false)
	if _, _, fps, _ := NewHubStore(filepath.Dir(a.hubStore.path)).Load(); len(fps) != 2 {
		t.Fatalf("not refreshed: %v", fps)
	}
	if id := storedID(t, a.hubStore.path); id != "srv-1" {
		t.Errorf("server id after a refresh: %v", id)
	}
}

// An agent that still runs while its server is connected again must not put the
// earlier id back, nor one where an older release enrolled and wrote none. One
// that finds no file to read writes the id it knows.
func TestRunningAgentKeepsTheNewServerID(t *testing.T) {
	path := HubFilePath(t.TempDir())
	enrolledFile(t, path, "srv-1")
	s := NewHubStore(filepath.Dir(path))
	save := func(want any) {
		t.Helper()
		if err := s.Save("hub-c", "1", nil); err != nil {
			t.Fatal(err)
		}
		if id := storedID(t, path); id != want {
			t.Errorf("server id = %v, want %v", id, want)
		}
	}
	save("srv-1")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	save("srv-1")
	enrolledFile(t, path, "srv-2")
	save("srv-2")
	if err := os.WriteFile(path, []byte(`{"host":"h","port":"1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	save(nil)
}

// An odd id costs the agent nothing but the id.
func TestOddServerIDKeepsTheHub(t *testing.T) {
	path := HubFilePath(t.TempDir())
	if err := os.WriteFile(path, []byte(`{"server_id":7,"host":"h","port":"1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if host, _, _, ok := NewHubStore(filepath.Dir(path)).Load(); !ok || host != "h" {
		t.Errorf("hub = %q, %v", host, ok)
	}
}
