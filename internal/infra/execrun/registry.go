package execrun

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
	"unicode/utf8"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
	"winterflow/pkg/logger"
)

// Engine is the part of the Docker Engine API client a run uses.
type Engine interface {
	FindServiceContainer(ctx context.Context, project, service string) (string, error)
	ExecCreate(ctx context.Context, containerID string, spec dockerapi.ExecSpec) (string, error)
	ExecStart(ctx context.Context, execID string, w io.Writer, started func()) error
	ExecInspect(ctx context.Context, execID string) (dockerapi.ExecState, error)
	ContainerRunning(ctx context.Context, id string) (bool, error)
}

var (
	ErrLimitApp    = errors.New("this app already runs its limit of commands")
	ErrLimitServer = errors.New("the server already runs its limit of commands")
	ErrNoRun       = errors.New("no such run")
	ErrStillAlive  = errors.New("the command could not be stopped; it is still running")

	errAppClosed = errors.New("the app is being deleted")
	errShutdown  = errors.New("the agent is stopping")
)

// Timings and bounds; package vars so tests shorten them. A registry copies
// them when it is made.
var (
	termGrace    = 10 * time.Second // a stop re-runs the helper this long while the exec reads live
	retryEvery   = 60 * time.Second // first retry of a failed kill; doubles up to retryMax
	retryMax     = 30 * time.Minute
	inspectEvery = 3 * time.Second  // inspect polling once a run's stream has ended
	startBound   = 30 * time.Second // how long Start (and a Stop of a starting run) waits for the start
	keepEnded    = 20               // ended runs kept per app
	chunkMax     = 131072           // most raw output bytes one Get returns

	killPoll      = time.Second      // a stop's helper re-run interval
	timeoutUnit   = time.Second      // one TimeoutSeconds
	callBound     = 30 * time.Second // one Docker API call
	killBound     = 60 * time.Second // one helper run (its script alone takes up to ~12 s)
	sweepRunBound = 20 * time.Second
	sweepBound    = 60 * time.Second
	forgetBound   = 30 * time.Second
	streamDrain   = 5 * time.Second // a confirmed end's wait for the stream to close by itself
)

// listArgvMax bounds a listed record's argv in total bytes.
const listArgvMax = 512

type timings struct {
	termGrace, retryEvery, retryMax, inspectEvery, startBound time.Duration
	killPoll, timeoutUnit, callBound, killBound               time.Duration
	sweepRun, sweep, forget, streamDrain                      time.Duration
	keepEnded, chunkMax                                       int
}

func currentTimings() timings {
	return timings{
		termGrace: termGrace, retryEvery: retryEvery, retryMax: retryMax, inspectEvery: inspectEvery,
		startBound: startBound, killPoll: killPoll, timeoutUnit: timeoutUnit, callBound: callBound,
		killBound: killBound, sweepRun: sweepRunBound, sweep: sweepBound, forget: forgetBound,
		streamDrain: streamDrain, keepEnded: keepEnded, chunkMax: chunkMax,
	}
}

// StartInput is one run to start.
type StartInput struct {
	Run     command.Run // RunID, AppID, Service, Command, Argv, User, Workdir, StartedBy, TimeoutSeconds (requested, 0 = default)
	Project string      // compose project name
	Limits  command.ExecSettings
	Hold    func() (release func(), err error) // beginOp for the run's life; nil in tests
}

type runKey struct{ app, run string }

// live is one run the registry tracks: reserved by a Start, running, or
// re-adopted by Sweep. Fields marked mu are guarded by Registry.mu.
type live struct {
	rec       command.Run          // mu
	out       *Output              // mu; nil for an adopted run
	sink      *sink                // set before the watcher starts
	written   bool                 // mu: a record is on disk
	adopted   bool                 // set before the watcher starts
	stopping  bool                 // mu: a stop is killing it
	timedOut  bool                 // mu: its timeout fired
	confirmed *dockerapi.ExecState // mu: a stop confirmed the end; the watcher writes it
	startErr  error                // mu: why the start failed
	release   func()               // the hold; called once, by end or detach
	done      chan struct{}        // closed when the run is no longer tracked
	left      chan struct{}        // closed when the run leaves starting (or ends)
	leftOnce  sync.Once
	endOnce   sync.Once
	wake      chan struct{} // cap 1: the watcher looks at confirmed, or inspects now
	killSem   chan struct{} // cap 1: one helper per run at a time
	putMu     sync.Mutex    // orders the record writes
}

func newLive(rec command.Run) *live {
	return &live{
		rec:     rec,
		done:    make(chan struct{}),
		left:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
		killSem: make(chan struct{}, 1),
	}
}

