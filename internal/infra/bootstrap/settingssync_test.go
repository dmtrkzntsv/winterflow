package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	serversettingsrepo "winterflow/internal/infra/db/repository/serversettings"
	"winterflow/internal/infra/db/types"
	"winterflow/pkg/logger"
)

var (
	ssOrg = dbtest.ID(1)
	ssSrv = dbtest.ID(11)
)

// settingsAnswer is the agent's answer named by rev.
func settingsAnswer(rev string) command.SettingsResponse {
	return command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}, Rev: rev}
}

// settingsAgent is a dispatcher for settings.get. With auto set it answers
// at once with that rev; otherwise each call waits until the test answers
// it. Dispatch always returns at once.
type settingsAgent struct {
	mu      sync.Mutex
	auto    string
	errText string // answer every call with this error
	pending []port.DispatchInput
}

func (a *settingsAgent) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	if in.Type != command.TypeSettingsGet || in.UserID != "" {
		return "", errors.New("unexpected command")
	}
	a.mu.Lock()
	a.pending = append(a.pending, in)
	auto, errText := a.auto, a.errText
	a.mu.Unlock()
	switch {
	case errText != "":
		in.OnResult(port.CommandResult{Error: errText})
	case auto != "":
		raw, _ := json.Marshal(settingsAnswer(auto))
		in.OnResult(port.CommandResult{Success: true, Payload: raw})
	}
	return "req", nil
}

func (a *settingsAgent) set(auto, errText string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.auto, a.errText = auto, errText
}

// calls is how many settings.get were dispatched.
func (a *settingsAgent) calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending)
}

// answer answers call i with rev.
func (a *settingsAgent) answer(i int, rev string) {
	a.mu.Lock()
	in := a.pending[i]
	a.mu.Unlock()
	raw, _ := json.Marshal(settingsAnswer(rev))
	in.OnResult(port.CommandResult{Success: true, Payload: raw})
}

// settingsHarness is one API process's watch on a database.
type settingsHarness struct {
	t     *testing.T
	d     *db.DB
	raw   *serversettingsrepo.Repo
	repo  port.ServerSettingsRepository // the wrapper, as every user gets it
	w     *settingsWatch
	agent *settingsAgent

	mu        sync.Mutex
	notified  int
	notifyErr int // the next n notifies fail
	// beforeReconcile runs at the start of the next reconcile only.
	beforeReconcile func()
}

// newSettingsDB is a database with one server.
func newSettingsDB(t *testing.T) *db.DB {
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, ssOrg, ssSrv)
	return d
}

func newSettingsHarness(t *testing.T, d *db.DB, wait time.Duration) *settingsHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	raw, err := serversettingsrepo.New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	h := &settingsHarness{t: t, d: d, raw: raw, agent: &settingsAgent{}}
	// Reconcile applies only while the row still has the answer's rev, as
	// the conditional write does.
	reconcile := func(ctx context.Context, serverID string, answer command.SettingsResponse) (bool, error) {
		h.mu.Lock()
		hook := h.beforeReconcile
		h.beforeReconcile = nil
		h.mu.Unlock()
		if hook != nil {
			hook()
		}
		row, _, ok, err := raw.Get(ctx, serverID)
		if err != nil {
			return false, err
		}
		return ok && row.Rev == answer.Rev, nil
	}
	notify := func(context.Context, string) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.notifyErr > 0 {
			h.notifyErr--
			return errors.New("the organization could not be read")
		}
		h.notified++
		return nil
	}
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	var repo port.ServerSettingsRepository
	h.w = newSettingsWatch(ctx, raw, newSettingsRead(h.agent, func() port.ServerSettingsRepository { return repo }, wait, log),
		reconcile, notify, log)
	repo = watchedSettings{ServerSettingsRepository: raw, watch: h.w}
	h.repo = repo
	t.Cleanup(func() {
		cancel()
		h.w.wg.Wait()
	})
	return h
}

func (h *settingsHarness) event(rev string) {
	h.w.event(dbtest.Ctx(h.t), ssSrv, command.AgentSettingsEvent{Rev: rev, Metrics: true, DiskScan: true})
}

func (h *settingsHarness) notifies() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.notified
}

func (h *settingsHarness) reading() bool {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	st, ok := h.w.servers[ssSrv]
	return ok && st.reading
}

// settle waits for the reads in flight to end.
func (h *settingsHarness) settle() {
	h.t.Helper()
	waitFor(h.t, "the read to end", func() bool { return !h.reading() })
	h.w.wg.Wait()
}

