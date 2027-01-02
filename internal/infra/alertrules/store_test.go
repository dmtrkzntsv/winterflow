package alertrules

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"winterflow/internal/domain/command"
)

func snapshot(server string, rev int64, rules ...string) command.AlertsSyncRequest {
	s := command.AlertsSyncRequest{Revision: rev, ServerID: server, Rules: []command.AlertRuleCopy{}, Overrides: []command.AlertOverrideCopy{}}
	for _, id := range rules {
		s.Rules = append(s.Rules, command.AlertRuleCopy{ID: id, TargetKind: "server", Metric: "cpu", Threshold: 90, DurationMinutes: 5, Enabled: true})
	}
	return s
}

func apply(t *testing.T, s *Store, snap command.AlertsSyncRequest, want bool) {
	t.Helper()
	if stored, err := s.Apply(snap); err != nil || stored != want {
		t.Fatalf("apply %s@%d: stored %v, %v; want %v", snap.ServerID, snap.Revision, stored, err, want)
	}
}

func holds(t *testing.T, s *Store, want command.AlertsSyncRequest) {
	t.Helper()
	if got, ok, err := s.Read(); err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("read = %+v, %v, %v; want %+v", got, ok, err, want)
	}
}

func TestStoreKeepsTheSnapshot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "alerts")
	s := New(dir)
	if _, ok, err := s.Read(); ok || err != nil {
		t.Fatalf("nothing stored: %v, %v", ok, err)
	}
	minutes, threshold := 3, 75.5
	snap := snapshot("srv-1", 4, "r1")
	snap.Overrides = append(snap.Overrides, command.AlertOverrideCopy{RuleID: "r1", AppID: "a1", DurationMinutes: &minutes, Threshold: &threshold})
	apply(t, s, snap, true)
	holds(t, New(dir), snap) // after a restart
	fi, err := os.Stat(filepath.Join(dir, "snapshot.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v, %v", fi, err)
	}
}

func TestOlderSnapshotIsIgnoredOfTheSameServer(t *testing.T) {
	s := New(t.TempDir())
	apply(t, s, snapshot("srv-1", 7, "r1"), true)
	apply(t, s, snapshot("srv-1", 6, "r2"), false)
	holds(t, s, snapshot("srv-1", 7, "r1"))
	apply(t, s, snapshot("srv-1", 7, "r3"), true) // as new as the stored one
	// Another server id's revisions have nothing to do with these.
	apply(t, s, snapshot("srv-2", 2, "r4"), true)
	holds(t, s, snapshot("srv-2", 2, "r4"))
}

func TestRevisionIsThisServersOnly(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if got := s.Revision("srv-1"); got != 0 {
		t.Fatalf("revision of nothing = %d", got)
	}
	apply(t, s, snapshot("srv-1", 7), true)
	if got := s.Revision("srv-1"); got != 7 {
		t.Fatalf("revision = %d", got)
	}
	for _, other := range []string{"srv-2", ""} {
		if got := s.Revision(other); got != 0 {
			t.Fatalf("revision for %q = %d", other, got)
		}
	}
}

// A file that can't be read is said so, and the next snapshot takes its place.
func TestUnreadableSnapshotIsReplaced(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), []byte(`{"revision":9,`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Read(); ok || err == nil {
		t.Fatalf("broken file: %v, %v", ok, err)
	}
	if got := s.Revision("srv-1"); got != 0 {
		t.Fatalf("revision of a broken file = %d", got)
	}
	apply(t, s, snapshot("srv-1", 2, "r1"), true)
	holds(t, s, snapshot("srv-1", 2, "r1"))
}

func TestOnChange(t *testing.T) {
	s := New(t.TempDir())
	apply(t, s, snapshot("srv-1", 1), true) // nobody listens
	var seen []int64
	listen := func() {
		snap, _, _ := s.Read() // the listener may read
		seen = append(seen, snap.Revision)
	}
	s.OnChange(listen)
	apply(t, s, snapshot("srv-1", 3), true)
	apply(t, s, snapshot("srv-1", 2), false)
	s.OnChange(nil)
	apply(t, s, snapshot("srv-1", 4), true)
	if !reflect.DeepEqual(seen, []int64{3}) {
		t.Fatalf("heard of %v", seen)
	}
}
