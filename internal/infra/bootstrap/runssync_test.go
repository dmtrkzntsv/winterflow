package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/usecase/hubs"
	"winterflow/internal/infra/db/dbtest"
	commandrunrepo "winterflow/internal/infra/db/repository/commandrun"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/dispatch"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

var (
	rsOrg  = dbtest.ID(1)
	rsSrv  = dbtest.ID(11)
	rsApp  = dbtest.ID(21)
	rsGone = dbtest.ID(29) // no such app
	rsUser = dbtest.ID(31)
	// rsT0 has nanoseconds: older agent records keep them.
	rsT0 = time.Date(2026, 12, 15, 10, 0, 0, 123456789, time.UTC)
)

const (
	epochE = "epoch-e"
	epochF = "epoch-f"
)

func rev(epoch string, seq int64) command.RunsRev { return command.RunsRev{Epoch: epoch, Seq: seq} }

func liveRun(appID, runID string, start time.Time) command.Run {
	return command.Run{RunID: runID, AppID: appID, Service: "web", Argv: []string{"echo", "hi"},
		Status: command.RunRunning, StartedAt: start, TimeoutSeconds: 300, StartedBy: "ui:ana@example.com"}
}

func endedRun(r command.Run) command.Run {
	end, code := r.StartedAt.Add(2*time.Second), 0
	r.Status, r.EndedAt, r.ExitCode = command.RunExited, &end, &code
	return r
}

func runKey(r command.Run) command.RunKey {
	return command.RunKey{AppID: r.AppID, RunID: r.RunID, StartedAt: r.StartedAt}
}

// runsClock is the test's clock.
type runsClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *runsClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *runsClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// historyAnswer answers one exec.history page: ok false sends no answer,
// errText an error answer.
type historyAnswer func(ctx context.Context, cursor string) (resp command.ExecHistoryResponse, errText string, ok bool)

// historyAgent is a dispatcher that answers exec.history as told.
type historyAgent struct {
	mu      sync.Mutex
	answer  historyAnswer
	cursors []string
	err     error // a dispatch that fails
}

func (a *historyAgent) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	req := in.Payload.(command.ExecHistoryRequest)
	a.mu.Lock()
	a.cursors = append(a.cursors, req.Cursor)
	answer, err := a.answer, a.err
	a.mu.Unlock()
	if err != nil {
		return "", err
	}
	resp, errText, ok := answer(ctx, req.Cursor)
	switch {
	case !ok:
	case errText != "":
		in.OnResult(port.CommandResult{Error: errText})
	default:
		b, _ := json.Marshal(resp)
		in.OnResult(port.CommandResult{Success: true, Payload: b})
	}
	return "req", nil
}

// fail makes every dispatch fail with err.
func (a *historyAgent) fail(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.err = err
}

func (a *historyAgent) set(f historyAnswer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.answer = f
}

// asked is how many pages were asked for.
func (a *historyAgent) asked() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.cursors)
}

// onePage answers a history of one page.
// It is called by concurrent catch-ups, so it only reads what it captured.
func onePage(at command.RunsRev, live []command.RunKey, runs ...command.Run) historyAnswer {
	if live == nil {
		live = []command.RunKey{}
	}
	return func(context.Context, string) (command.ExecHistoryResponse, string, bool) {
		return command.ExecHistoryResponse{Runs: append([]command.Run{}, runs...), Live: append([]command.RunKey{}, live...), Rev: at}, "", true
	}
}

// hold makes the agent hold its answers (f) until release: once asked is
// closed, the catch-up has noted its live rows and waits for the agent.
func (h *runsHarness) hold(f historyAnswer) (asked <-chan struct{}, release func()) {
	gate, entered := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.agent.set(func(ctx context.Context, cursor string) (command.ExecHistoryResponse, string, bool) {
		once.Do(func() { close(entered) })
		select {
		case <-gate:
		case <-ctx.Done():
			return command.ExecHistoryResponse{}, "", false
		}
		return f(ctx, cursor)
	})
	return entered, func() { close(gate) }
}

