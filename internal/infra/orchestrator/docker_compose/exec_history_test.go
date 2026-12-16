package dockercompose

import (
	"context"
	"errors"
	"sync"
	"testing"

	"winterflow/internal/domain/command"
)

// The status report carries the run registry's revision, from memory, on
// both of its paths; without a registry it carries none.
func TestStatusReportRunsRev(t *testing.T) {
	ctx := context.Background()

	off := newTestRepo(t)
	if resp, err := off.StatusReport(ctx); err != nil || resp.RunsRev != nil {
		t.Fatalf("exec off: %+v %v", resp, err)
	}

	// No apps folder yet.
	empty := newTestRepo(t)
	life, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	empty.useExecEngine(life, &execEngine{execs: map[string]*fakeExec{}, byRun: map[string]*fakeExec{}}, nil)
	empty.exec.Sweep(life)
	if resp, err := empty.StatusReport(ctx); err != nil || resp.RunsRev == nil || *resp.RunsRev != empty.exec.Rev() {
		t.Fatalf("no apps: %+v %v", resp, err)
	}

	r := newTestRepo(t)
	if _, err := saveConfig(t, r, "app-1", execCompose, plainConfig); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var evs []command.ExecRunEvent
	r.OnExecChange(func(ev command.ExecRunEvent) {
		mu.Lock()
		evs = append(evs, ev)
		mu.Unlock()
	})
	life2, cancel2 := context.WithCancel(ctx)
	eng := &execEngine{execs: map[string]*fakeExec{}, byRun: map[string]*fakeExec{}}
	r.useExecEngine(life2, eng, eng.kill)
	r.exec.Sweep(life2)
	t.Cleanup(func() {
		for _, run := range r.exec.Live() {
			eng.exit(run.RunID, 0)
		}
		waitFor(t, func() bool { return len(r.exec.Live()) == 0 })
		cancel2()
	})
	if _, err := r.ExecApp(ctx, declared("run-0001")); err != nil {
		t.Fatal(err)
	}
	eng.exit("run-0001", 0)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(evs) == 2 })
	stubDockerApp(t, "app-1", "running", 0)
	resp, err := r.StatusReport(ctx)
	if err != nil || resp.RunsRev == nil {
		t.Fatalf("report %+v %v", resp, err)
	}
	mu.Lock()
	last := evs[len(evs)-1].Rev
	mu.Unlock()
	if *resp.RunsRev != last || last.Seq != 2 {
		t.Fatalf("report rev %+v, last event %+v", *resp.RunsRev, last)
	}

	// exec.history answers the run with the same revision.
	h, err := r.ExecHistory(ctx, command.ExecHistoryRequest{})
	if err != nil || h.Rev != last || len(h.Runs) != 1 || h.Runs[0].Status != command.RunExited {
		t.Fatalf("history %+v %v", h, err)
	}
}

// With app commands off the status report and exec.history carry the same
// revision, of an epoch new at every start, and no run: the API then ends
// the runs it still has as live.
func TestExecOffRevision(t *testing.T) {
	seen := map[string]bool{}
	for range 2 {
		r := newTestRepo(t)
		if r.runsRev() != nil {
			t.Fatal("a revision before EnableExec")
		}
		r.enableExec(context.Background(), func() (string, error) { return "", errors.New("docker is down") })
		rev := r.runsRev()
		if rev == nil || rev.Epoch == "" || seen[rev.Epoch] {
			t.Fatalf("revision %+v, seen %v", rev, seen)
		}
		seen[rev.Epoch] = true
		h, err := r.ExecHistory(context.Background(), command.ExecHistoryRequest{})
		if err != nil || h.Rev != *rev || h.Runs == nil || len(h.Runs) != 0 || h.Live == nil || len(h.Live) != 0 || h.NextCursor != "" {
			t.Fatalf("history %+v %v", h, err)
		}
	}
}

// Before EnableExec exec.history answers an empty first page, and refuses
// a cursor.
func TestExecHistoryOff(t *testing.T) {
	r := newTestRepo(t)
	h, err := r.ExecHistory(context.Background(), command.ExecHistoryRequest{})
	if err != nil || h.Runs == nil || len(h.Runs) != 0 || h.Live == nil || h.Rev != (command.RunsRev{}) || h.NextCursor != "" {
		t.Fatalf("history %+v %v", h, err)
	}
	if _, err := r.ExecHistory(context.Background(), command.ExecHistoryRequest{Cursor: "abc"}); err == nil {
		t.Fatal("a cursor was taken with exec off")
	}
}
