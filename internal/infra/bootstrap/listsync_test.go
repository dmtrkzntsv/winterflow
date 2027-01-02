package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	apprepo "winterflow/internal/infra/db/repository/app"
	appdomainrepo "winterflow/internal/infra/db/repository/appdomain"
	serverdomainrepo "winterflow/internal/infra/db/repository/serverdomain"
	serverindexrepo "winterflow/internal/infra/db/repository/serverindex"
	serverstoragerepo "winterflow/internal/infra/db/repository/serverstorage"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

var (
	lsOrg        = dbtest.ID(1)
	lsSrv        = dbtest.ID(11)
	lsApp, lsNew = dbtest.ID(21), dbtest.ID(22)
)

func irev(epoch, seq int64) command.IndexRev { return command.IndexRev{Epoch: epoch, Seq: seq} }

// listAgent is an agent with three lists and their revision. It answers a
// command at once, on the caller's goroutine, unless hold is set.
type listAgent struct {
	mu       sync.Mutex
	rev      command.IndexRev
	noRev    bool // an older agent
	apps     []model.App
	unread   []string
	domains  []string
	storages []string
	// the registrations that do not read
	unreadDomains, unreadStorages []string
	fail                          map[command.Type]string
	silent                        bool
	// before runs ahead of each answer, outside the lock.
	before func(t command.Type)
	calls  []port.DispatchInput
	at     []time.Time // when each call came
}

func (a *listAgent) set(f func(a *listAgent)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(a)
}

func (a *listAgent) count(t command.Type) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, c := range a.calls {
		if c.Type == t {
			n++
		}
	}
	return n
}

// counts is how often each list was asked for: apps, domains, storages.
func (a *listAgent) counts() [3]int {
	return [3]int{a.count(command.TypeAppsList), a.count(command.TypeDomainList), a.count(command.TypeStorageList)}
}

func (a *listAgent) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	a.mu.Lock()
	a.calls, a.at = append(a.calls, in), append(a.at, time.Now())
	before := a.before
	a.mu.Unlock()
	if before != nil {
		before(in.Type)
	}
	a.mu.Lock()
	res, silent := a.answer(in), a.silent
	a.mu.Unlock()
	if !silent && in.OnResult != nil {
		in.OnResult(res)
	}
	return "req", nil
}

func (a *listAgent) answer(in port.DispatchInput) port.CommandResult {
	if msg := a.fail[in.Type]; msg != "" {
		return port.CommandResult{Error: msg}
	}
	rev := &command.IndexRev{Epoch: a.rev.Epoch, Seq: a.rev.Seq}
	if a.noRev {
		rev = nil
	}
	var body any
	switch in.Type {
	case command.TypeAppsList:
		if len(a.unread) > 0 && !in.Payload.(command.ListAppsRequest).Partial {
			return port.CommandResult{Error: "an app could not be read"}
		}
		body = command.ListAppsResponse{Apps: append([]model.App{}, a.apps...), Unreadable: a.unread, IndexRev: rev}
	case command.TypeDomainList:
		out := command.ListDomainsResponse{IndexRev: rev}
		if in.Payload.(command.ListDomainsRequest).Partial {
			out.Unreadable = a.unreadDomains
		}
		for _, n := range a.domains {
			out.Domains = append(out.Domains, command.Domain{RegisteredDomain: model.RegisteredDomain{Name: n, TLS: model.DomainTLSOff}})
		}
		body = out
	case command.TypeStorageList:
		out := command.ListStoragesResponse{IndexRev: rev}
		if in.Payload.(command.ListStoragesRequest).Partial {
			out.Unreadable = a.unreadStorages
		}
		for _, n := range a.storages {
			out.Storages = append(out.Storages, storageInfo(n))
		}
		body = out
	case command.TypeAppSave:
		body = command.SaveAppResponse{}
	case command.TypeDomainCreate:
		body = command.CreateDomainResponse{Domain: command.Domain{RegisteredDomain: model.RegisteredDomain{
			Name: in.Payload.(command.CreateDomainRequest).Name, TLS: model.DomainTLSOff}}}
	case command.TypeStorageSave:
		body = command.SaveStorageResponse{Storage: storageInfo("late")}
	default:
		return port.CommandResult{Success: true}
	}
	raw, _ := json.Marshal(body)
	return port.CommandResult{Success: true, Payload: raw}
}

func storageInfo(name string) command.StorageInfo {
	return command.StorageInfo{
		Storage:  model.Storage{Name: name, Type: model.StorageLocal, Local: &model.LocalStorage{Path: "/mnt/" + name}},
		Location: "/mnt/" + name,
	}
}

type listHarness struct {
	t        *testing.T
	d        *db.DB
	agent    *listAgent
	clk      *runsClock
	apps     *apprepo.Repo
	hosts    *appdomainrepo.Repo
	domains  *serverdomainrepo.Repo
	storages *serverstoragerepo.Repo
	index    *serverindexrepo.Repo
	s        *listSync
	rec      *recorder
}

