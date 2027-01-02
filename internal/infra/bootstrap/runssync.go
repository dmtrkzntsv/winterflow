package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

const (
	// runsPageWait bounds the wait for one exec.history page.
	runsPageWait = 30 * time.Second
	// runsRetryFirst is the pause after a failed catch-up, doubled after
	// each further failure up to runsRetryMax; it never gives up.
	runsRetryFirst = 30 * time.Second
	runsRetryMax   = 10 * time.Minute
	// runsUnknownRetries is how often a catch-up that met records of apps
	// the API does not have is tried again for one revision; then that
	// revision counts as seen.
	runsUnknownRetries = 5
	// runsIdle is how long a server's state is kept without a report.
	runsIdle = 24 * time.Hour
	// runsWriteTimeout bounds one database call.
	runsWriteTimeout = 10 * time.Second
	// runsMaxPages and runsMaxNoted bound one catch-up: more pages than
	// an agent can hold, or more live events than it can start meanwhile,
	// fail it.
	runsMaxPages = 1000
	runsMaxNoted = 10000
)

var (
	errRunsNoAnswer   = errors.New("the agent did not answer in time")
	errRunsNoRevision = errors.New("the agent's history has no revision")
	errRunsStuck      = errors.New("the agent's history cursor does not advance")
	errRunsTooLong    = errors.New("the agent's history has too many pages")
	errRunsTooMany    = errors.New("too many runs started during the catch-up")
)

// runsSync keeps command_runs in step with the agents' run registries. An
// exec.run event is stored at once; its revision (an epoch, new at every
// agent start, and a sequence number) shows whether an event was missed.
// Every apps.status report carries the agent's current revision: when it is
// not the one known, the agent's history is read (exec.history, a catch-up)
// on a goroutine of its own, one at a time per server and process. Each
// change notifies the server's organization with a command_run event.
//
// Nothing here waits for an agent on the caller's goroutine: event writes
// to the database (bounded), report only decides and starts a catch-up.
type runsSync struct {
	ctx      context.Context
	repo     port.CommandRunRepository
	dispatch port.CommandDispatcher
	fan      *statusFanout
	// exists tells whether a server is still known (nil: always).
	exists   func(ctx context.Context, serverID string) (bool, error)
	log      *logger.Logger
	now      func() time.Time
	pageWait time.Duration
	// wg tracks the catch-up goroutines (tests wait on it).
	wg sync.WaitGroup

	mu      sync.Mutex
	servers map[string]*runsServer
}

// runsServer is one server's state. write serializes an event's decision
// and write with a catch-up's notes and its end, so a live record is
// either noted by the catch-up or decided against the revision it set.
// The other fields are guarded by runsSync.mu (taken after write).
type runsServer struct {
	write sync.Mutex

	known      command.RunsRev // Epoch "" when none is known
	running    bool            // a catch-up runs
	noted      []notedRun      // live records stored while it runs
	failures   int             // failed catch-ups in a row
	retryAt    time.Time       // no catch-up before
	unknownRev command.RunsRev // the revision that met unknown apps
	unknownN   int             // how often it did
	lastReport time.Time
}

// notedRun is a live record an event stored during a catch-up.
type notedRun struct {
	key command.RunKey
	rev command.RunsRev
}

func newRunsSync(ctx context.Context, repo port.CommandRunRepository, d port.CommandDispatcher, fan *statusFanout,
	exists func(ctx context.Context, serverID string) (bool, error), log *logger.Logger) *runsSync {
	return &runsSync{
		ctx: ctx, repo: repo, dispatch: d, fan: fan, exists: exists, log: log,
		now: time.Now, pageWait: runsPageWait, servers: map[string]*runsServer{},
	}
}

// stateLocked is serverID's state, made on first use.
func (s *runsSync) stateLocked(serverID string) *runsServer {
	st, ok := s.servers[serverID]
	if !ok {
		st = &runsServer{lastReport: s.now()}
		s.servers[serverID] = st
	}
	return st
}