func (lv *live) closeLeft() { lv.leftOnce.Do(func() { close(lv.left) }) }

func (lv *live) isDone() bool {
	select {
	case <-lv.done:
		return true
	default:
		return false
	}
}

func (lv *live) poke() {
	select {
	case lv.wake <- struct{}{}:
	default:
	}
}

// sink is the stream's writer: it never fails, so the copy keeps draining
// (a process blocked on a full pipe would hang) while a disk error is kept
// for the record.
type sink struct {
	out *Output
	mu  sync.Mutex
	err error
}

func (s *sink) Write(p []byte) (int, error) {
	if _, err := s.out.Write(p); err != nil {
		s.mu.Lock()
		if s.err == nil {
			s.err = err
		}
		s.mu.Unlock()
	}
	return len(p), nil
}

func (s *sink) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Registry tracks an agent's app command runs: one watcher goroutine (plus
// the stream copy) per live run, records and output on disk through Store.
// Its mutex guards only in-memory state; no Docker call, wait or output
// read happens under it.
type Registry struct {
	life  context.Context
	store *Store
	eng   Engine
	kill  Killer
	adopt func(appID string) (release func(), err error)
	log   *logger.Logger
	tm    timings
	// after is the kill retry's wait (tests record the durations).
	after func(time.Duration) <-chan time.Time

	mu     sync.Mutex
	runs   map[runKey]*live
	closed map[string]bool // apps Forget closed

	swept     chan struct{}
	sweepOnce sync.Once
	wg        sync.WaitGroup
}

// NewRegistry makes a registry whose runs live as long as life. adopt takes
// the same guard a start's Hold takes, for a run re-adopted by Sweep (nil in
// tests). Sweep must be called once before runs are served.
func NewRegistry(life context.Context, store *Store, eng Engine, kill Killer, adopt func(appID string) (release func(), err error), log *logger.Logger) *Registry {
	return &Registry{
		life: life, store: store, eng: eng, kill: kill, adopt: adopt, log: log,
		tm:     currentTimings(),
		after:  time.After,
		runs:   map[runKey]*live{},
		closed: map[string]bool{},
		swept:  make(chan struct{}),
	}
}

func (g *Registry) debug(msg string, args ...any) {
	if g.log != nil {
		g.log.Debug(msg, args...)
	}
}

func (g *Registry) warn(msg string, args ...any) {
	if g.log != nil {
		g.log.Warn(msg, args...)
	}
}

// wait blocks until every watcher has returned (after life is done).
func (g *Registry) wait() { g.wg.Wait() }

func (g *Registry) waitSwept(ctx context.Context) error {
	select {
	case <-g.swept:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-g.life.Done():
		return errShutdown
	}
}

// outward hides the agent's own bookkeeping from an answer.
func outward(r command.Run) command.Run {
	r.ContainerID, r.ExecID = "", ""
	return r
}

// view is lv's record as an answer would show it: a live run's output
// counters read from its log. The log is read after the lock is let go.
func (g *Registry) view(lv *live) command.Run {
	g.mu.Lock()
	rec, out := lv.rec, lv.out
	g.mu.Unlock()
	if out != nil && !ended(rec.Status) {
		rec.OutputBytes, rec.Truncated = out.Total(), out.Truncated()
	}
	return rec
}

func (g *Registry) countLocked(appID string) (app, all int) {
	for k := range g.runs {
		all++
		if k.app == appID {
			app++
		}
	}
	return app, all
}

// clampLimits keeps limits inside the settings bounds; a value below its
// minimum takes the default.
func clampLimits(l command.ExecSettings) command.ExecSettings {
	d := command.DefaultExecSettings()
	if l.TimeoutSeconds < 1 {
		l.TimeoutSeconds = d.TimeoutSeconds
	}
	l.TimeoutSeconds = min(l.TimeoutSeconds, command.MaxExecTimeoutSeconds)
	if l.OutputBytes < command.MinExecOutputBytes {
		l.OutputBytes = d.OutputBytes
	}
	l.OutputBytes = min(l.OutputBytes, command.MaxExecOutputBytes)
	if l.PerApp < 1 {
		l.PerApp = d.PerApp
	}
	l.PerApp = min(l.PerApp, command.MaxExecPerApp)
	if l.PerServer < 1 {
		l.PerServer = d.PerServer
	}
	l.PerServer = min(l.PerServer, command.MaxExecPerServer)
	return l
}

