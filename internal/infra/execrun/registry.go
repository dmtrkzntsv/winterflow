package execrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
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
	// ErrStopQueued is a stop that did not get a kill helper in time: the
	// server is already stopping other commands (helperSlots at a time).
	// Nothing was tried; the run goes on.
	ErrStopQueued = errors.New("the command was not stopped: the server is busy stopping other commands; try again")

	// ErrRecordUnsure is a start whose run id may be known but whose record
	// could not be read: not a refusal (command.ExecRunUnsure).
	ErrRecordUnsure = errors.New(command.ExecRunUnsure)

	errAppClosed = errors.New("the app is being deleted")
	errShutdown  = errors.New("the agent is stopping")

	// errSecretHidden replaces Docker's error for a run with secrets: the
	// daemon may quote an argument, escaped or cut.
	errSecretHidden = errors.New(SecretHiddenText)
)

// SecretHiddenText stands for Docker's error text of a run with secrets.
const SecretHiddenText = "Docker could not run the command; its message is hidden because this run uses secrets"

// secretKeep is how long the container of an ended run given a secret is
// still reported by SecretContainers.
const secretKeep = time.Hour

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

	// helperSlots is how many kill helpers run at once on the server: each
	// is a docker CLI (about 8 threads and 34 MB), and the unit caps the
	// agent's tasks and memory. The rest wait for a slot.
	helperSlots = 4
	// stopQueue bounds a Stop's wait for a helper slot (then ErrStopQueued),
	// so a user's stop answers before the API stops awaiting it.
	stopQueue = 45 * time.Second
)

// Bounds of a listed record: its argv in total bytes, each variable's value,
// and the values in all.
const (
	listArgvMax     = 512
	listValueMax    = 256
	listVariableMax = 2048
)

type timings struct {
	termGrace, retryEvery, retryMax, inspectEvery, startBound time.Duration
	killPoll, timeoutUnit, callBound, killBound               time.Duration
	sweepRun, sweep, forget, streamDrain, stopQueue           time.Duration
	keepEnded, chunkMax, helperSlots                          int
}

func currentTimings() timings {
	return timings{
		termGrace: termGrace, retryEvery: retryEvery, retryMax: retryMax, inspectEvery: inspectEvery,
		startBound: startBound, killPoll: killPoll, timeoutUnit: timeoutUnit, callBound: callBound,
		killBound: killBound, sweepRun: sweepRunBound, sweep: sweepBound, forget: forgetBound,
		streamDrain: streamDrain, stopQueue: stopQueue, keepEnded: keepEnded, chunkMax: chunkMax,
		helperSlots: helperSlots,
	}
}

// StartInput is one run to start. Run is the record: its argv as typed and
// its variables without secret values. Argv and Env are what is executed;
// they are passed to the daemon and kept nowhere else.
type StartInput struct {
	// Run.UsesSecret hides Docker's error texts (the daemon may quote a
	// value) and the container's command lines in Monitoring.
	Run     command.Run // RunID, AppID, Service, Command, Argv, User, Workdir, StartedBy, StartedByUser, Variables, UsesSecret, TimeoutSeconds (requested, 0 = default)
	Argv    []string    // what is executed; nil: Run.Argv
	Env     []string    // NAME=value, without WF_RUN_ID (appended last)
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
	// usesSecret: Docker's errors are replaced by errSecretHidden.
	usesSecret bool
	release    func()        // the hold; called once, by end or detach
	done       chan struct{} // closed when the run is no longer tracked
	left       chan struct{} // closed when the run leaves starting (or ends)
	leftOnce   sync.Once
	endOnce    sync.Once
	wake       chan struct{} // cap 1: the watcher looks at confirmed, or inspects now
	killSem    chan struct{} // cap 1: one helper per run at a time
	putMu      sync.Mutex    // orders the record writes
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
	// helpers holds one token per kill helper running (cap helperSlots).
	// A run's own killSem is always taken before it, never after.
	helpers chan struct{}
	// after is the kill retry's wait (tests record the durations).
	after func(time.Duration) <-chan time.Time

	mu     sync.Mutex
	runs   map[runKey]*live
	closed map[string]bool // apps Forget closed
	// unsaved holds final records whose write failed, answered in place of
	// the stale live record on disk until a retry writes them.
	unsaved map[runKey]command.Run
	flushMu sync.Mutex // orders unsaved retries against Forget's folder removal
	// secretEnded is the last end of a run with UsesSecret per container,
	// kept secretKeep.
	secretEnded map[string]time.Time
	// epoch is new for every registry (every agent start); seq counts the
	// changes published since (publishLocked); onChange receives them.
	epoch    string
	seq      int64
	onChange func(command.ExecRunEvent)

	swept     chan struct{}
	sweepOnce sync.Once
	wg        sync.WaitGroup
}