var errDB = errors.New("database is busy")

// flakyRuns fails the next calls it is told to.
type flakyRuns struct {
	port.CommandRunRepository
	mu         sync.Mutex
	failUpsert int
	failMark   int
	failLive   int
}

// failNext makes the next n calls counted by *field fail.
func (f *flakyRuns) failNext(field *int, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*field = n
}

func (f *flakyRuns) take(n *int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if *n > 0 {
		*n--
		return true
	}
	return false
}

func (f *flakyRuns) UpsertRuns(ctx context.Context, serverID string, runs []command.Run) (bool, error) {
	if f.take(&f.failUpsert) {
		return false, errDB
	}
	return f.CommandRunRepository.UpsertRuns(ctx, serverID, runs)
}

func (f *flakyRuns) LiveRuns(ctx context.Context, serverID string) ([]command.RunKey, error) {
	if f.take(&f.failLive) {
		return nil, errDB
	}
	return f.CommandRunRepository.LiveRuns(ctx, serverID)
}

func (f *flakyRuns) MarkLost(ctx context.Context, serverID string, keys []command.RunKey, at time.Time) error {
	if f.take(&f.failMark) {
		return errDB
	}
	return f.CommandRunRepository.MarkLost(ctx, serverID, keys, at)
}

type runsHarness struct {
	s     *runsSync
	repo  *flakyRuns
	agent *historyAgent
	clk   *runsClock
	rec   *recorder
}

func newRunsHarness(t *testing.T) *runsHarness {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, rsOrg, rsSrv)
	dbtest.SeedMember(t, d, rsUser, rsOrg)
	dbtest.SeedApp(t, d, rsApp, rsSrv, "a")
	repo, err := commandrunrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	h := &runsHarness{
		repo:  &flakyRuns{CommandRunRepository: repo},
		agent: &historyAgent{answer: onePage(rev(epochE, 0), nil)},
		clk:   &runsClock{t: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)},
		rec:   &recorder{},
	}
	fan := &statusFanout{userIDs: func(context.Context, string) ([]string, error) { return []string{"u1"}, nil }, publish: h.rec.publish, log: log}
	ctx, cancel := context.WithCancel(context.Background())
	h.s = newRunsSync(ctx, h.repo, h.agent, fan, nil, log)
	h.s.now, h.s.pageWait = h.clk.now, 20*time.Millisecond
	t.Cleanup(func() {
		cancel()
		h.s.wg.Wait()
	})
	return h
}

// report hands in a status report and waits for the catch-up it starts.
func (h *runsHarness) report(at command.RunsRev) {
	h.s.report(rsSrv, &at)
	h.s.wg.Wait()
}

func (h *runsHarness) event(r command.Run, at command.RunsRev) {
	h.s.event(context.Background(), rsSrv, command.ExecRunEvent{Run: r, Rev: at})
}

// knownRev is the server's known revision, read under the sync's lock.
func (h *runsHarness) knownRev() command.RunsRev {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if st, ok := h.s.servers[rsSrv]; ok {
		return st.known
	}
	return command.RunsRev{}
}

// tracked is the servers the sync keeps state for, read under its lock.
func (h *runsHarness) tracked() map[string]bool {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	out := map[string]bool{}
	for id := range h.s.servers {
		out[id] = true
	}
	return out
}

// known settles the known revision at, through a catch-up of an empty
// history.
func (h *runsHarness) known(t *testing.T, at command.RunsRev) {
	t.Helper()
	h.agent.set(onePage(at, nil))
	h.report(at)
	if got := h.knownRev(); got != at {
		t.Fatalf("known = %+v, want %+v", got, at)
	}
}