// Start starts a run and answers its record: running once the daemon has
// accepted the start, or starting when that takes longer than startBound
// (the run goes on). A known run id answers its record; nothing is started
// twice.
func (g *Registry) Start(ctx context.Context, in StartInput) (command.Run, error) {
	r := in.Run
	if err := checkIDs(r.AppID, r.RunID); err != nil {
		return command.Run{}, err
	}
	if err := g.waitSwept(ctx); err != nil {
		return command.Run{}, err
	}
	// startBound covers the whole start: the Docker calls and the wait for
	// the daemon's acceptance.
	startBy := time.Now().Add(g.tm.startBound)
	lim := clampLimits(in.Limits)
	k := runKey{r.AppID, r.RunID}

	// A known run: tracked, or ended and on disk only.
	g.mu.Lock()
	if g.closed[r.AppID] {
		g.mu.Unlock()
		return command.Run{}, errAppClosed
	}
	lv := g.runs[k]
	g.mu.Unlock()
	if lv != nil {
		return outward(g.view(lv)), nil
	}
	if old, ok, err := g.store.Get(r.AppID, r.RunID); err != nil || ok {
		return outward(old), err
	}

	g.mu.Lock()
	if g.closed[r.AppID] {
		g.mu.Unlock()
		return command.Run{}, errAppClosed
	}
	if lv := g.runs[k]; lv != nil {
		g.mu.Unlock()
		return outward(g.view(lv)), nil
	}
	app, all := g.countLocked(r.AppID)
	if app >= lim.PerApp {
		g.mu.Unlock()
		return command.Run{}, ErrLimitApp
	}
	if all >= lim.PerServer {
		g.mu.Unlock()
		return command.Run{}, ErrLimitServer
	}
	argv := append([]string(nil), r.Argv...)
	lv = newLive(command.Run{
		RunID: r.RunID, AppID: r.AppID, Service: r.Service, Command: r.Command,
		Argv: argv, User: r.User, Workdir: r.Workdir,
		StartedBy: r.StartedBy, Status: command.RunStarting,
	})
	g.runs[k] = lv
	g.mu.Unlock()

	// A same-id run that ended between the read above and the reservation
	// wrote its record before it let its slot go.
	if old, ok, err := g.store.Get(r.AppID, r.RunID); err != nil || ok {
		g.end(lv, final{status: command.RunLost, startErr: errors.New("duplicate")})
		return outward(old), err
	}

	if in.Hold != nil {
		release, err := in.Hold()
		if err != nil {
			return g.failStart(lv, err)
		}
		lv.release = release
	}
	cctx, cancel := context.WithTimeout(ctx, g.tm.callBound)
	cid, err := g.eng.FindServiceContainer(cctx, in.Project, r.Service)
	cancel()
	if err != nil {
		return g.failStart(lv, err)
	}
	timeout := lim.TimeoutSeconds
	if r.TimeoutSeconds > 0 && r.TimeoutSeconds < timeout {
		timeout = r.TimeoutSeconds
	}
	g.mu.Lock()
	if g.closed[r.AppID] {
		g.mu.Unlock()
		return g.failStart(lv, errAppClosed)
	}
	lv.rec.ContainerID = cid
	lv.rec.TimeoutSeconds = timeout
	lv.rec.StartedAt = time.Now().UTC()
	g.mu.Unlock()
	if err := g.save(lv); err != nil {
		return g.failStart(lv, err)
	}
	out, err := OpenOutput(g.store.Dir(r.AppID), r.RunID, lim.OutputBytes)
	if err != nil {
		return g.failStart(lv, err)
	}
	g.mu.Lock()
	lv.out = out
	g.mu.Unlock()
	lv.sink = &sink{out: out}

	cctx, cancel = context.WithTimeout(ctx, g.tm.callBound)
	execID, err := g.eng.ExecCreate(cctx, cid, dockerapi.ExecSpec{
		Cmd: argv, Env: []string{"WF_RUN_ID=" + r.RunID}, User: r.User, WorkingDir: r.Workdir,
	})
	cancel()
	if err != nil {
		return g.failStart(lv, err)
	}
	g.mu.Lock()
	lv.rec.ExecID = execID
	g.mu.Unlock()
	if err := g.save(lv); err != nil {
		// Created, never started: no process exists.
		return g.failStart(lv, err)
	}

	g.wg.Add(1)
	go g.watch(lv)

	t := time.NewTimer(time.Until(startBy))
	defer t.Stop()
	select {
	case <-lv.left:
	case <-t.C:
	case <-ctx.Done():
	}
	g.mu.Lock()
	startErr := lv.startErr
	g.mu.Unlock()
	if startErr != nil {
		return command.Run{}, startErr
	}
	return outward(g.view(lv)), nil
}

// failStart ends a run whose start failed before its watcher began: a
// record already written is rewritten as lost with the error.
func (g *Registry) failStart(lv *live, err error) (command.Run, error) {
	g.end(lv, final{status: command.RunLost, errText: err.Error(), startErr: err})
	return command.Run{}, err
}

