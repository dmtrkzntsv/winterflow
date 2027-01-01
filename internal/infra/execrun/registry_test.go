package execrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
	"winterflow/pkg/logger"
)

// ---- fakes ----

// fakeProc is one exec the fake daemon knows.
type fakeProc struct {
	id, container string
	output        string
	streamErr     error         // what the stream returns when it ends
	streamEnd     chan struct{} // closed: the stream ends
	endOnce       sync.Once
	state         dockerapi.ExecState // guarded by fakeEngine.mu
	inspects      int                 // guarded by fakeEngine.mu
}

func (p *fakeProc) closeStream() { p.endOnce.Do(func() { close(p.streamEnd) }) }

type fakeEngine struct {
	mu         sync.Mutex
	container  string
	findErr    error
	createErr  error
	creates    int
	specs      []dockerapi.ExecSpec
	procs      map[string]*fakeProc
	byRun      map[string]*fakeProc
	ctDown     map[string]bool // containers not running
	ctChecks   int
	output     string // written by every new exec's stream
	streamErr  error
	inspectErr error
	// failInspects makes that many next inspects answer an error.
	failInspects int
	// startHook replaces ExecStart's default (started, write output, block
	// until the stream ends).
	startHook func(ctx context.Context, p *fakeProc, w io.Writer, started func()) error
	// inspectHook, when set, answers ExecInspect (called with mu held).
	inspectHook func(p *fakeProc) dockerapi.ExecState
	// findHook, when set, runs first in FindServiceContainer (mu not held).
	findHook func(ctx context.Context)
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		container: "ctr-1",
		procs:     map[string]*fakeProc{},
		byRun:     map[string]*fakeProc{},
		ctDown:    map[string]bool{},
	}
}

func (e *fakeEngine) FindServiceContainer(ctx context.Context, project, service string) (string, error) {
	e.mu.Lock()
	hook := e.findHook
	e.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.findErr != nil {
		return "", e.findErr
	}
	return e.container, nil
}

func (e *fakeEngine) ExecCreate(ctx context.Context, containerID string, spec dockerapi.ExecSpec) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.createErr != nil {
		return "", e.createErr
	}
	e.creates++
	e.specs = append(e.specs, spec)
	id := fmt.Sprintf("exec-%d", e.creates)
	p := &fakeProc{id: id, container: containerID, output: e.output, streamErr: e.streamErr,
		streamEnd: make(chan struct{}), state: dockerapi.ExecState{Found: true}}
	e.procs[id] = p
	for _, env := range spec.Env {
		if run, ok := strings.CutPrefix(env, "WF_RUN_ID="); ok {
			e.byRun[run] = p
		}
	}
	return id, nil
}

func (e *fakeEngine) ExecStart(ctx context.Context, execID string, w io.Writer, started func()) error {
	e.mu.Lock()
	p := e.procs[execID]
	hook := e.startHook
	e.mu.Unlock()
	if hook != nil {
		return hook(ctx, p, w, started)
	}
	e.mu.Lock()
	p.state.Running = true
	e.mu.Unlock()
	started()
	if p.output != "" {
		_, _ = w.Write([]byte(p.output))
	}
	select {
	case <-p.streamEnd:
		return p.streamErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *fakeEngine) ExecInspect(ctx context.Context, execID string) (dockerapi.ExecState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inspectErr != nil {
		return dockerapi.ExecState{}, e.inspectErr
	}
	if e.failInspects > 0 {
		e.failInspects--
		return dockerapi.ExecState{}, errors.New("daemon busy")
	}
	p := e.procs[execID]
	if p == nil {
		return dockerapi.ExecState{}, nil
	}
	p.inspects++
	if e.inspectHook != nil {
		return e.inspectHook(p), nil
	}
	return p.state, nil
}

func (e *fakeEngine) ContainerRunning(ctx context.Context, id string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ctChecks++
	return !e.ctDown[id], nil
}

// proc returns run runID's exec, waiting for it to be created.
func (e *fakeEngine) proc(t *testing.T, runID string) *fakeProc {
	t.Helper()
	var p *fakeProc
	eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		p = e.byRun[runID]
		return p != nil
	})
	return p
}

// exit ends run runID's process with code: inspect reads it ended, the
// stream closes.
func (e *fakeEngine) exit(t *testing.T, runID string, code int) {
	t.Helper()
	p := e.proc(t, runID)
	e.mu.Lock()
	p.state = dockerapi.ExecState{Found: true, ExitCode: &code}
	e.mu.Unlock()
	p.closeStream()
}

func (e *fakeEngine) createCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.creates
}

// fakeKiller records calls; act decides each call's answer.
type fakeKiller struct {
	mu    sync.Mutex
	calls []string // "container/run"
	act   func(n int, containerID, runID string) (bool, error)
	// ctxAct, when set, replaces act and sees the call's ctx.
	ctxAct func(ctx context.Context, n int, runID string) (bool, error)
}

func (k *fakeKiller) kill(ctx context.Context, containerID, runID string) (bool, error) {
	k.mu.Lock()
	k.calls = append(k.calls, containerID+"/"+runID)
	n := len(k.calls)
	act, ctxAct := k.act, k.ctxAct
	k.mu.Unlock()
	if ctxAct != nil {
		return ctxAct(ctx, n, runID)
	}
	if act == nil {
		return true, nil
	}
	return act(n, containerID, runID)
}

func (k *fakeKiller) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.calls)
}

// effective is a killer action that ends the run's process (code 143) and
// reports gone.
func effective(e *fakeEngine) func(int, string, string) (bool, error) {
	return func(_ int, _, runID string) (bool, error) {
		e.mu.Lock()
		p := e.byRun[runID]
		if p != nil {
			code := 143
			p.state = dockerapi.ExecState{Found: true, ExitCode: &code}
		}
		e.mu.Unlock()
		if p != nil {
			p.closeStream()
		}
		return true, nil
	}
}

// ---- harness ----

func shortTimings(t *testing.T) {
	t.Helper()
	saved := []any{termGrace, retryEvery, retryMax, inspectEvery, startBound, keepEnded, chunkMax,
		killPoll, timeoutUnit, killBound, sweepRunBound, sweepBound, forgetBound, streamDrain}
	termGrace = 150 * time.Millisecond
	retryEvery = 20 * time.Millisecond
	retryMax = 80 * time.Millisecond
	inspectEvery = 5 * time.Millisecond
	startBound = 2 * time.Second
	killPoll = 5 * time.Millisecond
	timeoutUnit = 30 * time.Millisecond
	killBound = 2 * time.Second
	sweepRunBound = time.Second
	sweepBound = 2 * time.Second
	forgetBound = 2 * time.Second
	streamDrain = 50 * time.Millisecond
	t.Cleanup(func() {
		termGrace = saved[0].(time.Duration)
		retryEvery = saved[1].(time.Duration)
		retryMax = saved[2].(time.Duration)
		inspectEvery = saved[3].(time.Duration)
		startBound = saved[4].(time.Duration)
		keepEnded = saved[5].(int)
		chunkMax = saved[6].(int)
		killPoll = saved[7].(time.Duration)
		timeoutUnit = saved[8].(time.Duration)
		killBound = saved[9].(time.Duration)
		sweepRunBound = saved[10].(time.Duration)
		sweepBound = saved[11].(time.Duration)
		forgetBound = saved[12].(time.Duration)
		streamDrain = saved[13].(time.Duration)
	})
}

type harness struct {
	g      *Registry
	cancel context.CancelFunc
	eng    *fakeEngine
	kill   *fakeKiller
	store  *Store
	dir    string

	mu       sync.Mutex
	adopted  []string
	released int
}

func testLog() *logger.Logger {
	return logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
}