func newListHarness(t *testing.T) *listHarness {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, lsOrg, lsSrv)
	h := &listHarness{t: t, d: d, agent: &listAgent{rev: irev(5, 1), fail: map[command.Type]string{}},
		clk: &runsClock{t: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)}}
	var err error
	must := func() {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	h.apps, err = apprepo.New(d.Tx, d.Driver, dbtest.Log)
	must()
	h.hosts, err = appdomainrepo.New(d.Tx, d.Driver, dbtest.Log)
	must()
	h.domains, err = serverdomainrepo.New(d.Tx, d.Driver, dbtest.Log)
	must()
	h.storages, err = serverstoragerepo.New(d.Tx, d.Driver, dbtest.Log)
	must()
	h.index, err = serverindexrepo.New(d.Tx, d.Driver, h.apps, h.hosts, h.domains, h.storages)
	must()
	h.s, h.rec = h.process(h.agent)
	return h
}

// process is one more API process on the same database.
func (h *listHarness) process(agent port.CommandDispatcher) (*listSync, *recorder) {
	rec := &recorder{}
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "fatal", Service: "test"})
	fan := &statusFanout{userIDs: func(context.Context, string) ([]string, error) { return []string{"u1"}, nil }, publish: rec.publish, log: log}
	ctx, cancel := context.WithCancel(context.Background())
	s := newListSync(ctx, h.index, h.d.Tx, agent, fan, nil, log)
	s.now, s.wait, s.gap = h.clk.now, 10*time.Second, 0
	h.t.Cleanup(func() {
		cancel()
		s.wg.Wait()
	})
	return s, rec
}

// usecase is the app usecase as the routes have it.
func (h *listHarness) usecase() *appuc.UseCase {
	return appuc.NewUseCase(&appuc.Deps{
		CommandDispatcher: h.agent, AppRepository: h.apps, AppDomainRepository: h.hosts,
		ServerDomainRepository: h.domains, ServerStorageRepository: h.storages, Lists: h.s, Log: dbtest.Log,
	})
}

// report hands in a status report and waits for the read it starts.
func (h *listHarness) report(rev command.IndexRev) {
	h.s.report(lsSrv, &rev)
	h.s.wg.Wait()
}

// names is the stored apps by id, domains and storages.
func (h *listHarness) names() string {
	h.t.Helper()
	ctx := dbtest.Ctx(h.t)
	apps, err := h.apps.GetApps(ctx, lsSrv)
	if err != nil {
		h.t.Fatal(err)
	}
	doms, err := h.domains.ListForServer(ctx, lsSrv)
	if err != nil {
		h.t.Fatal(err)
	}
	stores, err := h.storages.ListForServer(ctx, lsSrv)
	if err != nil {
		h.t.Fatal(err)
	}
	a, d, s := []string{}, []string{}, []string{}
	for _, x := range apps {
		a = append(a, x.Name)
	}
	for _, x := range doms {
		d = append(d, x.Name)
	}
	for _, x := range stores {
		s = append(s, x.Name)
	}
	return fmt.Sprint(a, d, s)
}

func (h *listHarness) want(what, names string) {
	h.t.Helper()
	if got := h.names(); got != names {
		h.t.Fatalf("%s: stored %s, want %s", what, got, names)
	}
}

func app(id, name string) model.App { return model.App{ID: id, Name: name} }

// A list that fails changes none of the three.
func TestFailedListHidesNothing(t *testing.T) {
	for _, list := range []command.Type{command.TypeAppsList, command.TypeDomainList, command.TypeStorageList} {
		t.Run(string(list), func(t *testing.T) {
			h := newListHarness(t)
			h.agent.set(func(a *listAgent) {
				a.apps, a.domains, a.storages = []model.App{app(lsApp, "a")}, []string{"a.app"}, []string{"disk"}
			})
			h.report(irev(5, 1))
			h.want("first read", "[a] [a.app] [disk]")
			h.agent.set(func(a *listAgent) {
				a.rev, a.apps, a.domains, a.storages = irev(5, 2), nil, nil, nil
				a.fail[list] = "the apps folder could not be read"
			})
			h.report(irev(5, 2))
			h.want("failed read", "[a] [a.app] [disk]")
			if h.rec.count() != 1 {
				t.Fatalf("notices = %d, want the first read's only", h.rec.count())
			}
		})
	}
}

// An app the agent could not read stays listed, and the others follow.
func TestUnreadableAppStaysListed(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.apps = []model.App{app(lsApp, "a"), app(lsNew, "b")} })
	h.report(irev(5, 1))
	h.agent.set(func(a *listAgent) {
		a.rev, a.apps, a.unread = irev(5, 2), []model.App{app(lsApp, "a2")}, []string{lsNew}
	})
	h.report(irev(5, 2))
	h.want("a list with an unreadable app", "[a2 b] [] []")
}