// NewRegistry makes a registry whose runs live as long as life. adopt takes
// the same guard a start's Hold takes, for a run re-adopted by Sweep (nil in
// tests). Sweep must be called once before runs are served.
func NewRegistry(life context.Context, store *Store, eng Engine, kill Killer, adopt func(appID string) (release func(), err error), log *logger.Logger) *Registry {
	tm := currentTimings()
	return &Registry{
		life: life, store: store, eng: eng, kill: kill, adopt: adopt, log: log,
		tm:      tm,
		helpers: make(chan struct{}, max(tm.helperSlots, 1)),
		after:   time.After,
		runs:    map[runKey]*live{},
		closed:  map[string]bool{},
		unsaved: map[runKey]command.Run{},
		swept:   make(chan struct{}),

		secretEnded: map[string]time.Time{},
		epoch:       util.GenerateID(),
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
	r.UsesSecret = false
	return r
}

// listed is a record as a list shows it, the one projection of a record
// that leaves the agent with others: outward, its argv cut to listArgvMax
// bytes, each variable's value to listValueMax and the values to
// listVariableMax in all.
func listed(r command.Run) command.Run {
	return outward(cutVariables(cutArgv(r)))
}

// cutVariables cuts r's variable values (never inside a character), into a
// new slice.
func cutVariables(r command.Run) command.Run {
	if len(r.Variables) == 0 {
		return r
	}
	vars := make([]command.RunVariable, len(r.Variables))
	room := listVariableMax
	for i, v := range r.Variables {
		v.Value = cutText(v.Value, min(listValueMax, room))
		room -= len(v.Value)
		vars[i] = v
	}
	r.Variables = vars
	return r
}

// noteSecretEndLocked keeps the end of a run given a secret for
// SecretContainers, and drops ends older than secretKeep. g.mu held.
func (g *Registry) noteSecretEndLocked(r command.Run, at time.Time) {
	if !r.UsesSecret || r.ContainerID == "" || time.Since(at) > secretKeep {
		return
	}
	if at.After(g.secretEnded[r.ContainerID]) {
		g.secretEnded[r.ContainerID] = at
	}
	for id, t := range g.secretEnded {
		if time.Since(t) > secretKeep {
			delete(g.secretEnded, id)
		}
	}
}

// SecretContainers answers the containers in which a run given a secret
// lives (started or adopted), or ended at since or later (ends are kept an
// hour). Monitoring hides their command lines: a secret in the env can still
// reach a child's command line through a shell.
func (g *Registry) SecretContainers(since time.Time) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, lv := range g.runs {
		if lv.rec.UsesSecret {
			add(lv.rec.ContainerID)
		}
	}
	for id, t := range g.secretEnded {
		if time.Since(t) > secretKeep {
			delete(g.secretEnded, id)
		} else if !t.Before(since) {
			add(id)
		}
	}
	return ids
}