func (h *settingsHarness) rowRev() string {
	h.t.Helper()
	row, _, ok, err := h.raw.Get(dbtest.Ctx(h.t), ssSrv)
	if err != nil || !ok {
		h.t.Fatalf("row: %v, %v", ok, err)
	}
	return row.Rev
}

func (h *settingsHarness) want(calls, notifies int) {
	h.t.Helper()
	if got := h.agent.calls(); got != calls {
		h.t.Errorf("settings.get dispatched %d times, want %d", got, calls)
	}
	if got := h.notifies(); got != notifies {
		h.t.Errorf("notified %d times, want %d", got, notifies)
	}
}

// A changed rev starts one read, which only its own answer ends: not the
// dispatch returning, not a save's answer, not another event.
func TestChangedRevReadsOnce(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.event("r1")
	waitFor(t, "the read", func() bool { return h.agent.calls() == 1 })
	if !h.reading() {
		t.Fatal("the read ended when the dispatch returned")
	}
	if err := h.repo.Put(dbtest.Ctx(t), ssSrv, settingsAnswer("r0")); err != nil {
		t.Fatal(err)
	}
	h.event("r1")
	if !h.reading() {
		t.Fatal("the read ended on a save's answer")
	}
	h.want(1, 0)

	h.agent.answer(0, "r1")
	h.settle()
	if rev := h.rowRev(); rev != "r1" {
		t.Fatalf("row rev = %q", rev)
	}
	h.want(1, 1)
	h.event("r1")
	h.want(1, 1)
}

// An event with another rev during a read is followed by one more read
// once it ends, since its answer is not the newest.
func TestRevChangedDuringRead(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.event("r1")
	waitFor(t, "the read", func() bool { return h.agent.calls() == 1 })
	h.event("r2")
	h.want(1, 0)
	h.agent.answer(0, "r1")
	waitFor(t, "the second read", func() bool { return h.agent.calls() == 2 })
	h.want(2, 0)
	h.agent.answer(1, "r2")
	h.settle()
	h.want(2, 1)
	if rev := h.rowRev(); rev != "r2" {
		t.Fatalf("row rev = %q", rev)
	}
}

// A read whose answer did not come in time ends, so the next event reads
// again. The answer that comes later is stored all the same; an old one is
// repaired by the next event.
func TestExpiredReadAnswersLate(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), 50*time.Millisecond)
	h.event("r1")
	waitFor(t, "the read", func() bool { return h.agent.calls() == 1 })
	h.settle()
	h.want(1, 0)

	h.agent.set("r1", "")
	h.event("r1")
	h.settle()
	h.want(2, 1)

	h.agent.answer(0, "r0") // the first read's answer, late and old
	if rev := h.rowRev(); rev != "r0" {
		t.Fatalf("row rev = %q, want the late answer stored", rev)
	}
	h.want(2, 1)

	h.event("r1")
	h.settle()
	h.want(3, 2)
	if rev := h.rowRev(); rev != "r1" {
		t.Fatalf("row rev = %q", rev)
	}
}

// A row that already has the announced rev needs no read: it is handled
// once.
func TestSameRevReadsNothing(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	if err := h.raw.Put(dbtest.Ctx(t), ssSrv, settingsAnswer("r1")); err != nil {
		t.Fatal(err)
	}
	h.event("r1")
	h.event("r1")
	h.want(0, 1)
}

// A read that failed is not retried by itself; the next event reads again.
func TestFailedReadRetriedByNextEvent(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.agent.set("", "settings: the file could not be read")
	h.event("r1")
	h.settle()
	h.want(1, 0)
	time.Sleep(20 * time.Millisecond)
	h.want(1, 0)

	h.agent.set("r1", "")
	h.event("r1")
	h.settle()
	h.want(2, 1)
}

// A save's answer stored before the event that announces its rev is
// handled by that event, once, without a read.
func TestAnswerBeforeItsEvent(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.agent.set("r0", "")
	h.event("r0")
	h.settle()
	h.want(1, 1)

	if err := h.repo.Put(dbtest.Ctx(t), ssSrv, settingsAnswer("r1")); err != nil {
		t.Fatal(err)
	}
	h.want(1, 1)
	h.event("r1")
	h.event("r1")
	h.want(1, 2)
}