// So does a domain or storage registration.
func TestUnreadableDomainsAndStoragesStayListed(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.domains, a.storages = []string{"a.app", "b.app"}, []string{"disk", "nas"} })
	h.report(irev(5, 1))
	h.agent.set(func(a *listAgent) {
		a.rev = irev(5, 2)
		a.domains, a.unreadDomains = nil, []string{"b.app"}
		a.storages, a.unreadStorages = nil, []string{"nas"}
	})
	h.report(irev(5, 2))
	h.want("lists with unreadable registrations", "[] [b.app] [nas]")
	// A user's refresh and the connect syncs leave them too.
	for _, user := range []string{"u1", ""} {
		if _, err := h.usecase().ListServerDomains(context.Background(), user, lsSrv); err != nil {
			t.Fatal(err)
		}
		if _, err := h.usecase().ListServerStorages(context.Background(), user, lsSrv); err != nil {
			t.Fatal(err)
		}
		h.s.wg.Wait()
		h.want("after a list for "+user, "[] [b.app] [nas]")
	}
}

// Browsers hear of lists that read differently or that they may have read
// before, not of a refresh that changed nothing.
func TestUnchangedListsAreNotAnnounced(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.apps = []model.App{app(lsApp, "a")} })
	h.report(irev(5, 1))
	notices := func(what string, want int) {
		t.Helper()
		if got := h.rec.count(); got != want {
			t.Fatalf("%s: %d notices, want %d", what, got, want)
		}
	}
	notices("first read", 1)
	refresh := func() {
		if _, err := h.usecase().RefreshApps(context.Background(), "u1", lsSrv); err != nil {
			t.Fatal(err)
		}
		h.s.wg.Wait()
	}
	refresh()
	h.agent.set(func(a *listAgent) { a.rev = irev(5, 2) })
	h.report(irev(5, 2))
	notices("nothing changed", 1)
	h.agent.set(func(a *listAgent) { a.apps[0].Name = "b" })
	refresh()
	notices("a changed name", 2)
	// The change itself stored what the read finds.
	h.agent.set(func(a *listAgent) { a.rev, a.apps[0].Name = irev(5, 3), "c" })
	if _, err := h.usecase().RenameApp(context.Background(), "u1", lsSrv, lsApp, "c", ""); err != nil {
		t.Fatal(err)
	}
	h.s.wg.Wait()
	notices("a change made here", 3)
	// Another process stored the change first.
	other, _ := h.process(h.agent)
	h.agent.set(func(a *listAgent) { a.rev, a.apps[0].Name = irev(5, 4), "d" })
	rev := irev(5, 4)
	other.report(lsSrv, &rev)
	other.wg.Wait()
	refresh()
	notices("a change stored elsewhere", 4)
}

// A change that waits for a read to be stored still has its whole budget.
func TestChangeBudgetStartsWithTheLock(t *testing.T) {
	h := newListHarness(t)
	h.report(irev(5, 1))
	h.s.mu.Lock()
	st := h.s.servers[lsSrv]
	h.s.mu.Unlock()
	apps := &deadlineApps{Repo: h.apps}
	uc := appuc.NewUseCase(&appuc.Deps{CommandDispatcher: h.agent, AppRepository: apps, Lists: h.s, Log: dbtest.Log})
	st.write.Lock()
	time.AfterFunc(1500*time.Millisecond, st.write.Unlock)
	if _, err := uc.DeleteApp(context.Background(), "u1", lsSrv, lsApp, false, false); err != nil {
		t.Fatal(err)
	}
	if apps.left < listsCallTimeout-time.Second || apps.left > listsCallTimeout {
		t.Fatalf("the change had %s left", apps.left)
	}
}

// deadlineApps notes the time a delete has left.
type deadlineApps struct {
	*apprepo.Repo
	left time.Duration
}

func (a *deadlineApps) DeleteApp(ctx context.Context, serverID, appID string) error {
	if d, ok := ctx.Deadline(); ok {
		a.left = time.Until(d)
	}
	return a.Repo.DeleteApp(ctx, serverID, appID)
}

// A user's refresh whose read failed is made up for, although the stored
// lists are as new as the agent's.
func TestFailedRefreshStaysForced(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.apps = []model.App{app(lsApp, "a")} })
	h.report(irev(5, 1))
	h.agent.set(func(a *listAgent) { a.apps[0].Name = "by hand"; a.fail[command.TypeStorageList] = "busy" })
	h.s.Refresh(lsSrv, irev(5, 1), true)
	h.s.wg.Wait()
	h.want("the failed refresh", "[a] [] []")
	h.agent.set(func(a *listAgent) { delete(a.fail, command.TypeStorageList) })
	h.clk.add(listsRetryFirst)
	h.report(irev(5, 1))
	h.want("the retry", "[by hand] [] []")
	h.report(irev(5, 1))
	if got := h.agent.count(command.TypeAppsList); got != 3 {
		t.Fatalf("apps.list asked %d times, want 3", got)
	}
}

