package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

const (
	// historyOverlap is how far before the time up to which everything is
	// stored a question begins: the two clocks differ a little.
	historyOverlap = 10 * time.Minute
	// historyAgain is how long after the first question the second one is
	// asked. What was still on its way to the server's own database at the
	// first one, or to this one, is there by then.
	historyAgain = 15 * time.Minute
	// historyHole is the time between two live samples, one a minute, from
	// which on one is missing.
	historyHole = 100 * time.Second
	// historyMoveEvery is how often the metrics time follows the live samples.
	historyMoveEvery = 10 * time.Minute
	// historyDay is how often a server is asked for the last day whatever
	// happened, and the pause of one whose history has no end.
	historyDay = 24 * time.Hour
	// historyClockLimit is how far the server's clock may be off. Its rows
	// would be stored at the wrong times.
	historyClockLimit = 5 * time.Minute
	// historyPause is the least time between two questions to one server, for
	// one whose connection comes and goes.
	historyPause = 5 * time.Minute
	// historyUnknownPause is that after an answer with apps the API does not
	// have yet, which is asked again after the next list, or after
	// historyUnknownRetry.
	historyUnknownPause = time.Minute
	historyUnknownRetry = time.Hour
	// historyRetryFirst is the pause after a failure, doubled after each
	// further one up to historyRetryMax; it never gives up.
	historyRetryFirst = 30 * time.Second
	historyRetryMax   = 10 * time.Minute
	// historyIdle is how long a server's state is kept without an event.
	historyIdle = 24 * time.Hour

	// A question's bounds, for an agent that is broken or hostile. A server
	// keeps about 380 rows of itself and of each app, in pages of 1 MiB.
	historyMaxPage  = 2 << 20
	historyMaxPages = 200
	historyMaxRows  = 400_000
	historyMaxWork  = 15 * time.Minute
	// historySlots is how many pages the process works on at once, over all
	// servers: after a restart all of them are asked.
	historySlots = 8
	// historyRunsChunk is how many runs are stored in one transaction.
	historyRunsChunk = 300

	historyPageWait       = 30 * time.Second
	historyCallTimeout    = 10 * time.Second
	historyImportTimeout  = 30 * time.Second
	historyRebuildTimeout = 2 * time.Minute
)

// historyDelayMax spreads the questions of servers that come back together (a
// variable so that tests shorten it).
var historyDelayMax = 30 * time.Second

var (
	errHistoryNoAnswer = errors.New("the agent did not answer in time")
	errHistoryOffline  = errors.New("the agent is not connected")
	errHistoryClock    = errors.New("the server's clock is more than 5 minutes off; nothing is imported until it is right")
	errHistoryStuck    = errors.New("the agent's history cursor does not advance")
	errHistoryThrough  = errors.New("the agent's history has no proper end")
	errHistoryUnread   = errors.New("the agent's history could not be read")
	errHistoryTooLong  = errors.New("the agent's history is too long")
)

// historyDeps are what historySync works with.
type historyDeps struct {
	times port.HistorySyncRepository
	// metrics is nil in an API that stores none: then only runs are asked for.
	metrics  historyMetrics
	runs     historyRuns
	dispatch port.CommandDispatcher
	fan      *statusFanout
	// has tells whether a server's agent reported a feature.
	has func(ctx context.Context, serverID, feature string) (bool, error)
	// exists tells whether a server is still known (nil: always).
	exists func(ctx context.Context, serverID string) (bool, error)
	log    *logger.Logger
}

type historyMetrics interface {
	ImportSamples(ctx context.Context, serverID string, rows []metrics.ImportRow) ([]string, error)
	Rebuild(ctx context.Context, serverID string, since, now time.Time) (int, error)
}

type historyRuns interface {
	UpsertRuns(ctx context.Context, serverID string, runs []command.Run) (bool, error)
}