// save writes lv's current record. Writes are ordered per run, so the last
// one carries the latest state; nothing is written for an app Forget
// closed, so no late write recreates its folder.
func (g *Registry) save(lv *live) error {
	lv.putMu.Lock()
	defer lv.putMu.Unlock()
	g.mu.Lock()
	rec := lv.rec
	g.mu.Unlock()
	return g.putLocked(lv, rec)
}

// putLocked writes rec as lv's record, lv.putMu held.
func (g *Registry) putLocked(lv *live, rec command.Run) error {
	g.mu.Lock()
	closed := g.closed[rec.AppID]
	g.mu.Unlock()
	if closed {
		return nil
	}
	if err := g.store.Put(rec); err != nil {
		return err
	}
	g.mu.Lock()
	lv.written = true
	g.mu.Unlock()
	return nil
}

// final is how a run ended.
type final struct {
	status   command.RunStatus
	code     *int
	errText  string
	startErr error // the start failed: Start answers this error
}

// end finishes lv once: closes its output, writes the final record, then
// frees its slot, releases its hold and prunes the app's ended runs. A
// failed record write still frees the slot and the hold.
func (g *Registry) end(lv *live, f final) {
	lv.endOnce.Do(func() {
		g.mu.Lock()
		out := lv.out
		g.mu.Unlock()
		var total int64
		var truncated bool
		var writeErr error
		if out != nil {
			_ = out.Close()
			total, truncated = out.Total(), out.Truncated()
			if lv.sink != nil {
				writeErr = lv.sink.failure()
			}
		}
		// The final record is written before it is shown and the slot let
		// go: a run that answers ended has its record on disk, and its slot
		// is free.
		now := time.Now().UTC()
		g.mu.Lock()
		rec := lv.rec
		written := lv.written
		g.mu.Unlock()
		rec.Status, rec.ExitCode, rec.EndedAt = f.status, f.code, &now
		if f.errText != "" && rec.Error == "" {
			rec.Error = f.errText
		}
		if out != nil {
			rec.OutputBytes, rec.Truncated = total, truncated
		}
		if writeErr != nil {
			rec.OutputLost = true
			if rec.Error == "" {
				rec.Error = "output could not be written: " + writeErr.Error()
			}
		}
		if written {
			lv.putMu.Lock()
			if err := g.putLocked(lv, rec); err != nil {
				g.warn("exec run record not written", "app", rec.AppID, "run", rec.RunID, "error", err)
			}
			lv.putMu.Unlock()
		}
		g.mu.Lock()
		lv.rec = rec
		lv.startErr = f.startErr
		delete(g.runs, runKey{rec.AppID, rec.RunID})
		closed := g.closed[rec.AppID]
		appID := rec.AppID
		g.mu.Unlock()
		if lv.release != nil {
			lv.release()
		}
		lv.closeLeft()
		close(lv.done)
		if written && !closed {
			if err := g.store.Prune(appID, g.tm.keepEnded); err != nil {
				g.warn("exec runs not pruned", "app", appID, "error", err)
			}
		}
	})
}

// detach lets go of lv at agent shutdown without ending it: the process
// goes on in its container, the record stays live on disk, and the next
// start's Sweep handles it.
func (g *Registry) detach(lv *live) {
	lv.endOnce.Do(func() {
		g.mu.Lock()
		out := lv.out
		g.mu.Unlock()
		if out != nil {
			_ = out.Close()
		}
		if lv.release != nil {
			lv.release()
		}
		lv.closeLeft()
		close(lv.done)
	})
}

// finalFor decides how lv ended from the exec's last state: a stop wins,
// then a sweep's adoption (lost), then a timeout; an exec the daemon no
// longer knows (or a container gone under a live one) is lost.
func (g *Registry) finalFor(lv *live, st dockerapi.ExecState) final {
	g.mu.Lock()
	stopping, timedOut := lv.stopping, lv.timedOut
	g.mu.Unlock()
	f := final{}
	if st.Ended() {
		f.code = st.ExitCode
	}
	switch {
	case stopping:
		f.status = command.RunStopped
	case lv.adopted:
		f.status, f.errText = command.RunLost, "the agent restarted while the command ran; it was stopped"
	case timedOut:
		f.status = command.RunTimedOut
	case st.Ended():
		f.status = command.RunExited
	default:
		f.status, f.errText = command.RunLost, "the command's container or exec went away; its end could not be read"
	}
	return f
}