// An old answer written between the comparison and the reconcile leaves
// the current one unhandled; the next event repairs the row, handles the
// current answer and notifies again.
func TestLateAnswerRepaired(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.agent.set("r1", "")
	h.event("r1")
	h.settle()
	h.want(1, 1)

	ctx := dbtest.Ctx(t)
	h.mu.Lock()
	h.beforeReconcile = func() {
		if err := h.raw.Put(ctx, ssSrv, settingsAnswer("r1")); err != nil {
			t.Error(err)
		}
	}
	h.mu.Unlock()
	h.agent.set("r2", "")
	h.event("r2")
	h.settle()
	h.want(2, 1)
	if rev := h.rowRev(); rev != "r1" {
		t.Fatalf("row rev = %q, want the late r1", rev)
	}

	h.event("r2")
	h.settle()
	h.want(3, 2)
	if rev := h.rowRev(); rev != "r2" {
		t.Fatalf("row rev = %q", rev)
	}
}

// An older replica's write drops rev; the next event reads again and
// announces the repaired row.
func TestOlderReplicaWriteRepaired(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.agent.set("r1", "")
	h.event("r1")
	h.settle()
	h.want(1, 1)

	if err := h.raw.Put(dbtest.Ctx(t), ssSrv, settingsAnswer("")); err != nil {
		t.Fatal(err)
	}
	h.event("r1")
	h.settle()
	h.want(2, 2)
	if rev := h.rowRev(); rev != "r1" {
		t.Fatalf("row rev = %q", rev)
	}
}

// Two processes on one database each tell their own browsers: the one
// that read and the one that found the row current.
func TestTwoProcessesBothNotify(t *testing.T) {
	d := newSettingsDB(t)
	a, b := newSettingsHarness(t, d, time.Minute), newSettingsHarness(t, d, time.Minute)
	a.agent.set("r1", "")
	b.agent.set("r1", "")
	a.event("r1")
	a.settle()
	b.event("r1")
	b.settle()
	a.want(1, 1)
	b.want(0, 1)
}

// A row another replica repaired is handled again: its updated_at moved.
func TestRepairByAnotherReplicaNotifies(t *testing.T) {
	d := newSettingsDB(t)
	a, b := newSettingsHarness(t, d, time.Minute), newSettingsHarness(t, d, time.Minute)
	a.agent.set("r1", "")
	b.agent.set("r1", "")
	a.event("r1")
	a.settle()
	a.want(1, 1)

	if err := a.raw.Put(dbtest.Ctx(t), ssSrv, settingsAnswer("")); err != nil {
		t.Fatal(err)
	}
	b.event("r1")
	b.settle()
	b.want(1, 1)
	// The repair came a minute later, as the next event does.
	dbtest.Exec(t, d, `UPDATE server_settings SET updated_at = ? WHERE server_id = ?`,
		types.DateTime(time.Now().Add(time.Minute)), ssSrv)

	a.event("r1")
	a.want(1, 2)
	a.event("r1")
	a.want(1, 2)
}

// A notify that failed leaves the answer unhandled; the next event
// notifies again.
func TestFailedNotifyRetried(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.notifyErr = 1
	h.agent.set("r1", "")
	h.event("r1")
	h.settle()
	h.want(1, 0)
	h.event("r1")
	h.want(1, 1)
	h.event("r1")
	h.want(1, 1)
}

// A server whose agent no longer has settings_server is forgotten; its
// saves do not bring the state back.
func TestDowngradeForgets(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.agent.set("r1", "")
	h.event("r1")
	h.settle()
	h.want(1, 1)

	h.w.connected(dbtest.Ctx(t), ssSrv, map[string]bool{command.FeatureSettings: true})
	if n := len(h.w.servers); n != 0 {
		t.Fatalf("%d servers kept", n)
	}
	if err := h.repo.Put(dbtest.Ctx(t), ssSrv, settingsAnswer("r2")); err != nil {
		t.Fatal(err)
	}
	if n := len(h.w.servers); n != 0 {
		t.Fatalf("a save made %d servers", n)
	}
	h.want(1, 1)

	// Upgraded again: the stored answer is announced anew.
	h.event("r2")
	h.want(1, 2)
}