// historySync fills the gaps an outage leaves in a server's metric samples and
// command runs, from what the server recorded itself (history.list).
//
// A server is asked when it comes online, when live samples were too far apart
// or one could not be stored, at the first report this process hears of it, and
// once a day. The question begins where the stored history is complete
// (port.HistorySync). For metrics that time moves only after a second question
// from the same start, to the end of the first: a process that dies between
// the two leaves it. While nothing is missing it follows the live samples.
//
// One goroutine per server works at a time, ended by ctx. What is due later
// (a retry, the second question) is started by the server's next heartbeat, so
// nothing waits for a server that is offline. Several processes may ask the
// same server; they store the same rows, and the times only move forward.
//
// What is stored here is the past: it is never shown to the alert rules, the
// status cache or the latest values.
type historySync struct {
	ctx context.Context
	historyDeps
	now   func() time.Time
	delay func() time.Duration
	slots chan struct{}
	// wg tracks the working goroutines (tests wait on it).
	wg sync.WaitGroup

	mu      sync.Mutex
	servers map[string]*historyServer
}

// historyServer is one server's state, guarded by historySync.mu. Only the
// working goroutine changes open.
type historyServer struct {
	running bool
	// unsupported: its agent has no history. The next registration asks again.
	unsupported bool
	asked       bool // since this process started
	missed      bool // a question is wanted as soon as the pause is over
	// hole: something may be missing that no stored answer covers yet.
	hole bool
	// gapFrom and gapTo are the live samples around a hole that showed during
	// the question; gapTo is zero without one.
	gapFrom, gapTo time.Time
	pauseUntil     time.Time // no question before
	dueAt          time.Time // the next try of one that did not store everything; zero: none
	dailyAt        time.Time
	failures       int // in a row
	lastError      string

	open *openQuestion // answered once; the second answer is due
	// waiting: the last answer had apps the API does not have. listed: their
	// list was stored since the question began.
	waiting, listed bool

	// synced: everything up to sampleAt is stored.
	synced    bool
	sampleAt  time.Time // the newest live sample
	movedAt   time.Time // when the metrics time last moved
	lastEvent time.Time
}

// openQuestion is a stretch of the metrics that was answered and stored once.
type openQuestion struct {
	since, through time.Time
	asked          time.Time
	due            time.Time     // when to ask for it again
	next           *openQuestion // one that began meanwhile: its since is this one's end
}

func newHistorySync(ctx context.Context, d historyDeps) *historySync {
	return &historySync{
		ctx: ctx, historyDeps: d, now: time.Now,
		delay: func() time.Duration { return rand.N(historyDelayMax) },
		slots: make(chan struct{}, historySlots), servers: map[string]*historyServer{},
	}
}

var (
	_ serverSync    = (*historySync)(nil)
	_ historyEvents = (*historySync)(nil)
)

// stateLocked is serverID's state, made on first use.
func (s *historySync) stateLocked(serverID string) *historyServer {
	now := s.now()
	st, ok := s.servers[serverID]
	if !ok {
		st = &historyServer{dailyAt: now.Add(historyDay)}
		s.servers[serverID] = st
	}
	st.lastEvent = now
	return st
}

// online asks a server that (re)registered or is heard of again.
func (s *historySync) online(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stateLocked(serverID)
	st.unsupported = false
	s.missLocked(serverID, st)
}

// heartbeat asks what is due.
func (s *historySync) heartbeat(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakeLocked(serverID, s.stateLocked(serverID))
}

// listed hears that the server's app list was stored: an app that was unknown
// may be there now.
func (s *historySync) listed(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.servers[serverID]
	if !ok {
		return
	}
	st.listed = true
	if st.waiting && !st.running {
		st.dueAt = s.now()
		s.wakeLocked(serverID, st)
	}
}