// watch follows one run until it ends or life does: the stream into the
// output (on a goroutine of its own, since ExecStart blocks), then inspect
// polling, the timeout and its kill retries, and a stop's confirmed end.
func (g *Registry) watch(lv *live) {
	defer g.wg.Done()
	g.mu.Lock()
	rec := lv.rec
	g.mu.Unlock()

	streamCtx, cancelStream := context.WithCancel(g.life)
	defer cancelStream()
	var streamDone chan error
	var accepted chan struct{}
	var pollC, timeoutC, retryC <-chan time.Time
	retries := 0
	streaming := false
	// pendingStart is a start error whose exec could not be inspected yet.
	var pendingStart error

	if lv.adopted {
		pollC = time.After(g.tm.inspectEvery)
		retryC = g.after(g.tm.backoff(0))
		retries = 1
	} else {
		streaming = true
		streamDone = make(chan error, 1)
		accepted = make(chan struct{})
		var once sync.Once
		started := func() { once.Do(func() { close(accepted) }) }
		go func() { streamDone <- g.eng.ExecStart(streamCtx, rec.ExecID, lv.sink, started) }()
		// The clock started with the run and covers all of it, a broken
		// stream included (TimeoutSeconds is at most a day).
		tt := time.NewTimer(time.Until(rec.StartedAt.Add(time.Duration(rec.TimeoutSeconds) * g.tm.timeoutUnit)))
		defer tt.Stop()
		timeoutC = tt.C
	}

	// finish ends the run; a stream still open gets streamDrain to close by
	// itself (the process is over), then is cut.
	finish := func(f final) {
		if streaming {
			t := time.NewTimer(g.tm.streamDrain)
			select {
			case <-streamDone:
			case <-t.C:
				cancelStream()
				<-streamDone
			}
			t.Stop()
			streaming = false
		}
		g.end(lv, f)
	}
	shutdown := func() {
		cancelStream()
		if streaming {
			<-streamDone
		}
		g.detach(lv)
	}
	// check inspects once; true when the run ended.
	check := func() bool {
		st, over := g.inspectEnded(g.life, rec.ExecID)
		if g.life.Err() != nil {
			return false
		}
		if !over {
			cctx, cancel := context.WithTimeout(g.life, g.tm.callBound)
			running, err := g.eng.ContainerRunning(cctx, rec.ContainerID)
			cancel()
			if err != nil || running {
				return false
			}
			st = dockerapi.ExecState{} // the container is gone: so is the exec's end
		}
		finish(g.finalFor(lv, st))
		return true
	}
	// tryKill is a timeout's (or an adopted run's) kill attempt; true when
	// the run ended.
	tryKill := func() bool {
		if acquireKill(g.life, lv) != nil {
			return false
		}
		g.mu.Lock()
		confirmed := lv.confirmed
		g.mu.Unlock()
		if confirmed != nil {
			releaseKill(lv)
			finish(g.finalFor(lv, *confirmed))
			return true
		}
		st, _, ended, err := g.killConfirmed(g.life, rec.ContainerID, rec.RunID, rec.ExecID)
		releaseKill(lv)
		if err != nil {
			g.warn("exec run kill failed", "app", rec.AppID, "run", rec.RunID, "error", err)
		}
		if ended {
			finish(g.finalFor(lv, st))
			return true
		}
		return false
	}

	for {
		if g.life.Err() != nil {
			shutdown()
			return
		}
		select {
		case <-g.life.Done():
			shutdown()
			return

		case <-accepted:
			accepted = nil
			g.markRunning(lv)

		case err := <-streamDone:
			streaming = false
			if g.life.Err() != nil {
				shutdown()
				return
			}
			if accepted != nil {
				select {
				case <-accepted:
					accepted = nil
					g.markRunning(lv)
				default:
				}
			}
			if accepted != nil {
				// The daemon never accepted the start. Only an inspect that
				// answers decides: launched (the error came after) goes on,
				// not launched fails the start; no answer leaves it pending
				// for the polls.
				accepted = nil
				if err == nil {
					g.markRunning(lv)
				} else {
					switch g.launchState(rec.ExecID) {
					case launched:
						g.markRunning(lv)
					case notLaunched:
						finish(final{status: command.RunLost, errText: err.Error(), startErr: err})
						return
					default:
						pendingStart = err
					}
				}
			}
			if err != nil {
				// The exec goes on in its container; later output is lost.
				g.mu.Lock()
				lv.rec.OutputLost = true
				g.mu.Unlock()
				g.debug("exec run stream broke", "app", rec.AppID, "run", rec.RunID, "error", err)
			}
			pollC = time.After(0)

		case <-pollC:
			if pendingStart != nil {
				switch g.launchState(rec.ExecID) {
				case launched:
					pendingStart = nil
					g.markRunning(lv)
				case notLaunched:
					finish(final{status: command.RunLost, errText: pendingStart.Error(), startErr: pendingStart})
					return
				default:
					pollC = time.After(g.tm.inspectEvery)
					continue
				}
			}
			if check() {
				return
			}
			pollC = time.After(g.tm.inspectEvery)

		case <-timeoutC:
			timeoutC = nil
			g.mu.Lock()
			lv.timedOut = true
			g.mu.Unlock()
			if tryKill() {
				return
			}
			retryC = g.after(g.tm.backoff(retries))
			retries++

		case <-retryC:
			if tryKill() {
				return
			}
			retryC = g.after(g.tm.backoff(retries))
			retries++

		case <-lv.wake:
			g.mu.Lock()
			confirmed := lv.confirmed
			g.mu.Unlock()
			if confirmed != nil {
				finish(g.finalFor(lv, *confirmed))
				return
			}
			if check() {
				return
			}
		}
	}
}