func TestReportWithNewRevReadsLists(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) {
		a.apps, a.domains, a.storages = []model.App{app(lsApp, "a")}, []string{"a.app"}, []string{"disk"}
	})
	h.report(irev(5, 1))
	h.want("first report", "[a] [a.app] [disk]")
	if got := h.agent.counts(); got != [3]int{1, 1, 1} {
		t.Fatalf("asked %v", got)
	}
	for _, c := range h.agent.calls {
		if c.UserID != "" {
			t.Fatalf("%s was asked for a user", c.Type)
		}
	}
	if h.rec.count() != 1 || h.rec.sent[0].Type != model.NotificationAppList ||
		!reflect.DeepEqual(h.rec.sent[0].Payload, model.AppListPayload{ServerID: lsSrv}) {
		t.Fatalf("notices = %+v", h.rec.sent)
	}
	h.report(irev(5, 1))
	h.report(irev(5, 0))
	if got := h.agent.counts(); got != [3]int{1, 1, 1} || h.rec.count() != 1 {
		t.Fatalf("the stored revision again: asked %v, %d notices", got, h.rec.count())
	}
	// A new process knows from the database that nothing changed.
	s, rec := h.process(h.agent)
	rev := irev(5, 1)
	s.report(lsSrv, &rev)
	s.wg.Wait()
	if got := h.agent.counts(); got != [3]int{1, 1, 1} || rec.count() != 0 {
		t.Fatalf("a new process: asked %v, %d notices", got, rec.count())
	}
	// An agent without a revision is left to the connect-time syncs.
	s.report(dbtest.ID(12), nil)
	s.wg.Wait()
	if len(h.agent.calls) != 3 {
		t.Fatalf("asked an older agent: %d calls", len(h.agent.calls))
	}
}

func TestOneReadAtATime(t *testing.T) {
	h := newListHarness(t)
	entered, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.agent.set(func(a *listAgent) {
		a.before = func(command.Type) { once.Do(func() { close(entered); <-gate }) }
	})
	first := irev(5, 1)
	h.s.report(lsSrv, &first)
	<-entered
	for seq := int64(2); seq <= 4; seq++ {
		r := irev(5, seq)
		h.agent.set(func(a *listAgent) { a.rev = r })
		h.s.report(lsSrv, &r)
	}
	// The held read answers what the agent had when it was asked.
	h.agent.set(func(a *listAgent) { a.rev = irev(5, 1) })
	h.agent.set(func(a *listAgent) {
		a.before = func(t command.Type) {
			if t == command.TypeAppsList { // the second round
				a.set(func(a *listAgent) { a.rev = irev(5, 4) })
			}
		}
	})
	close(gate)
	h.s.wg.Wait()
	if got := h.agent.counts(); got != [3]int{2, 2, 2} {
		t.Fatalf("asked %v, want two rounds", got)
	}
	if rev, err := h.index.Rev(dbtest.Ctx(t), lsSrv); err != nil || rev == nil || *rev != irev(5, 4) {
		t.Fatalf("stored revision = %+v, %v", rev, err)
	}
}

// Answers of two revisions are never stored together: the older list is
// read again.
func TestListsOfOneRevision(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.apps, a.domains = []model.App{app(lsApp, "a")}, []string{"a.app"} })
	var once sync.Once
	h.agent.set(func(a *listAgent) {
		a.before = func(t command.Type) {
			if t == command.TypeDomainList {
				once.Do(func() {
					a.set(func(a *listAgent) { a.rev, a.apps = irev(5, 2), append(a.apps, app(lsNew, "b")) })
				})
			}
		}
	})
	h.report(irev(5, 1))
	h.want("a change during the read", "[a b] [a.app] []")
	if got := h.agent.counts(); got != [3]int{2, 1, 1} {
		t.Fatalf("asked %v", got)
	}
	// An agent that changes at every answer fails the read.
	n := int64(2)
	h.agent.set(func(a *listAgent) {
		a.before = func(command.Type) { n++; a.set(func(a *listAgent) { a.rev = irev(5, n) }) }
	})
	h.report(irev(5, 3))
	if got := h.agent.count(command.TypeAppsList); got > 2+listsTries {
		t.Fatalf("apps.list asked %d times", got)
	}
}