// stored is every stored run by run id.
func (h *runsHarness) stored(t *testing.T) map[string]port.CommandRun {
	t.Helper()
	out := map[string]port.CommandRun{}
	for _, live := range []bool{true, false} {
		cursor := ""
		for {
			runs, next, err := h.repo.ListRuns(dbtest.Ctx(t), port.CommandRunFilter{UserID: rsUser, ServerID: rsSrv, Live: live, Cursor: cursor, Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range runs {
				out[r.RunID] = r
			}
			if next == "" {
				break
			}
			cursor = next
		}
	}
	return out
}

func (h *runsHarness) status(t *testing.T, runID string) command.RunStatus {
	t.Helper()
	return h.stored(t)[runID].Status
}

// noLiveRows fails when a run is stored as live.
func (h *runsHarness) noLiveRows(t *testing.T) {
	t.Helper()
	for id, r := range h.stored(t) {
		if r.EndedAt == nil {
			t.Fatalf("run %s is stored as live: %+v", id, r.Run)
		}
	}
}

// notices is the app ids of the command_run notifications sent.
func (h *runsHarness) notices(t *testing.T) []string {
	t.Helper()
	h.rec.mu.Lock()
	defer h.rec.mu.Unlock()
	var out []string
	for _, n := range h.rec.sent {
		p, ok := n.Payload.(model.CommandRunPayload)
		if n.Type != model.NotificationCommandRun || !ok || p.ServerID != rsSrv {
			t.Fatalf("notification %+v", n)
		}
		out = append(out, p.AppID)
	}
	return out
}

func TestRunsSyncContiguousEvents(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))
	r := liveRun(rsApp, "run-0001", rsT0)
	h.event(r, rev(epochE, 1))
	if got := h.status(t, "run-0001"); got != command.RunRunning {
		t.Fatalf("after the start: %q", got)
	}
	h.event(endedRun(r), rev(epochE, 2))
	h.report(rev(epochE, 2))
	if n := h.agent.asked(); n != 1 {
		t.Fatalf("%d pages asked, want only the first catch-up's", n)
	}
	if got := h.status(t, "run-0001"); got != command.RunExited {
		t.Fatalf("after the end: %q", got)
	}
	if got := h.notices(t); len(got) != 3 || got[1] != rsApp || got[2] != rsApp {
		t.Fatalf("notices = %q", got)
	}
}

func TestRunsSyncGapTriggersCatchUp(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))
	// Both events of the run were dropped.
	r := endedRun(liveRun(rsApp, "run-0001", rsT0))
	h.agent.set(onePage(rev(epochE, 2), nil, r))
	h.report(rev(epochE, 2))
	if got := h.status(t, "run-0001"); got != command.RunExited {
		t.Fatalf("status = %q", got)
	}
	if got := h.knownRev(); got != rev(epochE, 2) {
		t.Fatalf("known = %+v", got)
	}
	if got := h.notices(t); got[len(got)-1] != "" {
		t.Fatalf("a catch-up notifies without an app: %q", got)
	}
	// The revision is seen.
	h.report(rev(epochE, 2))
	if n := h.agent.asked(); n != 2 {
		t.Fatalf("%d pages asked", n)
	}
}

func TestRunsSyncNewEpoch(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))
	gone := liveRun(rsApp, "run-0001", rsT0)
	kept := liveRun(rsApp, "run-0002", rsT0.Add(time.Second))
	h.event(gone, rev(epochE, 1))
	h.event(kept, rev(epochE, 2))
	// The agent restarted: it adopted one run and knows nothing of the
	// other.
	h.agent.set(onePage(rev(epochF, 1), []command.RunKey{runKey(kept)}, kept))
	h.report(rev(epochF, 1))
	if got := h.status(t, "run-0001"); got != command.RunLost {
		t.Fatalf("the run the agent forgot: %q", got)
	}
	if got := h.status(t, "run-0002"); got != command.RunRunning {
		t.Fatalf("the adopted run: %q", got)
	}
	if got := h.knownRev(); got != rev(epochF, 1) {
		t.Fatalf("known = %+v", got)
	}
}