type launch int

const (
	launchUnknown launch = iota // the inspect failed
	launched                    // running or ended
	notLaunched                 // created and never started, or gone
)

// launchState inspects an exec whose start answered an error: the error may
// have come after the daemon launched it.
func (g *Registry) launchState(execID string) launch {
	ictx, cancel := context.WithTimeout(g.life, g.tm.callBound)
	defer cancel()
	st, err := g.eng.ExecInspect(ictx, execID)
	switch {
	case err != nil:
		return launchUnknown
	case st.Found && (st.Running || st.ExitCode != nil):
		return launched
	default:
		return notLaunched
	}
}

// markRunning records that the daemon accepted the start.
func (g *Registry) markRunning(lv *live) {
	g.mu.Lock()
	changed := lv.rec.Status == command.RunStarting
	if changed {
		lv.rec.Status = command.RunRunning
	}
	appID, runID := lv.rec.AppID, lv.rec.RunID
	g.mu.Unlock()
	if changed {
		if err := g.save(lv); err != nil {
			g.warn("exec run record not written", "app", appID, "run", runID, "error", err)
		}
	}
	lv.closeLeft()
}

// Get answers a run's record and its output from offset, at most max bytes
// (chunkMax when max is 0 or less, never more). The record is read first and
// the output with that record's ended-ness, so an answer never says ended
// while holding back bytes it could have returned.
func (g *Registry) Get(appID, runID string, offset int64, max int) (command.ExecGetResponse, error) {
	if err := checkIDs(appID, runID); err != nil {
		return command.ExecGetResponse{}, err
	}
	g.mu.Lock()
	lv := g.runs[runKey{appID, runID}]
	g.mu.Unlock()
	var rec command.Run
	if lv != nil {
		rec = g.view(lv)
	} else {
		var ok bool
		var err error
		rec, ok, err = g.store.Get(appID, runID)
		if err != nil {
			return command.ExecGetResponse{}, err
		}
		if !ok {
			return command.ExecGetResponse{}, ErrNoRun
		}
	}
	if max <= 0 || max > g.tm.chunkMax {
		max = g.tm.chunkMax
	}
	out, next, dropped, err := ReadOutput(g.store.Dir(appID), runID, offset, max, ended(rec.Status))
	if err != nil {
		return command.ExecGetResponse{}, err
	}
	return command.ExecGetResponse{Run: outward(rec), Output: out, NextOffset: next, DroppedBytes: dropped}, nil
}

// Stop ends a live run: the helper kills its processes and the daemon must
// confirm the exec is over, else ErrStillAlive with the run unchanged. An
// ended run answers its record.
func (g *Registry) Stop(ctx context.Context, appID, runID string) (command.Run, error) {
	if err := checkIDs(appID, runID); err != nil {
		return command.Run{}, err
	}
	if err := g.waitSwept(ctx); err != nil {
		return command.Run{}, err
	}
	g.mu.Lock()
	lv := g.runs[runKey{appID, runID}]
	g.mu.Unlock()
	if lv == nil {
		// Ended, or a record whose final write failed (it reads live; the
		// next start's sweep settles it).
		rec, ok, err := g.store.Get(appID, runID)
		if err != nil {
			return command.Run{}, err
		}
		if !ok {
			return command.Run{}, ErrNoRun
		}
		return outward(rec), nil
	}
	t := time.NewTimer(g.tm.startBound)
	defer t.Stop()
	select {
	case <-lv.left:
	case <-t.C:
		return outward(g.view(lv)), ErrStillAlive
	case <-ctx.Done():
		return command.Run{}, ctx.Err()
	}
	if lv.isDone() {
		return g.answerEnded(lv)
	}
	if err := acquireKill(ctx, lv); err != nil {
		return command.Run{}, err
	}
	err := g.stopKill(ctx, lv)
	releaseKill(lv)
	if err != nil {
		return outward(g.view(lv)), err
	}
	// The watcher writes the end; wait for it (it may be inside an inspect,
	// and gives the stream streamDrain to close).
	w := time.NewTimer(g.tm.callBound + g.tm.streamDrain)
	defer w.Stop()
	select {
	case <-lv.done:
	case <-w.C:
	case <-ctx.Done():
	}
	rec := g.view(lv)
	if !ended(rec.Status) {
		// The daemon confirmed the end; the watcher has not written it yet.
		rec.Status = command.RunStopped
	}
	return outward(rec), nil
}

