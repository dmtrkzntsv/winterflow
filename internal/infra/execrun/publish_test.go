package execrun

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
)

// events records what a registry publishes.
type events struct {
	mu  sync.Mutex
	evs []command.ExecRunEvent
}

func (e *events) add(ev command.ExecRunEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.evs = append(e.evs, ev)
}

func (e *events) all() []command.ExecRunEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.evs)
}

// listening is a harness whose registry publishes into an events, set
// before the sweep (the harness's sweep runs only when asked).
func listening(t *testing.T, dir string) (*harness, *events) {
	t.Helper()
	h := newHarness(t, dir, false)
	ev := &events{}
	h.g.OnChange(ev.add)
	return h, ev
}

func TestChangesCarryConsecutiveRevs(t *testing.T) {
	h, ev := listening(t, "")
	h.g.Sweep(context.Background())
	if rev := h.g.Rev(); rev.Epoch == "" || rev.Seq != 0 {
		t.Fatalf("fresh rev %+v", rev)
	}
	in := input("app-1", runA)
	in.Run.Argv = []string{"sh", "-c", strings.Repeat("x", 600)}
	in.Argv = in.Run.Argv
	h.start(t, in)
	h.eng.exit(t, runA, 0)
	h.waitStatus(t, "app-1", runA, command.RunExited)

	got := ev.all()
	if len(got) != 2 {
		t.Fatalf("%d events: %+v", len(got), got)
	}
	epoch := h.g.Rev().Epoch
	for i, e := range got {
		if e.Rev.Epoch != epoch || e.Rev.Seq != int64(i+1) {
			t.Fatalf("event %d rev %+v, epoch %s", i, e.Rev, epoch)
		}
		if e.Run.ContainerID != "" || e.Run.ExecID != "" || !e.Run.ArgvTruncated {
			t.Fatalf("event %d not listed: %+v", i, e.Run)
		}
	}
	if got[0].Run.Status != command.RunRunning || got[0].Run.EndedAt != nil {
		t.Fatalf("first event %+v", got[0].Run)
	}
	if got[1].Run.Status != command.RunExited || got[1].Run.EndedAt == nil || got[1].Run.ExitCode == nil {
		t.Fatalf("second event %+v", got[1].Run)
	}
	if !got[0].Run.StartedAt.Equal(got[1].Run.StartedAt) {
		t.Fatal("one execution, two start times")
	}

	// A failed start is no change.
	h.eng.mu.Lock()
	h.eng.createErr = errors.New("no such user")
	h.eng.mu.Unlock()
	if _, err := h.g.Start(context.Background(), input("app-1", runB)); err == nil {
		t.Fatal("start succeeded")
	}
	if n := len(ev.all()); n != 2 || h.g.Rev().Seq != 2 {
		t.Fatalf("a failed start counted: %d events, rev %+v", n, h.g.Rev())
	}

	// Another registry (the agent's next start) has another epoch.
	other := newHarness(t, "", true)
	if other.g.Rev().Epoch == epoch {
		t.Fatal("two registries share an epoch")
	}
}