// startFailed reports a run that ends provably without ever having run: it
// never left starting, has no exit code, and its end says why it never
// started (no exec was created, or the daemon read it created and never
// started). A run that may have run is never marked.
func startFailed(prev command.RunStatus, code *int, neverStarted bool) bool {
	return neverStarted && prev == command.RunStarting && code == nil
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
	closed := g.closed[r.AppID]
	g.mu.Unlock()
	if closed {
		return command.Run{}, errAppClosed
	}
	if old, ok, err := g.known(k); err != nil || ok {
		return old, err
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
	if rec, ok := g.unsaved[k]; ok {
		g.mu.Unlock()
		return outward(rec), nil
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
	// A request may only shorten the timeout.
	timeout := lim.TimeoutSeconds
	if r.TimeoutSeconds > 0 && r.TimeoutSeconds < timeout {
		timeout = r.TimeoutSeconds
	}
	// The record is whole once reserved: a resend answers it as it stands.
	// StartedAt is set again once the container is found, just before the
	// record is first written; the timeout clock counts from that one.
	lv := newLive(command.Run{
		RunID: r.RunID, AppID: r.AppID, Service: r.Service, Command: r.Command,
		Argv: slices.Clone(r.Argv), User: r.User, Workdir: r.Workdir,
		StartedBy: r.StartedBy, StartedByUser: r.StartedByUser, Status: command.RunStarting,
		StartedAt: nowMilli(), TimeoutSeconds: timeout,
		Variables: slices.Clone(r.Variables), UsesSecret: r.UsesSecret,
	})
	lv.usesSecret = r.UsesSecret
	g.runs[k] = lv
	g.mu.Unlock()

	// A same-id run that ended between the read above and the reservation
	// wrote its record before it let its slot go.
	if old, ok, err := g.store.Get(r.AppID, r.RunID); err != nil || ok {
		g.end(lv, final{status: command.RunLost, startErr: errors.New("duplicate"), neverStarted: true})
		if err != nil {
			return command.Run{}, fmt.Errorf("%w (%v)", ErrRecordUnsure, err)
		}
		return outward(old), nil
	}

	if in.Hold != nil {
		release, err := in.Hold()
		if err != nil {
			return g.failStart(lv, err)
		}
		lv.release = release
	}
	cctx, cancel := context.WithDeadline(ctx, startBy)
	cid, err := g.eng.FindServiceContainer(cctx, in.Project, r.Service)
	cancel()
	if err != nil {
		return g.failStart(lv, err)
	}
	g.mu.Lock()
	if g.closed[r.AppID] {
		g.mu.Unlock()
		return g.failStart(lv, errAppClosed)
	}
	lv.rec.ContainerID = cid
	lv.rec.StartedAt = nowMilli() // the lookup may have taken up to startBound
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

	// What is executed goes to the daemon only.
	argv := in.Argv
	if argv == nil {
		argv = r.Argv
	}
	env := append(slices.Clone(in.Env), "WF_RUN_ID="+r.RunID)
	cctx, cancel = context.WithDeadline(ctx, startBy)
	execID, err := g.eng.ExecCreate(cctx, cid, dockerapi.ExecSpec{
		Cmd: slices.Clone(argv), Env: env, User: r.User, WorkingDir: r.Workdir,
	})
	cancel()
	if err != nil {
		return g.failStart(lv, g.dockerErr(lv, err))
	}
	// Created, never started: until the watcher runs no process exists, so
	// a start that outlived Forget, or the agent, stops here.
	g.mu.Lock()
	lv.rec.ExecID = execID
	closed = g.closed[r.AppID]
	g.mu.Unlock()
	if closed {
		return g.failStart(lv, errAppClosed)
	}
	if err := g.save(lv); err != nil {
		return g.failStart(lv, err)
	}
	if g.life.Err() != nil {
		return g.failStart(lv, errShutdown)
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

// Known answers the record of a run id the registry knows (tracked, or
// ended and on disk), so a resent start answers it before anything about
// the request is read: a save may since have dropped the command or the
// service it names. ok is false for an unknown id; a record that cannot be
// read is ErrRecordUnsure. Start checks again, atomically.
func (g *Registry) Known(ctx context.Context, appID, runID string) (command.Run, bool, error) {
	if err := checkIDs(appID, runID); err != nil {
		return command.Run{}, false, err
	}
	if err := g.waitSwept(ctx); err != nil {
		return command.Run{}, false, err
	}
	return g.known(runKey{appID, runID})
}

func (g *Registry) known(k runKey) (command.Run, bool, error) {
	g.mu.Lock()
	lv := g.runs[k]
	g.mu.Unlock()
	if lv != nil {
		return outward(g.view(lv)), true, nil
	}
	if rec, ok := g.retryUnsaved(k); ok {
		return outward(rec), true, nil
	}
	old, ok, err := g.store.Get(k.app, k.run)
	if err != nil {
		return command.Run{}, false, fmt.Errorf("%w (%v)", ErrRecordUnsure, err)
	}
	return outward(old), ok, nil
}

// nowMilli is the time a record keeps: UTC, whole milliseconds.
func nowMilli() time.Time { return time.Now().UTC().Truncate(time.Millisecond) }

// dockerErr is err as a run may keep, log or answer it: the fixed text for a
// run with secrets.
func (g *Registry) dockerErr(lv *live, err error) error {
	if err != nil && lv.usesSecret {
		return errSecretHidden
	}
	return err
}

// failStart ends a run whose start failed before its watcher began (so
// before its exec, if any, was started): a record already written is
// rewritten as lost with the error.
func (g *Registry) failStart(lv *live, err error) (command.Run, error) {
	g.end(lv, final{status: command.RunLost, errText: err.Error(), startErr: err, neverStarted: true})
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
	g.flushApp(rec.AppID) // the disk takes writes again
	return nil
}

// keepUnsavedLocked keeps rec as an unsaved final record, at most keepEnded
// per app (the oldest ended dropped). g.mu held.
func (g *Registry) keepUnsavedLocked(rec command.Run) {
	g.unsaved[runKey{rec.AppID, rec.RunID}] = rec
	n := 0
	var oldest runKey
	var oldestAt time.Time
	for k, r := range g.unsaved {
		if k.app != rec.AppID {
			continue
		}
		n++
		if r.EndedAt != nil && (oldestAt.IsZero() || r.EndedAt.Before(oldestAt)) {
			oldest, oldestAt = k, *r.EndedAt
		}
	}
	if n > g.tm.keepEnded && !oldestAt.IsZero() {
		delete(g.unsaved, oldest)
	}
}

// retryUnsaved answers run k's unsaved final record, if it has one, and
// tries to write it again.
func (g *Registry) retryUnsaved(k runKey) (command.Run, bool) {
	g.mu.Lock()
	rec, ok := g.unsaved[k]
	g.mu.Unlock()
	if !ok {
		return command.Run{}, false
	}
	g.flushMu.Lock()
	defer g.flushMu.Unlock()
	g.mu.Lock()
	cur, still := g.unsaved[k]
	closed := g.closed[k.app]
	g.mu.Unlock()
	if !still || closed {
		return rec, true
	}
	if err := g.store.Put(cur); err != nil {
		g.debug("exec run record still not written", "app", k.app, "run", k.run, "error", err)
		return cur, true
	}
	g.mu.Lock()
	delete(g.unsaved, k)
	g.mu.Unlock()
	return cur, true
}

// flushApp retries an app's unsaved final records.
func (g *Registry) flushApp(appID string) {
	g.mu.Lock()
	var keys []runKey
	for k := range g.unsaved {
		if k.app == appID {
			keys = append(keys, k)
		}
	}
	g.mu.Unlock()
	for _, k := range keys {
		g.retryUnsaved(k)
	}
}

// final is how a run ended.
type final struct {
	status   command.RunStatus
	code     *int
	errText  string
	startErr error // the start failed: Start answers this error
	// neverStarted: the run provably never ran (StartFailed when it is
	// still starting).
	neverStarted bool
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
		rec.StartFailed = startFailed(rec.Status, f.code, f.neverStarted)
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
		var putErr error
		if written {
			lv.putMu.Lock()
			putErr = g.putLocked(lv, rec)
			lv.putMu.Unlock()
			if putErr != nil {
				g.warn("exec run record not written", "app", rec.AppID, "run", rec.RunID, "error", putErr)
			}
		}
		g.mu.Lock()
		lv.rec = rec
		lv.startErr = f.startErr
		delete(g.runs, runKey{rec.AppID, rec.RunID})
		g.noteSecretEndLocked(rec, now)
		if !rec.StartFailed {
			g.publishLocked(rec)
		}
		closed := g.closed[rec.AppID]
		if putErr != nil && !closed {
			// The disk still says live: the final record is answered from
			// memory and written again later.
			g.keepUnsavedLocked(rec)
		}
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
	} else if r, ok := g.retryUnsaved(runKey{appID, runID}); ok {
		rec = r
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
// confirm the exec is over, else ErrStillAlive with the run unchanged (or
// ErrStopQueued when no kill helper slot came free within stopQueue). An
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
		if rec, ok := g.retryUnsaved(runKey{appID, runID}); ok {
			return outward(rec), nil
		}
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
	// The run's own kill slot (a timeout's kill may hold it) and then a
	// server slot are waited for until queueBy, so a queued stop answers
	// ErrStopQueued rather than an API timeout.
	queueBy := time.Now().Add(g.tm.stopQueue)
	qctx, cancelQ := context.WithDeadline(ctx, queueBy)
	err := acquireKill(qctx, lv)
	cancelQ()
	if err != nil {
		if ctx.Err() != nil {
			return command.Run{}, ctx.Err()
		}
		if lv.isDone() {
			return g.answerEnded(lv)
		}
		return outward(g.view(lv)), ErrStopQueued
	}
	err = g.stopKill(ctx, lv, queueBy)
	releaseKill(lv)
	if err != nil {
		if lv.isDone() {
			// It ended meanwhile: the end is the answer.
			return g.answerEnded(lv)
		}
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
		now := time.Now().UTC()
		rec.Status, rec.EndedAt = command.RunStopped, &now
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
	g.flushApp(appID)
	stored, err := g.store.List(appID)
	if err != nil {
		return nil, 0, 0, err
	}
	g.mu.Lock()
	tracked := make(map[int]*live)
	for i, r := range stored {
		k := runKey{appID, r.RunID}
		if lv := g.runs[k]; lv != nil {
			tracked[i] = lv
		} else if u, ok := g.unsaved[k]; ok {
			stored[i] = u
		}
	}
	runningApp, runningServer = g.countLocked(appID)
	g.mu.Unlock()
	for i, lv := range tracked {
		stored[i] = g.view(lv)
	}
	for i := range stored {
		stored[i] = listed(stored[i])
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
	for k := range g.unsaved {
		if k.app == appID {
			delete(g.unsaved, k)
		}
	}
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
	g.flushMu.Lock()
	g.flushMu.Unlock() //nolint:staticcheck // a barrier: a retry in flight finishes first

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
		err := g.stopKill(ctx, lv, time.Time{})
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