// event stores one exec.run record. A live record the known revision
// already covers (same epoch, not newer) is dropped: a catch-up stored it,
// or its end. So is a live record of another epoch, or of none known: it
// may be a late start whose end is stored, and a catch-up is started
// instead. Anything else is stored and the organization told. The known
// revision moves only to the next one, and only once the record is stored.
func (s *runsSync) event(ctx context.Context, serverID string, ev command.ExecRunEvent) {
	s.mu.Lock()
	st := s.stateLocked(serverID)
	s.mu.Unlock()

	st.write.Lock()
	s.mu.Lock()
	live := ev.Run.EndedAt == nil
	sameEpoch := st.known.Epoch != "" && ev.Rev.Epoch == st.known.Epoch
	start := !sameEpoch && s.claimLocked(st)
	drop := live && (!sameEpoch || ev.Rev.Seq <= st.known.Seq)
	s.mu.Unlock()
	if start {
		s.start(serverID, st)
	}
	if drop {
		st.write.Unlock()
		return
	}

	wctx, cancel := context.WithTimeout(ctx, runsWriteTimeout)
	unknown, err := s.repo.UpsertRuns(wctx, serverID, []command.Run{ev.Run})
	cancel()
	s.mu.Lock()
	if err == nil && !unknown && sameEpoch && ev.Rev.Epoch == st.known.Epoch && ev.Rev.Seq == st.known.Seq+1 {
		st.known.Seq = ev.Rev.Seq
	}
	// One past the bound is kept: it fails the catch-up.
	if err == nil && live && st.running && len(st.noted) <= runsMaxNoted {
		st.noted = append(st.noted, notedRun{key: keyOf(ev.Run), rev: ev.Rev})
	}
	s.mu.Unlock()
	st.write.Unlock()
	if err != nil {
		s.log.Warn("command history: store a run", "error", err, "server_id", serverID, "app_id", ev.Run.AppID)
	}
	s.notify(ctx, serverID, ev.Run.AppID)
}

// report takes the revision of an apps.status report (nil: an agent
// without command history). One the known revision covers changes
// nothing; else a catch-up starts, unless one runs or the pause after a
// failed one has not passed.
func (s *runsSync) report(serverID string, rev *command.RunsRev) {
	if rev == nil {
		return
	}
	s.mu.Lock()
	st := s.stateLocked(serverID)
	st.lastReport = s.now()
	start := false
	if st.known.Epoch == "" || rev.Epoch != st.known.Epoch || rev.Seq > st.known.Seq {
		start = s.claimLocked(st)
	}
	s.mu.Unlock()
	if start {
		s.start(serverID, st)
	}
}

// claimLocked reserves the server's catch-up: none may run, and the pause
// after a failed one must have passed.
func (s *runsSync) claimLocked(st *runsServer) bool {
	if st.running || s.now().Before(st.retryAt) {
		return false
	}
	st.running, st.noted = true, nil
	return true
}

// start runs a claimed catch-up on its own goroutine, ended by s.ctx.
func (s *runsSync) start(serverID string, st *runsServer) {
	s.wg.Add(1)
	guard.Go(s.ctx, func() {
		defer s.wg.Done()
		s.catchUp(serverID, st)
	})
}

// catchUp reads the agent's whole history into command_runs. The rows
// stored as live are noted first; after the last page, those of them (and
// of the live records events stored meanwhile, up to the answer's
// revision) the agent no longer runs are marked lost. Only then does the
// answer's revision count as seen.
func (s *runsSync) catchUp(serverID string, st *runsServer) {
	st.write.Lock()
	dctx, cancel := context.WithTimeout(s.ctx, runsWriteTimeout)
	before, err := s.repo.LiveRuns(dctx, serverID)
	cancel()
	st.write.Unlock()
	if err != nil {
		s.failed(serverID, st, "read the live runs", err)
		return
	}

	first, unknown, err := s.readHistory(serverID)
	if err != nil {
		s.failed(serverID, st, "read the agent's history", err)
		return
	}

	st.write.Lock()
	s.mu.Lock()
	if len(st.noted) > runsMaxNoted {
		s.mu.Unlock()
		st.write.Unlock()
		s.failed(serverID, st, "note the runs started meanwhile", errRunsTooMany)
		return
	}
	candidates := before
	for _, n := range st.noted {
		// A record of another epoch than the answer's is not live at it
		// unless the answer lists it; one of the same epoch only when the
		// answer covers it.
		if n.rev.Epoch != first.Rev.Epoch || n.rev.Seq <= first.Rev.Seq {
			candidates = append(candidates, n.key)
		}
	}
	s.mu.Unlock()
	lost := notLive(candidates, first.Live)
	if len(lost) > 0 {
		dctx, cancel := context.WithTimeout(s.ctx, runsWriteTimeout)
		err = s.repo.MarkLost(dctx, serverID, lost, s.now())
		cancel()
	}
	if err != nil {
		st.write.Unlock()
		s.failed(serverID, st, "mark runs lost", err)
		return
	}
	s.mu.Lock()
	seen := true
	if unknown {
		if st.unknownRev != first.Rev {
			st.unknownRev, st.unknownN = first.Rev, 0
		}
		st.unknownN++
		seen = st.unknownN > runsUnknownRetries
	}
	if seen && (first.Rev.Epoch != st.known.Epoch || first.Rev.Seq > st.known.Seq) {
		st.known = first.Rev
	}
	st.running, st.noted, st.failures, st.retryAt = false, nil, 0, time.Time{}
	s.mu.Unlock()
	st.write.Unlock()

	nctx, cancel := context.WithTimeout(s.ctx, runsWriteTimeout)
	defer cancel()
	s.notify(nctx, serverID, "")
}