// sample takes a live sample of at. One that was not stored, or that came too
// long after the one before, has the server asked. Otherwise the metrics time
// follows, once in a while, when nothing before the sample is missing.
func (s *historySync) sample(ctx context.Context, serverID string, at time.Time, stored bool) {
	now := s.now()
	s.mu.Lock()
	st := s.stateLocked(serverID)
	prev := st.sampleAt
	if at.After(prev) {
		st.sampleAt = at
	}
	hole := !prev.IsZero() && at.Sub(prev) > historyHole
	switch {
	case hole && st.running:
		// Whether the answer that is on its way covers it shows at its end.
		if st.gapTo.IsZero() {
			st.gapFrom = prev
		}
		st.gapTo, st.synced, hole = at, false, false
	case hole:
		hole = !st.covers(prev, at)
	}
	if !stored || hole {
		s.missLocked(serverID, st)
		s.mu.Unlock()
		return
	}
	move := st.synced && !st.running && !st.hole && st.open == nil && st.dueAt.IsZero() && now.Sub(st.movedAt) >= historyMoveEvery
	if move {
		st.movedAt = now
	}
	s.mu.Unlock()
	if !move {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, historyCallTimeout)
	defer cancel()
	if err := s.times.Advance(ctx, serverID, port.HistoryMetrics, earlier(at, now)); err != nil {
		// The next one covers it.
		s.log.Debug("server history: move the time", "server_id", serverID, "error", err)
	}
}

// covers tells whether the samples missing between two live ones are in the
// last answer, or its rest in that one's second question, which is still due.
func (st *historyServer) covers(from, to time.Time) bool {
	last := st.open
	if last == nil {
		return false
	}
	if last.next != nil {
		last = last.next
	}
	return !from.After(last.through) && !to.After(last.asked.Add(historyHole))
}

// gapLocked settles the hole that showed during a question.
func (st *historyServer) gapLocked() {
	if !st.gapTo.IsZero() && !st.covers(st.gapFrom, st.gapTo) {
		st.missed, st.hole = true, true
	}
	st.gapFrom, st.gapTo = time.Time{}, time.Time{}
}

// missLocked notes that something may be missing.
func (s *historySync) missLocked(serverID string, st *historyServer) {
	st.missed, st.hole, st.synced = true, true, false
	s.wakeLocked(serverID, st)
}

// dueLocked tells whether the server is to be asked now.
func (s *historySync) dueLocked(st *historyServer) bool {
	now := s.now()
	switch {
	case st.running || st.unsupported || now.Before(st.pauseUntil):
		return false
	case !st.asked || st.missed:
		return true
	case !st.dueAt.IsZero():
		return !now.Before(st.dueAt)
	case st.open != nil:
		return !now.Before(st.open.due)
	}
	return !now.Before(st.dailyAt)
}

// wakeLocked starts a question on a goroutine of its own when one is due.
func (s *historySync) wakeLocked(serverID string, st *historyServer) {
	if s.ctx.Err() != nil || !s.dueLocked(st) {
		return
	}
	st.running = true
	s.wg.Add(1)
	guard.Go(s.ctx, func() {
		defer s.wg.Done()
		if !sleep(s.ctx, s.delay()) {
			return
		}
		s.ask(serverID, st)
	})
}

// question is one look at a server.
type question struct {
	serverID string
	began    time.Time
	hole     bool // it was asked since something may be missing
	daily    bool
	// notBefore is the first second that is wholly after the enrollment: what
	// began before it may be the server's last owner's.
	notBefore time.Time
	unknown   bool // an app the API does not have was met
	pages     int
	rows      int
	work      time.Duration // with a slot taken
}