// Prune forgets servers silent for a day and servers that are gone, but
// not one whose read runs.
func TestWatchPrunes(t *testing.T) {
	d := newSettingsDB(t)
	silent, deleted, reading, fresh := dbtest.ID(12), dbtest.ID(13), dbtest.ID(14), dbtest.ID(15)
	for _, id := range []string{silent, deleted, reading, fresh} {
		dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', ?)`,
			id, ssOrg, types.NewDateTime())
	}
	h := newSettingsHarness(t, d, time.Minute)
	clock := &runsClock{t: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)}
	h.w.now = clock.now
	gone := map[string]bool{deleted: true}
	h.w.exists = func(_ context.Context, id string) (bool, error) { return !gone[id], nil }
	ctx := dbtest.Ctx(t)
	h.agent.set("r1", "")
	for _, id := range []string{silent, deleted} {
		h.w.event(ctx, id, command.AgentSettingsEvent{Rev: "r1"})
	}
	h.w.wg.Wait()
	h.agent.set("", "")
	h.w.event(ctx, reading, command.AgentSettingsEvent{Rev: "r1"})
	waitFor(t, "the read", func() bool {
		h.w.mu.Lock()
		defer h.w.mu.Unlock()
		return h.w.servers[reading].reading
	})
	clock.add(23 * time.Hour)
	h.w.event(ctx, fresh, command.AgentSettingsEvent{Rev: "r1"})
	clock.add(2 * time.Hour)
	if err := h.w.prune(ctx); err != nil {
		t.Fatal(err)
	}
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	for id, want := range map[string]bool{silent: false, deleted: false, reading: true, fresh: true} {
		if _, ok := h.w.servers[id]; ok != want {
			t.Errorf("%s kept: %v, want %v", id, ok, want)
		}
	}
}

// A server with settings_server that connects with nothing announced is
// read at once; the answer counts as announced unless an event came.
func TestConnectReadsWhenNothingAnnounced(t *testing.T) {
	features := map[string]bool{command.FeatureSettings: true, command.FeatureSettingsServer: true}
	t.Run("no event meanwhile", func(t *testing.T) {
		h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
		h.agent.set("r1", "")
		h.w.connected(dbtest.Ctx(t), ssSrv, features)
		h.settle()
		h.want(1, 1)
		h.event("r1")
		h.want(1, 1)
	})
	t.Run("an event meanwhile", func(t *testing.T) {
		h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
		h.w.connected(dbtest.Ctx(t), ssSrv, features)
		waitFor(t, "the read", func() bool { return h.agent.calls() == 1 })
		h.event("r2")
		h.agent.answer(0, "r1")
		waitFor(t, "the second read", func() bool { return h.agent.calls() == 2 })
		h.want(2, 0)
		h.agent.answer(1, "r2")
		h.settle()
		h.want(2, 1)
	})
	t.Run("an older agent is not read", func(t *testing.T) {
		h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
		h.w.connected(dbtest.Ctx(t), ssSrv, map[string]bool{command.FeatureSettings: true})
		h.want(0, 0)
	})
}

// A connect after an event read nothing.
func TestConnectWithKnownRevReadsNothing(t *testing.T) {
	h := newSettingsHarness(t, newSettingsDB(t), time.Minute)
	h.agent.set("r1", "")
	h.event("r1")
	h.settle()
	h.want(1, 1)
	h.w.connected(dbtest.Ctx(t), ssSrv, map[string]bool{command.FeatureSettingsServer: true})
	h.settle()
	h.want(1, 1)
}

// settingsGetCounter answers settings.get as an older agent and counts.
type settingsGetCounter struct {
	mu    sync.Mutex
	calls map[string]int
}

func (a *settingsGetCounter) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	a.mu.Lock()
	a.calls[in.AgentID]++
	a.mu.Unlock()
	raw, _ := json.Marshal(settingsAnswer(""))
	in.OnResult(port.CommandResult{Success: true, Payload: raw})
	return "req", nil
}

// The connect-time settings sync is for agents without settings_server:
// the watch reads the others.
func TestConnectSyncSkipsNewAgents(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	agent := &settingsGetCounter{calls: map[string]int{}}
	d := newSettingsDB(t)
	raw, err := serversettingsrepo.New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	has := func(_ context.Context, serverID, feature string) (bool, error) {
		return serverID == "new" && feature == command.FeatureSettingsServer, nil
	}
	s := newSettingsSync(ctx, agent, raw, has, log)
	s.online("new")
	s.heartbeat("new")
	s.online(ssSrv)
	s.heartbeat(ssSrv)
	if agent.calls["new"] != 0 || agent.calls[ssSrv] != 1 {
		t.Fatalf("calls = %v", agent.calls)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) != 0 {
		t.Fatalf("pending = %v", s.pending)
	}
}