func TestOlderListIsDropped(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.rev, a.apps = irev(5, 7), []model.App{app(lsApp, "seven")} })
	h.report(irev(5, 7))
	h.agent.set(func(a *listAgent) { a.rev, a.apps = irev(5, 5), []model.App{app(lsNew, "five")} })
	h.s.Refresh(lsSrv, irev(5, 7), true) // read although nothing is newer
	h.s.wg.Wait()
	h.want("an older list", "[seven] [] []")
	if rev, err := h.index.Rev(dbtest.Ctx(t), lsSrv); err != nil || rev == nil || *rev != irev(5, 7) {
		t.Fatalf("stored revision = %+v, %v", rev, err)
	}
	if h.rec.count() != 1 {
		t.Fatalf("notices = %d, want none for refused lists", h.rec.count())
	}
}

func TestTwoProcessesOneDatabase(t *testing.T) {
	for name, older := range map[string]command.IndexRev{"same epoch": irev(5, 1), "earlier epoch": irev(4, 9)} {
		t.Run(name, func(t *testing.T) {
			h := newListHarness(t)
			// The slow process gets its answers, without the new app, before
			// the fast one's, and stores them after.
			slowAgent := &listAgent{rev: older, apps: []model.App{app(lsApp, "a")}, fail: map[command.Type]string{}}
			slow, slowRec := h.process(slowAgent)
			held, gate := make(chan struct{}), make(chan struct{})
			slowAgent.before = func(tp command.Type) {
				if tp == command.TypeStorageList {
					close(held)
					<-gate
				}
			}
			slow.report(lsSrv, &older)
			<-held

			h.agent.set(func(a *listAgent) { a.rev, a.apps = irev(5, 2), []model.App{app(lsApp, "a"), app(lsNew, "new")} })
			h.report(irev(5, 2))
			rule := dbtest.ID(91)
			dbtest.Exec(t, h.d, `INSERT INTO alert_rules (rule_id, organization_id, target_kind, metric, threshold, duration_minutes, enabled, created_at)
				VALUES (?, ?, 'app', 'down', 0, 5, TRUE, '2027-01-01 12:00:00')`, rule, lsOrg)
			dbtest.Exec(t, h.d, `INSERT INTO alert_states (rule_id, server_id, app_id, state, since) VALUES (?, ?, ?, 'firing', '2027-01-01 12:00:00')`, rule, lsSrv, lsNew)
			dbtest.Exec(t, h.d, `INSERT INTO alert_events (event_id, organization_id, rule_id, server_id, app_id, target_kind, metric, kind, title, message, created_at)
				VALUES (?, ?, ?, ?, ?, 'app', 'down', 'firing', 't', 'm', '2027-01-01 12:00:00')`, dbtest.ID(92), lsOrg, rule, lsSrv, lsNew)

			close(gate)
			slow.wg.Wait()
			h.want("after the slower process", "[a new] [] []")
			for _, table := range []string{"alert_states", "alert_events"} {
				if got := dbtest.QueryString(t, h.d, "SELECT CAST(COUNT(*) AS VARCHAR) FROM "+table); got != "1" {
					t.Fatalf("%s rows = %s", table, got)
				}
			}
			if slowRec.count() != 0 {
				t.Fatalf("the slower process sent %d notices", slowRec.count())
			}
		})
	}
}

// Another process stored newer lists: this one's browsers hear of it too.
func TestListsStoredElsewhereAreAnnounced(t *testing.T) {
	h := newListHarness(t)
	other, rec := h.process(h.agent)
	h.report(irev(5, 1))
	rev := irev(5, 1)
	other.report(lsSrv, &rev) // the first sight says nothing
	other.wg.Wait()
	h.agent.set(func(a *listAgent) { a.rev = irev(5, 2) })
	h.report(irev(5, 2))
	rev = irev(5, 2)
	other.report(lsSrv, &rev)
	other.wg.Wait()
	other.report(lsSrv, &rev)
	other.wg.Wait()
	if rec.count() != 1 || h.agent.count(command.TypeAppsList) != 2 {
		t.Fatalf("notices = %d, apps.list asked %d times", rec.count(), h.agent.count(command.TypeAppsList))
	}
}

// Whoever waits for an app hears of lists that were stored, here or by another
// process, and of nothing else.
func TestStoredListsAreToldOn(t *testing.T) {
	h := newListHarness(t)
	other, _ := h.process(h.agent)
	var here, there atomic.Int32
	h.s.stored = func(id string) {
		if id == lsSrv {
			here.Add(1)
		}
	}
	other.stored = func(string) { there.Add(1) }
	look := func(rev command.IndexRev) {
		h.agent.set(func(a *listAgent) { a.rev = rev })
		h.report(rev)
		other.report(lsSrv, &rev)
		other.wg.Wait()
	}
	look(irev(5, 1))
	look(irev(5, 1))
	if here.Load() != 1 || there.Load() != 0 {
		t.Fatalf("told %d and %d times, want once and never", here.Load(), there.Load())
	}
	look(irev(5, 2))
	if here.Load() != 2 || there.Load() != 1 {
		t.Fatalf("told %d and %d times after new lists, want 2 and 1", here.Load(), there.Load())
	}
}