// readHistory reads and stores every page of the agent's history: the
// first page (with the revision and the live runs) and whether a record
// of an app the server does not have was met.
func (s *runsSync) readHistory(serverID string) (first command.ExecHistoryResponse, unknown bool, err error) {
	cursor := ""
	for page := 0; ; page++ {
		if page == runsMaxPages {
			return first, false, errRunsTooLong
		}
		resp, err := s.fetch(serverID, cursor)
		if err != nil {
			return first, false, err
		}
		if page == 0 {
			if resp.Rev.Epoch == "" {
				return first, false, errRunsNoRevision
			}
			first = resp
		}
		if len(resp.Runs) > 0 {
			dctx, cancel := context.WithTimeout(s.ctx, runsWriteTimeout)
			unk, err := s.repo.UpsertRuns(dctx, serverID, resp.Runs)
			cancel()
			if err != nil {
				return first, false, err
			}
			unknown = unknown || unk
		}
		if resp.NextCursor == "" {
			return first, unknown, nil
		}
		if resp.NextCursor == cursor {
			return first, false, errRunsStuck
		}
		cursor = resp.NextCursor
	}
}

// fetch asks the agent for one page, dispatched for no user, and awaits it
// at most pageWait.
func (s *runsSync) fetch(serverID, cursor string) (command.ExecHistoryResponse, error) {
	var out command.ExecHistoryResponse
	ch, deliver := port.NewResultChan()
	dctx, cancel := context.WithTimeout(s.ctx, runsWriteTimeout)
	_, err := s.dispatch.Dispatch(dctx, port.DispatchInput{
		AgentID: serverID, Type: command.TypeExecHistory, Payload: command.ExecHistoryRequest{Cursor: cursor},
		OnResult: deliver, Wait: s.pageWait,
	})
	cancel()
	if err != nil {
		return out, err
	}
	res, ok := port.AwaitResult(s.ctx, ch, s.pageWait)
	if !ok {
		if err := s.ctx.Err(); err != nil {
			return out, err
		}
		return out, errRunsNoAnswer
	}
	if err := res.Err(); err != nil {
		return out, err
	}
	if err := json.Unmarshal(res.Payload, &out); err != nil {
		return out, errors.New("the agent's history could not be read")
	}
	return out, nil
}

// failed ends a catch-up that stored less than everything: the revision
// is not seen, and the next attempt waits a pause that doubles with each
// failure in a row.
func (s *runsSync) failed(serverID string, st *runsServer, step string, err error) {
	s.mu.Lock()
	st.failures++
	pause := runsRetryMax
	if st.failures <= 6 {
		pause = min(runsRetryFirst<<(st.failures-1), runsRetryMax)
	}
	st.running, st.noted, st.retryAt = false, nil, s.now().Add(pause)
	s.mu.Unlock()
	s.log.Warn("command history: catch-up failed, trying again later", "server_id", serverID,
		"step", step, "error", err, "pause", pause.String())
}

// notify tells the server's organization to read the history again.
func (s *runsSync) notify(ctx context.Context, serverID, appID string) {
	s.fan.send(ctx, serverID, model.Notification{
		Type:      model.NotificationCommandRun,
		Payload:   model.CommandRunPayload{ServerID: serverID, AppID: appID},
		Timestamp: s.now(),
	})
}

// prune forgets the servers without a report for a day and the servers
// that are gone (deleted, possibly on another replica). A server whose
// catch-up runs is kept.
func (s *runsSync) prune(ctx context.Context) error {
	now := s.now()
	var ids []string
	s.mu.Lock()
	for id, st := range s.servers {
		switch {
		case st.running:
		case now.Sub(st.lastReport) > runsIdle:
			delete(s.servers, id)
		default:
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	if s.exists == nil {
		return nil
	}
	for _, id := range ids {
		ok, err := s.exists(ctx, id)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		s.mu.Lock()
		if st, found := s.servers[id]; found && !st.running {
			delete(s.servers, id)
		}
		s.mu.Unlock()
	}
	return nil
}

// keyOf is the execution a record names.
func keyOf(r command.Run) command.RunKey {
	return command.RunKey{AppID: r.AppID, RunID: r.RunID, StartedAt: r.StartedAt}
}

// notLive is the candidates the agent's live runs do not hold, compared by
// app, run and start in Unix milliseconds (an older record has
// nanoseconds), once each.
func notLive(candidates, live []command.RunKey) []command.RunKey {
	type id struct {
		app, run string
		ms       int64
	}
	of := func(k command.RunKey) id { return id{k.AppID, k.RunID, k.StartedAt.UnixMilli()} }
	skip := make(map[id]bool, len(live)+len(candidates))
	for _, k := range live {
		skip[of(k)] = true
	}
	var out []command.RunKey
	for _, k := range candidates {
		if !skip[of(k)] {
			skip[of(k)] = true
			out = append(out, k)
		}
	}
	return out
}