func TestRunsSyncKeepsRunStartedMeanwhile(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))
	old := liveRun(rsApp, "run-0001", rsT0) // the agent's record has nanoseconds
	h.event(old, rev(epochE, 1))
	asked, release := h.hold(onePage(rev(epochE, 3), []command.RunKey{runKey(old)}, old))
	h.s.report(rsSrv, ptr(rev(epochE, 3)))
	<-asked
	// Started after the answer was made: the answer does not list it.
	meanwhile := liveRun(rsApp, "run-0002", rsT0.Add(time.Minute))
	h.event(meanwhile, rev(epochE, 4))
	release()
	h.s.wg.Wait()
	if got := h.status(t, "run-0001"); got != command.RunRunning {
		t.Fatalf("a live run with a nanosecond start: %q", got)
	}
	if got := h.status(t, "run-0002"); got != command.RunRunning {
		t.Fatalf("a run started meanwhile: %q", got)
	}
}

func TestRunsSyncIncompletePages(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))
	stale := liveRun(rsApp, "run-0001", rsT0)
	h.event(stale, rev(epochE, 1))
	other := endedRun(liveRun(rsApp, "run-0002", rsT0.Add(time.Second)))
	var mu sync.Mutex
	secondFails := true
	h.agent.set(func(_ context.Context, cursor string) (command.ExecHistoryResponse, string, bool) {
		if cursor == "" {
			return command.ExecHistoryResponse{Runs: []command.Run{other}, Live: []command.RunKey{}, Rev: rev(epochE, 5), NextCursor: "page-2"}, "", true
		}
		mu.Lock()
		defer mu.Unlock()
		if secondFails {
			return command.ExecHistoryResponse{}, "the agent restarted since this history was first read", true
		}
		return command.ExecHistoryResponse{Runs: []command.Run{}, Live: []command.RunKey{}}, "", true
	})
	pauses := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	h.report(rev(epochE, 5))
	for i, pause := range pauses {
		asked := h.agent.asked()
		if got := h.status(t, "run-0001"); got != command.RunRunning {
			t.Fatalf("failure %d: marked %q from an incomplete history", i+1, got)
		}
		h.clk.add(pause - time.Second)
		h.report(rev(epochE, 5))
		if h.agent.asked() != asked {
			t.Fatalf("failure %d: tried again before %s", i+1, pause)
		}
		h.clk.add(time.Second)
		h.report(rev(epochE, 5))
		if h.agent.asked() != asked+2 {
			t.Fatalf("failure %d: not tried again after %s (%d pages asked)", i+1, pause, h.agent.asked()-asked)
		}
	}
	mu.Lock()
	secondFails = false
	mu.Unlock()
	h.clk.add(10 * time.Minute)
	h.report(rev(epochE, 5))
	if got := h.status(t, "run-0001"); got != command.RunLost {
		t.Fatalf("after a whole history: %q", got)
	}
	if got := h.knownRev(); got != rev(epochE, 5) {
		t.Fatalf("known = %+v", got)
	}
}