// ask asks the server for both kinds and stores the answers.
func (s *historySync) ask(serverID string, st *historyServer) {
	// What is noted from here on is for the next question.
	s.mu.Lock()
	q := question{serverID: serverID, began: s.now(), hole: st.hole}
	q.daily = st.open == nil && !q.began.Before(st.dailyAt)
	st.asked, st.missed, st.hole, st.listed = true, false, false, false
	open := st.open
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(s.ctx, historyCallTimeout)
	ok, err := s.has(ctx, serverID, command.FeatureHistory)
	var times port.HistorySync
	if ok && err == nil {
		times, err = s.times.Get(ctx, serverID)
	}
	cancel()
	if errors.Is(err, model.ErrNotFound) {
		ok, err = false, nil // deleted
	}
	if err != nil {
		s.failed(serverID, st, q, err)
		return
	}
	if !ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		// One that registered again meanwhile may have been updated.
		again := st.missed
		*st = historyServer{unsupported: !again, missed: again, hole: again, dailyAt: st.dailyAt, lastEvent: st.lastEvent}
		return
	}
	q.notBefore = times.Enrolled.Truncate(time.Second).Add(time.Second)

	metricsDone, err := s.askMetrics(&q, st, times, open)
	// These would only be the same again.
	if !errors.Is(err, errHistoryNoAnswer) && !errors.Is(err, errHistoryOffline) && !errors.Is(err, errHistoryClock) {
		err = errors.Join(err, s.askRuns(&q, times))
	}
	if metricsDone {
		q.hole = false
	}
	if err != nil {
		s.failed(serverID, st, q, err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	st.running, st.failures, st.lastError = false, 0, ""
	st.waiting, st.dueAt = q.unknown, time.Time{}
	st.pauseUntil = now.Add(historyPause)
	if q.unknown {
		st.hole = st.hole || q.hole
		st.pauseUntil, st.dueAt = now.Add(historyUnknownPause), now.Add(historyUnknownRetry)
		if st.listed {
			st.dueAt = now
		}
	}
	st.gapLocked()
	st.synced = s.metrics != nil && st.open == nil && !st.hole && !q.unknown
}

// askMetrics stores the samples since the time up to which they are complete,
// builds the longer buckets again and moves the time if it may. done: no rows
// were left out.
func (s *historySync) askMetrics(q *question, st *historyServer, times port.HistorySync, open *openQuestion) (done bool, err error) {
	if s.metrics == nil {
		s.mu.Lock()
		if q.daily {
			st.dailyAt = q.began.Add(historyDay)
		}
		s.mu.Unlock()
		return true, nil
	}
	since := times.Metrics.Add(-historyOverlap)
	if q.daily {
		since = earlier(since, q.began.Add(-historyDay))
	}
	if open != nil {
		since = open.since
	}
	since = later(since, times.Enrolled)

	imported, unknown := false, false
	through, err := s.pages(q, command.HistoryMetrics, since, func(page command.HistoryResponse) error {
		rows := make([]metrics.ImportRow, 0, len(page.Rows))
		for _, r := range page.Rows {
			if start := time.UnixMilli(r.Start).UTC(); !start.Before(q.notBefore) {
				rows = append(rows, metrics.ImportRow{AppID: r.AppID, Tier: metrics.Tier(r.Tier), Start: start, Samples: r.Samples, Data: r.Data})
			}
		}
		if len(rows) == 0 {
			return nil
		}
		ctx, cancel := context.WithTimeout(s.ctx, historyImportTimeout)
		defer cancel()
		imported = true
		apps, err := s.metrics.ImportSamples(ctx, q.serverID, rows)
		unknown = unknown || len(apps) > 0
		if err != nil {
			return fmt.Errorf("store samples: %w", err)
		}
		return nil
	})
	// Also for a part of the answer: the next one brings only what is missing
	// then, maybe nothing.
	if imported {
		err = errors.Join(err, s.rebuild(q, since))
	}
	q.unknown = q.unknown || unknown
	if err != nil || unknown {
		return false, err
	}

	now := s.now()
	this := &openQuestion{since: since, through: through, asked: q.began, due: now.Add(historyAgain)}
	next, moveTo := this, time.Time{}
	if open != nil {
		left := *open
		next = &left
		if q.hole {
			left.next = this
		}
		if !q.began.Before(open.due) {
			moveTo = earlier(open.through, now)
			if next = left.next; next != nil {
				rest := *next
				rest.since = later(moveTo.Add(-historyOverlap), times.Enrolled)
				next = &rest
			}
		}
	}
	if !moveTo.IsZero() {
		ctx, cancel := context.WithTimeout(s.ctx, historyCallTimeout)
		defer cancel()
		if err := s.times.Advance(ctx, q.serverID, port.HistoryMetrics, moveTo); err != nil {
			return false, fmt.Errorf("move the metrics time: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st.open = next
	if !moveTo.IsZero() {
		st.movedAt = now
	}
	if q.daily {
		st.dailyAt = q.began.Add(historyDay)
	}
	// A server without live samples since has its next one measured from here.
	st.sampleAt = later(st.sampleAt, through)
	return true, nil
}

func (s *historySync) rebuild(q *question, since time.Time) error {
	release, ok := s.slot()
	if !ok {
		return s.ctx.Err()
	}
	defer release()
	ctx, cancel := context.WithTimeout(s.ctx, historyRebuildTimeout)
	defer cancel()
	if _, err := s.metrics.Rebuild(ctx, q.serverID, since, s.now()); err != nil {
		return fmt.Errorf("build the longer buckets: %w", err)
	}
	return nil
}

// askRuns stores the runs that ended since the time up to which they are
// complete, which moves to the answer's end. Live ones are not stored: only
// the run registry's own catch-up (runsSync) can tell that one was lost.
func (s *historySync) askRuns(q *question, times port.HistorySync) error {
	since := later(times.Runs.Add(-historyOverlap), times.Enrolled)
	unknown, stored := false, false
	through, err := s.pages(q, command.HistoryRuns, since, func(page command.HistoryResponse) error {
		runs := slices.DeleteFunc(page.Runs, func(r command.Run) bool {
			return r.EndedAt == nil || r.StartedAt.Before(q.notBefore)
		})
		for chunk := range slices.Chunk(runs, historyRunsChunk) {
			ctx, cancel := context.WithTimeout(s.ctx, historyCallTimeout)
			unk, err := s.runs.UpsertRuns(ctx, q.serverID, chunk)
			cancel()
			if err != nil {
				return fmt.Errorf("store runs: %w", err)
			}
			unknown, stored = unknown || unk, true
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(s.ctx, historyCallTimeout)
	defer cancel()
	if stored {
		s.fan.send(ctx, q.serverID, model.Notification{
			Type: model.NotificationCommandRun, Payload: model.CommandRunPayload{ServerID: q.serverID}, Timestamp: s.now(),
		})
	}
	q.unknown = q.unknown || unknown
	if err != nil || unknown {
		return err
	}
	if err := s.times.Advance(ctx, q.serverID, port.HistoryRuns, earlier(through, s.now())); err != nil {
		return fmt.Errorf("move the runs time: %w", err)
	}
	return nil
}

// pages reads one kind page by page, each stored by store before the next is
// asked for, and answers the history's end. A slot is held for a page at a
// time, so a server with a long history does not keep the others waiting.
func (s *historySync) pages(q *question, kind string, since time.Time, store func(command.HistoryResponse) error) (time.Time, error) {
	in := command.HistoryRequest{Kind: kind, Since: since.UnixMilli(), NotBefore: q.notBefore.UnixMilli()}
	q.pages, q.rows, q.work = 0, 0, 0
	for {
		next, err := s.page(q, in, store)
		if err != nil {
			return time.Time{}, fmt.Errorf("%s: %w", kind, err)
		}
		if next.Cursor == "" {
			return time.UnixMilli(next.Through).UTC(), nil
		}
		in = next
	}
}

// page reads and stores one page and answers the request for the next one,
// without a cursor after the last.
func (s *historySync) page(q *question, in command.HistoryRequest, store func(command.HistoryResponse) error) (command.HistoryRequest, error) {
	release, ok := s.slot()
	if !ok {
		return in, s.ctx.Err()
	}
	defer release()
	start := time.Now()
	defer func() { q.work += time.Since(start) }()

	page, err := s.fetch(q.serverID, in)
	if err != nil {
		return in, err
	}
	q.pages++
	q.rows += len(page.Rows) + len(page.Runs)
	// The clock first: with a wrong one nothing of the page is right.
	if off := s.now().Sub(time.UnixMilli(page.Now)); off.Abs() > historyClockLimit {
		return in, errHistoryClock
	}
	if page.Through <= 0 || page.Through > page.Now || in.Cursor != "" && page.Through != in.Through {
		return in, errHistoryThrough
	}
	if page.NextCursor != "" && page.NextCursor == in.Cursor {
		return in, errHistoryStuck
	}
	if q.rows > historyMaxRows {
		return in, errHistoryTooLong
	}
	if err := store(page); err != nil {
		return in, err
	}
	if page.NextCursor != "" && (q.pages >= historyMaxPages || q.work+time.Since(start) > historyMaxWork) {
		return in, errHistoryTooLong
	}
	in.Through, in.Cursor = page.Through, page.NextCursor
	return in, nil
}

// slot waits for one of the process's slots; false when it ends first.
func (s *historySync) slot() (release func(), ok bool) {
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, true
	case <-s.ctx.Done():
		return nil, false
	}
}

// fetch asks the agent for one page, dispatched for no user.
func (s *historySync) fetch(serverID string, in command.HistoryRequest) (command.HistoryResponse, error) {
	var out command.HistoryResponse
	ch, deliver := port.NewResultChan()
	ctx, cancel := context.WithTimeout(s.ctx, historyCallTimeout)
	_, err := s.dispatch.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID, Type: command.TypeHistoryList, Payload: in, OnResult: deliver, Wait: historyPageWait,
	})
	cancel()
	if err != nil {
		return out, err
	}
	res, ok := port.AwaitResult(s.ctx, ch, historyPageWait)
	if !ok {
		if err := s.ctx.Err(); err != nil {
			return out, err
		}
		return out, errHistoryNoAnswer
	}
	if err := res.Err(); err != nil {
		if err.Error() == bus.ErrAgentNotConnected {
			return out, errHistoryOffline
		}
		return out, errors.New(command.ExternalText(err.Error()))
	}
	if len(res.Payload) > historyMaxPage || json.Unmarshal(res.Payload, &out) != nil {
		return command.HistoryResponse{}, errHistoryUnread
	}
	return out, nil
}

// failed ends a question that did not store everything. It is asked again
// after a pause that doubles with each failure in a row; one whose history has
// no end only the next day, since every try costs as much. Only a new error is
// a warning, and a first missing answer is none: the connection may just have
// gone again.
func (s *historySync) failed(serverID string, st *historyServer, q question, err error) {
	if s.ctx.Err() != nil {
		return // stopping
	}
	s.mu.Lock()
	st.failures++
	pause := historyRetryMax
	if st.failures <= 6 {
		pause = min(historyRetryFirst<<(st.failures-1), historyRetryMax)
	}
	if errors.Is(err, errHistoryTooLong) {
		pause = historyDay
	}
	st.running, st.synced = false, false
	st.hole = st.hole || q.hole
	st.gapLocked()
	st.waiting = st.waiting || q.unknown
	st.pauseUntil = s.now().Add(pause)
	st.dueAt = st.pauseUntil
	minor := st.lastError == err.Error()
	if st.failures == 1 && (errors.Is(err, errHistoryNoAnswer) || errors.Is(err, errHistoryOffline)) {
		minor = true
	} else {
		st.lastError = err.Error()
	}
	s.mu.Unlock()
	write := s.log.Warn
	if minor {
		write = s.log.Debug
	}
	write("server history: not everything was stored, trying again later", "server_id", serverID, "error", err, "pause", pause.String())
}

// prune forgets the servers without an event for a day and those that are
// gone. One that is being asked is kept.
func (s *historySync) prune(ctx context.Context) error {
	now := s.now()
	var ids []string
	s.mu.Lock()
	for id, st := range s.servers {
		switch {
		case st.running:
		case now.Sub(st.lastEvent) > historyIdle:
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

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
