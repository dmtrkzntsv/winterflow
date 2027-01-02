package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

const (
	// listsWait bounds the wait for the three answers of one read.
	listsWait = 30 * time.Second
	// listsGap is the least time between two reads of one server, so that
	// several changes in a row (one save makes a few) cause one more read.
	listsGap = time.Second
	// listsTries is how often a read asks again for the lists that are
	// behind, before it gives up on an agent that keeps changing.
	listsTries = 5
	// listsRetryFirst is the pause after a failed read, doubled after each
	// further failure up to listsRetryMax; it never gives up.
	listsRetryFirst = 30 * time.Second
	listsRetryMax   = 10 * time.Minute
	// listsIdle is how long a server's state is kept without a report.
	listsIdle = 24 * time.Hour
	// listsCallTimeout bounds one dispatch or small database call,
	// listsApplyTimeout the write of the three lists.
	listsCallTimeout  = 10 * time.Second
	listsApplyTimeout = 30 * time.Second
)

var (
	errListsNoAnswer   = errors.New("the agent did not answer in time")
	errListsNoRevision = errors.New("an answer has no revision")
	errListsChanging   = errors.New("the agent's lists kept changing")
	errListsOlder      = errors.New("the agent's lists are older than the stored ones")
)

// listSync keeps the stored app, domain and storage lists in step with the
// agents' files. Every apps.status report carries the revision of the
// agent's lists; when the stored lists are older, or a change made here has
// them read again, the three are asked for and replaced in one transaction,
// which refuses lists older than the stored ones (ServerIndexRepository).
// Agents without a revision are left to the connect-time syncs.
//
// One goroutine per server works at a time, ended by ctx; report and Refresh
// only note what to do and start it.
type listSync struct {
	ctx      context.Context
	repo     port.ServerIndexRepository
	tx       *backend.TxManager
	dispatch port.CommandDispatcher
	fan      *statusFanout
	// exists tells whether a server is still known (nil: always).
	exists func(ctx context.Context, serverID string) (bool, error)
	log    *logger.Logger
	// stored, when set, hears that a server's lists were stored, by this
	// process or another one. It must not wait.
	stored func(serverID string)
	now    func() time.Time
	wait   time.Duration
	gap    time.Duration
	// wg tracks the working goroutines (tests wait on it).
	wg sync.WaitGroup

	mu      sync.Mutex
	servers map[string]*listServer
}

var _ port.ServerLists = (*listSync)(nil)

// listServer is one server's state. write serializes a change with the end
// of a read, so lists read before the change are never stored after it. The
// other fields are guarded by listSync.mu (taken after write).
type listServer struct {
	write sync.Mutex

	latest     *command.IndexRev // the newest the agent told; nil: it has none
	wanted     bool              // something to check since the last look
	force      bool              // read also when the stored lists are as new
	changes    int               // changes made here, counted
	working    bool
	lastRead   time.Time         // when the last read began
	told       *command.IndexRev // the stored revision the browsers know of
	failures   int               // failed reads in a row
	lastError  string
	retryAt    time.Time // no read before
	lastReport time.Time
}

func newListSync(ctx context.Context, repo port.ServerIndexRepository, tx *backend.TxManager, d port.CommandDispatcher, fan *statusFanout,
	exists func(ctx context.Context, serverID string) (bool, error), log *logger.Logger) *listSync {
	return &listSync{
		ctx: ctx, repo: repo, tx: tx, dispatch: d, fan: fan, exists: exists, log: log,
		now: time.Now, wait: listsWait, gap: listsGap, servers: map[string]*listServer{},
	}
}

// report takes the revision of an apps.status report (nil: an older agent).
func (s *listSync) report(serverID string, rev *command.IndexRev) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rev == nil {
		if st, ok := s.servers[serverID]; ok {
			st.latest, st.wanted, st.force = nil, false, false
		}
		return
	}
	s.wakeLocked(serverID, s.noteLocked(serverID, *rev))
}