// Every way a catch-up can fall short marks nothing lost, leaves the
// revision unseen and waits the pause before the next try.
func TestRunsSyncFailureKinds(t *testing.T) {
	stale := liveRun(rsApp, "run-0001", rsT0)
	for name, setup := range map[string]func(h *runsHarness){
		"zero revision": func(h *runsHarness) { h.agent.set(onePage(command.RunsRev{}, nil)) },
		"cursor stuck": func(h *runsHarness) {
			h.agent.set(func(context.Context, string) (command.ExecHistoryResponse, string, bool) {
				return command.ExecHistoryResponse{Runs: []command.Run{}, Live: []command.RunKey{}, Rev: rev(epochE, 5), NextCursor: "same"}, "", true
			})
		},
		"page write fails": func(h *runsHarness) {
			h.agent.set(onePage(rev(epochE, 5), nil, endedRun(liveRun(rsApp, "run-0002", rsT0))))
			h.repo.failNext(&h.repo.failUpsert, 1)
		},
		"live rows unread": func(h *runsHarness) {
			h.agent.set(onePage(rev(epochE, 5), nil))
			h.repo.failNext(&h.repo.failLive, 1)
		},
		"dispatch fails": func(h *runsHarness) { h.agent.fail(errors.New("the server has no hub")) },
		"no answer": func(h *runsHarness) {
			h.agent.set(func(context.Context, string) (command.ExecHistoryResponse, string, bool) {
				return command.ExecHistoryResponse{}, "", false
			})
		},
		"error answer": func(h *runsHarness) {
			h.agent.set(func(context.Context, string) (command.ExecHistoryResponse, string, bool) {
				return command.ExecHistoryResponse{}, "the agent restarted since this history was first read", true
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunsHarness(t)
			h.known(t, rev(epochE, 0))
			h.event(stale, rev(epochE, 1))
			setup(h)
			h.report(rev(epochE, 5))
			if got := h.status(t, "run-0001"); got != command.RunRunning {
				t.Fatalf("marked %q", got)
			}
			if got := h.knownRev(); got != rev(epochE, 1) {
				t.Fatalf("known = %+v", got)
			}
			asked := h.agent.asked()
			h.clk.add(runsRetryFirst - time.Second)
			h.report(rev(epochE, 5))
			if h.agent.asked() != asked {
				t.Fatal("tried again before the pause")
			}
		})
	}
}

func TestRunsSyncFailedUpsertNotSeen(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))
	r := liveRun(rsApp, "run-0001", rsT0)
	h.event(r, rev(epochE, 1))
	h.repo.failNext(&h.repo.failUpsert, 1)
	h.event(endedRun(r), rev(epochE, 2))
	if got := h.knownRev(); got != rev(epochE, 1) {
		t.Fatalf("a failed write moved known to %+v", got)
	}
	h.agent.set(onePage(rev(epochE, 2), nil, endedRun(r)))
	asked := h.agent.asked()
	h.report(rev(epochE, 2))
	if h.agent.asked() != asked+1 || h.status(t, "run-0001") != command.RunExited {
		t.Fatalf("no catch-up after a failed write: %q", h.status(t, "run-0001"))
	}

	// An app the server does not have (yet).
	h.event(endedRun(liveRun(rsGone, "run-0003", rsT0)), rev(epochE, 3))
	if got := h.knownRev(); got != rev(epochE, 2) {
		t.Fatalf("an unknown app moved known to %+v", got)
	}
	h.agent.set(onePage(rev(epochE, 3), nil))
	asked = h.agent.asked()
	h.report(rev(epochE, 3))
	if h.agent.asked() != asked+1 {
		t.Fatal("no catch-up after an unknown app")
	}

	// A failed MarkLost: not seen either.
	h.event(liveRun(rsApp, "run-0004", rsT0), rev(epochE, 4))
	h.repo.failNext(&h.repo.failMark, 1)
	h.agent.set(onePage(rev(epochE, 6), nil))
	h.report(rev(epochE, 6))
	if got := h.knownRev(); got != rev(epochE, 4) {
		t.Fatalf("known = %+v after a failed MarkLost", got)
	}
}

func TestRunsSyncLateStart(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))

	// This epoch, during the catch-up: the agent no longer keeps the run.
	asked, release := h.hold(onePage(rev(epochE, 2), nil))
	h.s.report(rsSrv, ptr(rev(epochE, 2)))
	<-asked
	h.event(liveRun(rsApp, "run-0001", rsT0), rev(epochE, 1))
	release()
	h.s.wg.Wait()
	h.noLiveRows(t)

	// This epoch, after it.
	h.event(liveRun(rsApp, "run-0002", rsT0), rev(epochE, 1))
	h.noLiveRows(t)

	// The agent restarted. During the catch-up, a late start of the
	// epoch known so far, and one of an older epoch.
	asked, release = h.hold(onePage(rev(epochF, 1), nil))
	h.s.report(rsSrv, ptr(rev(epochF, 1)))
	<-asked
	h.event(liveRun(rsApp, "run-0003", rsT0), rev(epochE, 3))
	h.event(liveRun(rsApp, "run-0004", rsT0), rev("epoch-d", 9))
	release()
	h.s.wg.Wait()
	h.noLiveRows(t)

	// After it: a late start of the older epoch starts a catch-up of
	// its own; nothing stays live.
	h.event(liveRun(rsApp, "run-0005", rsT0), rev(epochE, 4))
	h.s.wg.Wait()
	h.noLiveRows(t)
	if len(h.stored(t)) != 2 {
		t.Fatalf("stored %v", h.stored(t))
	}
}

