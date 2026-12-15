package execrun

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"winterflow/internal/domain/command"
)

func testRunRecord(app string, i int, status command.RunStatus) command.Run {
	return command.Run{
		RunID:     fmt.Sprintf("run-%08d", i),
		AppID:     app,
		Service:   "web",
		Argv:      []string{"echo", "hi"},
		Status:    status,
		StartedAt: time.Date(2026, 12, 14, 0, 0, i, 0, time.UTC),
		StartedBy: "user-1",
	}
}

func TestStoreRoundTripAndPrune(t *testing.T) {
	s := NewStore(t.TempDir())
	const app = "app-1"
	for i := range 25 {
		r := testRunRecord(app, i, command.RunExited)
		if err := s.Put(r); err != nil {
			t.Fatal(err)
		}
		o, err := OpenOutput(s.Dir(app), r.RunID, 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = o.Write([]byte("out"))
		_ = o.Close()
	}
	// The two running runs are the oldest: kept anyway.
	for i := 100; i < 102; i++ {
		r := testRunRecord(app, i-200, command.RunRunning)
		r.RunID = fmt.Sprintf("live-%08d", i)
		if err := s.Put(r); err != nil {
			t.Fatal(err)
		}
	}

	got, ok, err := s.Get(app, "run-00000003")
	if err != nil || !ok || got.RunID != "run-00000003" || got.Status != command.RunExited {
		t.Fatalf("Get = %+v %v %v", got, ok, err)
	}
	if _, ok, err := s.Get(app, "run-99999999"); err != nil || ok {
		t.Fatalf("Get missing = %v %v", ok, err)
	}

	list, err := s.List(app)
	if err != nil || len(list) != 27 {
		t.Fatalf("List = %d %v", len(list), err)
	}
	for i := 1; i < len(list); i++ {
		if list[i].StartedAt.After(list[i-1].StartedAt) {
			t.Fatal("List is not newest first")
		}
	}

	if err := s.Prune(app, 20); err != nil {
		t.Fatal(err)
	}
	list, err = s.List(app)
	if err != nil || len(list) != 22 {
		t.Fatalf("after Prune: %d %v", len(list), err)
	}
	live := 0
	for _, r := range list {
		if r.Status == command.RunRunning {
			live++
		}
	}
	if live != 2 {
		t.Fatalf("running kept = %d", live)
	}
	for i := range 5 {
		id := fmt.Sprintf("run-%08d", i)
		if _, ok, _ := s.Get(app, id); ok {
			t.Fatalf("%s not pruned", id)
		}
		if segs, _ := filepath.Glob(filepath.Join(s.Dir(app), id+".*")); len(segs) != 0 {
			t.Fatalf("%s files left: %v", id, segs)
		}
	}
	if segs, _ := filepath.Glob(filepath.Join(s.Dir(app), "run-00000024.*.log")); len(segs) != 1 {
		t.Fatalf("kept run's log = %v", segs)
	}

	// Modes: folders 0700, records 0600.
	for _, p := range []string{filepath.Dir(s.Dir(app)), s.Dir(app)} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", p, fi.Mode(), err)
		}
	}
	fi, err := os.Stat(filepath.Join(s.Dir(app), "run-00000024.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("record mode: %v %v", fi.Mode(), err)
	}

	if err := s.RemoveApp(app); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Dir(app)); !os.IsNotExist(err) {
		t.Fatalf("app folder left: %v", err)
	}
	if list, err := s.List(app); err != nil || len(list) != 0 {
		t.Fatalf("List after RemoveApp: %d %v", len(list), err)
	}
}

func TestStoreListToleratesStrayFiles(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.Put(testRunRecord("a", 1, command.RunExited)); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(testRunRecord("b", 2, command.RunRunning)); err != nil {
		t.Fatal(err)
	}
	dir := s.Dir("a")
	for name, body := range map[string]string{
		"run-broken1.json":        "{not json",
		"notes.txt":               "x",
		"bad.name.json":           "{}",
		"run-00000001.0.log":      "out",
		"run-00000009.json.tmp12": "{}",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.List("a")
	if err != nil || len(list) != 1 || list[0].RunID != "run-00000001" {
		t.Fatalf("List = %+v %v", list, err)
	}
	// A stray file in the exec folder itself is ignored too.
	if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "stray"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	all, err := s.All()
	if err != nil || len(all) != 2 {
		t.Fatalf("All = %d %v", len(all), err)
	}
	old := filepath.Join(dir, "run-00000009.json.tmp12")
	past := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(dir, "run-00000008.json.tmp34")
	if err := os.WriteFile(fresh, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune("a", 0); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.List("a"); len(list) != 0 {
		t.Fatalf("Prune(0) left %d", len(list))
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("stale temp file kept: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh temp file removed: %v", err)
	}
	if all, err := NewStore(t.TempDir()).All(); err != nil || len(all) != 0 {
		t.Fatalf("All on empty = %d %v", len(all), err)
	}
}

func TestStoreRejectsBadIDs(t *testing.T) {
	s := NewStore(t.TempDir())
	bad := testRunRecord("../x", 1, command.RunExited)
	if err := s.Put(bad); err == nil {
		t.Fatal("Put accepted a bad app id")
	}
	bad = testRunRecord("app", 1, command.RunExited)
	bad.RunID = "../x"
	if err := s.Put(bad); err == nil {
		t.Fatal("Put accepted a bad run id")
	}
	if _, _, err := s.Get("../x", "run-00000001"); err == nil {
		t.Fatal("Get accepted a bad app id")
	}
	if _, _, err := s.Get("app", "../x"); err == nil {
		t.Fatal("Get accepted a bad run id")
	}
	if _, err := s.List("../x"); err == nil {
		t.Fatal("List accepted a bad app id")
	}
	if err := s.Prune("../x", 1); err == nil {
		t.Fatal("Prune accepted a bad app id")
	}
	if err := s.RemoveApp("../x"); err == nil {
		t.Fatal("RemoveApp accepted a bad app id")
	}
	if err := s.RemoveApp(".."); err == nil {
		t.Fatal("RemoveApp accepted ..")
	}
}
