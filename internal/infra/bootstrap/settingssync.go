package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/pkg/logger"
)

const (
	// settingsReadWait bounds the wait for one settings.get answer.
	settingsReadWait = 30 * time.Second
	// settingsDBTimeout bounds one database call.
	settingsDBTimeout = 10 * time.Second
	// settingsIdle is how long a server's state is kept without an event.
	settingsIdle = 24 * time.Hour
)

var (
	errSettingsNoAnswer = errors.New("the agent did not answer in time")
	errSettingsDecode   = errors.New("the agent's settings could not be read")
)

// reconcileFunc applies a current answer beyond the stored row; applied
// is true when the stored row still had the answer's rev and the server
// still has settings_server.
type reconcileFunc func(ctx context.Context, serverID string, answer command.SettingsResponse) (applied bool, err error)

// reconcileNothing applies nothing and reports it applied.
func reconcileNothing(context.Context, string, command.SettingsResponse) (bool, error) {
	return true, nil
}

// settingsWatch keeps the API's copy of each agent's settings current. An
// agent with settings_server announces its rev in an agent.settings event
// on every change and once a minute. When the stored row has another rev,
// the agent is asked (settings.get), one read at a time per server; when
// it has the announced rev, the answer is current and is handled once per
// process: reconcile, then a server_settings notification to the server's
// organization, so every replica's browsers hear of it.
//
// A current answer counts as handled under the row's rev and updated_at,
// so a row overwritten and repaired, by whichever replica, is handled
// again. updated_at has whole seconds: a row this process saw differ from
// the announced rev loses its mark, so a repair within the same second is
// handled again too.
//
// event, connected and stored run on goroutines every command and event
// shares (the events subscriber, the result handler): they only change the
// server's state in memory. The work runs on the server's own goroutines:
// at most one worker, which compares the row with the announced rev and
// handles a current answer (repeated requests merge), and at most one
// read beside it, so a save's answer is handled while a read waits.
type settingsWatch struct {
	ctx       context.Context
	repo      port.ServerSettingsRepository // reads only
	read      func(ctx context.Context, serverID string) error
	reconcile reconcileFunc
	notify    func(ctx context.Context, serverID string) error
	// exists tells whether a server is still known (nil: always).
	exists func(ctx context.Context, serverID string) (bool, error)
	log    *logger.Logger
	now    func() time.Time
	// wg tracks the workers and the reads (tests wait on it).
	wg sync.WaitGroup

	mu      sync.Mutex
	servers map[string]*settingsServer
}

// settingsServer is one server's state, guarded by settingsWatch.mu.
type settingsServer struct {
	announced  string    // the newest announced rev ("" none)
	handledRev string    // the rev and updated_at of the row handled last
	handledAt  time.Time //
	lastEvent  time.Time

	reading bool // the read runs
	working bool // the worker runs
	// check asks the worker to compare the row with the announced rev and
	// read when they differ; handle to handle the row when it is current.
	check, handle bool
	// epoch changes when the server is forgotten while its goroutines
	// run; what they started before writes no handled mark.
	epoch int
	// forgotten: downgraded while its goroutines run; the last to end
	// removes the state.
	forgotten bool
}

// connectReadKey marks the context of a read started at connect; its value
// is the server id.
type connectReadKey struct{}

func newSettingsWatch(ctx context.Context, repo port.ServerSettingsRepository, read func(ctx context.Context, serverID string) error,
	reconcile reconcileFunc, notify func(ctx context.Context, serverID string) error, log *logger.Logger) *settingsWatch {
	return &settingsWatch{
		ctx: ctx, repo: repo, read: read, reconcile: reconcile, notify: notify, log: log,
		now: time.Now, servers: map[string]*settingsServer{},
	}
}

// stateLocked is serverID's state, made on first use; a forgotten one is
// taken up again.
func (w *settingsWatch) stateLocked(serverID string) *settingsServer {
	st, ok := w.servers[serverID]
	if !ok {
		st = &settingsServer{}
		w.servers[serverID] = st
	}
	st.forgotten, st.lastEvent = false, w.now()
	return st
}

// event remembers the newest announced rev; the worker compares it with
// the stored row.
func (w *settingsWatch) event(_ context.Context, serverID string, ev command.AgentSettingsEvent) {
	if ev.Rev == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.stateLocked(serverID)
	st.announced, st.check = ev.Rev, true
	w.workLocked(serverID, st)
}

