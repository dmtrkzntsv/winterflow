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
// Nothing here waits for an agent on the caller's goroutine: event and
// stored make bounded database calls, a read runs on its own goroutine.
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
	// wg tracks the reads (tests wait on it).
	wg sync.WaitGroup

	mu      sync.Mutex
	servers map[string]*settingsServer
}

// settingsServer is one server's state. handle serializes the handling of
// a current answer; the other fields are guarded by settingsWatch.mu.
type settingsServer struct {
	handle sync.Mutex

	announced  string    // the newest announced rev ("" none)
	reading    bool      // a read runs
	handledRev string    // the rev and updated_at of the row handled last
	handledAt  time.Time //
	lastEvent  time.Time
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

// stateLocked is serverID's state, made on first use.
func (w *settingsWatch) stateLocked(serverID string) *settingsServer {
	st, ok := w.servers[serverID]
	if !ok {
		st = &settingsServer{lastEvent: w.now()}
		w.servers[serverID] = st
	}
	return st
}

// event remembers the newest announced rev and compares it with the
// stored row: the same rev is a current answer, another one starts a read
// (or is left to the read that runs).
func (w *settingsWatch) event(ctx context.Context, serverID string, ev command.AgentSettingsEvent) {
	if ev.Rev == "" {
		return
	}
	w.mu.Lock()
	st := w.stateLocked(serverID)
	st.announced, st.lastEvent = ev.Rev, w.now()
	w.mu.Unlock()

	gctx, cancel := context.WithTimeout(ctx, settingsDBTimeout)
	row, at, ok, err := w.repo.Get(gctx, serverID)
	cancel()
	if err != nil {
		w.log.Warn("settings: read the stored copy", "error", err, "server_id", serverID)
		return
	}
	if ok && row.Rev == ev.Rev {
		w.mu.Lock()
		done := st.handledRev == row.Rev && st.handledAt.Equal(at)
		w.mu.Unlock()
		if !done {
			w.stored(ctx, serverID, row)
		}
		return
	}
	w.mu.Lock()
	st.handledRev, st.handledAt = "", time.Time{}
	w.mu.Unlock()
	w.startRead(serverID, st, false)
}

// connected is told a server's features when its agent (re)registers,
// after they were stored. Without settings_server the server is forgotten;
// with it and nothing announced yet, one read starts at once, since the
// agent's first event is sent before its stream exists.
func (w *settingsWatch) connected(_ context.Context, serverID string, features map[string]bool) {
	if !features[command.FeatureSettingsServer] {
		w.downgraded(w.ctx, serverID)
		return
	}
	w.mu.Lock()
	st := w.stateLocked(serverID)
	start := st.announced == ""
	w.mu.Unlock()
	if start {
		w.startRead(serverID, st, true)
	}
}

// stored is told every answer written to the copy. Only an answer whose
// rev is the newest announced is current; the row is read back and, when
// it still has that rev and was not handled at its updated_at, handled.
// The answer of a read started at connect counts as announced when no
// event came meanwhile.
func (w *settingsWatch) stored(ctx context.Context, serverID string, answer command.SettingsResponse) {
	w.mu.Lock()
	st, ok := w.servers[serverID]
	if !ok {
		w.mu.Unlock()
		return
	}
	if id, _ := ctx.Value(connectReadKey{}).(string); id == serverID && st.announced == "" {
		st.announced = answer.Rev
	}
	current := answer.Rev != "" && answer.Rev == st.announced
	if !current {
		st.handledRev, st.handledAt = "", time.Time{}
	}
	w.mu.Unlock()
	if !current {
		return
	}

	st.handle.Lock()
	defer st.handle.Unlock()
	gctx, cancel := context.WithTimeout(ctx, settingsDBTimeout)
	row, at, found, err := w.repo.Get(gctx, serverID)
	cancel()
	if err != nil {
		w.log.Warn("settings: read the stored copy", "error", err, "server_id", serverID)
		return
	}
	w.mu.Lock()
	current = found && row.Rev == st.announced
	done := current && st.handledRev == row.Rev && st.handledAt.Equal(at)
	w.mu.Unlock()
	if !current || done {
		return
	}

	rctx, cancel := context.WithTimeout(ctx, settingsDBTimeout)
	applied, err := w.reconcile(rctx, serverID, row)
	cancel()
	if err != nil {
		w.log.Warn("settings: apply the agent's answer", "error", err, "server_id", serverID)
		return
	}
	if !applied {
		return
	}
	nctx, cancel := context.WithTimeout(ctx, settingsDBTimeout)
	err = w.notify(nctx, serverID)
	cancel()
	if err != nil {
		w.log.Warn("settings: tell the organization", "error", err, "server_id", serverID)
		return
	}
	w.mu.Lock()
	if w.servers[serverID] == st {
		st.handledRev, st.handledAt = row.Rev, at
	}
	w.mu.Unlock()
}

// downgraded forgets a server whose agent no longer has settings_server.
func (w *settingsWatch) downgraded(_ context.Context, serverID string) {
	w.mu.Lock()
	delete(w.servers, serverID)
	w.mu.Unlock()
}

// startRead starts the server's read unless one runs.
func (w *settingsWatch) startRead(serverID string, st *settingsServer, connect bool) {
	w.mu.Lock()
	if st.reading || w.servers[serverID] != st {
		w.mu.Unlock()
		return
	}
	st.reading = true
	w.mu.Unlock()
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.readLoop(serverID, st, connect)
	}()
}

// readLoop reads the agent's settings. When the announced rev changed
// during a read and the row still differs from it, one more follows at
// once. A failed read ends the loop; the next event tries again.
func (w *settingsWatch) readLoop(serverID string, st *settingsServer, connect bool) {
	for {
		w.mu.Lock()
		want := st.announced
		w.mu.Unlock()
		ctx := w.ctx
		if connect {
			ctx = context.WithValue(ctx, connectReadKey{}, serverID)
		}
		connect = false
		if err := w.read(ctx, serverID); err != nil {
			w.endRead(st)
			if w.ctx.Err() == nil {
				w.log.Warn("settings: read the agent's settings", "error", err, "server_id", serverID)
			}
			return
		}
		gctx, cancel := context.WithTimeout(w.ctx, settingsDBTimeout)
		row, _, ok, err := w.repo.Get(gctx, serverID)
		cancel()
		if err != nil {
			w.endRead(st)
			w.log.Warn("settings: read the stored copy", "error", err, "server_id", serverID)
			return
		}
		w.mu.Lock()
		again := st.announced != want && (!ok || row.Rev != st.announced) && w.servers[serverID] == st
		if !again {
			st.reading = false
		}
		w.mu.Unlock()
		if !again {
			return
		}
	}
}

func (w *settingsWatch) endRead(st *settingsServer) {
	w.mu.Lock()
	st.reading = false
	w.mu.Unlock()
}

// prune forgets the servers without an event for a day and the servers
// that are gone (deleted, possibly on another replica). A server whose
// read runs is kept.
func (w *settingsWatch) prune(ctx context.Context) error {
	now := w.now()
	var ids []string
	w.mu.Lock()
	for id, st := range w.servers {
		switch {
		case st.reading:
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
		if st, found := w.servers[id]; found && !st.reading {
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
