package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"winterflow/internal/domain/backup/recipe"
	"winterflow/internal/domain/command"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
)

// A delete that fails and keeps the app leaves its backups as they were: the
// runs it stopped are no attempts, and the app can be backed up at once.
func TestDeletingAppThatStays(t *testing.T) {
	e := newEngine(planned("app-1", "db", recipe.TypeSQLite, true, "5m"), planned("app-1", "media", recipe.TypeFiles, true, recipe.Manual))
	s, clock, dir := start(t, e)
	idle(t, clock)
	if o := outcome(t, s.RunNow("app-1", "db")); o.Err != nil {
		t.Fatal(o.Err)
	}
	idle(t, clock)
	stateFile := filepath.Join(dir, "backups", "state.json")
	before, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	ran(t, e)

	e.mu.Lock()
	e.block, e.exitDelay = make(chan struct{}), 50*time.Millisecond
	e.mu.Unlock()
	clock.Advance(time.Minute)
	running, queued := s.RunNow("app-1", "db"), s.RunNow("app-1", "media")
	ran(t, e)
	done := s.Deleting("app-1")
	if got := e.exits.Load(); got != 2 {
		t.Fatalf("Deleting returned before the run did (exits = %d)", got)
	}
	if o := outcome(t, running); o.Err == nil {
		t.Fatal("the run was not stopped")
	}
	if o := outcome(t, queued); !errors.Is(o.Err, errDeleting) {
		t.Fatalf("the queued one = %+v", o)
	}
	e.mu.Lock()
	e.block = nil
	e.mu.Unlock()
	// However long the delete takes, nothing of the app runs.
	clock.Advance(2 * tombstoneTTL)
	s.Reload()
	noRun(t, e)
	for _, ch := range []<-chan Outcome{s.RunNow("app-1", "media"), s.Restore("app-1", "db", "20261011T120000Z-manual")} {
		if o := outcome(t, ch); !errors.Is(o.Err, errDeleting) {
			t.Fatalf("during the delete = %+v", o)
		}
	}
	if after, _ := os.ReadFile(stateFile); string(after) != string(before) {
		t.Errorf("state was\n%s\nand is\n%s", before, after)
	}
	if h := s.Health("app-1", clock.Now(), nil); len(h) != 2 || h[0].LastSuccess != t0.Unix() || h[0].LastError != "" {
		t.Errorf("health = %+v", h)
	}

	done(false)
	// Its schedule went on meanwhile.
	if j := ran(t, e); j.AppID != "app-1" || j.Backup != "db" || j.Kind != command.PointScheduled {
		t.Fatalf("run = %+v", j)
	}
	if o := outcome(t, s.RunNow("app-1", "media")); o.Err != nil {
		t.Fatalf("after the failed delete: %v", o.Err)
	}
	if o := outcome(t, s.Restore("app-1", "db", "20261011T120000Z-manual")); o.Err != nil {
		t.Fatalf("restore after the failed delete: %v", o.Err)
	}
}

// One that is gone takes its state with it.
func TestDeletingAppThatIsGone(t *testing.T) {
	e := &gateEngine{fakeEngine: newEngine(planned("app-1", "db", recipe.TypeSQLite, true, recipe.Manual)),
		entered: make(chan struct{}), release: make(chan struct{})}
	dir := t.TempDir()
	s, clock := startOn(t, e, dir)
	idle(t, clock)
	if o := outcome(t, s.RunNow("app-1", "db")); o.Err != nil {
		t.Fatal(o.Err)
	}
	// This engine lists the app for ever: the read after the delete waits.
	e.gate.Store(true)
	defer func() {
		<-e.entered
		e.gate.Store(false)
		e.release <- struct{}{}
	}()
	s.Deleting("app-1")(true)
	if h := s.Health("app-1", clock.Now(), nil); len(h) != 0 {
		t.Errorf("health = %+v", h)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "backups", "state.json")); string(raw) != "{}" {
		t.Errorf("state = %s", raw)
	}
	if o := outcome(t, s.RunNow("app-1", "db")); !errors.Is(o.Err, errDeleting) {
		t.Errorf("afterwards = %+v", o)
	}
}

// Two deletes of one app: the first one's failure does not open it to runs
// while the second still removes its volumes, nor does a failure once it is gone.
func TestDeletingTwice(t *testing.T) {
	e := newEngine(planned("app-1", "db", recipe.TypeSQLite, true, recipe.Manual))
	s, clock, _ := start(t, e)
	idle(t, clock)
	blocked := func() bool { return errors.Is(outcome(t, s.RunNow("app-1", "db")).Err, errDeleting) }
	first, second := s.Deleting("app-1"), s.Deleting("app-1")
	first(false)
	if !blocked() {
		t.Error("open while the second delete goes on")
	}
	second(false)
	if blocked() {
		t.Error("still blocked")
	}
	first, second = s.Deleting("app-1"), s.Deleting("app-1")
	first(true)
	second(false)
	if !blocked() {
		t.Error("a deleted app is open")
	}
}

// A restore the delete stopped leaves the app alone; it is its cause that
// says so.
func TestDeletingStopsARestore(t *testing.T) {
	e := newEngine(planned("app-1", "db", recipe.TypeSQLite, true, recipe.Manual))
	e.block = make(chan struct{})
	s, clock, _ := start(t, e)
	idle(t, clock)
	s.Restore("app-1", "db", "20261011T120000Z-manual")
	restored(t, e)
	s.Deleting("app-1")
	if c := restored(t, e); !errors.Is(c.cause, dockercompose.ErrAppDeleted) {
		t.Fatalf("cause = %v", c.cause)
	}
}