// connected is told a server's features when its agent (re)registers,
// after they were stored. Without settings_server the server is forgotten;
// with it and nothing announced yet, one read starts at once, since the
// agent's first event is sent before its stream exists.
func (w *settingsWatch) connected(ctx context.Context, serverID string, features map[string]bool) {
	if !features[command.FeatureSettingsServer] {
		w.downgraded(ctx, serverID)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.stateLocked(serverID)
	if st.announced == "" {
		w.readLocked(serverID, st, true)
	}
}

// stored is told every answer written to the copy. Only an answer whose
// rev is the newest announced is current: the worker reads the row back
// and handles it. The answer of a read started at connect counts as
// announced when no event came meanwhile.
func (w *settingsWatch) stored(ctx context.Context, serverID string, answer command.SettingsResponse) {
	w.mu.Lock()
	defer w.mu.Unlock()
	st, ok := w.servers[serverID]
	if !ok || st.forgotten {
		return
	}
	if id, _ := ctx.Value(connectReadKey{}).(string); id == serverID && st.announced == "" {
		st.announced = answer.Rev
	}
	if answer.Rev == "" || answer.Rev != st.announced {
		st.handledRev, st.handledAt = "", time.Time{}
		return
	}
	st.handle = true
	w.workLocked(serverID, st)
}

// downgraded forgets a server whose agent no longer has settings_server.
// While its goroutines run the state stays, emptied, so a connect then
// starts no second read; they end without a handled mark.
func (w *settingsWatch) downgraded(_ context.Context, serverID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	st, ok := w.servers[serverID]
	if !ok {
		return
	}
	if !st.reading && !st.working {
		delete(w.servers, serverID)
		return
	}
	st.announced, st.handledRev, st.handledAt = "", "", time.Time{}
	st.check, st.handle, st.forgotten = false, false, true
	st.epoch++
}

// workLocked starts the server's worker unless it runs.
func (w *settingsWatch) workLocked(serverID string, st *settingsServer) {
	if st.working {
		return
	}
	st.working = true
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.work(serverID, st)
	}()
}

// readLocked starts the server's read unless it runs.
func (w *settingsWatch) readLocked(serverID string, st *settingsServer, connect bool) {
	if st.reading {
		return
	}
	st.reading = true
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.readOnce(serverID, st, connect)
	}()
}

// endLocked removes a forgotten state once its last goroutine ended.
func (w *settingsWatch) endLocked(serverID string, st *settingsServer) {
	if st.forgotten && !st.reading && !st.working && w.servers[serverID] == st {
		delete(w.servers, serverID)
	}
}

// work runs the requests made meanwhile, merged, until none is left.
func (w *settingsWatch) work(serverID string, st *settingsServer) {
	for {
		w.mu.Lock()
		if !st.check && !st.handle {
			st.working = false
			w.endLocked(serverID, st)
			w.mu.Unlock()
			return
		}
		check, epoch := st.check, st.epoch
		st.check, st.handle = false, false
		w.mu.Unlock()
		if w.ctx.Err() != nil {
			w.mu.Lock()
			st.working = false
			w.mu.Unlock()
			return
		}
		w.settle(serverID, st, check, epoch)
	}
}

// settle reads the row: one with the announced rev is handled unless it
// was at its updated_at; another one loses the handled mark and, when
// check, is read from the agent.
func (w *settingsWatch) settle(serverID string, st *settingsServer, check bool, epoch int) {
	gctx, cancel := context.WithTimeout(w.ctx, settingsDBTimeout)
	row, at, ok, err := w.repo.Get(gctx, serverID)
	cancel()
	if err != nil {
		w.log.Warn("settings: read the stored copy", "error", err, "server_id", serverID)
		return
	}
	w.mu.Lock()
	if st.epoch != epoch {
		w.mu.Unlock()
		return
	}
	current := ok && row.Rev != "" && row.Rev == st.announced
	if !current {
		st.handledRev, st.handledAt = "", time.Time{}
		if check && st.announced != "" {
			w.readLocked(serverID, st, false)
		}
		w.mu.Unlock()
		return
	}
	done := st.handledRev == row.Rev && st.handledAt.Equal(at)
	w.mu.Unlock()
	if done {
		return
	}

	rctx, cancel := context.WithTimeout(w.ctx, settingsDBTimeout)
	applied, err := w.reconcile(rctx, serverID, row)
	cancel()
	if err != nil {
		w.log.Warn("settings: apply the agent's answer", "error", err, "server_id", serverID)
		return
	}
	if !applied {
		return
	}
	nctx, cancel := context.WithTimeout(w.ctx, settingsDBTimeout)
	err = w.notify(nctx, serverID)
	cancel()
	if err != nil {
		w.log.Warn("settings: tell the organization", "error", err, "server_id", serverID)
		return
	}
	w.mu.Lock()
	if st.epoch == epoch {
		st.handledRev, st.handledAt = row.Rev, at
	}
	w.mu.Unlock()
}