func TestRunsSyncReusedRunID(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))
	first := liveRun(rsApp, "run-0001", rsT0)
	h.event(first, rev(epochE, 1))
	// The agent no longer keeps the first; a later start reuses its id.
	again := liveRun(rsApp, "run-0001", rsT0.Add(time.Hour))
	h.agent.set(onePage(rev(epochE, 3), []command.RunKey{runKey(again)}, again))
	h.report(rev(epochE, 3))
	got := h.stored(t)["run-0001"]
	if got.Status != command.RunRunning || !got.StartedAt.Equal(again.StartedAt.Truncate(time.Millisecond)) {
		t.Fatalf("stored %+v", got.Run)
	}
}

func TestRunsSyncUnknownAppRetries(t *testing.T) {
	h := newRunsHarness(t)
	h.agent.set(onePage(rev(epochE, 1), nil, endedRun(liveRun(rsGone, "run-0001", rsT0))))
	for range 10 {
		h.report(rev(epochE, 1))
	}
	if n := h.agent.asked(); n != 1+runsUnknownRetries {
		t.Fatalf("%d catch-ups, want %d", n, 1+runsUnknownRetries)
	}
	if got := h.knownRev(); got != rev(epochE, 1) {
		t.Fatalf("known = %+v", got)
	}
	// A new revision counts again.
	h.agent.set(onePage(rev(epochE, 2), nil, endedRun(liveRun(rsGone, "run-0001", rsT0))))
	h.report(rev(epochE, 2))
	h.report(rev(epochE, 2))
	if n := h.agent.asked(); n != 3+runsUnknownRetries {
		t.Fatalf("%d catch-ups", n)
	}
}

func TestRunsSyncOneAtATime(t *testing.T) {
	h := newRunsHarness(t)
	asked, release := h.hold(onePage(rev(epochE, 1), nil))
	h.s.report(rsSrv, ptr(rev(epochE, 1)))
	<-asked
	h.s.report(rsSrv, ptr(rev(epochE, 2)))
	h.s.report(rsSrv, ptr(rev(epochF, 1)))
	h.event(endedRun(liveRun(rsApp, "run-0001", rsT0)), rev(epochF, 2))
	release()
	h.s.wg.Wait()
	if n := h.agent.asked(); n != 1 {
		t.Fatalf("%d catch-ups at once", n)
	}
}

// An agent that comes back with app commands off reports an epoch of its
// own and an empty history: its live runs end, and a later start with
// commands on is caught up with as usual.
func TestRunsSyncCommandsOff(t *testing.T) {
	h := newRunsHarness(t)
	h.known(t, rev(epochE, 0))
	run := liveRun(rsApp, "run-0001", rsT0)
	h.event(run, rev(epochE, 1))
	h.agent.set(onePage(rev("epoch-off", 0), nil))
	h.report(rev("epoch-off", 0))
	if got := h.status(t, "run-0001"); got != command.RunLost {
		t.Fatalf("after commands went off: %q", got)
	}
	asked := h.agent.asked()
	h.report(rev("epoch-off", 0))
	if h.agent.asked() != asked {
		t.Fatal("a known revision was asked for again")
	}
	h.agent.set(onePage(rev(epochF, 0), nil, endedRun(run)))
	h.report(rev(epochF, 0))
	if got := h.status(t, "run-0001"); got != endedRun(run).Status {
		t.Fatalf("after commands came back: %q", got)
	}
}

func TestRunsSyncNilReport(t *testing.T) {
	h := newRunsHarness(t)
	h.s.report(rsSrv, nil)
	if len(h.tracked()) != 0 || h.agent.asked() != 0 {
		t.Fatal("an agent without command history was asked")
	}
}