// A save's callback that writes after a newer list was stored is undone by
// the read it causes: at once in the process that wrote, else with the next
// report.
func TestLateSaveCallbackHeals(t *testing.T) {
	late := func(ctx context.Context, h *listHarness) error {
		return h.apps.SaveApp(ctx, model.App{ID: lsApp, ServerID: lsSrv, Name: "late"})
	}
	t.Run("same process", func(t *testing.T) {
		h := newListHarness(t)
		h.agent.set(func(a *listAgent) { a.rev, a.apps = irev(5, 3), []model.App{app(lsApp, "newest")} })
		h.report(irev(5, 3))
		if _, err := h.usecase().SaveApp(context.Background(), "u1", lsSrv, app(lsApp, "late"), command.AppPayload{}, true, appuc.SaveCheck{}); err != nil {
			t.Fatal(err)
		}
		h.s.wg.Wait()
		h.want("after the late callback", "[newest] [] []")
		if got := h.agent.counts(); got != [3]int{2, 2, 2} {
			t.Fatalf("asked %v", got)
		}
	})
	t.Run("another process", func(t *testing.T) {
		h := newListHarness(t)
		h.agent.set(func(a *listAgent) { a.rev, a.apps = irev(5, 3), []model.App{app(lsApp, "newest")} })
		h.report(irev(5, 3))
		other, _ := h.process(h.agent) // no report seen yet
		if err := other.Change(context.Background(), lsSrv, func(ctx context.Context) error { return late(ctx, h) }); err != nil {
			t.Fatal(err)
		}
		other.wg.Wait()
		h.want("before a report", "[late] [] []")
		h.report(irev(5, 3))
		h.want("after the next report", "[newest] [] []")
	})
}

// Lists read before a change in this process are not stored after it.
func TestChangeDuringReadDiscardsIt(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.apps = []model.App{app(lsApp, "a")} })
	h.report(irev(5, 1))
	applied := h.rec.count()
	held, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.agent.set(func(a *listAgent) {
		a.rev = irev(5, 2)
		a.before = func(tp command.Type) {
			if tp == command.TypeStorageList {
				once.Do(func() { close(held); <-gate })
			}
		}
	})
	rev := irev(5, 2)
	h.s.report(lsSrv, &rev)
	<-held // the app list, still with the app, is answered
	h.agent.set(func(a *listAgent) { a.apps = nil })
	if err := h.s.Change(context.Background(), lsSrv, func(ctx context.Context) error { return h.apps.DeleteApp(ctx, lsSrv, lsApp) }); err != nil {
		t.Fatal(err)
	}
	close(gate)
	h.s.wg.Wait()
	h.want("after the delete", "[] [] []")
	if got := dbtest.QueryString(t, h.d, "SELECT CAST(COUNT(*) AS VARCHAR) FROM apps"); got != "0" {
		t.Fatalf("the deleted app came back hidden (%s rows)", got)
	}
	if got := h.rec.count() - applied; got != 1 {
		t.Fatalf("notices = %d, want one for the second read", got)
	}
}

// A failed change is undone with its mark and reads nothing.
func TestFailedChangeReadsNothing(t *testing.T) {
	h := newListHarness(t)
	h.report(irev(5, 1))
	boom := errors.New("boom")
	err := h.s.Change(context.Background(), lsSrv, func(ctx context.Context) error {
		if err := h.apps.SaveApp(ctx, model.App{ID: lsApp, ServerID: lsSrv, Name: "x"}); err != nil {
			return err
		}
		return boom
	})
	h.s.wg.Wait()
	if !errors.Is(err, boom) || h.agent.counts() != [3]int{1, 1, 1} {
		t.Fatalf("err = %v, asked %v", err, h.agent.counts())
	}
	h.want("after the failed change", "[] [] []")
}

func TestFailedReadTriesAgain(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) {
		a.apps = []model.App{app(lsApp, "a")}
		a.fail[command.TypeAppsList] = "the apps folder could not be read"
	})
	asked := 0
	for i, pause := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		h.report(irev(5, 1))
		asked++
		if got := h.agent.count(command.TypeAppsList); got != asked {
			t.Fatalf("try %d: asked %d times", i+1, got)
		}
		h.clk.add(pause - time.Second)
		h.report(irev(5, int64(i)+2)) // a newer revision does not end the pause
		if got := h.agent.count(command.TypeAppsList); got != asked {
			t.Fatalf("asked again within the %s pause", pause)
		}
		h.clk.add(time.Second)
	}
	h.agent.set(func(a *listAgent) { delete(a.fail, command.TypeAppsList); a.rev = irev(5, 9) })
	h.report(irev(5, 9))
	h.want("after the failures", "[a] [] []")
	// The next failure starts at the short pause again.
	h.agent.set(func(a *listAgent) { a.rev, a.silent = irev(5, 10), true })
	h.s.wait = 20 * time.Millisecond
	h.report(irev(5, 10))
	h.s.wait = 10 * time.Second
	h.agent.set(func(a *listAgent) { a.silent = false })
	h.clk.add(listsRetryFirst)
	h.report(irev(5, 10))
	if rev, err := h.index.Rev(dbtest.Ctx(t), lsSrv); err != nil || rev == nil || *rev != irev(5, 10) {
		t.Fatalf("stored revision = %+v, %v", rev, err)
	}
}