// A run the sweep adopts and one it ends lost are both changes; one that
// never started is not.
func TestSweepPublishes(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	put := func(run, execID string) {
		t.Helper()
		if err := store.Put(command.Run{RunID: run, AppID: "app-1", Service: "web", Argv: []string{"x"},
			Status: command.RunRunning, ContainerID: "ctr-1", ExecID: execID, StartedAt: time.Now(),
			TimeoutSeconds: 300}); err != nil {
			t.Fatal(err)
		}
	}
	put("run-live0001", "exec-live")
	put("run-ended001", "exec-ended")
	if err := store.Put(command.Run{RunID: "run-noexec01", AppID: "app-1", Service: "web", Argv: []string{"x"},
		Status: command.RunStarting, ContainerID: "ctr-1", StartedAt: time.Now(), TimeoutSeconds: 300}); err != nil {
		t.Fatal(err)
	}
	h, ev := listening(t, dir)
	h.eng.mu.Lock()
	h.eng.procs["exec-live"] = &fakeProc{id: "exec-live", streamEnd: make(chan struct{}),
		state: dockerapi.ExecState{Found: true, Running: true}}
	two := 2
	h.eng.procs["exec-ended"] = &fakeProc{id: "exec-ended", streamEnd: make(chan struct{}),
		state: dockerapi.ExecState{Found: true, ExitCode: &two}}
	h.eng.mu.Unlock()
	h.kill.act = func(_ int, _, run string) (bool, error) { return run == "run-ended001", nil }
	h.g.Sweep(context.Background())

	got := map[string]command.Run{}
	for _, e := range ev.all() {
		got[e.Run.RunID] = e.Run
	}
	if len(got) != 2 || h.g.Rev().Seq != 2 {
		t.Fatalf("events %+v, rev %+v", got, h.g.Rev())
	}
	if r := got["run-live0001"]; r.Status != command.RunRunning {
		t.Fatalf("adopted %+v", r)
	}
	if r := got["run-ended001"]; r.Status != command.RunLost || r.EndedAt == nil || r.ExitCode == nil {
		t.Fatalf("lost %+v", r)
	}
}

// page reads every history page from the first.
func allPages(t *testing.T, g *Registry) []command.ExecHistoryResponse {
	t.Helper()
	var pages []command.ExecHistoryResponse
	cursor := ""
	for range 100 {
		p, err := g.History(cursor)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, p)
		if p.NextCursor == "" {
			return pages
		}
		cursor = p.NextCursor
	}
	t.Fatal("history never ends")
	return nil
}

func historyHarness(t *testing.T, pageMax int) *harness {
	t.Helper()
	h := newHarnessWith(t, "", true, func() {
		saved := historyPageMax
		historyPageMax = pageMax
		t.Cleanup(func() { historyPageMax = saved })
	})
	return h
}

// runEnded starts and ends a run of app.
func runEnded(t *testing.T, h *harness, app, run string, code int) {
	t.Helper()
	h.start(t, input(app, run))
	h.eng.exit(t, run, code)
	h.waitStatus(t, app, run, command.RunExited)
}