// readOnce reads the agent's settings; its answer is stored (and passed to
// stored) before it returns. When the announced rev changed during the
// read, the worker compares again, which reads once more if the row still
// differs. A failed read is not retried; the next event tries again.
func (w *settingsWatch) readOnce(serverID string, st *settingsServer, connect bool) {
	w.mu.Lock()
	want, epoch := st.announced, st.epoch
	w.mu.Unlock()
	ctx := w.ctx
	if connect {
		ctx = context.WithValue(ctx, connectReadKey{}, serverID)
	}
	err := w.read(ctx, serverID)
	if err != nil && w.ctx.Err() == nil {
		w.log.Warn("settings: read the agent's settings", "error", err, "server_id", serverID)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st.reading = false
	if err == nil && st.epoch == epoch && st.announced != want && w.ctx.Err() == nil {
		st.check = true
		w.workLocked(serverID, st)
	}
	w.endLocked(serverID, st)
}

// prune forgets the servers without an event for a day and the servers
// that are gone (deleted, possibly on another replica). A server whose
// worker or read runs is kept.
func (w *settingsWatch) prune(ctx context.Context) error {
	now := w.now()
	var ids []string
	w.mu.Lock()
	for id, st := range w.servers {
		switch {
		case st.reading || st.working:
		case now.Sub(st.lastEvent) > settingsIdle:
			delete(w.servers, id)
		default:
			ids = append(ids, id)
		}
	}
	w.mu.Unlock()
	if w.exists == nil {
		return nil
	}
	for _, id := range ids {
		ok, err := w.exists(ctx, id)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		w.mu.Lock()
		if st, found := w.servers[id]; found && !st.reading && !st.working {
			delete(w.servers, id)
		}
		w.mu.Unlock()
	}
	return nil
}

// newSettingsRead is the watch's read: settings.get dispatched for no user
// with its own result channel. The answer is stored through repo (the
// watched repository, so stored sees it) before the read returns; only
// that answer ends the read, at most wait after the dispatch.
func newSettingsRead(d port.CommandDispatcher, repo func() port.ServerSettingsRepository, wait time.Duration,
	log *logger.Logger) func(ctx context.Context, serverID string) error {
	return func(ctx context.Context, serverID string) error {
		ch, deliver := port.NewResultChan()
		dctx, cancel := context.WithTimeout(ctx, settingsDBTimeout)
		_, err := d.Dispatch(dctx, port.DispatchInput{
			AgentID: serverID, Type: command.TypeSettingsGet, Payload: command.SettingsGetRequest{}, Wait: wait,
			OnResult: func(res port.CommandResult) {
				if res.Success {
					res = storeSettings(ctx, repo(), serverID, res, log)
				}
				deliver(res)
			},
		})
		cancel()
		if err != nil {
			return err
		}
		res, ok := port.AwaitResult(ctx, ch, wait)
		if !ok {
			if err := ctx.Err(); err != nil {
				return err
			}
			return errSettingsNoAnswer
		}
		return res.Err()
	}
}

// storeSettings records a settings answer; a failure turns the result into
// one.
func storeSettings(ctx context.Context, repo port.ServerSettingsRepository, serverID string, res port.CommandResult,
	log *logger.Logger) port.CommandResult {
	var got command.SettingsResponse
	if err := json.Unmarshal(res.Payload, &got); err != nil {
		return port.CommandResult{Error: errSettingsDecode.Error()}
	}
	pctx, cancel := context.WithTimeout(ctx, settingsDBTimeout)
	err := repo.Put(pctx, serverID, got)
	cancel()
	if err != nil {
		log.Warn("settings: store the agent's answer", "error", err, "server_id", serverID)
		return port.CommandResult{Error: err.Error()}
	}
	return res
}

// watchedSettings is the settings repository every user gets: each answer
// stored is passed to the watch.
type watchedSettings struct {
	port.ServerSettingsRepository
	watch *settingsWatch
}

func (r watchedSettings) Put(ctx context.Context, serverID string, answer command.SettingsResponse) error {
	if err := r.ServerSettingsRepository.Put(ctx, serverID, answer); err != nil {
		return err
	}
	r.watch.stored(ctx, serverID, answer)
	return nil
}