// An agent whose lists stay older than the stored ones (its epoch went
// back) is not asked at every report.
func TestRefusedListsPause(t *testing.T) {
	h := newListHarness(t)
	h.report(irev(5, 1))
	if err := h.index.Forget(dbtest.Ctx(t), lsSrv); err != nil {
		t.Fatal(err)
	}
	h.agent.set(func(a *listAgent) { a.rev = irev(4, 1) })
	for i := 0; i < 5; i++ {
		h.report(irev(4, 1))
	}
	if got := h.agent.count(command.TypeAppsList); got != 2 {
		t.Fatalf("apps.list asked %d times, want one refused read", got)
	}
}

// A page's refresh starts the one read of all three lists; its own answer
// is stored by nobody. An agent without a revision keeps the direct write.
func TestRefreshGoesThroughSync(t *testing.T) {
	refreshes := map[string]func(uc *appuc.UseCase) (string, error){
		"apps": func(uc *appuc.UseCase) (string, error) { return uc.RefreshApps(context.Background(), "u1", lsSrv) },
		"domains": func(uc *appuc.UseCase) (string, error) {
			return uc.ListServerDomains(context.Background(), "u1", lsSrv)
		},
		"storages": func(uc *appuc.UseCase) (string, error) {
			return uc.ListServerStorages(context.Background(), "u1", lsSrv)
		},
	}
	own := map[string]int{"apps": 0, "domains": 1, "storages": 2}
	direct := map[string]string{"apps": "[a] [] []", "domains": "[] [a.app] []", "storages": "[] [] [disk]"}
	for name, refresh := range refreshes {
		t.Run(name, func(t *testing.T) {
			h := newListHarness(t)
			h.agent.set(func(a *listAgent) {
				a.apps, a.domains, a.storages = []model.App{app(lsApp, "a")}, []string{"a.app"}, []string{"disk"}
			})
			if _, err := refresh(h.usecase()); err != nil {
				t.Fatal(err)
			}
			h.s.wg.Wait()
			h.want("after the refresh", "[a] [a.app] [disk]")
			want := [3]int{1, 1, 1}
			want[own[name]]++
			if got := h.agent.counts(); got != want {
				t.Fatalf("asked %v, want %v", got, want)
			}
			if first := h.agent.calls[0]; first.UserID != "u1" {
				t.Fatalf("the user's own command went out for %q", first.UserID)
			}
			// Again, although nothing is newer: the user asked.
			if _, err := refresh(h.usecase()); err != nil {
				t.Fatal(err)
			}
			h.s.wg.Wait()
			if got := len(h.agent.calls); got != 8 {
				t.Fatalf("%d commands after the second refresh, want 8", got)
			}
		})
		t.Run(name+" of an older agent", func(t *testing.T) {
			h := newListHarness(t)
			h.agent.set(func(a *listAgent) {
				a.noRev = true
				a.apps, a.domains, a.storages = []model.App{app(lsApp, "a")}, []string{"a.app"}, []string{"disk"}
			})
			if _, err := refresh(h.usecase()); err != nil {
				t.Fatal(err)
			}
			h.s.wg.Wait()
			h.want("after the refresh", direct[name])
			if len(h.agent.calls) != 1 {
				t.Fatalf("%d commands, want the refresh only", len(h.agent.calls))
			}
		})
	}
}

// The system's own list command hands over the revision only.
func TestConnectSyncHandsOverTheRevision(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.domains = []string{"a.app"} })
	if _, err := h.usecase().ListServerDomains(context.Background(), "", lsSrv); err != nil {
		t.Fatal(err)
	}
	h.s.wg.Wait()
	h.want("after the connect", "[] [a.app] []")
	if _, err := h.usecase().ListServerDomains(context.Background(), "", lsSrv); err != nil {
		t.Fatal(err)
	}
	h.s.wg.Wait()
	if got := h.agent.counts(); got != [3]int{1, 3, 1} {
		t.Fatalf("asked %v, want one read and two connects", got)
	}
}