func TestHistoryPages(t *testing.T) {
	const pageMax = 2000
	h := historyHarness(t, pageMax)
	runEnded(t, h, "app-a", "run-a0000001", 0)
	runEnded(t, h, "app-a", "run-a0000002", 1)
	runEnded(t, h, "app-a", "run-a0000003", 2)
	runEnded(t, h, "app-b", "run-b0000001", 0)
	h.start(t, input("app-b", "run-b0000002")) // live
	runEnded(t, h, "app-c", "run-c0000001", 0)
	h.eng.mu.Lock()
	h.eng.createErr = errors.New("no such user")
	h.eng.mu.Unlock()
	if _, err := h.g.Start(context.Background(), input("app-c", "run-cfailed1")); err == nil {
		t.Fatal("start succeeded")
	}
	h.eng.mu.Lock()
	h.eng.createErr = nil
	h.eng.mu.Unlock()
	// A run still starting is left out, of the live runs too.
	h.eng.startHook = func(ctx context.Context, _ *fakeProc, _ io.Writer, _ func()) error {
		<-ctx.Done()
		return ctx.Err()
	}
	sctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	if r, err := h.g.Start(sctx, input("app-c", "run-cstart01")); err != nil || r.Status != command.RunStarting {
		t.Fatalf("starting run %+v %v", r, err)
	}
	cancel()

	pages := allPages(t, h.g)
	if len(pages) < 2 {
		t.Fatalf("%d pages: the cap did not cut", len(pages))
	}
	var ids []string
	fuller := 0
	for i, p := range pages {
		if len(p.Runs) == 0 {
			t.Fatalf("page %d is empty", i)
		}
		if b, _ := json.Marshal(p); len(b) > pageMax {
			t.Fatalf("page %d is %d bytes encoded", i, len(b))
		}
		if len(p.Runs) > 1 {
			fuller++
		}
		if (i == 0) != (p.Rev.Epoch != "") || (i > 0 && p.Live != nil) {
			t.Fatalf("page %d rev %+v live %v", i, p.Rev, p.Live)
		}
		for _, r := range p.Runs {
			if r.ContainerID != "" || r.ExecID != "" || r.StartFailed {
				t.Fatalf("record %+v", r)
			}
			if ended(r.Status) && r.EndedAt == nil {
				t.Fatalf("ended without ended_at: %+v", r)
			}
			ids = append(ids, r.RunID)
		}
	}
	if fuller == 0 {
		t.Fatal("no page holds two records")
	}
	want := []string{"run-a0000003", "run-a0000002", "run-a0000001", "run-b0000002", "run-b0000001", "run-c0000001"}
	if !slices.Equal(ids, want) {
		t.Fatalf("records %v, want %v", ids, want)
	}
	first := pages[0]
	if first.Rev != h.g.Rev() || len(first.Live) != 1 || first.Live[0].RunID != "run-b0000002" ||
		first.Live[0].AppID != "app-b" || first.Live[0].StartedAt.IsZero() {
		t.Fatalf("first page rev %+v live %+v", first.Rev, first.Live)
	}

	// The cursor's own record pruned between two pages changes nothing.
	p1, err := h.g.History("")
	if err != nil || p1.NextCursor == "" {
		t.Fatalf("page %+v %v", p1, err)
	}
	last := p1.Runs[len(p1.Runs)-1]
	if err := os.Remove(h.store.recordPath(last.AppID, last.RunID)); err != nil {
		t.Fatal(err)
	}
	rest := []string{}
	for _, r := range p1.Runs {
		rest = append(rest, r.RunID)
	}
	for cursor := p1.NextCursor; cursor != ""; {
		p, err := h.g.History(cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Runs {
			rest = append(rest, r.RunID)
		}
		cursor = p.NextCursor
	}
	if !slices.Equal(rest, want) {
		t.Fatalf("after a prune %v, want %v", rest, want)
	}

	// A cursor of another registry (an earlier agent start) is refused.
	other := historyHarness(t, pageMax)
	if _, err := other.g.History(p1.NextCursor); !errors.Is(err, ErrHistoryRestart) {
		t.Fatalf("another epoch's cursor: %v", err)
	}
	if _, err := h.g.History("not a cursor"); err == nil {
		t.Fatal("a broken cursor was taken")
	}
}

// A page always holds one record, however small the cap.
func TestHistoryPageHoldsOne(t *testing.T) {
	h := historyHarness(t, 10)
	runEnded(t, h, "app-a", "run-a0000001", 0)
	runEnded(t, h, "app-a", "run-a0000002", 0)
	pages := allPages(t, h.g)
	if len(pages) != 2 || len(pages[0].Runs) != 1 || len(pages[1].Runs) != 1 {
		t.Fatalf("pages %+v", pages)
	}
}

func TestHistoryVariableCuts(t *testing.T) {
	h := newHarness(t, "", true)
	in := input("app-1", runA)
	for i := range 20 {
		in.Run.Variables = append(in.Run.Variables, command.RunVariable{
			Name: "V" + string(rune('A'+i)), Value: strings.Repeat("é", 150),
		})
	}
	in.Run.Variables = append(in.Run.Variables, command.RunVariable{Name: "PASS", Secret: true})
	in.Run.UsesSecret = true
	in.Run.Argv = []string{"sh", "-c", strings.Repeat("y", 700)}
	h.start(t, in)
	p, err := h.g.History("")
	if err != nil || len(p.Runs) != 1 {
		t.Fatalf("history %+v %v", p, err)
	}
	r := p.Runs[0]
	if r.UsesSecret || r.ContainerID != "" || r.ExecID != "" || !r.ArgvTruncated || len(r.Variables) != 21 {
		t.Fatalf("record %+v", r)
	}
	total := 0
	for _, v := range r.Variables {
		if len(v.Value) > 256 || !utf8.ValidString(v.Value) {
			t.Fatalf("%s is %d bytes", v.Name, len(v.Value))
		}
		total += len(v.Value)
	}
	if total > 2048 || total == 0 {
		t.Fatalf("values are %d bytes", total)
	}
}

func TestHistoryAfterSweep(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	for run, execID := range map[string]string{"run-live0001": "exec-live", "run-gone0001": "exec-gone"} {
		if err := store.Put(command.Run{RunID: run, AppID: "app-1", Service: "web", Argv: []string{"x"},
			Status: command.RunRunning, ContainerID: "ctr-1", ExecID: execID, StartedAt: time.Now(),
			TimeoutSeconds: 300}); err != nil {
			t.Fatal(err)
		}
	}
	h := newHarness(t, dir, false)
	h.eng.mu.Lock()
	h.eng.procs["exec-live"] = &fakeProc{id: "exec-live", streamEnd: make(chan struct{}),
		state: dockerapi.ExecState{Found: true, Running: true}}
	h.eng.mu.Unlock()
	h.kill.act = func(_ int, _, run string) (bool, error) { return run == "run-gone0001", nil }

	type answer struct {
		p   command.ExecHistoryResponse
		err error
	}
	done := make(chan answer, 1)
	go func() {
		p, err := h.g.History("")
		done <- answer{p, err}
	}()
	select {
	case a := <-done:
		t.Fatalf("history answered before the sweep: %+v %v", a.p, a.err)
	case <-time.After(50 * time.Millisecond):
	}
	h.g.Sweep(context.Background())
	a := <-done
	if a.err != nil {
		t.Fatal(a.err)
	}
	status := map[string]command.Run{}
	for _, r := range a.p.Runs {
		status[r.RunID] = r
	}
	if r := status["run-gone0001"]; r.Status != command.RunLost || r.EndedAt == nil {
		t.Fatalf("swept %+v", r)
	}
	if r := status["run-live0001"]; r.Status != command.RunRunning {
		t.Fatalf("adopted %+v", r)
	}
	if len(a.p.Live) != 1 || a.p.Live[0].RunID != "run-live0001" || a.p.Rev.Seq != 2 {
		t.Fatalf("live %+v rev %+v", a.p.Live, a.p.Rev)
	}
}

// A record that reads live on disk but is no longer tracked is read again:
// a failed reread fails the page (left out, the run could be marked lost),
// a record that is simply gone is left out.
func TestHistoryRereadFails(t *testing.T) {
	h := newHarness(t, "", true)
	if err := h.store.Put(command.Run{RunID: runA, AppID: "app-1", Service: "web", Argv: []string{"x"},
		Status: command.RunRunning, StartedAt: time.Now(), TimeoutSeconds: 300}); err != nil {
		t.Fatal(err)
	}
	h.g.reread = func(string, string) (command.Run, bool, error) {
		return command.Run{}, false, errors.New("disk read failed")
	}
	if p, err := h.g.History(""); err == nil {
		t.Fatalf("history %+v, want an error", p)
	}
	h.g.reread = func(string, string) (command.Run, bool, error) { return command.Run{}, false, nil }
	p, err := h.g.History("")
	if err != nil || len(p.Runs) != 0 {
		t.Fatalf("history %+v %v, want no runs", p, err)
	}
}

// An ended run whose final record could not be written is in the history
// as ended, from memory.
func TestHistoryHasUnsavedRecords(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	h := newHarness(t, "", true)
	h.start(t, input("app-1", runA))
	h.g.mu.Lock()
	lv := h.g.runs[runKey{"app-1", runA}]
	h.g.mu.Unlock()
	dir := h.store.Dir("app-1")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	h.eng.exit(t, runA, 0)
	<-lv.done
	p, err := h.g.History("")
	if err != nil || len(p.Runs) != 1 || p.Runs[0].Status != command.RunExited || p.Runs[0].EndedAt == nil {
		t.Fatalf("history %+v %v", p, err)
	}
	if len(p.Live) != 0 {
		t.Fatalf("live %+v", p.Live)
	}
}