// answerEnded answers a run that is no longer tracked: its end, or its
// start's failure.
func (g *Registry) answerEnded(lv *live) (command.Run, error) {
	g.mu.Lock()
	startErr, written := lv.startErr, lv.written
	g.mu.Unlock()
	if startErr != nil && !written {
		return command.Run{}, ErrNoRun
	}
	return outward(g.view(lv)), nil
}

// List answers an app's kept runs, newest first, each argv cut to 512 bytes
// in total, with the app's and the server's live-run counts.
func (g *Registry) List(appID string) (runs []command.Run, runningApp, runningServer int, err error) {
	if err := checkAppID(appID); err != nil {
		return nil, 0, 0, err
	}
	select {
	case <-g.swept:
	case <-g.life.Done():
		return nil, 0, 0, errShutdown
	}
	stored, err := g.store.List(appID)
	if err != nil {
		return nil, 0, 0, err
	}
	g.mu.Lock()
	tracked := make(map[int]*live)
	for i, r := range stored {
		if lv := g.runs[runKey{appID, r.RunID}]; lv != nil {
			tracked[i] = lv
		}
	}
	runningApp, runningServer = g.countLocked(appID)
	g.mu.Unlock()
	for i, lv := range tracked {
		stored[i] = g.view(lv)
	}
	for i := range stored {
		stored[i] = outward(cutArgv(stored[i]))
	}
	return stored, runningApp, runningServer, nil
}

// cutArgv cuts r's argv to listArgvMax bytes in total (never inside a
// character), into a new slice.
func cutArgv(r command.Run) command.Run {
	total := 0
	for _, a := range r.Argv {
		total += len(a)
	}
	if total <= listArgvMax {
		return r
	}
	var argv []string
	room := listArgvMax
	for _, a := range r.Argv {
		if len(a) > room {
			cut := room
			for cut > 0 && !utf8.RuneStart(a[cut]) {
				cut--
			}
			if cut > 0 {
				argv = append(argv, a[:cut])
			}
			break
		}
		argv = append(argv, a)
		room -= len(a)
	}
	r.Argv, r.ArgvTruncated = argv, true
	return r
}

// Live answers every live run, for agent.update's refusal message.
func (g *Registry) Live() []command.Run {
	g.mu.Lock()
	lvs := make([]*live, 0, len(g.runs))
	for _, lv := range g.runs {
		lvs = append(lvs, lv)
	}
	g.mu.Unlock()
	runs := make([]command.Run, 0, len(lvs))
	for _, lv := range lvs {
		runs = append(runs, outward(g.view(lv)))
	}
	return runs
}

// Forget closes the registry to an app, stops its live runs and removes its
// folder, all within forgetBound. A run whose container is already gone is
// left to its watcher (no helper); one that cannot be stopped in time keeps
// its slot and its watcher, but writes nothing more.
func (g *Registry) Forget(ctx context.Context, appID string) {
	if !command.ValidAppID(appID) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, g.tm.forget)
	defer cancel()
	_ = g.waitSwept(ctx)
	g.mu.Lock()
	g.closed[appID] = true
	var lvs []*live
	for k, lv := range g.runs {
		if k.app == appID {
			lvs = append(lvs, lv)
		}
	}
	g.mu.Unlock()

	var wg sync.WaitGroup
	for _, lv := range lvs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.forgetRun(ctx, lv)
		}()
	}
	wg.Wait()
	// A write that began before the app was closed finishes before the
	// folder goes; later ones see it closed.
	for _, lv := range lvs {
		lv.putMu.Lock()
		lv.putMu.Unlock() //nolint:staticcheck // a barrier
	}
	if err := g.store.RemoveApp(appID); err != nil {
		g.warn("exec runs folder not removed", "app", appID, "error", err)
	}
}