// Every confirmed change is written at once and has the lists read again.
func TestChangesGoThroughSync(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		do   func(uc *appuc.UseCase) (string, error)
		want string // before the read
	}{
		"rename app": {func(uc *appuc.UseCase) (string, error) { return uc.RenameApp(ctx, "u1", lsSrv, lsApp, "renamed", "") }, "[renamed] [a.app] [disk]"},
		"delete app": {func(uc *appuc.UseCase) (string, error) { return uc.DeleteApp(ctx, "u1", lsSrv, lsApp, false, false) }, "[] [a.app] [disk]"},
		"create domain": {func(uc *appuc.UseCase) (string, error) {
			return uc.CreateDomain(ctx, "u1", lsSrv, command.CreateDomainRequest{Name: "b.app"})
		}, "[a] [a.app b.app] [disk]"},
		"delete domain": {func(uc *appuc.UseCase) (string, error) { return uc.DeleteDomain(ctx, "u1", lsSrv, "a.app") }, "[a] [] [disk]"},
		"save storage": {func(uc *appuc.UseCase) (string, error) {
			return uc.SaveStorage(ctx, "u1", lsSrv, command.SaveStorageRequest{})
		}, "[a] [a.app] [disk late]"},
		"delete storage": {func(uc *appuc.UseCase) (string, error) { return uc.DeleteStorage(ctx, "u1", lsSrv, "disk") }, "[a] [a.app] []"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newListHarness(t)
			h.agent.set(func(a *listAgent) {
				a.apps, a.domains, a.storages = []model.App{app(lsApp, "a")}, []string{"a.app"}, []string{"disk"}
			})
			h.report(irev(5, 1))
			h.agent.set(func(a *listAgent) { a.fail[command.TypeAppsList] = "busy" })
			if _, err := tc.do(h.usecase()); err != nil {
				t.Fatal(err)
			}
			h.s.wg.Wait()
			h.want("the callback's write", tc.want)
			if rev, err := h.index.Rev(dbtest.Ctx(t), lsSrv); err != nil || rev != nil {
				t.Fatalf("revision after the change = %+v, %v; want unknown", rev, err)
			}
			if got := h.agent.count(command.TypeAppsList); got != 2 {
				t.Fatalf("apps.list asked %d times, want 2", got)
			}
		})
	}
}

func TestListSyncForgetsIdleServers(t *testing.T) {
	h := newListHarness(t)
	h.report(irev(5, 1))
	gone := map[string]bool{}
	h.s.exists = func(_ context.Context, id string) (bool, error) { return !gone[id], nil }
	tracked := func() int {
		if err := h.s.prune(context.Background()); err != nil {
			t.Fatal(err)
		}
		h.s.mu.Lock()
		defer h.s.mu.Unlock()
		return len(h.s.servers)
	}
	if tracked() != 1 {
		t.Fatal("a reporting server was forgotten")
	}
	gone[lsSrv] = true
	if tracked() != 0 {
		t.Fatal("a deleted server is still tracked")
	}
	gone[lsSrv] = false
	h.report(irev(5, 1))
	h.clk.add(listsIdle + time.Minute)
	if tracked() != 0 {
		t.Fatal("an idle server is still tracked")
	}
}

// Reads of one server keep their distance, so the changes one save makes
// cause at most one more read.
func TestReadsKeepTheirDistance(t *testing.T) {
	h := newListHarness(t)
	h.s.now, h.s.gap = time.Now, 300*time.Millisecond
	h.report(irev(5, 1))
	h.agent.set(func(a *listAgent) { a.rev = irev(5, 4) })
	for seq := int64(2); seq <= 4; seq++ {
		rev := irev(5, seq)
		h.s.report(lsSrv, &rev)
		time.Sleep(20 * time.Millisecond)
	}
	h.s.wg.Wait()
	if got := h.agent.counts(); got != [3]int{2, 2, 2} {
		t.Fatalf("asked %v, want two rounds", got)
	}
	// The first call of each round of three. The gap counts from a moment
	// before the first was sent, hence the margin.
	if apart := h.agent.at[3].Sub(h.agent.at[0]); apart < 150*time.Millisecond {
		t.Fatalf("the second read began %s after the first", apart)
	}

}

// Every status report hands its revision on, an older agent's none.
func TestStatusEventReportsTheListRevision(t *testing.T) {
	h := newListHarness(t)
	h.agent.set(func(a *listAgent) { a.apps = []model.App{app(lsApp, "a")} })
	sink, _ := newTestSink(&recorder{}, nil)
	sink.lists = h.s
	for _, body := range []command.GetAppsStatusResponse{{}, {IndexRev: &command.IndexRev{Epoch: 5, Seq: 1}}} {
		raw, _ := json.Marshal(body)
		sink.handle(context.Background(), bus.EventMessage{ServerID: lsSrv, Kind: bus.EventAppsStatus, Payload: raw})
		h.s.wg.Wait()
		want := "[] [] []"
		if body.IndexRev != nil {
			want = "[a] [] []"
		}
		h.want("after the event", want)
	}
}