// Refresh takes the revision of a list answer someone else asked for.
func (s *listSync) Refresh(serverID string, rev command.IndexRev, always bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.noteLocked(serverID, rev)
	st.force = st.force || always
	st.retryAt = time.Time{} // the agent answers
	s.wakeLocked(serverID, st)
}

// Change writes to the stored lists (see port.ServerLists). The lists are
// read again at once when this process hears the agent's reports; else the
// next report finds them marked, in whichever process.
func (s *listSync) Change(ctx context.Context, serverID string, fn func(ctx context.Context) error) error {
	s.mu.Lock()
	st := s.servers[serverID]
	s.mu.Unlock()
	if st != nil {
		st.write.Lock()
		defer st.write.Unlock()
	}
	// Only now: the wait for a read being stored can take the whole budget.
	ctx, cancel := context.WithTimeout(ctx, listsCallTimeout)
	defer cancel()
	err := s.tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.repo.Forget(ctx, serverID); err != nil {
			return err
		}
		return fn(ctx)
	})
	if err != nil || st == nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st.changes++
	if st.latest != nil {
		st.force, st.retryAt = true, time.Time{}
		s.wakeLocked(serverID, st)
	}
	return nil
}

// noteLocked records a revision the agent told.
func (s *listSync) noteLocked(serverID string, rev command.IndexRev) *listServer {
	st, ok := s.servers[serverID]
	if !ok {
		st = &listServer{}
		s.servers[serverID] = st
	}
	st.lastReport = s.now()
	if st.latest == nil || st.latest.Before(rev) {
		st.latest = &rev
	}
	return st
}

// wakeLocked has the server looked at: by the goroutine that works on it, or
// by a new one unless the pause after a failed read has not passed.
func (s *listSync) wakeLocked(serverID string, st *listServer) {
	st.wanted = true
	if st.working || s.now().Before(st.retryAt) || s.ctx.Err() != nil {
		return
	}
	st.working = true
	s.wg.Add(1)
	guard.Go(s.ctx, func() {
		defer s.wg.Done()
		s.work(serverID, st)
	})
}

// work looks at the server until nothing new was noted meanwhile, or a step
// failed.
func (s *listSync) work(serverID string, st *listServer) {
	for {
		s.mu.Lock()
		if !st.wanted || s.ctx.Err() != nil {
			st.working = false
			s.mu.Unlock()
			return
		}
		st.wanted = false
		latest, force := st.latest, st.force
		s.mu.Unlock()
		if latest == nil {
			continue
		}
		if !force {
			behind, err := s.behind(serverID, st, *latest)
			if err != nil {
				s.failed(serverID, st, err)
				return
			}
			if !behind {
				continue
			}
		}
		if err := s.read(serverID, st); err != nil {
			s.failed(serverID, st, err)
			return
		}
	}
}

// behind reports whether the stored lists are older than latest or are to be
// read again. Lists another process stored are announced here too, since it
// reaches its own browsers only.
func (s *listSync) behind(serverID string, st *listServer, latest command.IndexRev) (bool, error) {
	ctx, cancel := context.WithTimeout(s.ctx, listsCallTimeout)
	defer cancel()
	stored, err := s.repo.Rev(ctx, serverID)
	if err != nil {
		return false, fmt.Errorf("read the stored revision: %w", err)
	}
	if stored == nil {
		return true, nil
	}
	s.mu.Lock()
	// The first look says nothing: a page loaded since this process started
	// has these lists.
	news := st.told != nil && *st.told != *stored
	st.told = stored
	s.mu.Unlock()
	if news {
		s.notify(serverID)
		s.announce(serverID)
	}
	return stored.Before(latest), nil
}