func TestRunsSyncPrune(t *testing.T) {
	h := newRunsHarness(t)
	gone := map[string]bool{"srv-deleted": true}
	h.s.exists = func(_ context.Context, id string) (bool, error) { return !gone[id], nil }
	for _, id := range []string{"srv-idle", "srv-deleted", rsSrv} {
		h.s.report(id, ptr(rev(epochE, 0)))
	}
	h.s.wg.Wait()
	h.clk.add(runsIdle - time.Minute)
	h.s.report(rsSrv, ptr(rev(epochE, 0)))
	h.s.report("srv-deleted", ptr(rev(epochE, 0)))
	h.s.wg.Wait()
	h.clk.add(2 * time.Minute)
	if err := h.s.prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	if kept := h.tracked(); !kept[rsSrv] || len(kept) != 1 {
		t.Fatalf("kept %v", kept)
	}
}

// TestRunsSyncFirstAskBeforeBridge: in standalone the first report can
// come before the in-process bridge consumes the request queue; that
// question is lost, and the next report after the pause asks again.
func TestRunsSyncFirstAskBeforeBridge(t *testing.T) {
	h := newRunsHarness(t)
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	cfg := config.NewServerConfig("standalone")
	b := membus.NewBus(log)
	m := dispatch.NewManager(b, hubs.SingleQueue(cfg), discardNotifications{}, log)
	h.s.dispatch = m
	r := endedRun(liveRun(rsApp, "run-0001", rsT0))

	h.report(rev(epochE, 1))
	if got := h.stored(t); len(got) != 0 || h.knownRev().Epoch != "" {
		t.Fatalf("stored %v without an answer", got)
	}

	// The bridge subscribes and answers from now on.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	msgs, stop, err := b.Subscribe(ctx, cfg.GetBusRequestQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stop() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for msg := range msgs {
			var cmd bus.CommandMessage
			if json.Unmarshal([]byte(msg.Payload), &cmd) != nil {
				continue
			}
			payload, _ := json.Marshal(command.ExecHistoryResponse{Runs: []command.Run{r}, Live: []command.RunKey{}, Rev: rev(epochE, 1)})
			m.HandleResult(model.Notification{Type: model.NotificationOperationResult, Ref: cmd.RequestID, Payload: json.RawMessage(payload)})
		}
	}()
	h.s.pageWait = 5 * time.Second
	h.clk.add(runsRetryFirst)
	h.report(rev(epochE, 1))
	if got := h.status(t, "run-0001"); got != command.RunExited {
		t.Fatalf("status = %q", got)
	}
	_ = stop()
	cancel()
	<-done
}

type discardNotifications struct{ port.NotificationManager }

func (discardNotifications) Publish(string, model.Notification) {}

func ptr[T any](v T) *T { return &v }

// fakeRunsEvents records the command history hooks the sink calls.
type fakeRunsEvents struct {
	events  []command.ExecRunEvent
	reports []*command.RunsRev
}

func (f *fakeRunsEvents) event(_ context.Context, _ string, ev command.ExecRunEvent) {
	f.events = append(f.events, ev)
}

func (f *fakeRunsEvents) report(_ string, rev *command.RunsRev) { f.reports = append(f.reports, rev) }

func TestEventSinkCommandRuns(t *testing.T) {
	sink, _ := newTestSink(&recorder{}, nil)
	runs := &fakeRunsEvents{}
	sink.runs = runs
	ctx := context.Background()
	payload, _ := json.Marshal(command.ExecRunEvent{Run: liveRun(rsApp, "run-0001", rsT0), Rev: rev(epochE, 4)})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventExecRun, Payload: payload})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventAppsStatus, Payload: []byte(`{"apps":[],"runs_rev":{"epoch":"epoch-e","seq":4}}`)})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventAppsStatus, Payload: []byte(`{"apps":[]}`)})
	if len(runs.events) != 1 || runs.events[0].Rev != rev(epochE, 4) || runs.events[0].Run.RunID != "run-0001" {
		t.Fatalf("events = %+v", runs.events)
	}
	if len(runs.reports) != 2 || *runs.reports[0] != rev(epochE, 4) || runs.reports[1] != nil {
		t.Fatalf("reports = %+v", runs.reports)
	}
}