// newHarness builds a registry over a fresh data dir; sweep runs Sweep at
// once (tests of the sweep pass false).
func newHarness(t *testing.T, dir string, sweep bool) *harness {
	t.Helper()
	return newHarnessWith(t, dir, sweep, nil)
}

// newHarnessWith runs tweak after the short timings are set and before the
// registry copies them.
func newHarnessWith(t *testing.T, dir string, sweep bool, tweak func()) *harness {
	t.Helper()
	shortTimings(t)
	if tweak != nil {
		tweak()
	}
	if dir == "" {
		dir = t.TempDir()
	}
	h := &harness{eng: newFakeEngine(), kill: &fakeKiller{}, store: NewStore(dir), dir: dir}
	life, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.g = NewRegistry(life, h.store, h.eng, h.kill.kill, func(appID string) (func(), error) {
		h.mu.Lock()
		h.adopted = append(h.adopted, appID)
		h.mu.Unlock()
		return func() {
			h.mu.Lock()
			h.released++
			h.mu.Unlock()
		}, nil
	}, testLog())
	t.Cleanup(func() {
		cancel()
		h.g.wait()
	})
	if sweep {
		h.g.Sweep(context.Background())
	}
	return h
}

func limits() command.ExecSettings { return command.DefaultExecSettings() }

func input(app, run string) StartInput {
	return StartInput{
		Run:     command.Run{RunID: run, AppID: app, Service: "web", Argv: []string{"echo", "hi"}, StartedBy: "user-1"},
		Project: "proj",
		Limits:  limits(),
	}
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *harness) start(t *testing.T, in StartInput) command.Run {
	t.Helper()
	r, err := h.g.Start(context.Background(), in)
	if err != nil {
		t.Fatalf("start %s: %v", in.Run.RunID, err)
	}
	return r
}

func (h *harness) waitStatus(t *testing.T, app, run string, want command.RunStatus) command.Run {
	t.Helper()
	var got command.ExecGetResponse
	eventually(t, func() bool {
		var err error
		got, err = h.g.Get(app, run, 0, 0)
		return err == nil && got.Run.Status == want
	})
	return got.Run
}