// read asks the agent for the three lists and stores them. Lists a change
// made here has overtaken are dropped: the change has them read again.
func (s *listSync) read(serverID string, st *listServer) (err error) {
	s.mu.Lock()
	rest := s.gap - s.now().Sub(st.lastRead)
	s.mu.Unlock()
	if rest > 0 && !sleep(s.ctx, min(rest, s.gap)) {
		return s.ctx.Err()
	}
	s.mu.Lock()
	// What was noted until now is covered by this read.
	forced := st.force
	st.force, st.lastRead = false, s.now()
	changes := st.changes
	s.mu.Unlock()
	if forced {
		defer func() {
			if err != nil { // the retry reads in any case too
				s.mu.Lock()
				st.force = st.latest != nil
				s.mu.Unlock()
			}
		}()
	}

	lists, err := s.fetch(serverID)
	if err != nil {
		return err
	}
	out, dropped, err := s.apply(serverID, st, lists, changes)
	if err != nil {
		return fmt.Errorf("store the lists: %w", err)
	}
	if dropped {
		return nil
	}
	if !out.Stored {
		// Another process was faster, unless nothing newer is known: then
		// asking again at every report would change nothing.
		behind, err := s.behind(serverID, st, lists.Rev)
		if err != nil {
			return err
		}
		if behind {
			return errListsOlder
		}
	}
	s.mu.Lock()
	// The browsers read the list again when it reads differently now, or did
	// since they last heard: after a change (no Prev), or lists another
	// process stored.
	news := out.Stored && (out.Changed || out.Prev == nil || (st.told != nil && *st.told != *out.Prev))
	if out.Stored {
		rev := lists.Rev
		st.told = &rev
	}
	st.failures, st.lastError, st.retryAt = 0, "", time.Time{}
	s.mu.Unlock()
	if out.Stored {
		s.announce(serverID)
	}
	if news {
		s.notify(serverID)
	}
	return nil
}

func (s *listSync) apply(serverID string, st *listServer, lists port.Lists, changes int) (out port.ListsApplied, dropped bool, err error) {
	st.write.Lock()
	defer st.write.Unlock()
	s.mu.Lock()
	dropped = st.changes != changes
	s.mu.Unlock()
	if dropped {
		return out, true, nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, listsApplyTimeout)
	defer cancel()
	out, err = s.repo.Apply(ctx, serverID, lists)
	return out, false, err
}

// fetch reads the three lists until they are of one revision: a list's
// revision is from before it was read, so equal ones were all true at it.
func (s *listSync) fetch(serverID string) (port.Lists, error) {
	var (
		out  port.Lists
		apps command.ListAppsResponse
		doms command.ListDomainsResponse
		strs command.ListStoragesResponse
	)
	revs := make([]*command.IndexRev, 3)
	for try := 0; try < listsTries; try++ {
		var newest command.IndexRev
		for _, r := range revs {
			if r != nil && newest.Before(*r) {
				newest = *r
			}
		}
		var asks []listAsk
		for i, ask := range []listAsk{
			{command.TypeAppsList, command.ListAppsRequest{Partial: true}, func(raw []byte) (*command.IndexRev, error) {
				apps = command.ListAppsResponse{}
				err := json.Unmarshal(raw, &apps)
				return apps.IndexRev, err
			}, &revs[0]},
			{command.TypeDomainList, command.ListDomainsRequest{Partial: true}, func(raw []byte) (*command.IndexRev, error) {
				doms = command.ListDomainsResponse{}
				err := json.Unmarshal(raw, &doms)
				return doms.IndexRev, err
			}, &revs[1]},
			{command.TypeStorageList, command.ListStoragesRequest{RegistryOnly: true, Partial: true}, func(raw []byte) (*command.IndexRev, error) {
				strs = command.ListStoragesResponse{}
				err := json.Unmarshal(raw, &strs)
				return strs.IndexRev, err
			}, &revs[2]},
		} {
			if revs[i] == nil || *revs[i] != newest {
				asks = append(asks, ask)
			}
		}
		if err := s.ask(serverID, asks); err != nil {
			return out, err
		}
		if *revs[0] == *revs[1] && *revs[1] == *revs[2] {
			out = port.Lists{Rev: *revs[0], Apps: apps.Apps,
				KeepApps: apps.Unreadable, KeepDomains: doms.Unreadable, KeepStorages: strs.Unreadable}
			for _, d := range doms.Domains {
				out.Domains = append(out.Domains, d.RegisteredDomain)
			}
			for _, st := range strs.Storages {
				out.Storages = append(out.Storages, st.Summary())
			}
			return out, nil
		}
	}
	return out, errListsChanging
}