func (g *Registry) forgetRun(ctx context.Context, lv *live) {
	select {
	case <-lv.left:
	case <-ctx.Done():
		return
	}
	if lv.isDone() {
		return
	}
	g.mu.Lock()
	cid, appID, runID := lv.rec.ContainerID, lv.rec.AppID, lv.rec.RunID
	g.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, g.tm.callBound)
	running, err := g.eng.ContainerRunning(cctx, cid)
	cancel()
	if err == nil && !running {
		lv.poke() // the watcher's inspect ends it
	} else if acquireKill(ctx, lv) == nil {
		err := g.stopKill(ctx, lv)
		releaseKill(lv)
		if err != nil {
			g.warn("exec run not stopped for a deleted app", "app", appID, "run", runID, "error", err)
		}
	}
	select {
	case <-lv.done:
	case <-ctx.Done():
	}
}

// Sweep settles the runs a previous agent left live on disk; call it once at
// agent start, before commands are served (Start, Stop and List wait for
// it). Each run gets sweepRunBound, the whole sweep sweepBound: a run whose
// container is gone, or whose processes the helper ends and the daemon
// confirms over, is marked lost; any other (the kill failed, the exec still
// reads live, no time was left) is re-adopted: it holds its slot and the
// adopt guard, is followed by inspect and killed again with the backoff,
// and ends lost. Its output is not captured any more.
func (g *Registry) Sweep(ctx context.Context) {
	defer g.sweepOnce.Do(func() { close(g.swept) })
	ctx, cancel := context.WithTimeout(ctx, g.tm.sweep)
	defer cancel()
	runs, err := g.store.All()
	if err != nil {
		g.warn("exec runs not swept", "error", err)
		return
	}
	pruned := map[string]bool{}
	for _, r := range runs {
		if ended(r.Status) {
			continue
		}
		r.OutputBytes, r.Truncated = logTotals(g.store.Dir(r.AppID), r.RunID)
		if ctx.Err() != nil {
			g.adoptRun(r)
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, g.tm.sweepRun)
		over, st, why := g.sweepOne(rctx, r)
		cancel()
		if !over {
			g.adoptRun(r)
			continue
		}
		now := time.Now().UTC()
		r.Status, r.EndedAt = command.RunLost, &now
		if st.Ended() {
			r.ExitCode = st.ExitCode
		}
		if r.Error == "" {
			r.Error = why
		}
		if err := g.store.Put(r); err != nil {
			g.warn("swept exec run not written", "app", r.AppID, "run", r.RunID, "error", err)
		}
		pruned[r.AppID] = true
	}
	for app := range pruned {
		if err := g.store.Prune(app, g.tm.keepEnded); err != nil {
			g.warn("exec runs not pruned", "app", app, "error", err)
		}
	}
}

// sweepOne decides whether a run left live is over; why says how.
func (g *Registry) sweepOne(ctx context.Context, r command.Run) (over bool, st dockerapi.ExecState, why string) {
	const restarted = "the agent restarted while the command ran"
	if r.ContainerID == "" || r.ExecID == "" {
		// Recorded before its exec was created, or created and never
		// started (the start comes after the exec id is written).
		return true, st, "the agent restarted before the command started"
	}
	cctx, cancel := context.WithTimeout(ctx, g.tm.callBound)
	running, err := g.eng.ContainerRunning(cctx, r.ContainerID)
	cancel()
	if err != nil {
		g.warn("swept exec run's container not checked", "app", r.AppID, "run", r.RunID, "error", err)
		return false, st, ""
	}
	if !running {
		return true, st, restarted + "; its container is gone"
	}
	st, _, ended, err := g.killConfirmed(ctx, r.ContainerID, r.RunID, r.ExecID)
	if err != nil {
		g.warn("swept exec run not killed", "app", r.AppID, "run", r.RunID, "error", err)
	}
	if !ended {
		return false, st, ""
	}
	return true, st, restarted + "; it was stopped"
}

// adoptRun tracks a run Sweep could not end: it holds a slot and the adopt
// guard until its watcher sees it end.
func (g *Registry) adoptRun(r command.Run) {
	var release func()
	if g.adopt != nil {
		rel, err := g.adopt(r.AppID)
		if err != nil {
			g.warn("swept exec run not guarded", "app", r.AppID, "run", r.RunID, "error", err)
		} else {
			release = rel
		}
	}
	lv := newLive(r)
	lv.adopted = true
	lv.written = true
	lv.release = release
	lv.closeLeft()
	g.mu.Lock()
	g.runs[runKey{r.AppID, r.RunID}] = lv
	g.mu.Unlock()
	g.wg.Add(1)
	go g.watch(lv)
}

// logTotals reads a run's output log for its total and whether the oldest
// bytes were dropped (a run whose watcher is gone never recorded them).
func logTotals(dir, runID string) (total int64, truncated bool) {
	segs, _, err := listSegments(dir, runID)
	held := heldChain(segs)
	if err != nil || len(held) == 0 {
		return 0, false
	}
	last := held[len(held)-1]
	return last.start + last.size, held[0].start > 0
}