func (h *harness) live(t *testing.T) int {
	t.Helper()
	_, _, n, err := h.g.List("app-1")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

const runA = "run-aaaaaaaa"
const runB = "run-bbbbbbbb"

// ---- tests ----

func TestRunLifecycle(t *testing.T) {
	h := newHarness(t, "", true)
	h.eng.output = "hi"
	r := h.start(t, input("app-1", runA))
	if r.Status != command.RunRunning {
		t.Fatalf("status %s, want running", r.Status)
	}
	h.eng.exit(t, runA, 0)
	got := h.waitStatus(t, "app-1", runA, command.RunExited)
	if got.ExitCode == nil || *got.ExitCode != 0 || got.EndedAt == nil {
		t.Fatalf("record %+v", got)
	}
	resp, err := h.g.Get("app-1", runA, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "hi" || resp.NextOffset != 2 || resp.Run.OutputBytes != 2 {
		t.Fatalf("get %+v", resp)
	}
	spec := h.eng.specs[0]
	if !slices.Equal(spec.Env, []string{"WF_RUN_ID=" + runA}) || !slices.Equal(spec.Cmd, []string{"echo", "hi"}) {
		t.Fatalf("spec %+v", spec)
	}
	if h.live(t) != 0 {
		t.Fatal("slot not freed")
	}
}

func TestRunMissingBinary(t *testing.T) {
	h := newHarness(t, "", true)
	h.eng.output = `OCI runtime exec failed: exec: "nope": executable file not found in $PATH`
	h.start(t, input("app-1", runA))
	h.eng.exit(t, runA, 127)
	got := h.waitStatus(t, "app-1", runA, command.RunExited)
	if *got.ExitCode != 127 {
		t.Fatalf("code %d", *got.ExitCode)
	}
	resp, _ := h.g.Get("app-1", runA, 0, 0)
	if !strings.Contains(resp.Output, `exec: "nope": executable file not found`) {
		t.Fatalf("output %q", resp.Output)
	}
}

func TestRunSurvivesBrokenStream(t *testing.T) {
	h := newHarness(t, "", true)
	h.eng.streamErr = io.ErrUnexpectedEOF
	h.eng.inspectHook = func(p *fakeProc) dockerapi.ExecState {
		if p.inspects <= 2 {
			return dockerapi.ExecState{Found: true, Running: true}
		}
		code := 5
		return dockerapi.ExecState{Found: true, ExitCode: &code}
	}
	h.start(t, input("app-1", runA))
	h.eng.proc(t, runA).closeStream()
	got := h.waitStatus(t, "app-1", runA, command.RunExited)
	if !got.OutputLost || *got.ExitCode != 5 {
		t.Fatalf("record %+v", got)
	}
}

func TestRunLost(t *testing.T) {
	h := newHarness(t, "", true)
	h.start(t, input("app-1", runA))
	p := h.eng.proc(t, runA)
	h.eng.mu.Lock()
	p.state = dockerapi.ExecState{}
	h.eng.mu.Unlock()
	p.closeStream()
	got := h.waitStatus(t, "app-1", runA, command.RunLost)
	if got.Error == "" {
		t.Fatal("lost run without an error")
	}
}

func TestDuplicateRunID(t *testing.T) {
	h := newHarness(t, "", true)
	first := h.start(t, input("app-1", runA))
	second := h.start(t, input("app-1", runA))
	if second.RunID != first.RunID || second.StartedAt != first.StartedAt || h.eng.createCount() != 1 {
		t.Fatalf("second start made another run: %+v (%d creates)", second, h.eng.createCount())
	}
	h.eng.exit(t, runA, 0)
	h.waitStatus(t, "app-1", runA, command.RunExited)
	third := h.start(t, input("app-1", runA))
	if third.Status != command.RunExited || h.eng.createCount() != 1 {
		t.Fatalf("start after the end: %+v (%d creates)", third, h.eng.createCount())
	}
}

func TestLimits(t *testing.T) {
	h := newHarness(t, "", true)
	in := input("app-1", runA)
	in.Limits.PerApp = 1
	h.start(t, in)
	in2 := input("app-1", runB)
	in2.Limits.PerApp = 1
	if _, err := h.g.Start(context.Background(), in2); !errors.Is(err, ErrLimitApp) {
		t.Fatalf("err %v, want ErrLimitApp", err)
	}
	in3 := input("app-2", "run-cccccccc")
	in3.Limits.PerServer = 1
	if _, err := h.g.Start(context.Background(), in3); !errors.Is(err, ErrLimitServer) {
		t.Fatalf("err %v, want ErrLimitServer", err)
	}
	h.eng.exit(t, runA, 0)
	h.waitStatus(t, "app-1", runA, command.RunExited)
	h.start(t, in2)
	h.eng.exit(t, runB, 0)
	h.waitStatus(t, "app-1", runB, command.RunExited)
	h.start(t, in3)
}

func TestTimeoutKills(t *testing.T) {
	h := newHarness(t, "", true)
	h.kill.act = effective(h.eng)
	in := input("app-1", runA)
	in.Limits.TimeoutSeconds = 1
	h.start(t, in)
	got := h.waitStatus(t, "app-1", runA, command.RunTimedOut)
	if got.TimeoutSeconds != 1 {
		t.Fatalf("record %+v", got)
	}
	if h.kill.calls[0] != "ctr-1/"+runA {
		t.Fatalf("killer called with %v", h.kill.calls)
	}

	// A kill that fails keeps the run and its slot, and is retried.
	h.kill.mu.Lock()
	h.kill.calls = nil
	h.kill.act = func(int, string, string) (bool, error) { return false, nil }
	h.kill.mu.Unlock()
	in = input("app-1", runB)
	in.Limits.TimeoutSeconds = 1
	h.start(t, in)
	eventually(t, func() bool { return h.kill.count() >= 2 })
	resp, _ := h.g.Get("app-1", runB, 0, 0)
	if resp.Run.Status != command.RunRunning || h.live(t) != 1 {
		t.Fatalf("after failed kills: %s, %d live", resp.Run.Status, h.live(t))
	}
	h.kill.mu.Lock()
	h.kill.act = effective(h.eng)
	h.kill.mu.Unlock()
	h.waitStatus(t, "app-1", runB, command.RunTimedOut)
	if h.live(t) != 0 {
		t.Fatal("slot not freed")
	}
}

// A resend while the first start still looks up its container answers a
// record whose start time and timeout are already set.
func TestDuplicateDuringContainerLookup(t *testing.T) {
	h := newHarness(t, "", true)
	entered, release := make(chan struct{}), make(chan struct{})
	h.eng.findHook = func(ctx context.Context) {
		close(entered)
		<-release
	}
	in := input("app-1", runA)
	in.Limits.TimeoutSeconds = 300
	in.Run.TimeoutSeconds = 60
	done := make(chan command.Run, 1)
	go func() {
		r, err := h.g.Start(context.Background(), in)
		if err != nil {
			t.Errorf("first start: %v", err)
		}
		done <- r
	}()
	<-entered
	check := func(what string, r command.Run) {
		t.Helper()
		if r.StartedAt.IsZero() || r.TimeoutSeconds != 60 || r.Status != command.RunStarting {
			t.Errorf("%s during the lookup: started_at %v, timeout_seconds %d, status %s", what, r.StartedAt, r.TimeoutSeconds, r.Status)
		}
	}
	dup, err := h.g.Start(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	check("duplicate start", dup)
	known, ok, err := h.g.Known(context.Background(), "app-1", runA)
	if err != nil || !ok {
		t.Fatalf("known: %v %v", ok, err)
	}
	check("known", known)
	close(release)
	first := <-done
	if first.TimeoutSeconds != 60 || first.StartedAt.Before(dup.StartedAt) || h.eng.createCount() != 1 {
		t.Fatalf("first start: %+v (%d creates)", first, h.eng.createCount())
	}
}

func TestRequestTimeoutOnlyShortens(t *testing.T) {
	h := newHarness(t, "", true)
	in := input("app-1", runA)
	in.Limits.TimeoutSeconds = 300
	in.Run.TimeoutSeconds = 600
	if r := h.start(t, in); r.TimeoutSeconds != 300 {
		t.Fatalf("timeout %d, want 300", r.TimeoutSeconds)
	}
	in = input("app-1", runB)
	in.Limits.TimeoutSeconds = 300
	in.Run.TimeoutSeconds = 60
	if r := h.start(t, in); r.TimeoutSeconds != 60 {
		t.Fatalf("timeout %d, want 60", r.TimeoutSeconds)
	}
}

func TestStop(t *testing.T) {
	h := newHarness(t, "", true)
	ctx := context.Background()
	h.kill.act = effective(h.eng)
	h.start(t, input("app-1", runA))
	r, err := h.g.Stop(ctx, "app-1", runA)
	if err != nil || r.Status != command.RunStopped {
		t.Fatalf("stop: %+v, %v", r, err)
	}
	if h.live(t) != 0 {
		t.Fatal("slot not freed")
	}

	// Not gone: an error, the run unchanged.
	h.kill.mu.Lock()
	h.kill.act = func(int, string, string) (bool, error) { return false, nil }
	h.kill.mu.Unlock()
	h.start(t, input("app-1", runB))
	if _, err := h.g.Stop(ctx, "app-1", runB); !errors.Is(err, ErrStillAlive) {
		t.Fatalf("err %v, want ErrStillAlive", err)
	}
	resp, _ := h.g.Get("app-1", runB, 0, 0)
	if resp.Run.Status != command.RunRunning {
		t.Fatalf("status %s", resp.Run.Status)
	}
	// It ends by itself later: exited, not stopped.
	h.eng.exit(t, runB, 0)
	h.waitStatus(t, "app-1", runB, command.RunExited)

	// An ended run answers its record without a kill.
	calls := h.kill.count()
	r, err = h.g.Stop(ctx, "app-1", runB)
	if err != nil || r.Status != command.RunExited || h.kill.count() != calls {
		t.Fatalf("stop of an ended run: %+v, %v", r, err)
	}
	if _, err := h.g.Stop(ctx, "app-1", "run-unknown1"); !errors.Is(err, ErrNoRun) {
		t.Fatalf("err %v, want ErrNoRun", err)
	}
}

func TestStopKillerGoneButExecRunning(t *testing.T) {
	h := newHarness(t, "", true)
	h.start(t, input("app-1", runA)) // the default killer says gone and does nothing
	_, err := h.g.Stop(context.Background(), "app-1", runA)
	if !errors.Is(err, ErrStillAlive) {
		t.Fatalf("err %v, want ErrStillAlive", err)
	}
	if h.kill.count() < 2 {
		t.Fatalf("killer ran %d times, want it re-run", h.kill.count())
	}
	resp, _ := h.g.Get("app-1", runA, 0, 0)
	if resp.Run.Status != command.RunRunning {
		t.Fatalf("status %s", resp.Run.Status)
	}
}

func TestStopBeforeProcessLaunched(t *testing.T) {
	h := newHarness(t, "", true)
	// The daemon accepted the start but has not launched the process: the
	// exec reads created (no exit code) twice, then running.
	h.eng.startHook = func(ctx context.Context, p *fakeProc, w io.Writer, started func()) error {
		started()
		select {
		case <-p.streamEnd:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.eng.inspectHook = func(p *fakeProc) dockerapi.ExecState {
		if p.state.ExitCode == nil && p.inspects > 2 {
			p.state.Running = true
		}
		return p.state
	}
	kills := h.kill
	kills.act = func(n int, c, run string) (bool, error) {
		if n <= 2 {
			return true, nil // nothing found yet
		}
		return effective(h.eng)(n, c, run)
	}
	h.start(t, input("app-1", runA))
	r, err := h.g.Stop(context.Background(), "app-1", runA)
	if err != nil || r.Status != command.RunStopped {
		t.Fatalf("stop: %+v, %v", r, err)
	}
	if kills.count() != 3 {
		t.Fatalf("killer ran %d times, want 3", kills.count())
	}
}

func TestKillRetryBacksOff(t *testing.T) {
	h := newHarness(t, "", true)
	var mu sync.Mutex
	var waits []time.Duration
	h.g.after = func(d time.Duration) <-chan time.Time {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		return time.After(time.Millisecond)
	}
	h.kill.act = func(int, string, string) (bool, error) { return false, nil }
	in := input("app-1", runA)
	in.Limits.TimeoutSeconds = 1
	h.start(t, in)
	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(waits) >= 5
	})
	mu.Lock()
	got := slices.Clone(waits[:5])
	mu.Unlock()
	want := []time.Duration{retryEvery, 2 * retryEvery, 4 * retryEvery, retryMax, retryMax}
	if !slices.Equal(got, want) {
		t.Fatalf("retry waits %v, want %v", got, want)
	}
}

func TestForgetSkipsHelperWhenContainerGone(t *testing.T) {
	h := newHarness(t, "", true)
	h.start(t, input("app-1", runA))
	p := h.eng.proc(t, runA)
	h.eng.mu.Lock()
	h.eng.ctDown["ctr-1"] = true
	p.state = dockerapi.ExecState{} // the container went, and its exec with it
	h.eng.mu.Unlock()
	h.g.Forget(context.Background(), "app-1")
	if h.kill.count() != 0 {
		t.Fatal("killer called for a container that is gone")
	}
	if h.live(t) != 0 {
		t.Fatal("slot not freed")
	}
	if _, err := os.Stat(h.store.Dir("app-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("app folder still there: %v", err)
	}
}

func TestHoldHeldForLife(t *testing.T) {
	h := newHarness(t, "", true)
	var mu sync.Mutex
	holds, releases := 0, 0
	in := input("app-1", runA)
	in.Hold = func() (func(), error) {
		mu.Lock()
		holds++
		mu.Unlock()
		return func() {
			mu.Lock()
			releases++
			mu.Unlock()
		}, nil
	}
	h.start(t, in)
	mu.Lock()
	if holds != 1 || releases != 0 {
		t.Fatalf("holds %d releases %d while running", holds, releases)
	}
	mu.Unlock()
	h.eng.exit(t, runA, 0)
	h.waitStatus(t, "app-1", runA, command.RunExited)
	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return releases == 1
	})
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	if releases != 1 {
		t.Fatalf("released %d times", releases)
	}
	mu.Unlock()

	// A refused hold fails the start and frees its slot.
	in = input("app-1", runB)
	in.Limits.PerServer = 1
	in.Hold = func() (func(), error) { return nil, errors.New("an update is in progress") }
	if _, err := h.g.Start(context.Background(), in); err == nil || !strings.Contains(err.Error(), "update") {
		t.Fatalf("err %v", err)
	}
	in.Hold = nil
	h.start(t, in)
	if h.eng.createCount() != 2 {
		t.Fatalf("creates %d", h.eng.createCount())
	}
}

func TestForget(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, dir, true)
	h.kill.act = effective(h.eng)
	h.start(t, input("app-1", runA))
	h.start(t, input("app-2", runB))
	h.g.Forget(context.Background(), "app-1")
	if h.kill.count() != 1 || h.kill.calls[0] != "ctr-1/"+runA {
		t.Fatalf("killer calls %v", h.kill.calls)
	}
	if _, err := os.Stat(h.store.Dir("app-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("app folder still there: %v", err)
	}
	if _, err := h.g.Start(context.Background(), input("app-1", "run-cccccccc")); err == nil {
		t.Fatal("start for a forgotten app succeeded")
	}
	if _, _, n, _ := h.g.List("app-2"); n != 1 {
		t.Fatalf("other app's run: %d live", n)
	}
	// Nothing came back after the folder went.
	time.Sleep(30 * time.Millisecond)
	if _, err := os.Stat(h.store.Dir("app-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("app folder recreated: %v", err)
	}

	h2 := newHarness(t, t.TempDir(), true)
	h2.start(t, input("app-1", "run-cccccccc"))
}

func TestSweep(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	put := func(app, run, ctr, execID string, st command.RunStatus) {
		t.Helper()
		r := command.Run{RunID: run, AppID: app, Service: "web", Argv: []string{"x"}, Status: st,
			ContainerID: ctr, ExecID: execID, StartedAt: time.Now(), TimeoutSeconds: 300}
		if err := store.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	put("app-1", "run-gone0001", "ctr-gone", "exec-a", command.RunRunning)
	put("app-1", "run-kill0001", "ctr-1", "exec-b", command.RunRunning)
	put("app-2", "run-stay0001", "ctr-1", "exec-c", command.RunRunning)
	put("app-1", "run-nexe0001", "ctr-1", "", command.RunStarting)
	put("app-1", "run-done0001", "ctr-1", "exec-d", command.RunExited)
	o, err := OpenOutput(store.Dir("app-1"), "run-kill0001", 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = o.Write([]byte("abc"))
	_ = o.Close()

	h := newHarness(t, dir, false)
	h.eng.mu.Lock()
	h.eng.ctDown["ctr-gone"] = true
	h.eng.procs["exec-b"] = &fakeProc{id: "exec-b", streamEnd: make(chan struct{}),
		state: dockerapi.ExecState{Found: true, ExitCode: new(int)}}
	h.eng.procs["exec-c"] = &fakeProc{id: "exec-c", streamEnd: make(chan struct{}),
		state: dockerapi.ExecState{Found: true, Running: true}}
	h.eng.mu.Unlock()
	h.kill.act = func(_ int, _, run string) (bool, error) { return run != "run-stay0001", nil }
	h.g.Sweep(context.Background())

	for _, run := range []string{"run-gone0001", "run-kill0001", "run-nexe0001"} {
		r, _, _ := store.Get("app-1", run)
		if r.Status != command.RunLost || r.EndedAt == nil || r.Error == "" {
			t.Fatalf("%s: %+v", run, r)
		}
	}
	if r, _, _ := store.Get("app-1", "run-kill0001"); r.OutputBytes != 3 {
		t.Fatalf("swept run's output bytes %d, want 3", r.OutputBytes)
	}
	if r, _, _ := store.Get("app-1", "run-done0001"); r.Status != command.RunExited {
		t.Fatalf("ended run touched: %+v", r)
	}
	h.kill.mu.Lock()
	calls := slices.Clone(h.kill.calls)
	h.kill.mu.Unlock()
	for _, c := range calls {
		if strings.HasPrefix(c, "ctr-gone/") || strings.HasSuffix(c, "run-nexe0001") {
			t.Fatalf("killer called for %s", c)
		}
	}
	_, _, server, _ := h.g.List("app-2")
	h.mu.Lock()
	adopted := slices.Clone(h.adopted)
	h.mu.Unlock()
	if server != 1 || !slices.Equal(adopted, []string{"app-2"}) {
		t.Fatalf("live %d, adopted %v", server, adopted)
	}
	// The adopted run is retried and ends lost once its exec has ended.
	eventually(t, func() bool { return h.kill.count() >= 4 })
	h.eng.mu.Lock()
	h.eng.procs["exec-c"].state = dockerapi.ExecState{Found: true, ExitCode: new(int)}
	h.eng.mu.Unlock()
	h.waitStatus(t, "app-2", "run-stay0001", command.RunLost)
	eventually(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.released == 1
	})
	if _, _, n, _ := h.g.List("app-2"); n != 0 {
		t.Fatalf("%d live after the end", n)
	}
}

func TestStartWaitsForSweep(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if err := store.Put(command.Run{RunID: "run-stay0001", AppID: "app-2", Service: "web", Argv: []string{"x"},
		Status: command.RunRunning, ContainerID: "ctr-1", ExecID: "exec-c", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, dir, false)
	h.eng.procs["exec-c"] = &fakeProc{id: "exec-c", streamEnd: make(chan struct{}),
		state: dockerapi.ExecState{Found: true, Running: true}}
	gate := make(chan struct{})
	h.kill.act = func(int, string, string) (bool, error) {
		<-gate
		return false, nil
	}
	sweepDone := make(chan struct{})
	go func() {
		h.g.Sweep(context.Background())
		close(sweepDone)
	}()
	eventually(t, func() bool { return h.kill.count() == 1 })
	startErr := make(chan error, 1)
	go func() {
		in := input("app-1", runA)
		in.Limits.PerServer = 1
		_, err := h.g.Start(context.Background(), in)
		startErr <- err
	}()
	select {
	case err := <-startErr:
		t.Fatalf("start returned before the sweep: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	h.kill.mu.Lock()
	h.kill.act = func(int, string, string) (bool, error) { return false, nil }
	h.kill.mu.Unlock()
	close(gate)
	<-sweepDone
	if err := <-startErr; !errors.Is(err, ErrLimitServer) {
		t.Fatalf("err %v, want ErrLimitServer", err)
	}
}

func TestStartHandshake(t *testing.T) {
	h := newHarness(t, "", true)
	boom := errors.New("docker: container is not running (HTTP 409)")
	h.eng.startHook = func(ctx context.Context, p *fakeProc, w io.Writer, started func()) error {
		return boom
	}
	in := input("app-1", runA)
	in.Limits.PerServer = 1
	if _, err := h.g.Start(context.Background(), in); !errors.Is(err, boom) {
		t.Fatalf("err %v, want %v", err, boom)
	}
	r, ok, _ := h.store.Get("app-1", runA)
	if !ok || r.Status != command.RunLost || !strings.Contains(r.Error, "not running") {
		t.Fatalf("record %+v", r)
	}
	h.eng.mu.Lock()
	h.eng.startHook = nil
	h.eng.mu.Unlock()
	in = input("app-1", runB)
	in.Limits.PerServer = 1
	if r := h.start(t, in); r.Status != command.RunRunning {
		t.Fatalf("status %s", r.Status)
	}
}

func TestStopDuringStarting(t *testing.T) {
	h := newHarness(t, "", true)
	h.kill.act = effective(h.eng)
	gate := make(chan struct{})
	h.eng.startHook = func(ctx context.Context, p *fakeProc, w io.Writer, started func()) error {
		<-gate
		h.eng.mu.Lock()
		p.state.Running = true
		h.eng.mu.Unlock()
		started()
		select {
		case <-p.streamEnd:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	go func() { _, _ = h.g.Start(context.Background(), input("app-1", runA)) }()
	h.eng.proc(t, runA)
	stopped := make(chan command.Run, 1)
	go func() {
		r, err := h.g.Stop(context.Background(), "app-1", runA)
		if err != nil {
			t.Error(err)
		}
		stopped <- r
	}()
	select {
	case <-stopped:
		t.Fatal("stop returned while the run was starting")
	case <-time.After(30 * time.Millisecond):
	}
	if h.kill.count() != 0 {
		t.Fatal("killer ran before the start was accepted")
	}
	close(gate)
	r := <-stopped
	if r.Status != command.RunStopped || h.kill.count() != 1 {
		t.Fatalf("stop: %+v, %d kills", r, h.kill.count())
	}
}

func TestPruneKeeps20(t *testing.T) {
	h := newHarness(t, "", true)
	for i := range 22 {
		run := fmt.Sprintf("run-%08d", i)
		h.start(t, input("app-1", run))
		h.eng.exit(t, run, 0)
		h.waitStatus(t, "app-1", run, command.RunExited)
	}
	eventually(t, func() bool {
		runs, _, _, err := h.g.List("app-1")
		return err == nil && len(runs) == 20
	})
	runs, _, _, _ := h.g.List("app-1")
	if runs[0].RunID != "run-00000021" || runs[19].RunID != "run-00000002" {
		t.Fatalf("kept %s..%s", runs[0].RunID, runs[19].RunID)
	}
}

func TestListCutsArgv(t *testing.T) {
	h := newHarness(t, "", true)
	in := input("app-1", runA)
	in.Run.Argv = nil
	for range 16 {
		in.Run.Argv = append(in.Run.Argv, strings.Repeat("é", 512)) // 1 KiB each
	}
	h.start(t, in)
	runs, app, server, err := h.g.List("app-1")
	if err != nil || len(runs) != 1 || app != 1 || server != 1 {
		t.Fatalf("list %v %d %d %v", len(runs), app, server, err)
	}
	total := 0
	for _, a := range runs[0].Argv {
		total += len(a)
		if !strings.HasPrefix(strings.Repeat("é", 512), a) {
			t.Fatalf("item cut inside a character: %q", a)
		}
	}
	if total > 512 || !runs[0].ArgvTruncated || total == 0 {
		t.Fatalf("listed argv is %d bytes, truncated %v", total, runs[0].ArgvTruncated)
	}
	resp, _ := h.g.Get("app-1", runA, 0, 0)
	if !slices.Equal(resp.Run.Argv, in.Run.Argv) || resp.Run.ArgvTruncated {
		t.Fatal("get did not return the whole argv")
	}
}

func TestOutwardRecordsHideIDs(t *testing.T) {
	h := newHarness(t, "", true)
	h.kill.act = effective(h.eng)
	hidden := func(where string, r command.Run) {
		t.Helper()
		if r.ContainerID != "" || r.ExecID != "" {
			t.Fatalf("%s carries ids: %+v", where, r)
		}
	}
	r := h.start(t, input("app-1", runA))
	hidden("start", r)
	resp, _ := h.g.Get("app-1", runA, 0, 0)
	hidden("get", resp.Run)
	runs, _, _, _ := h.g.List("app-1")
	hidden("list", runs[0])
	hidden("live", h.g.Live()[0])
	stored, _, _ := h.store.Get("app-1", runA)
	if stored.ContainerID != "ctr-1" || stored.ExecID == "" {
		t.Fatalf("stored record %+v", stored)
	}
	r, err := h.g.Stop(context.Background(), "app-1", runA)
	if err != nil {
		t.Fatal(err)
	}
	hidden("stop", r)
	resp, _ = h.g.Get("app-1", runA, 0, 0)
	hidden("get after end", resp.Run)
}

type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

func TestDockerKillerArgs(t *testing.T) {
	var got []string
	answer := func(out string, err error) Killer {
		return DockerKiller(func(ctx context.Context, args []string) ([]byte, error) {
			got = args
			return []byte(out), err
		})
	}
	gone, err := answer("", nil)(context.Background(), "abc123", runA)
	if err != nil || !gone {
		t.Fatalf("exit 0: %v %v", gone, err)
	}
	wantHead := []string{"run", "--rm", "--pid=container:abc123", "--network", "none", "--cap-drop", "ALL",
		"--cap-add", "KILL", "--cap-add", "SYS_PTRACE", "--cap-add", "DAC_READ_SEARCH"}
	wantHead = append(wantHead, "--security-opt", "no-new-privileges", "--log-driver", "none",
		"--memory", "32m", "--pids-limit", "32", "--cpu-shares", "256")
	wantTail := []string{"alpine:3.20", "sh", "-c", killScript, "wf-kill", runA}
	if !slices.Equal(got[:len(wantHead)], wantHead) || !slices.Equal(got[len(got)-len(wantTail):], wantTail) ||
		len(got) != len(wantHead)+len(wantTail) {
		t.Fatalf("args %q", got)
	}
	if gone, err := answer("", fmt.Errorf("docker run: %w", exitErr(3)))(context.Background(), "abc123", runA); err != nil || gone {
		t.Fatalf("exit 3: %v %v", gone, err)
	}
	for _, msg := range []string{"Error response from daemon: No such container: abc123",
		"Error response from daemon: Container abc123 is not running"} {
		if gone, err := answer(msg, exitErr(125))(context.Background(), "abc123", runA); err != nil || !gone {
			t.Fatalf("%q: %v %v", msg, gone, err)
		}
	}
	if _, err := answer("Unable to find image", exitErr(125))(context.Background(), "abc123", runA); err == nil {
		t.Fatal("other failure read as an answer")
	}
	if _, err := answer("", nil)(context.Background(), "abc123", "../x"); err == nil {
		t.Fatal("invalid run id accepted")
	}
}

// TestKillScriptOnHost runs the helper's script with the host's sh against a
// child carrying the marker.
func TestKillScriptOnHost(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("no /proc")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	id := fmt.Sprintf("run-hostkill-%d", os.Getpid())
	child := exec.Command("sleep", "30")
	child.Env = append(os.Environ(), "WF_RUN_ID="+id)
	if err := child.Start(); err != nil {
		t.Skip("cannot start sleep:", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- child.Wait() }()
	t.Cleanup(func() { _ = child.Process.Kill() })

	// A neighbour whose marker only starts with the id is left alone.
	other := exec.Command("sleep", "30")
	other.Env = append(os.Environ(), "WF_RUN_ID="+id+"x")
	if err := other.Start(); err != nil {
		t.Skip("cannot start sleep:", err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })

	out, err := exec.Command(sh, "-c", killScript, "wf-kill", id).CombinedOutput()
	if err != nil {
		t.Fatalf("script: %v: %s", err, out)
	}
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("marked process still running")
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unmarked process was killed: %v", err)
	}
	// Nothing left: exit 0 at once.
	if out, err := exec.Command(sh, "-c", killScript, "wf-kill", id).CombinedOutput(); err != nil {
		t.Fatalf("second run: %v: %s", err, out)
	}
}

func TestStartErrorWithInspectFailing(t *testing.T) {
	h := newHarness(t, "", true)
	boom := errors.New("docker exec start: connection reset")
	h.eng.startHook = func(ctx context.Context, p *fakeProc, w io.Writer, started func()) error {
		return boom
	}
	// The inspects right after the error fail; the run stays pending until
	// one answers. Created-not-started: the start failed.
	h.eng.failInspects = 3
	in := input("app-1", runA)
	in.Limits.PerServer = 1
	if _, err := h.g.Start(context.Background(), in); !errors.Is(err, boom) {
		t.Fatalf("err %v, want %v", err, boom)
	}
	if r, _, _ := h.store.Get("app-1", runA); r.Status != command.RunLost {
		t.Fatalf("record %+v", r)
	}

	// Launched after all: it goes on, its output lost.
	h.eng.mu.Lock()
	h.eng.failInspects = 3
	h.eng.startHook = func(ctx context.Context, p *fakeProc, w io.Writer, started func()) error {
		h.eng.mu.Lock()
		p.state.Running = true
		h.eng.mu.Unlock()
		return boom
	}
	h.eng.mu.Unlock()
	in = input("app-1", runB)
	in.Limits.PerServer = 1
	r := h.start(t, in)
	if r.Status != command.RunRunning || !r.OutputLost {
		t.Fatalf("record %+v", r)
	}
	h.eng.exit(t, runB, 4)
	if got := h.waitStatus(t, "app-1", runB, command.RunExited); *got.ExitCode != 4 {
		t.Fatalf("record %+v", got)
	}
}

func TestShutdownLeavesRunsLive(t *testing.T) {
	h := newHarness(t, "", true)
	released := 0
	var mu sync.Mutex
	in := input("app-1", runA)
	in.Hold = func() (func(), error) {
		return func() { mu.Lock(); released++; mu.Unlock() }, nil
	}
	h.start(t, in)
	h.cancel()
	h.g.wait()
	r, ok, _ := h.store.Get("app-1", runA)
	if !ok || r.Status != command.RunRunning || r.EndedAt != nil {
		t.Fatalf("record after shutdown %+v", r)
	}
	mu.Lock()
	defer mu.Unlock()
	if released != 1 || h.kill.count() != 0 {
		t.Fatalf("released %d, kills %d", released, h.kill.count())
	}
}

func TestFailedFinalWriteFreesSlot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	h := newHarness(t, "", true)
	released := 0
	var mu sync.Mutex
	in := input("app-1", runA)
	in.Limits.PerServer = 1
	in.Hold = func() (func(), error) {
		return func() { mu.Lock(); released++; mu.Unlock() }, nil
	}
	h.start(t, in)
	dir := h.store.Dir("app-1")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	h.eng.exit(t, runA, 0)
	eventually(t, func() bool { return h.live(t) == 0 })
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return released == 1 })

	// The disk still says running; every answer gives the end at once.
	if r, _, _ := h.store.Get("app-1", runA); r.Status != command.RunRunning {
		t.Fatalf("stored %+v, want the stale running one", r)
	}
	resp, err := h.g.Get("app-1", runA, 0, 0)
	if err != nil || resp.Run.Status != command.RunExited || resp.Run.EndedAt == nil {
		t.Fatalf("get %+v, %v", resp.Run, err)
	}
	if r, err := h.g.Stop(context.Background(), "app-1", runA); err != nil || r.Status != command.RunExited {
		t.Fatalf("stop %+v, %v", r, err)
	}
	if runs, _, _, _ := h.g.List("app-1"); len(runs) != 1 || runs[0].Status != command.RunExited {
		t.Fatalf("list %+v", runs)
	}
	if r, err := h.g.Start(context.Background(), in); err != nil || r.Status != command.RunExited {
		t.Fatalf("duplicate start %+v, %v", r, err)
	}
	if h.kill.count() != 0 || h.eng.createCount() != 1 {
		t.Fatal("an ended run was killed or started again")
	}

	// Writable again: the next access writes it.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.Get("app-1", runA, 0, 0); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := h.store.Get("app-1", runA); r.Status != command.RunExited || r.EndedAt == nil {
		t.Fatalf("stored after the retry %+v", r)
	}
	h.g.mu.Lock()
	left := len(h.g.unsaved)
	h.g.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d unsaved records left", left)
	}
	in2 := input("app-2", runB)
	in2.Limits.PerServer = 1
	h.start(t, in2)
}

func TestUnsavedWrittenByNextRunEnd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	h := newHarness(t, "", true)
	h.start(t, input("app-1", runA))
	h.start(t, input("app-1", runB))
	dir := h.store.Dir("app-1")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	h.eng.exit(t, runA, 0)
	eventually(t, func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.unsaved) == 1
	})
	_ = os.Chmod(dir, 0o700)
	h.eng.exit(t, runB, 0)
	eventually(t, func() bool {
		r, _, _ := h.store.Get("app-1", runA)
		return r.Status == command.RunExited
	})
}

func TestStartReturnsStartingAtBound(t *testing.T) {
	h := newHarnessWith(t, "", true, func() { startBound = 50 * time.Millisecond })
	h.eng.startHook = func(ctx context.Context, p *fakeProc, w io.Writer, started func()) error {
		select { // the daemon never answers the start
		case <-p.streamEnd:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r, err := h.g.Start(context.Background(), input("app-1", runA))
	if err != nil || r.Status != command.RunStarting || r.StartedAt.IsZero() {
		t.Fatalf("start %+v, %v", r, err)
	}
	if h.live(t) != 1 {
		t.Fatal("the run left to its watcher holds no slot")
	}
}

func TestSweepOutOfTimeAdopts(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	for _, r := range []command.Run{
		{RunID: "run-slow0001", ExecID: "exec-a", StartedAt: time.Unix(3, 0)},
		{RunID: "run-late0001", ExecID: "exec-b", StartedAt: time.Unix(2, 0)},
		{RunID: "run-nexe0001", StartedAt: time.Unix(1, 0)}, // no exec id
	} {
		r.AppID, r.Service, r.Argv, r.Status, r.ContainerID = "app-1", "web", []string{"x"}, command.RunRunning, "ctr-1"
		if err := store.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	h := newHarnessWith(t, dir, false, func() { sweepBound = 40 * time.Millisecond })
	h.g.after = func(time.Duration) <-chan time.Time { return nil } // no retries in this test
	for _, id := range []string{"exec-a", "exec-b"} {
		h.eng.procs[id] = &fakeProc{id: id, streamEnd: make(chan struct{}),
			state: dockerapi.ExecState{Found: true, Running: true}}
	}
	h.kill.ctxAct = func(ctx context.Context, n int, run string) (bool, error) {
		<-ctx.Done() // the first helper outlives the whole sweep
		return false, ctx.Err()
	}
	h.g.Sweep(context.Background())
	if h.kill.count() != 1 {
		t.Fatalf("killer ran %d times, want 1 (the rest out of time)", h.kill.count())
	}
	if _, _, n, _ := h.g.List("app-1"); n != 2 {
		t.Fatalf("%d live, want both executed runs adopted", n)
	}
	if r, _, _ := store.Get("app-1", "run-nexe0001"); r.Status != command.RunLost {
		t.Fatalf("record without an exec %+v", r)
	}
}

func TestSweepNeverLaunchedIsLost(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if err := store.Put(command.Run{RunID: "run-new00001", AppID: "app-1", Service: "web", Argv: []string{"x"},
		Status: command.RunStarting, ContainerID: "ctr-1", ExecID: "exec-a", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, dir, false)
	h.eng.procs["exec-a"] = &fakeProc{id: "exec-a", streamEnd: make(chan struct{}),
		state: dockerapi.ExecState{Found: true}} // created, never started
	h.g.Sweep(context.Background())
	r, _, _ := store.Get("app-1", "run-new00001")
	if r.Status != command.RunLost || h.kill.count() != 0 {
		t.Fatalf("record %+v, %d kills", r, h.kill.count())
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.adopted) != 0 || h.eng.procs["exec-a"].inspects != 2 {
		t.Fatalf("adopted %v, inspects %d", h.adopted, h.eng.procs["exec-a"].inspects)
	}
}

func TestOutputWriteErrorKeepsRun(t *testing.T) {
	h := newHarness(t, "", true)
	gate := make(chan struct{})
	h.eng.startHook = func(ctx context.Context, p *fakeProc, w io.Writer, started func()) error {
		h.eng.mu.Lock()
		p.state.Running = true
		h.eng.mu.Unlock()
		started()
		<-gate
		if n, err := w.Write([]byte("late")); n != 4 || err != nil {
			t.Errorf("sink write: %d, %v", n, err)
		}
		<-p.streamEnd
		return nil
	}
	h.start(t, input("app-1", runA))
	h.g.mu.Lock()
	out := h.g.runs[runKey{"app-1", runA}].out
	h.g.mu.Unlock()
	_ = out.Close() // the next write fails as a disk error would
	close(gate)
	h.eng.exit(t, runA, 0)
	got := h.waitStatus(t, "app-1", runA, command.RunExited)
	if !got.OutputLost || !strings.Contains(got.Error, "output could not be written") {
		t.Fatalf("record %+v", got)
	}
}

func TestInvalidIDsRefused(t *testing.T) {
	h := newHarness(t, "", true)
	ctx := context.Background()
	for _, ids := range [][2]string{{"../x", runA}, {"app-1", "../x"}, {"app-1", "short"}} {
		if _, err := h.g.Start(ctx, input(ids[0], ids[1])); err == nil {
			t.Fatalf("start %v accepted", ids)
		}
		if _, err := h.g.Get(ids[0], ids[1], 0, 0); err == nil || errors.Is(err, ErrNoRun) {
			t.Fatalf("get %v: %v", ids, err)
		}
		if _, err := h.g.Stop(ctx, ids[0], ids[1]); err == nil || errors.Is(err, ErrNoRun) {
			t.Fatalf("stop %v: %v", ids, err)
		}
	}
	if _, _, _, err := h.g.List("../x"); err == nil {
		t.Fatal("list of an invalid app accepted")
	}
	if h.eng.createCount() != 0 {
		t.Fatal("an exec was created")
	}
}

func TestGetClampsChunk(t *testing.T) {
	h := newHarnessWith(t, "", true, func() { chunkMax = 4 })
	h.eng.output = "hello world"
	h.start(t, input("app-1", runA))
	h.eng.exit(t, runA, 0)
	h.waitStatus(t, "app-1", runA, command.RunExited)
	for _, c := range []struct {
		max  int
		want string
	}{{0, "hell"}, {-1, "hell"}, {100, "hell"}, {2, "he"}} {
		resp, err := h.g.Get("app-1", runA, 0, c.max)
		if err != nil || resp.Output != c.want || resp.NextOffset != int64(len(c.want)) {
			t.Fatalf("max %d: %+v, %v", c.max, resp, err)
		}
	}
}

// TestHelperSlotsBoundKills ends many runs at once by their timeout: while
// helpers are held, no more than helperSlots run; the queued ones still get
// their whole killBound once they hold a slot, and every run ends.
func TestHelperSlotsBoundKills(t *testing.T) {
	h := newHarnessWith(t, "", true, func() { killBound = 10 * time.Second })
	const n = 12
	release := make(chan struct{})
	var mu sync.Mutex
	var short []time.Duration
	end := effective(h.eng)
	h.kill.ctxAct = func(ctx context.Context, _ int, runID string) (bool, error) {
		if dl, ok := ctx.Deadline(); ok {
			if left := time.Until(dl); left < killBound-time.Second {
				mu.Lock()
				short = append(short, left)
				mu.Unlock()
			}
		}
		select {
		case <-release:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		return end(0, "", runID)
	}
	for i := range n {
		in := input("app-1", fmt.Sprintf("run-%08d", i))
		in.Limits.PerApp, in.Limits.PerServer, in.Limits.TimeoutSeconds = n, n, 1
		h.start(t, in)
	}
	// The killer records a call only once its slot is held.
	eventually(t, func() bool { return h.kill.count() == helperSlots })
	time.Sleep(1500 * time.Millisecond) // longer than the tolerance above
	if c := h.kill.count(); c != helperSlots {
		t.Fatalf("%d helpers ran together, want %d", c, helperSlots)
	}
	close(release)
	for i := range n {
		h.waitStatus(t, "app-1", fmt.Sprintf("run-%08d", i), command.RunTimedOut)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(short) > 0 {
		t.Fatalf("helpers started with less than killBound left: %v", short)
	}
	if h.live(t) != 0 {
		t.Fatal("slots not freed")
	}
}

// TestQueuedStopReturns fills every helper slot; a stop whose context ends
// while it queues, and one that queues past stopQueue, return promptly with
// ErrStopQueued and leave the run live and not stopping: it later exits by
// itself as exited.
func TestQueuedStopReturns(t *testing.T) {
	saved := stopQueue
	t.Cleanup(func() { stopQueue = saved })
	h := newHarnessWith(t, "", true, func() { stopQueue = 100 * time.Millisecond })
	release := make(chan struct{})
	var mu sync.Mutex
	inside := 0
	end := effective(h.eng)
	h.kill.ctxAct = func(ctx context.Context, _ int, runID string) (bool, error) {
		mu.Lock()
		inside++
		mu.Unlock()
		select {
		case <-release:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		return end(0, "", runID)
	}
	ids := make([]string, helperSlots+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("run-%08d", i)
		in := input("app-1", ids[i])
		in.Limits.PerApp = len(ids)
		h.start(t, in)
	}
	stopped := make(chan error, helperSlots)
	for _, id := range ids[:helperSlots] {
		go func() {
			_, err := h.g.Stop(context.Background(), "app-1", id)
			stopped <- err
		}()
	}
	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return inside == helperSlots
	})
	last := ids[helperSlots]

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	r, err := h.g.Stop(ctx, "app-1", last)
	if !errors.Is(err, ErrStopQueued) || errors.Is(err, ErrStillAlive) || time.Since(began) > time.Second {
		t.Fatalf("stop with an ending context: %v after %v", err, time.Since(began))
	}
	if r.Status != command.RunRunning {
		t.Fatalf("record %+v", r)
	}
	began = time.Now()
	if _, err := h.g.Stop(context.Background(), "app-1", last); !errors.Is(err, ErrStopQueued) || time.Since(began) > time.Second {
		t.Fatalf("stop past stopQueue: %v after %v", err, time.Since(began))
	}
	mu.Lock()
	if inside != helperSlots {
		t.Fatalf("%d helpers ran, want %d", inside, helperSlots)
	}
	mu.Unlock()
	h.eng.exit(t, last, 0)
	h.waitStatus(t, "app-1", last, command.RunExited)

	close(release)
	for range helperSlots {
		if err := <-stopped; err != nil {
			t.Fatalf("stop: %v", err)
		}
	}
}

// TestStopReRunBoundedByBudget: the first helper is slow and finds nothing
// while the exec still reads live; the re-run hangs. It is cut at what is
// left of killBound + callBound + termGrace from the first helper's slot,
// not given a killBound of its own, and the stop answers ErrStillAlive with
// the run still running.
func TestStopReRunBoundedByBudget(t *testing.T) {
	saved := callBound
	t.Cleanup(func() { callBound = saved })
	h := newHarnessWith(t, "", true, func() {
		killBound = 2 * time.Second
		callBound = 100 * time.Millisecond
	})
	budget := killBound + callBound + termGrace
	var mu sync.Mutex
	var slotAt, rerunDeadline time.Time
	h.kill.ctxAct = func(ctx context.Context, n int, _ string) (bool, error) {
		if n == 1 {
			mu.Lock()
			slotAt = time.Now()
			mu.Unlock()
			time.Sleep(killBound - 200*time.Millisecond) // slow, and finds nothing
			return true, nil
		}
		if dl, ok := ctx.Deadline(); ok {
			mu.Lock()
			if rerunDeadline.IsZero() {
				rerunDeadline = dl
			}
			mu.Unlock()
		}
		<-ctx.Done()
		return false, ctx.Err()
	}
	h.start(t, input("app-1", runA))
	began := time.Now()
	_, err := h.g.Stop(context.Background(), "app-1", runA)
	took := time.Since(began)
	if !errors.Is(err, ErrStillAlive) {
		t.Fatalf("err %v, want ErrStillAlive", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if rerunDeadline.IsZero() || rerunDeadline.After(slotAt.Add(budget+50*time.Millisecond)) {
		t.Fatalf("re-run deadline %v after the first slot, want at most %v", rerunDeadline.Sub(slotAt), budget)
	}
	if took > budget+time.Second {
		t.Fatalf("stop took %v, want about %v", took, budget)
	}
	if r := h.waitStatus(t, "app-1", runA, command.RunRunning); r.EndedAt != nil {
		t.Fatalf("record %+v", r)
	}
}

// TestTimeoutKillSkipsHelperForEndedProcess: every helper slot is held when
// a run times out, and its process has already ended (the stream still
// open, so no poll saw it). One inspect before queueing ends the run as
// timed_out with its exit code, frees its slot and starts no helper.
func TestTimeoutKillSkipsHelperForEndedProcess(t *testing.T) {
	h := newHarness(t, "", true)
	for range cap(h.g.helpers) {
		h.g.helpers <- struct{}{}
	}
	// Every inspect reads the process ended: marked only after the start, a
	// slow runner's timeout could come first, find it running and queue for
	// a helper slot for good.
	code := 0
	h.eng.inspectHook = func(*fakeProc) dockerapi.ExecState {
		return dockerapi.ExecState{Found: true, ExitCode: &code}
	}
	in := input("app-1", runA)
	in.Limits.TimeoutSeconds = 5
	h.start(t, in)
	r := h.waitStatus(t, "app-1", runA, command.RunTimedOut)
	if r.ExitCode == nil || *r.ExitCode != 0 {
		t.Fatalf("record %+v", r)
	}
	if h.kill.count() != 0 {
		t.Fatalf("killer ran %d times, want none", h.kill.count())
	}
	if h.live(t) != 0 {
		t.Fatal("slot not freed")
	}
}

// A known run id whose record cannot be read is not a refusal: Known and
// Start answer ErrRecordUnsure (its text command.ExecRunUnsure) and start
// nothing.
func TestStartUnreadableRecordIsUnsure(t *testing.T) {
	h := newHarness(t, "", true)
	if err := os.MkdirAll(h.store.Dir("app-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.store.recordPath("app-1", runA), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := h.g.Known(context.Background(), "app-1", runA); ok || !errors.Is(err, ErrRecordUnsure) {
		t.Fatalf("known: %v, %v", ok, err)
	}
	_, err := h.g.Start(context.Background(), input("app-1", runA))
	if !errors.Is(err, ErrRecordUnsure) || !strings.HasPrefix(err.Error(), command.ExecRunUnsure) {
		t.Fatalf("start: %v", err)
	}
	if h.eng.createCount() != 0 {
		t.Fatal("an exec was created")
	}
	// Known answers a tracked run and an unknown id too.
	h.start(t, input("app-1", runB))
	if r, ok, err := h.g.Known(context.Background(), "app-1", runB); !ok || err != nil || r.RunID != runB || r.ContainerID != "" {
		t.Fatalf("known live: %+v, %v, %v", r, ok, err)
	}
	if _, ok, err := h.g.Known(context.Background(), "app-1", "run-unknown1"); ok || err != nil {
		t.Fatalf("unknown: %v, %v", ok, err)
	}
}

// An exec the daemon accepted but never started: the stream ends with the
// daemon's reason and the exec keeps reading created. The run ends lost
// with that reason (cut to errorTextMax), its slot freed.
func TestAcceptedNeverStartedEndsLost(t *testing.T) {
	h := newHarness(t, "", true)
	reason := "docker exec stream: OCI runtime exec failed: " + strings.Repeat("é", 1000)
	h.eng.startHook = func(_ context.Context, _ *fakeProc, _ io.Writer, started func()) error {
		started()
		return errors.New(reason)
	}
	h.start(t, input("app-1", runA))
	r := h.waitStatus(t, "app-1", runA, command.RunLost)
	if !strings.HasPrefix(r.Error, "docker exec stream: OCI runtime exec failed") || len(r.Error) > errorTextMax ||
		!utf8.ValidString(r.Error) || !r.OutputLost {
		t.Fatalf("record error of %d bytes: %.80q, output_lost %v", len(r.Error), r.Error, r.OutputLost)
	}
	if h.live(t) != 0 {
		t.Fatal("slot not freed")
	}
}

// A stream that breaks while the process lives goes on: its error is kept,
// and the run ends by its exit.
func TestBrokenStreamRunGoesOn(t *testing.T) {
	h := newHarness(t, "", true)
	h.eng.startHook = func(_ context.Context, p *fakeProc, _ io.Writer, started func()) error {
		h.eng.mu.Lock()
		p.state.Running = true
		h.eng.mu.Unlock()
		started()
		return io.ErrUnexpectedEOF
	}
	h.start(t, input("app-1", runA))
	time.Sleep(10 * inspectEvery)
	if r := h.waitStatus(t, "app-1", runA, command.RunRunning); r.EndedAt != nil {
		t.Fatalf("record %+v", r)
	}
	h.eng.exit(t, runA, 3)
	r := h.waitStatus(t, "app-1", runA, command.RunExited)
	if r.ExitCode == nil || *r.ExitCode != 3 || !r.OutputLost || !strings.Contains(r.Error, "unexpected EOF") {
		t.Fatalf("record %+v", r)
	}
}

// A start whose call failed with the exec reading not started on the first
// inspect and running on the second is launched, not lost.
func TestLaunchStateReadsTwice(t *testing.T) {
	h := newHarness(t, "", true)
	h.eng.startHook = func(context.Context, *fakeProc, io.Writer, func()) error {
		return errors.New("connection reset")
	}
	h.eng.inspectHook = func(p *fakeProc) dockerapi.ExecState {
		if p.state.ExitCode == nil && p.inspects >= 2 {
			p.state.Running = true
		}
		return p.state
	}
	h.start(t, input("app-1", runA))
	h.waitStatus(t, "app-1", runA, command.RunRunning)
	h.eng.exit(t, runA, 0)
	h.waitStatus(t, "app-1", runA, command.RunExited)
}