// listAsk is one list command: decode keeps its answer and returns the
// revision, which goes to rev.
type listAsk struct {
	typ     command.Type
	payload any
	decode  func(raw []byte) (*command.IndexRev, error)
	rev     **command.IndexRev
}

// ask dispatches the commands for no user and awaits every answer, within
// s.wait in all.
func (s *listSync) ask(serverID string, asks []listAsk) error {
	answers := make([]<-chan port.CommandResult, len(asks))
	for i, a := range asks {
		ch, deliver := port.NewResultChan()
		ctx, cancel := context.WithTimeout(s.ctx, listsCallTimeout)
		_, err := s.dispatch.Dispatch(ctx, port.DispatchInput{
			AgentID: serverID, Type: a.typ, Payload: a.payload, OnResult: deliver, Wait: s.wait,
		})
		cancel()
		if err != nil {
			return fmt.Errorf("%s: %w", a.typ, err)
		}
		answers[i] = ch
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.wait)
	defer cancel()
	for i, a := range asks {
		res, ok := port.AwaitResult(ctx, answers[i], s.wait)
		if !ok {
			if err := s.ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("%s: %w", a.typ, errListsNoAnswer)
		}
		if err := res.Err(); err != nil {
			return fmt.Errorf("%s: %w", a.typ, err)
		}
		rev, err := a.decode(res.Payload)
		if err != nil {
			return fmt.Errorf("%s: the answer could not be read", a.typ)
		}
		if rev == nil {
			return fmt.Errorf("%s: %w", a.typ, errListsNoRevision)
		}
		*a.rev = rev
	}
	return nil
}

// failed ends the work: nothing was stored, and the next read waits for the
// first report after a pause that doubles with each failure in a row. Only a
// new error is a warning, so an agent that stays broken does not fill the
// log; a first missing answer is none either, since the standalone agent
// answers nothing while it deploys.
func (s *listSync) failed(serverID string, st *listServer, err error) {
	s.mu.Lock()
	st.failures++
	pause := listsRetryMax
	if st.failures <= 6 {
		pause = min(listsRetryFirst<<(st.failures-1), listsRetryMax)
	}
	st.working, st.retryAt = false, s.now().Add(pause)
	minor := st.lastError == err.Error()
	if st.failures == 1 && errors.Is(err, errListsNoAnswer) {
		minor = true
	} else {
		st.lastError = err.Error()
	}
	s.mu.Unlock()
	if s.ctx.Err() != nil {
		return // stopping
	}
	write := s.log.Warn
	if minor {
		write = s.log.Debug
	}
	write("server lists: read failed, trying again later", "server_id", serverID, "error", err, "pause", pause.String())
}

func (s *listSync) announce(serverID string) {
	if s.stored != nil {
		s.stored(serverID)
	}
}

// notify tells the server's organization to read the app list again.
func (s *listSync) notify(serverID string) {
	ctx, cancel := context.WithTimeout(s.ctx, listsCallTimeout)
	defer cancel()
	s.fan.send(ctx, serverID, model.Notification{
		Type: model.NotificationAppList, Payload: model.AppListPayload{ServerID: serverID}, Timestamp: s.now(),
	})
}

// prune forgets the servers without a report for a day and the servers that
// are gone (their stored revision goes with the server's row). One that is
// worked on is kept.
func (s *listSync) prune(ctx context.Context) error {
	now := s.now()
	var ids []string
	s.mu.Lock()
	for id, st := range s.servers {
		switch {
		case st.working:
		case now.Sub(st.lastReport) > listsIdle:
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
		if st, found := s.servers[id]; found && !st.working {
			delete(s.servers, id)
		}
		s.mu.Unlock()
	}
	return nil
}

// sleep waits d; false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
