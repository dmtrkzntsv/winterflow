package bootstrap

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/status"
	"winterflow/internal/domain/usecase/enrollment"
	"winterflow/internal/domain/usecase/hubs"
	infracert "winterflow/internal/infra/cert"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	commandrunrepo "winterflow/internal/infra/db/repository/commandrun"
	enrollmentrepo "winterflow/internal/infra/db/repository/enrollment"
	historysyncrepo "winterflow/internal/infra/db/repository/historysync"
	metricrepo "winterflow/internal/infra/db/repository/metric"
	serverrepo "winterflow/internal/infra/db/repository/server"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/dispatch"
	"winterflow/internal/infra/transport/grpc/proto"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

var (
	hsOrg  = dbtest.ID(1)
	hsSrv  = dbtest.ID(11)
	hsApp  = dbtest.ID(21)
	hsNew  = dbtest.ID(22) // an app the cloud doesn't know at first
	hsT0   = time.Date(2027, 1, 1, 0, 3, 20, 0, time.UTC)
	hsFrom = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC) // the enrollment
)

// historyDB is a database with the server, its app and the repositories.
type historyDB struct {
	*db.DB
	metrics *metricrepo.Repo
	runs    *commandrunrepo.Repo
	sync    *historysyncrepo.Repo
}

func newHistoryDB(t *testing.T, log *logger.Logger, now func() time.Time) *historyDB {
	t.Helper()
	d := &historyDB{DB: dbtest.Open(t)}
	dbtest.SeedServer(t, d.DB, hsOrg, hsSrv)
	dbtest.Exec(t, d.DB, `UPDATE servers SET created_at = ? WHERE server_id = ?`, hsFrom.Format(time.DateTime), hsSrv)
	dbtest.SeedApp(t, d.DB, hsApp, hsSrv, "a")
	var err error
	if d.metrics, err = metricrepo.New(d.Tx, d.Driver, log); err != nil {
		t.Fatal(err)
	}
	d.metrics.SetClock(now)
	if d.runs, err = commandrunrepo.New(d.Tx, d.Driver, log); err != nil {
		t.Fatal(err)
	}
	if d.sync, err = historysyncrepo.New(d.Tx, d.Driver); err != nil {
		t.Fatal(err)
	}
	return d
}

// kept is what a database holds of a server's samples once its maintenance has
// run, in memory: SQL costs too much here for the long outages, and only the
// cloud's own is the subject. The server's is written to its database when it is
// asked.
type kept struct {
	mu      sync.Mutex
	rows    map[metrics.Tier]map[string][]metrics.Bucket // by app, oldest first
	changed bool
}

func newKept() *kept {
	k := &kept{rows: map[metrics.Tier]map[string][]metrics.Bucket{}}
	for _, tier := range metrics.Tiers {
		k.rows[tier] = map[string][]metrics.Bucket{}
	}
	return k
}

// putLocked keeps a row that is there, like the database.
func (k *kept) putLocked(tier metrics.Tier, app string, start time.Time, row func() metrics.Bucket) {
	rows := k.rows[tier][app]
	i, found := slices.BinarySearchFunc(rows, start, func(r metrics.Bucket, at time.Time) int { return r.Start.Compare(at) })
	if !found {
		k.rows[tier][app], k.changed = slices.Insert(rows, i, row()), true
	}
}

func (k *kept) add(at time.Time, app string, v metrics.Values) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(v) > 0 {
		start := metrics.Tier1.BucketStart(at).UTC()
		k.putLocked(metrics.Tier1, app, start, func() metrics.Bucket { return metrics.Bucket{Start: start, Samples: 1, Data: v} })
	}
}

func (k *kept) store(s metrics.Sample) {
	at := time.Unix(s.TS, 0)
	k.add(at, "", s.Server.Values())
	for _, a := range s.Apps {
		k.add(at, a.AppID, a.Values())
	}
}

// lose drops a minute.
func (k *kept) lose(at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for app, rows := range k.rows[metrics.Tier1] {
		k.rows[metrics.Tier1][app] = slices.DeleteFunc(rows, func(b metrics.Bucket) bool { return b.Start.Equal(at) })
	}
	k.changed = true
}

// maintain is the repository's Rollup and Prune.
func (k *kept) maintain(now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.rollupLocked(now)
	for _, tier := range metrics.Tiers {
		for app, rows := range k.rows[tier] {
			first := slices.IndexFunc(rows, func(b metrics.Bucket) bool { return !b.Start.Before(now.Add(-tier.Retention())) })
			if first < 0 {
				first = len(rows)
			}
			if first > 0 {
				k.rows[tier][app], k.changed = slices.Clone(rows[first:]), true
			}
		}
	}
}

func (k *kept) rollupLocked(now time.Time) {
	for _, p := range metrics.RollupPairs {
		lower, upper := p.To.BucketStart(now.Add(-p.From.Retention())), p.To.BucketStart(now.Add(-metrics.RollupGrace))
		for app, rows := range k.rows[p.From] {
			for i := 0; i < len(rows); {
				start, end := p.To.BucketStart(rows[i].Start), i+1
				for end < len(rows) && p.To.BucketStart(rows[end].Start).Equal(start) {
					end++
				}
				if !start.Before(lower) && start.Before(upper) {
					k.putLocked(p.To, app, start, func() metrics.Bucket { return metrics.Rollup(start, rows[i:end]) })
				}
				i = end
			}
		}
	}
}

// writeTo makes the rows d's, if they have changed since the last time.
func (k *kept) writeTo(ctx context.Context, d *historyDB) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.changed {
		return nil
	}
	var values []string
	var args []any
	for tier, apps := range k.rows {
		for app, rows := range apps {
			for _, b := range rows {
				data, err := json.Marshal(b.Data)
				if err != nil {
					return err
				}
				values = append(values, "(?, ?, ?, ?, ?, ?)")
				args = append(args, hsSrv, app, int(tier), b.Start.Format(time.DateTime), b.Samples, string(data))
			}
		}
	}
	err := d.Tx.WithTx(ctx, func(ctx context.Context) error {
		q := d.Tx.Querier(ctx)
		if _, err := q.ExecContext(ctx, dbtest.Rebind(d.Driver, `DELETE FROM metric_samples WHERE server_id = ?`), hsSrv); err != nil {
			return err
		}
		for len(values) > 0 { // a statement takes only so many parameters
			n := min(len(values), 1000)
			if _, err := q.ExecContext(ctx, dbtest.Rebind(d.Driver, `INSERT INTO metric_samples (server_id, app_id, tier, bucket_start, samples, data) VALUES `+
				strings.Join(values[:n], ", ")), args[:6*n]...); err != nil {
				return err
			}
			values, args = values[n:], args[6*n:]
		}
		return nil
	})
	k.changed = err != nil
	return err
}

func (k *kept) tier(tier metrics.Tier) map[string][]metrics.Bucket {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := map[string][]metrics.Bucket{}
	for app, rows := range k.rows[tier] {
		if len(rows) > 0 {
			out[app] = slices.Clone(rows)
		}
	}
	return out
}

// ownHistory is the server's database, with what it has kept until now.
type ownHistory struct {
	appagent.HistorySource
	w *historyWorld
}

func (s ownHistory) Metrics(ctx context.Context, since, notBefore, through time.Time, after appagent.HistoryKey, maxBytes int) ([]command.HistoryRow, *appagent.HistoryKey, error) {
	if err := s.w.own.writeTo(ctx, s.w.local); err != nil {
		return nil, nil, err
	}
	return s.HistorySource.Metrics(ctx, since, notBefore, through, after, maxBytes)
}

func (s ownHistory) Rollup(ctx context.Context, now time.Time) (int, error) {
	if err := s.w.own.writeTo(ctx, s.w.local); err != nil {
		return 0, err
	}
	n, err := s.HistorySource.Rollup(ctx, now)
	if err != nil {
		return n, err
	}
	k := s.w.own
	k.mu.Lock()
	defer k.mu.Unlock()
	changed := k.changed
	k.rollupLocked(now) // what the database has now too
	k.changed = changed
	return n, nil
}

func (w *historyWorld) history() appagent.HistorySource {
	return ownHistory{appagent.NewHistorySource(hsSrv, w.local.metrics, w.local.runs), w}
}

// historyWorld is a server with its own database, the cloud it is connected to
// over a real bus and, for comparison, what a cloud that never lost the
// connection would hold. Time is the test's.
type historyWorld struct {
	t    *testing.T
	ctx  context.Context
	log  *logger.Logger
	logs *historyLog
	clk  *runsClock
	cfg  *config.ServerConfig
	b    *membus.Bus

	cloud, local *historyDB
	own, twin    *kept // the samples of the server and of that cloud
	apis         []*historyAPI

	mu       sync.Mutex
	online   bool
	features map[string]bool
	skew     time.Duration // how far the server's clock is ahead
	asked    []command.HistoryRequest
	types    []string
	answers  map[string]func(req *proto.RequestEnvelope) any // instead of the agent's
	during   func()                                          // runs once, while an answer is on its way
	agent    *appagent.Dispatcher
	silent   int // how many more commands wait for release
	release  chan struct{}
	values   func(i int) float64

	// turn is held for a minute of the server or one event: during runs while
	// the test itself goes on.
	turn    sync.Mutex
	minutes int
	newApp  bool // the server has hsNew too
}

type historyLog struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *historyLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *historyLog) lines(part string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.Buffer.String(), part)
}

// historyAPI is one process of the cloud's API.
type historyAPI struct {
	w       *historyWorld
	sink    *eventSink
	h       *historySync
	alerts  *countingAlerts
	store   *countingStore
	handled chan struct{}
	stop    func()
}

func (w *historyWorld) now() time.Time { return w.clk.now() }

func newHistoryWorld(t *testing.T) *historyWorld {
	t.Helper()
	// Two minutes are for a deadlock. CI needs many times what a case takes here.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	w := &historyWorld{t: t, ctx: ctx, own: newKept(), twin: newKept(), clk: &runsClock{t: hsT0}, logs: &historyLog{}, online: true,
		features: map[string]bool{command.FeatureHistory: true}, answers: map[string]func(*proto.RequestEnvelope) any{}}
	w.values = func(i int) float64 { return 0.1 + float64(i%7)/3 }
	w.log = &logger.Logger{Logger: slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	w.cloud, w.local = newHistoryDB(t, w.log, w.now), newHistoryDB(t, w.log, w.now)
	t.Setenv("AGENT_DATA_DIR", t.TempDir())
	w.cfg = config.NewServerConfig("standalone") // for its one request queue
	w.b = membus.NewBus(w.log)
	w.agent = appagent.NewDispatcher(dockercompose.NewRepository(w.cfg, w.log), nil, w.log)
	w.agent.SetHistoryClock(func() time.Time { return w.now().Add(w.ahead()) })
	w.agent.SetHistory(w.history())
	if err := appagent.NewInProcessBridge(w.b, w.cfg, w, w.log).Start(w.ctx); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *historyWorld) ahead() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.skew
}

func (w *historyWorld) set(f func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f()
}

// Dispatch is the hub and the agent behind it.
func (w *historyWorld) Dispatch(ctx context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	w.mu.Lock()
	online, answer := w.online, w.answers[req.Type]
	w.types = append(w.types, req.Type)
	if req.Type == string(command.TypeHistoryList) {
		var in command.HistoryRequest
		_ = json.Unmarshal(req.Payload, &in)
		w.asked = append(w.asked, in)
	}
	silent := w.silent > 0
	if silent {
		w.silent--
	}
	w.mu.Unlock()
	if silent {
		<-w.release
	}
	if !online {
		return &proto.ResponseEnvelope{Base: &proto.BaseResponse{MessageId: req.Base.MessageId,
			ResponseCode: proto.ResponseCode_RESPONSE_CODE_SERVER_ERROR, Detail: bus.ErrAgentNotConnected}}
	}
	var resp *proto.ResponseEnvelope
	if answer == nil {
		resp = w.agent.Dispatch(ctx, req)
	} else {
		raw, _ := json.Marshal(answer(req))
		resp = &proto.ResponseEnvelope{Base: &proto.BaseResponse{MessageId: req.Base.MessageId,
			ResponseCode: proto.ResponseCode_RESPONSE_CODE_SUCCESS}, Payload: raw}
	}
	w.mu.Lock()
	during := w.during
	w.during = nil
	w.mu.Unlock()
	if during != nil {
		during()
	}
	return resp
}

// process starts an API process on the cloud's database.
func (w *historyWorld) process() *historyAPI {
	w.t.Helper()
	ctx, cancel := context.WithCancel(w.ctx)
	d := dispatch.NewManager(w.b, hubs.SingleQueue(w.cfg), discardNotifications{}, w.log)
	if err := startResponseSubscriber(ctx, w.b, d, w.cfg, w.log); err != nil {
		w.t.Fatal(err)
	}
	fan := &statusFanout{userIDs: func(context.Context, string) ([]string, error) { return []string{"u1"}, nil }, publish: func(string, model.Notification) {}, log: w.log}
	a := &historyAPI{w: w, alerts: &countingAlerts{}, store: &countingStore{}, handled: make(chan struct{}, 64)}
	a.h = newHistorySync(ctx, historyDeps{
		times: w.cloud.sync, metrics: w.cloud.metrics, runs: w.cloud.runs, dispatch: d, fan: fan, log: w.log,
		has: func(_ context.Context, _, feature string) (bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.features[feature], nil
		},
	})
	a.h.now, a.h.delay = w.now, func() time.Duration { return 0 }
	a.sink = &eventSink{cache: status.NewCache(statusTTL), store: a.store, fan: fan, log: w.log, metrics: w.cloud.metrics,
		latest: metrics.NewLatestStore(), alerts: a.alerts, sync: a.h, history: a.h, now: w.now}
	if err := bus.SubscribeJSON(ctx, w.b, w.cfg.GetBusEventsQueue(), w.log, func(ev bus.EventMessage) {
		a.sink.handle(ctx, ev)
		a.handled <- struct{}{}
	}); err != nil {
		w.t.Fatal(err)
	}
	a.stop = func() {
		cancel()
		a.h.wg.Wait()
		w.apis = remove(w.apis, a)
	}
	w.t.Cleanup(func() { cancel(); a.h.wg.Wait() })
	w.apis = append(w.apis, a)
	return a
}

func remove(all []*historyAPI, a *historyAPI) (out []*historyAPI) {
	for _, x := range all {
		if x != a {
			out = append(out, x)
		}
	}
	return out
}

// send publishes an event and waits until every process has handled it.
func (w *historyWorld) send(kind bus.EventKind, payload any) {
	w.t.Helper()
	w.turn.Lock()
	defer w.turn.Unlock()
	w.sendLocked(kind, payload)
}

func (w *historyWorld) sendLocked(kind bus.EventKind, payload any) {
	w.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.b.Publish(w.ctx, w.cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: hsSrv, Kind: kind, Payload: raw}); err != nil {
		w.t.Fatal(err)
	}
	for _, a := range w.apis {
		select {
		case <-a.handled:
		case <-time.After(20 * time.Second):
			w.t.Fatal("an event was not handled")
		}
	}
}

// settle waits for the questions under way.
func (w *historyWorld) settle() {
	for _, a := range w.apis {
		a.h.wg.Wait()
	}
}

func (w *historyWorld) sample() metrics.Sample {
	i := w.minutes
	cpu, app := w.values(i), float64(i%5)/9
	s := metrics.Sample{TS: w.now().Add(w.ahead()).Unix(), Server: metrics.ServerSample{CPU: &cpu, MemUsed: float64(i) * 1.1},
		Apps: []metrics.AppSample{{AppID: hsApp, CPU: &app, ContainersUnavailable: i%3 == 0}}}
	if w.newApp {
		s.Apps = append(s.Apps, metrics.AppSample{AppID: hsNew, CPU: &cpu})
	}
	if i%4 == 0 {
		temp := 40 + float64(i)/7
		s.Server.Temp = &temp
	}
	return s
}

// live is a minute of the server: its own database and the twin get the sample,
// the cloud too when it is connected.
func (w *historyWorld) live() { w.minute(true) }

// lost is a minute whose live sample gets lost, but not the heartbeat.
func (w *historyWorld) lost() { w.minute(false) }

func (w *historyWorld) minute(arrives bool) {
	w.t.Helper()
	w.turn.Lock()
	defer w.turn.Unlock()
	w.clk.add(time.Minute)
	w.minutes++
	s := w.sample()
	w.store(s)
	for _, a := range w.apis {
		a.sink.sweep(w.ctx, a.sink.cache, w.now())
	}
	w.mu.Lock()
	online := w.online
	w.mu.Unlock()
	if online {
		if arrives {
			w.sendLocked(bus.EventServerMetrics, s)
		}
		w.sendLocked(bus.EventServerOnline, nil)
	}
	// The maintenance of each runs at its own times.
	if w.minutes%10 == 4 {
		w.twin.maintain(w.now())
		w.maintainCloud()
	}
	if w.minutes%10 == 7 {
		w.own.maintain(w.now())
	}
}

// store is what the server and the twin record of a minute.
func (w *historyWorld) store(s metrics.Sample) {
	w.own.store(s)
	w.twin.store(s)
}

// seed is the server's first minutes, all of which the cloud got: it starts with
// their rows instead of the events.
func (w *historyWorld) seed(minutes int) {
	w.t.Helper()
	for range minutes {
		w.clk.add(time.Minute)
		w.minutes++
		w.store(w.sample())
		if w.minutes%10 == 4 {
			w.twin.maintain(w.now())
		}
		if w.minutes%10 == 7 {
			w.own.maintain(w.now())
		}
	}
	if err := w.twin.writeTo(w.ctx, w.cloud); err != nil {
		w.t.Fatal(err)
	}
}

// away is a long outage: the server samples once in every minutes, and the
// maintenance runs at most 50 minutes apart: what is not in a longer bucket after
// an hour is gone.
func (w *historyWorld) away(minutes, every int) {
	w.t.Helper()
	w.disconnect()
	w.turn.Lock()
	defer w.turn.Unlock()
	maintained := -10 // at the most, by the minutes before
	for i := every; i <= minutes; i += every {
		w.clk.add(time.Duration(every) * time.Minute)
		w.minutes += every
		w.store(w.sample())
		if i+every-maintained > 50 || i+every > minutes {
			maintained = i
			w.own.maintain(w.now())
			w.twin.maintain(w.now())
		}
	}
}

func (w *historyWorld) maintainCloud() {
	w.t.Helper()
	if _, err := w.cloud.metrics.Rollup(w.ctx, w.now()); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.cloud.metrics.Prune(w.ctx, w.now()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *historyWorld) run(minutes int) {
	w.t.Helper()
	for range minutes {
		w.live()
		w.settle()
	}
}

func (w *historyWorld) disconnect() { w.set(func() { w.online = false }) }

// connect is a hub's: the capabilities event comes once the stream is there.
func (w *historyWorld) connect() {
	w.t.Helper()
	w.set(func() { w.online = true })
	w.send(bus.EventCapabilities, capabilitiesEvent{Features: w.features})
	w.settle()
}

// questions are the first pages of metrics that were asked for since the last
// call.
func (w *historyWorld) questions() []command.HistoryRequest {
	return w.firstPages(command.HistoryMetrics)
}

func (w *historyWorld) firstPages(kind string) (out []command.HistoryRequest) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, in := range w.asked {
		if in.Kind == kind && in.Cursor == "" {
			out = append(out, in)
		}
	}
	w.asked = nil
	return out
}

func (w *historyWorld) times() port.HistorySync {
	w.t.Helper()
	got, err := w.cloud.sync.Get(w.ctx, hsSrv)
	if err != nil {
		w.t.Fatal(err)
	}
	return got
}

// rows are a database's samples of a tier, and how many.
func (d *historyDB) rows(t *testing.T, tier metrics.Tier) map[string][]metrics.Bucket {
	t.Helper()
	from := time.Time{}.AddDate(2000, 0, 0)
	out, err := d.metrics.AppsSeries(dbtest.Ctx(t), hsSrv, tier, from)
	if err != nil {
		t.Fatal(err)
	}
	own, err := d.metrics.Series(dbtest.Ctx(t), hsSrv, "", tier, from)
	if err != nil {
		t.Fatal(err)
	}
	if len(own) > 0 {
		out[""] = own
	}
	return out
}

// compare fails for a tier that is not the twin's.
func (w *historyWorld) compare() {
	w.t.Helper()
	w.twin.maintain(w.now())
	w.maintainCloud()
	for _, tier := range metrics.Tiers {
		got, want := w.cloud.rows(w.t, tier), w.twin.tier(tier)
		if reflect.DeepEqual(got, want) {
			continue
		}
		var diff []string
		for app, rows := range want {
			have := map[time.Time]metrics.Bucket{}
			for _, r := range got[app] {
				have[r.Start] = r
			}
			for _, r := range rows {
				if !reflect.DeepEqual(have[r.Start], r) && len(diff) < 4 {
					diff = append(diff, fmt.Sprintf("%q %s: %d samples, want %d", app, r.Start.Format(time.DateTime), have[r.Start].Samples, r.Samples))
				}
			}
		}
		w.t.Errorf("tier %d is not the twin's (%d and %d rows of the server): %s", tier, len(got[""]), len(want[""]), strings.Join(diff, "; "))
	}
}

// countingAlerts counts what the alert rules see.
type countingAlerts struct {
	mu                sync.Mutex
	beats, samples    int
	lastAt            time.Time
	other             int
	appStatus, sweeps int
}

func (c *countingAlerts) add(f func()) { c.mu.Lock(); defer c.mu.Unlock(); f() }
func (c *countingAlerts) ObserveHeartbeat(context.Context, string) {
	c.add(func() { c.beats++ })
}
func (c *countingAlerts) ObserveMetrics(_ context.Context, _ string, at time.Time, _ metrics.Values, _ map[string]metrics.Values) {
	c.add(func() { c.samples++; c.lastAt = at })
}
func (c *countingAlerts) ObserveAppStatus(context.Context, string, map[string]bool) {
	c.add(func() { c.appStatus++ })
}
func (c *countingAlerts) ObserveMonitoring(context.Context, string, bool, bool) {}
func (c *countingAlerts) Sweep(context.Context)                                 { c.add(func() { c.sweeps++ }) }

type countingStore struct {
	fakeStore
	mu   sync.Mutex
	seen int
}

func (s *countingStore) TouchLastSeen(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen++
	return nil
}

// smallPages answers the metrics in pages of 4 KiB and counts them. The bridge
// asks for one at a time.
type smallPages struct {
	appagent.HistorySource
	pages *int
}

func (s smallPages) Metrics(ctx context.Context, since, notBefore, through time.Time, after appagent.HistoryKey, maxBytes int) ([]command.HistoryRow, *appagent.HistoryKey, error) {
	*s.pages++
	return s.HistorySource.Metrics(ctx, since, notBefore, through, after, min(maxBytes, 4<<10))
}

// What the others compare with is what the repository would hold.
func TestKeptIsWhatADatabaseHolds(t *testing.T) {
	now := hsT0
	d, k := newHistoryDB(t, dbtest.Log, func() time.Time { return now }), newKept()
	for i := range 72 {
		now = now.Add(40 * time.Minute)
		v := metrics.Values{"cpu": 0.1 + float64(i%7)/3}
		if i%5 == 0 {
			v["temp"] = 40 + float64(i)/7
		}
		if _, err := d.metrics.InsertSample(t.Context(), hsSrv, now, v, map[string]metrics.Values{hsApp: v}); err != nil {
			t.Fatal(err)
		}
		k.add(now, "", v)
		k.add(now, hsApp, v)
		if _, err := d.metrics.Rollup(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		if _, err := d.metrics.Prune(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		k.maintain(now)
	}
	for _, tier := range metrics.Tiers {
		if got, want := k.tier(tier), d.rows(t, tier); len(want) != 2 || !reflect.DeepEqual(got, want) {
			t.Errorf("tier %d: %v, want %v", tier, got, want)
		}
	}
}

func TestOutagesMatchTwin(t *testing.T) {
	for _, c := range []struct {
		name                  string
		before, outage, after int
		// every: the server samples once in so many minutes meanwhile.
		every int
		// midway lives this many minutes, some buckets' ends among them, while
		// the first answer is on its way.
		midway int
	}{
		{"1 minute", 37, 1, 25, 1, 0},
		{"30 minutes", 95, 30, 25, 1, 0},
		{"30 minutes, the answer comes after the buckets' end", 107, 30, 25, 1, 4},
		{"5 hours", 68, 300, 25, 2, 0},
		// Past the end of a bucket of each length.
		{"5 hours, the answer comes after the buckets' end", 177, 300, 25, 2, 4},
		{"3 days", 85, 3 * 24 * 60, 25, 5, 0},
		// Its first day is left in the 480-minute rows only.
		{"8 days", 85, 8 * 24 * 60, 25, 24, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newHistoryWorld(t)
			pages := 0
			w.agent.SetHistory(smallPages{w.history(), &pages})
			w.process()
			w.seed(c.before - 20)
			w.run(20) // asked twice, so the time has moved
			w.away(c.outage, c.every)
			pages = 0
			// The question is asked before the next sample.
			if c.midway > 0 {
				w.set(func() {
					w.during = func() {
						for range c.midway {
							w.live()
						}
						// One that closed meanwhile is built from what is there.
						if _, err := w.cloud.metrics.Rollup(w.ctx, w.now()); err != nil {
							t.Error(err)
						}
					}
				})
			}
			w.connect()
			if c.outage >= 300 && pages < 3 {
				t.Errorf("the history came in %d pages", pages)
			}
			w.run(c.after)
			w.compare()
			for _, tier := range metrics.Tiers {
				if int(tier) < c.outage && len(w.cloud.rows(t, tier)[""]) == 0 {
					t.Errorf("nothing to compare in tier %d", tier)
				}
			}
			if got := w.times().Metrics; got.Before(w.now().Add(-30 * time.Minute)) {
				t.Errorf("the metrics time is %v, %v ago", got, w.now().Sub(got))
			}
			if n := w.logs.lines("level=WARN"); n != 0 {
				t.Errorf("%d warnings:\n%s", n, w.logs.String())
			}
		})
	}
}

// quiet has the world's server asked twice after its start, so that nothing is
// left to ask.
func (w *historyWorld) quiet() {
	w.t.Helper()
	w.seed(5)
	w.run(25)
	if len(w.questions()) == 0 {
		w.t.Fatal("nothing was asked at the start")
	}
}

func TestOneHoleTriggers(t *testing.T) {
	failing := func(w *historyWorld, a *historyAPI) {
		a.sink.metrics = failingMetrics{}
		w.live()
		a.sink.metrics = w.cloud.metrics
		w.settle()
	}
	for _, c := range []struct {
		name string
		do   func(w *historyWorld, a *historyAPI)
		want int
	}{
		{"nothing missed", func(w *historyWorld, _ *historyAPI) { w.run(8) }, 0},
		{"a sample that is 30 s late", func(w *historyWorld, _ *historyAPI) {
			w.clk.add(30 * time.Second)
			w.run(1)
		}, 0},
		{"a minute is missing", func(w *historyWorld, _ *historyAPI) {
			w.disconnect()
			w.run(1)
			w.set(func() { w.online = true })
			w.run(1)
		}, 1},
		{"a sample is missing among heartbeats", func(w *historyWorld, _ *historyAPI) {
			w.lost()
			w.settle()
			w.run(1)
		}, 1},
		{"a sample can't be stored", failing, 1},
		{"the agent comes online", func(w *historyWorld, _ *historyAPI) { w.connect() }, 1},
		{"a process starts", func(w *historyWorld, a *historyAPI) {
			a.stop()
			w.process()
			w.run(1)
		}, 1},
		{"several at once", func(w *historyWorld, a *historyAPI) {
			w.disconnect()
			w.run(3)
			w.connect()
			w.run(1)
		}, 1},
		// A server that flaps is asked once in historyPause at most.
		{"again and again", func(w *historyWorld, _ *historyAPI) {
			for range 20 {
				w.connect()
			}
		}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newHistoryWorld(t)
			a := w.process()
			w.quiet()
			c.do(w, a)
			if got := w.questions(); len(got) != c.want {
				t.Errorf("%d questions, want %d: %+v", len(got), c.want, got)
			}
			w.run(20) // the second question is among them
			w.compare()
		})
	}

	t.Run("once a day for the last day", func(t *testing.T) {
		w := newHistoryWorld(t)
		w.process()
		w.quiet()
		// Heartbeats alone show no hole, and are all that the daily one needs.
		beat := func(n int) {
			for range n {
				w.clk.add(time.Minute)
				w.send(bus.EventServerOnline, nil)
				w.settle()
			}
		}
		beat(23 * 60)
		if got := w.questions(); len(got) != 0 {
			t.Fatalf("asked %d times in the first 23 hours", len(got))
		}
		beat(60)
		got := w.questions()
		if len(got) != 2 || got[0].Since != got[1].Since {
			t.Fatalf("questions after a day = %+v, want the two of one", got)
		}
		if ago := w.now().Sub(time.UnixMilli(got[0].Since)); ago < 24*time.Hour || ago > 25*time.Hour {
			t.Errorf("asked for the last %v, want a day", ago)
		}
	})
}

type failingMetrics struct{}

func (failingMetrics) InsertSample(context.Context, string, time.Time, metrics.Values, map[string]metrics.Values) ([]string, error) {
	return nil, errDB
}

// The metrics time moves along with the live samples once the cloud has
// everything, every ten minutes at most, and not beyond a hole.
func TestTimeMovesAlong(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	w.quiet()
	start := w.times().Metrics
	moves, last := 0, start
	for range 60 {
		w.run(1)
		if got := w.times().Metrics; got.After(last) {
			moves, last = moves+1, got
		}
	}
	if moves < 5 || moves > 6 || w.now().Sub(last) > 11*time.Minute {
		t.Errorf("moved %d times in an hour, to %v ago", moves, w.now().Sub(last))
	}
	// A hole that can't be filled yet.
	w.questions()
	w.set(func() { w.features = nil })
	a.sink.metrics = failingMetrics{}
	w.run(1)
	a.sink.metrics = w.cloud.metrics
	w.set(func() {
		w.answers[string(command.TypeHistoryList)] = func(*proto.RequestEnvelope) any { return map[string]any{} }
		w.features = map[string]bool{command.FeatureHistory: true}
	})
	w.connect()
	held := w.times().Metrics
	w.run(45)
	if got := w.times().Metrics; !got.Equal(held) {
		t.Errorf("the time moved from %v to %v over a hole", held, got)
	}
}

func TestSecondQuestionAfter15Minutes(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	w.run(40)
	old := w.times().Metrics
	w.disconnect()
	w.run(33)
	w.questions()
	w.connect()
	connected := w.now()
	first := w.questions()
	if len(first) != 1 {
		t.Fatalf("%d questions at once", len(first))
	}
	if want := old.Add(-10 * time.Minute).UnixMilli(); first[0].Since != want || first[0].Through != 0 {
		t.Errorf("asked %+v, want since %d", first[0], want)
	}
	w.run(14)
	if got := w.questions(); len(got) != 0 {
		t.Fatalf("asked again after %v: %+v", w.now().Sub(connected), got)
	}
	if got := w.times().Metrics; !got.Equal(old) {
		t.Errorf("the time moved before the second question, from %v to %v", old, got)
	}

	// A process that ends now leaves the old time to the next one.
	a.stop()
	w.process()
	w.run(1)
	if got := w.questions(); len(got) != 1 || got[0].Since != first[0].Since {
		t.Fatalf("the next process asks %+v, want since %d", got, first[0].Since)
	}
	stored := w.now()
	w.run(14)
	if got := w.times().Metrics; !got.Equal(old) {
		t.Errorf("the time moved before the second question, from %v to %v", old, got)
	}
	w.run(2)
	second := w.questions()
	if len(second) != 1 || second[0].Since != first[0].Since || second[0].Through != 0 || second[0].Cursor != "" {
		t.Fatalf("second question = %+v, want since %d", second, first[0].Since)
	}
	if want := stored.Add(-2 * time.Minute); !w.times().Metrics.Equal(want) {
		t.Errorf("the time = %v, want the first question's end %v", w.times().Metrics, want)
	}
	w.run(20)
	if got := w.questions(); len(got) != 0 {
		t.Errorf("a third question: %+v", got)
	}
	w.compare()
}

// A hole after the first question is asked for at once, and again 15 minutes
// after that, whatever the first one's second question did meanwhile.
func TestHoleBetweenTheTwoQuestions(t *testing.T) {
	w := newHistoryWorld(t)
	w.process()
	w.quiet()
	w.connect()
	first := w.now()
	w.run(7)
	w.disconnect()
	w.run(2)
	w.connect()
	hole := w.now()
	if got := w.questions(); len(got) != 2 || got[0].Since != got[1].Since {
		t.Fatalf("questions = %+v, want two from the same time", got)
	}
	w.run(7)
	if got, want := w.times().Metrics, first.Add(-2*time.Minute); !got.Equal(want) {
		t.Errorf("the time = %v, want the first question's end %v", got, want)
	}
	if got := w.questions(); len(got) != 1 {
		t.Errorf("%d questions when the second one was due", len(got))
	}
	w.run(7)
	if got := w.questions(); len(got) != 0 {
		t.Errorf("asked %d times too early", len(got))
	}
	w.run(2)
	if got := w.questions(); len(got) != 1 || got[0].Since != first.Add(-12*time.Minute).UnixMilli() {
		t.Errorf("the hole's second question = %+v", got)
	}
	if got, want := w.times().Metrics, hole.Add(-2*time.Minute); !got.Equal(want) {
		t.Errorf("the time = %v, want the end of the hole's question %v", got, want)
	}
	w.compare()
}

// The first sample after an outage often comes while the question is under way.
// It shows the same outage, which is not asked for once more.
func TestSampleDuringTheQuestion(t *testing.T) {
	for _, fails := range []bool{false, true} {
		w := newHistoryWorld(t)
		w.process()
		w.quiet()
		w.disconnect()
		w.run(5)
		w.set(func() { w.during = w.live })
		if fails {
			w.set(func() {
				w.answers[string(command.TypeHistoryList)] = func(*proto.RequestEnvelope) any { return map[string]any{} }
				w.during = func() { w.live(); w.set(func() { delete(w.answers, string(command.TypeHistoryList)) }) }
			})
		}
		w.connect()
		w.run(12)
		want := 1
		if fails {
			want = 2 // the retry
		}
		if got := w.questions(); len(got) != want {
			t.Errorf("failed first: %v: %d questions, want %d", fails, len(got), want)
		}
		w.run(6)
		if got := w.questions(); len(got) != 1 {
			t.Errorf("failed first: %v: %d second questions", fails, len(got))
		}
		w.compare()
	}
}

// A hole that shows during the second question is in neither answer for sure:
// it gets two questions of its own.
func TestHoleDuringTheSecondQuestion(t *testing.T) {
	w := newHistoryWorld(t)
	w.process()
	w.quiet()
	w.connect()
	w.run(14)
	w.questions()
	w.set(func() {
		w.during = func() {
			w.lost()
			w.live()
		}
	})
	w.run(4)
	if got := w.questions(); len(got) != 1 {
		t.Fatalf("%d questions, want the second one", len(got))
	}
	w.run(5)
	if got := w.questions(); len(got) != 1 {
		t.Errorf("the hole was asked for %d times, want once", len(got))
	}
	w.run(16)
	if got := w.questions(); len(got) != 1 {
		t.Errorf("the hole was asked for again %d times, want once", len(got))
	}
	w.compare()
}

// A minute that only the cloud got is missing from the server's own longer
// buckets too. Once the rest of them arrived, the cloud's are built again.
func TestRebuildUsesWhatOnlyTheCloudHas(t *testing.T) {
	w := newHistoryWorld(t)
	w.process()
	w.run(45) // until 00:48:20
	lost := w.now().Add(time.Minute).Truncate(time.Minute)
	w.run(1)
	w.own.lose(lost)
	w.disconnect()
	w.run(25)
	w.connect()
	w.run(40)
	w.compare()
}

// Another hole while the second question is due gets two questions of its own,
// and does not put off the first one's.
func TestFlappingServerMakesProgress(t *testing.T) {
	w := newHistoryWorld(t)
	w.process()
	w.quiet()
	old := w.times().Metrics
	for range 9 {
		w.disconnect()
		w.run(2)
		w.connect()
		w.run(5)
	}
	if got := w.times().Metrics; !got.After(old.Add(30 * time.Minute)) {
		t.Errorf("after 63 minutes the time moved by %v", got.Sub(old))
	}
	w.run(20)
	w.compare()
	w.questions()
	w.run(60)
	if got := w.questions(); len(got) != 0 {
		t.Errorf("still asked %d times an hour later", len(got))
	}
}

func TestTwoProcessesAgree(t *testing.T) {
	w := newHistoryWorld(t)
	w.process()
	w.process()
	w.run(50)
	w.away(200, 2)
	w.connect()
	w.run(7)
	// Another one begins in the middle of it.
	w.process()
	w.run(30)
	w.compare()
	if got := w.times().Metrics; w.now().Sub(got) > 15*time.Minute {
		t.Errorf("the metrics time is %v ago", w.now().Sub(got))
	}
}

func TestWrongClockImportsNothing(t *testing.T) {
	for skew, imports := range map[time.Duration]bool{6 * time.Minute: false, -6 * time.Minute: false, 4 * time.Minute: true, -4 * time.Minute: true} {
		t.Run(skew.String(), func(t *testing.T) {
			w := newHistoryWorld(t)
			w.set(func() { w.skew = skew })
			w.run(45)
			code := 0
			end := w.now().Add(skew - 20*time.Minute)
			if _, err := w.local.runs.UpsertRuns(w.ctx, hsSrv, []command.Run{{RunID: "run-0001", AppID: hsApp, Status: command.RunExited,
				ExitCode: &code, StartedAt: end.Add(-time.Second), EndedAt: &end}}); err != nil {
				t.Fatal(err)
			}
			w.process()
			w.connect()
			stored := len(w.cloud.rows(t, metrics.Tier1)[""])
			times := w.times()
			if got := stored > 0; got != imports {
				t.Fatalf("%d minutes imported", stored)
			}
			if got := !times.Runs.Equal(hsFrom); got != imports {
				t.Errorf("the runs time = %v", times.Runs)
			}
			if times.Runs.After(w.now()) {
				t.Errorf("the runs time is ahead: %v", times.Runs)
			}
			if got := w.logs.lines("clock") > 0; got == imports {
				t.Errorf("logged: %s", w.logs.String())
			}
			if imports {
				return
			}
			// Said once, and tried again until the clock is right.
			w.run(30)
			if n := w.logs.lines("clock"); n != 1 {
				t.Errorf("logged %d times", n)
			}
			w.set(func() { w.skew = 0 })
			w.run(12)
			if got := w.times(); got.Runs.Equal(hsFrom) {
				t.Errorf("nothing was imported once the clock was right")
			}
		})
	}
}

func TestUnknownAppIsTriedAgain(t *testing.T) {
	setup := func(t *testing.T) (*historyWorld, *historyAPI) {
		w := newHistoryWorld(t)
		w.run(40)
		dbtest.SeedApp(t, w.local.DB, hsNew, hsSrv, "n")
		for i := range 20 {
			w.own.add(w.now().Add(-time.Duration(i+3)*time.Minute), hsNew, metrics.Values{"cpu": 1})
		}
		a := w.process()
		w.connect()
		if got := w.questions(); len(got) != 1 {
			t.Fatalf("%d questions", len(got))
		}
		if got := w.cloud.rows(t, metrics.Tier1); len(got[""]) == 0 || len(got[hsApp]) == 0 || len(got[hsNew]) != 0 {
			t.Fatalf("stored %d rows of the server, %d and %d of the apps", len(got[""]), len(got[hsApp]), len(got[hsNew]))
		}
		w.run(25)
		if got := w.questions(); len(got) != 0 {
			t.Fatalf("asked %d times without a new list", len(got))
		}
		if got := w.times().Metrics; !got.Equal(hsFrom) {
			t.Fatalf("the time moved to %v", got)
		}
		return w, a
	}
	// Each of the two then gets there.
	done := func(t *testing.T, w *historyWorld) {
		t.Helper()
		if got := w.cloud.rows(t, metrics.Tier10)[hsNew]; len(got) == 0 {
			t.Error("nothing of the new app was stored")
		}
		w.run(17)
		if got := w.times().Metrics; got.Equal(hsFrom) {
			t.Error("the time has not moved")
		}
	}
	t.Run("with the next list", func(t *testing.T) {
		w, a := setup(t)
		dbtest.SeedApp(t, w.cloud.DB, hsNew, hsSrv, "n")
		a.h.listed(hsSrv)
		w.settle()
		if got := w.questions(); len(got) != 1 {
			t.Fatalf("asked %d times after the list", len(got))
		}
		done(t, w)
		// A list changes nothing when nothing waits for it.
		w.questions()
		a.h.listed(hsSrv)
		w.settle()
		if got := w.questions(); len(got) != 0 {
			t.Errorf("asked %d times after another list", len(got))
		}
	})
	t.Run("hourly", func(t *testing.T) {
		w, _ := setup(t)
		w.run(30)
		if got := w.questions(); len(got) != 0 {
			t.Fatalf("asked %d times within an hour", len(got))
		}
		w.run(6)
		if got := w.questions(); len(got) != 1 {
			t.Fatalf("asked %d times after an hour", len(got))
		}
		if got := w.times().Metrics; !got.Equal(hsFrom) {
			t.Fatalf("the time moved to %v without the app", got)
		}
		dbtest.SeedApp(t, w.cloud.DB, hsNew, hsSrv, "n") // another process stored it
		w.run(61)
		done(t, w)
	})
	t.Run("a list that came during the question", func(t *testing.T) {
		w := newHistoryWorld(t)
		w.run(10)
		dbtest.SeedApp(t, w.local.DB, hsNew, hsSrv, "n")
		w.own.add(w.now().Add(-5*time.Minute), hsNew, metrics.Values{"cpu": 1})
		a := w.process()
		w.set(func() { w.during = func() { a.h.listed(hsSrv) } })
		w.connect()
		dbtest.SeedApp(t, w.cloud.DB, hsNew, hsSrv, "n")
		w.run(2)
		if got := w.questions(); len(got) != 2 {
			t.Errorf("asked %d times, want again within two minutes", len(got))
		}
	})
}

// endedRuns are n runs of a second each, one a minute, oldest first.
func endedRuns(from time.Time, n int) []command.Run {
	var out []command.Run
	for i := range n {
		start, code := from.Add(time.Duration(i)*time.Minute), i
		end := start.Add(time.Second)
		out = append(out, command.Run{RunID: fmt.Sprintf("run-%05d", i), AppID: hsApp, Service: "web", Argv: []string{"true"}, Status: command.RunExited,
			ExitCode: &code, StartedAt: start, EndedAt: &end, TimeoutSeconds: 300, StartedBy: "ui:recovery key"})
	}
	return out
}

func (d *historyDB) runCount(t *testing.T) string {
	t.Helper()
	return dbtest.QueryString(t, d.DB, `SELECT CAST(COUNT(*) AS TEXT) FROM command_runs WHERE ended_at IS NOT NULL AND status = 'exited'`)
}

// withRunFiles gives every process the older catch-up by revision, over the 20
// runs the agent keeps in files.
func (w *historyWorld) withRunFiles(a *historyAPI, runs []command.Run) {
	w.set(func() {
		w.answers[string(command.TypeExecHistory)] = func(*proto.RequestEnvelope) any {
			return command.ExecHistoryResponse{Runs: runs[max(0, len(runs)-20):], Live: []command.RunKey{}, Rev: rev(epochE, int64(len(runs)))}
		}
	})
	rs := newRunsSync(w.ctx, w.cloud.runs, a.h.dispatch, a.sink.fan, nil, w.log)
	rs.now = w.now
	a.sink.runs = rs
	w.t.Cleanup(rs.wg.Wait)
}

func TestRunsBeyondTwenty(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	w.quiet()
	w.disconnect()
	runs := endedRuns(w.now().Add(time.Minute), 100)
	w.run(110)
	if _, err := w.local.runs.UpsertRuns(w.ctx, hsSrv, runs); err != nil {
		t.Fatal(err)
	}
	w.withRunFiles(a, runs)
	// The cloud saw this one start, and takes its end.
	started := runs[50]
	started.Status, started.EndedAt, started.ExitCode = command.RunRunning, nil, nil
	if _, err := w.cloud.runs.UpsertRuns(w.ctx, hsSrv, []command.Run{started}); err != nil {
		t.Fatal(err)
	}
	before := w.times().Runs
	w.connect()
	at := rev(epochE, 100)
	w.send(bus.EventAppsStatus, command.GetAppsStatusResponse{RunsRev: &at})
	w.settle()
	a.sink.runs.(*runsSync).wg.Wait()
	if got := w.cloud.runCount(t); got != "100" {
		t.Errorf("%s runs in the cloud, want 100", got)
	}
	if got := w.times().Runs; !got.After(before) {
		t.Errorf("the runs time stayed at %v", got)
	}
	if got := w.firstPages(command.HistoryRuns); len(got) != 1 || got[0].Since != before.Add(-10*time.Minute).UnixMilli() {
		t.Errorf("asked for runs: %+v, want once since %v", got, before)
	}
}

// The catch-up by revision is usually the faster one: it reads only 20 runs, and
// concludes that the one the cloud saw start is lost. Its true end then
// replaces that.
func TestHistoryReplacesLost(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	w.quiet()
	w.disconnect()
	runs := endedRuns(w.now().Add(time.Minute), 100)
	w.run(110)
	if _, err := w.local.runs.UpsertRuns(w.ctx, hsSrv, runs); err != nil {
		t.Fatal(err)
	}
	w.withRunFiles(a, runs)
	started := runs[50]
	started.Status, started.EndedAt, started.ExitCode = command.RunRunning, nil, nil
	if _, err := w.cloud.runs.UpsertRuns(w.ctx, hsSrv, []command.Run{started}); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		return dbtest.QueryString(t, w.cloud.DB, `SELECT status FROM command_runs WHERE run_id = ?`, started.RunID)
	}
	release := make(chan struct{})
	a.h.delay = func() time.Duration { <-release; return 0 }
	w.set(func() { w.online = true })
	w.send(bus.EventCapabilities, capabilitiesEvent{Features: w.features})
	at := rev(epochE, 100)
	w.send(bus.EventAppsStatus, command.GetAppsStatusResponse{RunsRev: &at})
	a.sink.runs.(*runsSync).wg.Wait()
	if got := status(); got != string(command.RunLost) {
		t.Errorf("the run reads %s before the history came, want lost", got)
	}
	close(release)
	w.settle()
	if got := w.cloud.runCount(t); got != "100" {
		t.Errorf("%s ended runs in the cloud, want 100", got)
	}
	if got := status(); got != string(command.RunExited) {
		t.Errorf("the run reads %s, want its end", got)
	}
}

// The server itself concluded that a run was lost whose end the cloud saw.
func TestHistoryLostKeepsASeenEnd(t *testing.T) {
	w := newHistoryWorld(t)
	w.process()
	runs := endedRuns(w.now().Add(-time.Hour), 1)
	if _, err := w.cloud.runs.UpsertRuns(w.ctx, hsSrv, runs); err != nil {
		t.Fatal(err)
	}
	lost, other := runs[0], endedRuns(w.now().Add(-time.Hour), 2)[1]
	end := lost.EndedAt.Add(time.Minute)
	lost.Status, lost.ExitCode, lost.EndedAt = command.RunLost, nil, &end
	w.scripted(func(in command.HistoryRequest) command.HistoryResponse {
		if in.Kind != command.HistoryRuns {
			return command.HistoryResponse{}
		}
		return command.HistoryResponse{Runs: []command.Run{lost, other}}
	})
	w.connect()
	if got := w.cloud.runCount(t); got != "2" { // with the other one, so the answer was stored
		t.Errorf("%s runs with a seen end, want 2", got)
	}
}

func TestOldAgentIsNotAsked(t *testing.T) {
	w := newHistoryWorld(t)
	w.set(func() { w.features = map[string]bool{command.FeatureExec: true} })
	w.process()
	w.run(20)
	w.disconnect()
	w.run(10)
	w.connect()
	w.run(90)
	if len(w.types) != 0 {
		t.Fatalf("an older agent got %v", w.types)
	}
	if got := w.times(); !got.Metrics.Equal(hsFrom) || !got.Runs.Equal(hsFrom) {
		t.Errorf("times = %+v", got)
	}
	// Once it was updated, it is.
	w.set(func() { w.features = map[string]bool{command.FeatureHistory: true} })
	w.connect()
	if got := w.questions(); len(got) != 1 {
		t.Errorf("an updated agent was asked %d times", len(got))
	}
}

// An API from before this asks a new agent for its runs as it always did.
func TestOldAPIStillGetsRuns(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	a.sink.sync, a.sink.history = nil, nil
	runs := endedRuns(w.now().Add(-time.Hour), 15)
	w.withRunFiles(a, runs)
	w.connect()
	at := rev(epochE, 15)
	w.send(bus.EventAppsStatus, command.GetAppsStatusResponse{RunsRev: &at})
	a.sink.runs.(*runsSync).wg.Wait()
	if got := w.cloud.runCount(t); got != "15" {
		t.Errorf("%s runs in the cloud, want 15", got)
	}
	if !reflect.DeepEqual(w.types, []string{string(command.TypeExecHistory)}) {
		t.Errorf("the agent was asked %v", w.types)
	}
}

// An API that stores no metrics asks for the runs alone.
func TestNoMetricsNoQuestion(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	a.h.metrics, a.sink.metrics = nil, nil
	if _, err := w.local.runs.UpsertRuns(w.ctx, hsSrv, endedRuns(w.now().Add(-time.Hour), 3)); err != nil {
		t.Fatal(err)
	}
	w.run(60)
	if got := w.questions(); len(got) != 0 {
		t.Errorf("asked for metrics: %+v", got)
	}
	if got := w.cloud.runCount(t); got != "3" {
		t.Errorf("%s runs, want 3", got)
	}
}

type onlyHub struct{}

func (onlyHub) Pick(context.Context) (model.Hub, error) {
	return model.Hub{ID: "hub-01.example.com", PublicAddr: "hub-01.example.com:443"}, nil
}

type noPins struct{}

func (noPins) Active(context.Context) ([]string, error) { return nil, nil }

// enroll gives the cloud the server through a real enrollment at at, and
// answers its id.
func enroll(t *testing.T, d *db.DB, at time.Time) string {
	t.Helper()
	ctx := dbtest.Ctx(t)
	dir := t.TempDir()
	if _, err := cert.EnsureHubPKI(dir, []string{"localhost"}); err != nil {
		t.Fatal(err)
	}
	signer, err := infracert.NewCASigner(filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := enrollmentrepo.New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	uc := enrollment.New(repo, signer, onlyHub{}, noPins{}, func() time.Time { return at })
	started, err := uc.Start(ctx, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})), "box", "203.0.113.1")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := uc.Claim(ctx, started.Code, hsOrg)
	if err != nil {
		t.Fatal(err)
	}
	return srv.ID
}

func TestNothingOlderThanTheEnrollment(t *testing.T) {
	w := newHistoryWorld(t)
	w.run(47)
	// The server was somebody else's until now, in the middle of a second.
	w.clk.add(400 * time.Millisecond)
	enrolled := w.now()
	bound := enrolled.Truncate(time.Second).Add(time.Second)
	id := enroll(t, w.cloud.DB, enrolled)
	dbtest.Exec(t, w.cloud.DB, `UPDATE apps SET server_id = ? WHERE app_id = ?`, id, hsApp)
	// Its own database followed the new id; here a second name does.
	w.agent.SetHistory(w.history())

	run := func(id string, start, end time.Time) command.Run {
		r := endedRuns(start, 1)[0]
		r.RunID, r.EndedAt = id, &end
		return r
	}
	soon := enrolled.Add(5 * time.Minute)
	if _, err := w.local.runs.UpsertRuns(w.ctx, hsSrv, []command.Run{
		run("run-before", enrolled.Add(-time.Minute), enrolled.Add(-time.Second)),
		run("run-across", bound.Add(-time.Millisecond), soon),
		run("run-after1", bound, soon),
	}); err != nil {
		t.Fatal(err)
	}
	w.run(40)
	a := w.process()
	first := bound.Truncate(time.Minute).Add(time.Minute)
	bucket := metrics.Tier10.BucketStart(first)
	samples := int(bucket.Add(10*time.Minute).Sub(first) / time.Minute)
	ask := func(strict bool) {
		t.Helper()
		if !strict { // a broken agent sends what it was not asked for
			w.set(func() {
				w.answers[string(command.TypeHistoryList)] = func(req *proto.RequestEnvelope) any {
					var in command.HistoryRequest
					_ = json.Unmarshal(req.Payload, &in)
					in.NotBefore, in.Since = 0, 0
					raw, _ := json.Marshal(in)
					resp := w.agent.Dispatch(w.ctx, &proto.RequestEnvelope{Base: req.Base, Type: req.Type, Payload: raw})
					return json.RawMessage(resp.Payload)
				}
			})
		}
		a.h.online(id)
		w.settle()
		minutes, err := w.cloud.metrics.Series(w.ctx, id, "", metrics.Tier1, hsFrom)
		if err != nil || len(minutes) == 0 || !minutes[0].Start.Equal(first) {
			t.Errorf("the first minute is not %v (%d of them, %v)", first, len(minutes), err)
		}
		// The bucket of the enrollment is built from its minutes since then.
		rows, err := w.cloud.metrics.Series(w.ctx, id, "", metrics.Tier10, hsFrom)
		if err != nil || len(rows) == 0 {
			t.Fatalf("no bucket of ten minutes: %v", err)
		}
		if !rows[0].Start.Equal(bucket) || rows[0].Samples != samples {
			t.Errorf("the first bucket = %v with %d samples, want %v with %d", rows[0].Start, rows[0].Samples, bucket, samples)
		}
		if got := dbtest.QueryString(t, w.cloud.DB, `SELECT CAST(MIN(run_id) AS TEXT) || ' ' || CAST(COUNT(*) AS TEXT) FROM command_runs`); got != "run-after1 1" {
			t.Errorf("runs = %s, want the one that started after the enrollment", got)
		}
	}
	ask(true)
	for _, in := range w.asked {
		if in.NotBefore != bound.UnixMilli() || in.Since != enrolled.Truncate(time.Second).UnixMilli() {
			t.Errorf("asked %+v, want nothing before %d", in, bound.UnixMilli())
		}
	}
	if len(w.asked) != 2 {
		t.Errorf("%d questions, want both kinds", len(w.asked))
	}
	w.clk.add(historyPause)
	ask(false)
}

func TestNoAlertAndNoHeartbeatFromHistory(t *testing.T) {
	w := newHistoryWorld(t)
	w.values = func(i int) float64 {
		if i > 30 && i <= 90 {
			return 99 // only while the cloud was not there
		}
		return 5
	}
	a := w.process()
	w.run(30)
	w.disconnect()
	w.run(60)
	beats, samples, seen := a.alerts.beats, a.alerts.samples, a.store.seen
	latest, _ := a.sink.latest.Get(hsSrv)
	if got := a.sink.cache.ServerLiveness(hsSrv, w.now()); got != status.LivenessUnknown {
		t.Fatalf("liveness = %v", got)
	}

	// The answers of a server that is silent otherwise.
	w.set(func() { w.online = true })
	a.h.online(hsSrv)
	w.settle()
	if got := len(w.cloud.rows(t, metrics.Tier1)[""]); got < 50 {
		t.Fatalf("only %d minutes were imported", got)
	}
	if a.alerts.beats != beats || a.alerts.samples != samples || a.alerts.appStatus != 0 {
		t.Errorf("the alert rules saw %d heartbeats, %d samples and %d app reports of the history", a.alerts.beats-beats, a.alerts.samples-samples, a.alerts.appStatus)
	}
	if a.store.seen != seen {
		t.Error("the history counts as seen")
	}
	if got := a.sink.cache.ServerLiveness(hsSrv, w.now()); got != status.LivenessUnknown {
		t.Errorf("liveness = %v after the history", got)
	}
	if got, _ := a.sink.latest.Get(hsSrv); !got.At.Equal(latest.At) {
		t.Errorf("the live values are of %v, want %v", got.At, latest.At)
	}
	// An API that starts now warms its rules up from what came in live.
	warm, err := w.cloud.metrics.Tier1Range(w.ctx, w.now().Add(-time.Hour), w.now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range warm {
		if row.Data["cpu"] == 99 {
			t.Fatalf("the rules would start with the imported minute %v", row.Start)
		}
	}

	// The second question, among live samples.
	w.run(20)
	if got := a.alerts.samples - samples; got != 20 {
		t.Errorf("the alert rules saw %d samples in 20 live minutes", got)
	}
	if !a.alerts.lastAt.Equal(w.now().Truncate(time.Second)) {
		t.Errorf("the last sample seen is of %v", a.alerts.lastAt)
	}
}

// scripted answers history.list by itself.
func (w *historyWorld) scripted(f func(in command.HistoryRequest) command.HistoryResponse) {
	w.set(func() {
		w.answers[string(command.TypeHistoryList)] = func(req *proto.RequestEnvelope) any {
			var in command.HistoryRequest
			_ = json.Unmarshal(req.Payload, &in)
			out := f(in)
			if out.Now == 0 {
				out.Now = w.now().UnixMilli()
			}
			if out.Through == 0 {
				out.Through = w.now().Add(-2 * time.Minute).UnixMilli()
			}
			return out
		}
	})
}

// What an agent answers can't keep the API busy or move its times wrongly.
func TestBrokenAnswers(t *testing.T) {
	row := func(w *historyWorld, n int) command.HistoryRow {
		return command.HistoryRow{Tier: 1, Start: w.now().Truncate(time.Minute).Add(-time.Duration(n+3) * time.Minute).UnixMilli(), Samples: 1, Data: json.RawMessage(`{"cpu":1}`)}
	}
	was := historyMaxRows
	historyMaxRows = 3000
	defer func() { historyMaxRows = was }()
	const rowsPerPage = 1000
	for _, c := range []struct {
		name   string
		answer func(w *historyWorld, page int, in command.HistoryRequest) command.HistoryResponse
		pages  int // asked for at most
		// how long until it is asked again
		pause time.Duration
	}{
		{"a cursor that stays", func(w *historyWorld, _ int, _ command.HistoryRequest) command.HistoryResponse {
			return command.HistoryResponse{Rows: []command.HistoryRow{row(w, 0)}, NextCursor: "same"}
		}, 2, historyRetryFirst},
		{"no end", func(w *historyWorld, page int, _ command.HistoryRequest) command.HistoryResponse {
			return command.HistoryResponse{NextCursor: fmt.Sprint("p", page)}
		}, historyMaxPages, historyDay},
		{"too many rows", func(_ *historyWorld, page int, in command.HistoryRequest) command.HistoryResponse {
			if in.Kind == command.HistoryRuns {
				return command.HistoryResponse{NextCursor: strings.Repeat("x", historyMaxPage)}
			}
			rows := make([]command.HistoryRow, rowsPerPage)
			return command.HistoryResponse{Rows: rows, NextCursor: fmt.Sprint("p", page)}
		}, historyMaxRows/rowsPerPage + 1, historyDay},
		{"too many rows in one page", func(_ *historyWorld, _ int, in command.HistoryRequest) command.HistoryResponse {
			if in.Kind == command.HistoryRuns {
				return command.HistoryResponse{NextCursor: strings.Repeat("x", historyMaxPage)}
			}
			return command.HistoryResponse{Rows: make([]command.HistoryRow, historyMaxPageRows+1)}
		}, 1, historyDay},
		{"an end in the future", func(w *historyWorld, _ int, _ command.HistoryRequest) command.HistoryResponse {
			return command.HistoryResponse{Through: w.now().Add(time.Hour).UnixMilli()}
		}, 1, historyRetryFirst},
		{"an end that moves", func(w *historyWorld, page int, _ command.HistoryRequest) command.HistoryResponse {
			return command.HistoryResponse{Through: w.now().Add(time.Duration(page-10) * time.Minute).UnixMilli(), NextCursor: fmt.Sprint("p", page)}
		}, 2, historyRetryFirst},
		{"no clock", func(w *historyWorld, _ int, _ command.HistoryRequest) command.HistoryResponse {
			return command.HistoryResponse{Now: 1}
		}, 1, historyRetryFirst},
		{"a page that is too large", func(w *historyWorld, _ int, _ command.HistoryRequest) command.HistoryResponse {
			return command.HistoryResponse{NextCursor: strings.Repeat("x", historyMaxPage)}
		}, 1, historyRetryFirst},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newHistoryWorld(t)
			pages := map[string]int{}
			w.scripted(func(in command.HistoryRequest) command.HistoryResponse {
				pages[in.Kind]++
				return c.answer(w, pages[in.Kind], in)
			})
			a := w.process()
			w.connect()
			if pages[command.HistoryMetrics] != c.pages {
				t.Errorf("%d pages of metrics asked for, want %d", pages[command.HistoryMetrics], c.pages)
			}
			if got := w.times(); !got.Metrics.Equal(hsFrom) || !got.Runs.Equal(hsFrom) {
				t.Errorf("times = %+v", got)
			}
			if n := w.logs.lines("level=WARN"); n != 1 {
				t.Errorf("%d warnings:\n%s", n, w.logs.String())
			}
			for _, step := range []struct {
				add  time.Duration
				want bool
			}{{c.pause - time.Second, false}, {time.Second, true}} {
				clear(pages)
				w.clk.add(step.add)
				a.h.online(hsSrv)
				a.h.heartbeat(hsSrv)
				w.settle()
				if got := len(pages) > 0; got != step.want {
					t.Errorf("asked after another %v: %v", step.add, got)
				}
			}
		})
	}
}

// A failure is tried again after 30 s, then less and less often, and is a
// warning only when it is a new one.
func TestHistoryBackoff(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	w.disconnect()
	a.h.online(hsSrv)
	w.settle()
	w.questions()
	var gaps []time.Duration
	last := w.now()
	for range 8 * 60 {
		w.clk.add(5 * time.Second)
		a.h.heartbeat(hsSrv)
		w.settle()
		if len(w.questions()) > 0 {
			gaps, last = append(gaps, w.now().Sub(last)), w.now()
		}
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	if len(gaps) < 6 || !reflect.DeepEqual(gaps, want[:len(gaps)]) {
		t.Errorf("pauses = %v, want %v", gaps, want)
	}
	if n := w.logs.lines("level=WARN"); n > 1 {
		t.Errorf("%d warnings", n)
	}
	w.set(func() { w.online = true })
	w.run(12)
	if got := w.times().Runs; got.Equal(hsFrom) {
		t.Error("not asked again once it answers")
	}
}

// Live records are the older catch-up's: nothing here could end them.
func TestHistoryStoresNoLiveRun(t *testing.T) {
	w := newHistoryWorld(t)
	w.scripted(func(in command.HistoryRequest) command.HistoryResponse {
		if in.Kind != command.HistoryRuns {
			return command.HistoryResponse{}
		}
		runs := endedRuns(w.now().Add(-time.Hour), 2)
		runs[1].Status, runs[1].EndedAt, runs[1].ExitCode = command.RunRunning, nil, nil
		return command.HistoryResponse{Runs: runs}
	})
	w.process()
	w.connect()
	if got := dbtest.QueryString(t, w.cloud.DB, `SELECT CAST(COUNT(*) AS TEXT) FROM command_runs`); got != "1" {
		t.Errorf("%s runs stored, want the ended one", got)
	}
}

func TestHistorySyncForgetsIdleServers(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	w.run(1)
	gone := dbtest.ID(77)
	a.h.exists = func(_ context.Context, id string) (bool, error) { return id != gone, nil }
	a.h.online(gone)
	w.settle()
	tracked := func() int {
		a.h.mu.Lock()
		defer a.h.mu.Unlock()
		return len(a.h.servers)
	}
	if got := tracked(); got != 2 {
		t.Fatalf("%d servers", got)
	}
	if err := a.h.prune(w.ctx); err != nil {
		t.Fatal(err)
	}
	if got := tracked(); got != 1 {
		t.Errorf("%d servers after the deleted one, want 1", got)
	}
	w.clk.add(25 * time.Hour)
	if err := a.h.prune(w.ctx); err != nil {
		t.Fatal(err)
	}
	if got := tracked(); got != 0 {
		t.Errorf("%d servers after a day, want none", got)
	}
}

// The questions of a process that ends don't outlive it.
func TestHistorySyncStopsWithItsContext(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	a.h.delay = func() time.Duration { return time.Hour }
	a.h.online(hsSrv)
	done := make(chan struct{})
	go func() { a.stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a question goes on")
	}
	a.h.online(hsSrv)
	if got := w.questions(); len(got) != 0 {
		t.Errorf("asked %d times", len(got))
	}
}

// The API asks for what it missed; a server's own process, which is the one
// that answers, does not.
func TestOnlyTheCloudAsksForHistory(t *testing.T) {
	was := historyDelayMax
	historyDelayMax = 1
	defer func() { historyDelayMax = was }()
	t.Setenv("METRICS_ENABLED", "true")
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	for topology, want := range map[string]bool{"distributed": true, "standalone": false} {
		t.Run(topology, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d := dbtest.Open(t)
			dbtest.SeedServer(t, d, hsOrg, hsSrv)
			dbtest.Exec(t, d, `UPDATE servers SET hub_id = 'hub-01.example.com' WHERE server_id = ?`, hsSrv)
			cfg := config.NewServerConfig(topology)
			b := membus.NewBus(dbtest.Log)
			msgs, stop, err := b.Subscribe(ctx, cfg.HubRequestQueue("hub-01.example.com"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stop() }()
			WireCore(ctx, b, d, cfg, dbtest.Log, WithHubRegistry(staticHubs{}))
			raw, _ := json.Marshal(capabilitiesEvent{Features: map[string]bool{command.FeatureHistory: true}})
			if err := b.Publish(ctx, cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: hsSrv, Kind: bus.EventCapabilities, Payload: raw}); err != nil {
				t.Fatal(err)
			}
			// The other syncs of the connection are asked in both.
			others, asked := false, false
			for end := time.After(5 * time.Second); !others || asked != want; {
				select {
				case m := <-msgs:
					if strings.Contains(m.Payload, string(command.TypeHistoryList)) {
						asked = true
					} else {
						others = true
					}
				case <-end:
					t.Fatalf("history asked for: %v, want %v (other commands: %v)", asked, want, others)
				}
			}
			for end := time.After(300 * time.Millisecond); !want; {
				select {
				case m := <-msgs:
					if strings.Contains(m.Payload, string(command.TypeHistoryList)) {
						t.Fatal("a server's own process asks for history")
					}
					continue
				case <-end:
				}
				break
			}
		})
	}
}

// appStarts has the server make an app that the cloud's list doesn't have yet.
func (w *historyWorld) appStarts() {
	w.t.Helper()
	dbtest.SeedApp(w.t, w.local.DB, hsNew, hsSrv, "n")
	w.turn.Lock()
	defer w.turn.Unlock()
	w.newApp = true
}

// The metrics time doesn't move over live samples whose app the cloud doesn't
// have yet: they are asked for once it does, also by another process.
func TestTimeStaysAtDroppedSamples(t *testing.T) {
	for _, c := range []struct {
		name               string
		minutes            int
		restart            bool
		questionsMeanwhile int
	}{{"usual", 2, false, 0}, {"late", 25, false, 0}, {"late, then a restart", 25, true, 2}, {"over an hour", 75, false, 1}} {
		t.Run(c.name, func(t *testing.T) {
			w := newHistoryWorld(t)
			a := w.process()
			w.quiet()
			w.appStarts()
			from := w.now()
			w.run(c.minutes)
			if c.restart {
				a.stop()
				a = w.process()
				w.run(3)
			}
			if got := w.times().Metrics; got.After(from) {
				t.Fatalf("the time moved to %v, %v after the app's start", got, got.Sub(from))
			}
			if got := w.questions(); len(got) > c.questionsMeanwhile {
				t.Errorf("asked %d times meanwhile", len(got))
			}
			dbtest.SeedApp(t, w.cloud.DB, hsNew, hsSrv, "n")
			a.h.listed(hsSrv)
			w.run(5)
			if got := w.questions(); len(got) != 1 {
				t.Errorf("asked %d times after the list, want once", len(got))
			}
			w.run(25)
			w.compare()
			if got := w.times().Metrics; w.now().Sub(got) > 15*time.Minute {
				t.Errorf("the time is still at %v", got)
			}
		})
	}
}

// The same for a sample that comes while the question is on its way that would
// let the time follow.
func TestTimeStaysAtSampleDroppedDuringQuestion(t *testing.T) {
	w := newHistoryWorld(t)
	w.run(20)
	a := w.process()
	w.connect()
	var at time.Time
	w.set(func() {
		w.during = func() {
			at = w.now()
			a.h.sample(w.ctx, hsSrv, at, []string{hsNew}, nil)
		}
	})
	w.run(50)
	if at.IsZero() {
		t.Fatal("no second question")
	}
	if got := w.times().Metrics; got.After(at) {
		t.Errorf("the time moved to %v after the sample", got.Sub(at))
	}
	w.questions()
	a.h.listed(hsSrv)
	w.settle()
	if got := w.questions(); len(got) != 1 {
		t.Errorf("asked %d times after the list", len(got))
	}
	w.run(30)
	if got := w.times().Metrics; !got.After(at) {
		t.Error("the time stays")
	}
}

// A second question that meets an unknown app waits like the first.
func TestSecondQuestionWithUnknownApp(t *testing.T) {
	w := newHistoryWorld(t)
	w.run(20)
	w.process()
	w.connect()
	w.appStarts()
	w.questions()
	w.run(65)
	if got := w.questions(); len(got) < 1 || len(got) > 2 {
		t.Errorf("asked %d times in an hour", len(got))
	}
}

// A day another process asked for is not asked for again.
func TestDailyQuestionOfAnotherProcess(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	w.quiet()
	if err := w.cloud.sync.Advance(w.ctx, hsSrv, port.HistoryDay, w.now()); err != nil {
		t.Fatal(err)
	}
	a.h.mu.Lock()
	a.h.servers[hsSrv].dailyAt = w.now()
	a.h.mu.Unlock()
	w.run(30)
	if got := w.questions(); len(got) != 0 {
		t.Errorf("asked %d times", len(got))
	}
	if got := w.times().Metrics; w.now().Sub(got) > 15*time.Minute {
		t.Errorf("the time is still at %v", got)
	}
}

// A sample dropped while that is still to be found out is asked for all the
// same.
func TestSampleDroppedBeforeTheDailyQuestion(t *testing.T) {
	w := newHistoryWorld(t)
	a := w.process()
	w.quiet()
	dbtest.SeedApp(t, w.local.DB, hsNew, hsSrv, "n")
	if err := w.cloud.sync.Advance(w.ctx, hsSrv, port.HistoryDay, w.now()); err != nil {
		t.Fatal(err)
	}
	a.h.mu.Lock()
	a.h.servers[hsSrv].dailyAt = w.now()
	a.h.mu.Unlock()
	delays := 0
	a.h.delay = func() time.Duration {
		if delays++; delays == 1 {
			w.own.add(w.now(), hsNew, metrics.Values{"cpu": 1})
			a.h.sample(w.ctx, hsSrv, w.now(), []string{hsNew}, nil)
		}
		return 0
	}
	a.h.heartbeat(hsSrv)
	w.settle()
	w.run(20)
	if delays == 0 {
		t.Fatal("the daily question did not come up")
	}
	dbtest.SeedApp(t, w.cloud.DB, hsNew, hsSrv, "n")
	a.h.listed(hsSrv)
	w.settle()
	if got := w.cloud.rows(t, metrics.Tier1)[hsNew]; len(got) != 1 {
		t.Errorf("%d minutes of the new app", len(got))
	}
	w.run(30)
	if got := w.times().Metrics; w.now().Sub(got) > 15*time.Minute {
		t.Errorf("the time is still at %v", got)
	}
}

// The daily question comes once a day also when no process lives that long.
func TestDailyQuestionSurvivesRestarts(t *testing.T) {
	w := newHistoryWorld(t)
	w.process()
	w.quiet()
	days, lastDay := 0, time.Time{}
	for range 6 {
		w.apis[0].stop()
		w.clk.add(4*time.Hour + 40*time.Minute)
		w.process()
		w.run(20) // for both questions
		for _, q := range w.questions() {
			if since := time.UnixMilli(q.Since); w.now().Sub(since) > 24*time.Hour && !since.Equal(lastDay) {
				days, lastDay = days+1, since
			}
		}
	}
	if days != 1 {
		t.Errorf("asked for the last day %d times in 30 hours, want once", days)
	}
}

// A page of small elements doesn't grow into hundreds of megabytes.
func TestPageOfEmptyElements(t *testing.T) {
	fill := func(head, element, tail string) json.RawMessage {
		n := (historyMaxPage - len(head) - len(tail) - 1) / (len(element) + 1)
		return json.RawMessage(head + strings.Repeat(element+",", n-1) + element + tail)
	}
	now := hsT0.UnixMilli()
	end := fmt.Sprintf(`],"through":%d,"now":%d}`, now-120000, now)
	for name, page := range map[string]json.RawMessage{
		"runs":              fill(`{"runs":[`, `{}`, end),
		"rows":              fill(`{"rows":[`, `{}`, end),
		"both in one":       fill(`{"rows":[],"runs":[],"rows":[`, `{}`, end),
		"variables":         fill(`{"runs":[{"variables":[`, `{}`, `]}`+end),
		"arguments":         fill(`{"runs":[{"argv":[`, `""`, `]}`+end),
		"a large run":       json.RawMessage(`{"runs":[{"argv":["` + strings.Repeat(`","`, historyMaxRunParts+1) + `"]}` + end),
		"an unknown member": fill(`{"more":[`, `{}`, end),
	} {
		kind := command.HistoryRuns
		if name == "rows" || name == "both in one" {
			kind = command.HistoryMetrics
		}
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := decodeHistory(page, kind)
			runtime.ReadMemStats(&after)
			if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 100 {
				t.Errorf("%d MB allocated", got)
			}
			if want := name != "an unknown member"; errors.Is(err, errHistoryTooLong) != want {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// Nor is such a page made into Go values on its way to whoever asked for it.
func TestAnswersStayBytes(t *testing.T) {
	ctx := dbtest.Ctx(t)
	cfg, b := config.NewServerConfig("standalone"), membus.NewBus(dbtest.Log)
	msgs, stop, err := b.Subscribe(ctx, cfg.GetBusRequestQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stop() }()
	d := dispatch.NewManager(b, hubs.SingleQueue(cfg), discardNotifications{}, dbtest.Log)
	if err := startResponseSubscriber(ctx, b, d, cfg, dbtest.Log); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ payload, want string }{
		{`{"runs":[` + strings.Repeat(`{},`, historyMaxPage/3) + `{}]}`, ""}, {`null`, "-"}, {`{"b":1,"a":12345678901234567890}`, ""},
	} {
		ch, deliver := port.NewResultChan()
		id, err := d.Dispatch(ctx, port.DispatchInput{AgentID: hsSrv, Type: command.TypeHistoryList, Payload: struct{}{}, OnResult: deliver, Wait: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		<-msgs
		answer := model.Notification{Ref: id, Status: model.NotificationStatusSuccess, Payload: json.RawMessage(c.payload)}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := b.Publish(ctx, cfg.GetBusResponseQueue(), answer); err != nil {
			t.Fatal(err)
		}
		res, ok := port.AwaitResult(ctx, ch, 20*time.Second)
		runtime.ReadMemStats(&after)
		want := c.want
		if want == "" {
			want = c.payload
		}
		if !ok || !res.Success || want != "-" && string(res.Payload) != want || want == "-" && len(res.Payload) > 0 {
			t.Fatalf("ok %v, success %v, %d bytes, want %d", ok, res.Success, len(res.Payload), len(want))
		}
		if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 60 {
			t.Errorf("%d MB allocated", got)
		}
	}
}

// What waits for a slot is bounded too. A page that finds no room is asked for
// again a few times, from where the question was.
func TestPagesWaitingForASlot(t *testing.T) {
	was := historyBusyWait
	historyBusyWait = time.Millisecond
	defer func() { historyBusyWait = was }()
	t.Run("for a while", func(t *testing.T) {
		w := newHistoryWorld(t)
		a := w.process()
		var asked []string
		busy := 0
		w.scripted(func(in command.HistoryRequest) command.HistoryResponse {
			if in.Kind == command.HistoryRuns {
				return command.HistoryResponse{}
			}
			asked = append(asked, in.Cursor)
			a.h.held.Store(0)
			if in.Cursor == "p2" && busy < historyBusyTries-1 {
				busy++
				a.h.held.Store(historyMaxHeld)
			}
			next := map[string]string{"": "p2", "p2": "p3"}[in.Cursor]
			return command.HistoryResponse{NextCursor: next}
		})
		w.connect()
		want := append([]string{""}, slices.Repeat([]string{"p2"}, historyBusyTries)...)
		if want = append(want, "p3"); !slices.Equal(asked, want) {
			t.Errorf("asked for %q, want %q", asked, want)
		}
		if n := w.logs.lines("level=WARN"); n != 0 {
			t.Errorf("%d warnings:\n%s", n, w.logs.String())
		}
	})
	t.Run("for long", func(t *testing.T) {
		w := newHistoryWorld(t)
		w.run(20)
		a := w.process()
		a.h.held.Store(historyMaxHeld - 10)
		w.connect()
		if n := len(w.cloud.rows(t, metrics.Tier1)[""]); n != 0 {
			t.Fatalf("%d minutes stored", n)
		}
		if got := a.h.held.Load(); got != historyMaxHeld-10 {
			t.Fatalf("held = %d", got)
		}
		w.mu.Lock()
		asked := len(w.asked)
		w.mu.Unlock()
		if asked != historyBusyTries {
			t.Errorf("asked %d times, want %d", asked, historyBusyTries)
		}
		a.h.held.Store(0)
		w.run(30)
		w.compare()
		if got := a.h.held.Load(); got != 0 {
			t.Errorf("held = %d at the end", got)
		}
	})
}

// What an agent sends is read as json.Unmarshal reads it.
func TestDecodeHistory(t *testing.T) {
	runs := endedRuns(hsT0, 3)
	runs[1].Argv = []string{`a "quoted, one\\"`, strings.Repeat(",", 2*historyMaxRunParts)}
	cpu := json.RawMessage(`{"cpu":1}`)
	full := command.HistoryResponse{Rows: []command.HistoryRow{{Tier: 1, Start: 5, Samples: 1, Data: cpu}, {AppID: hsApp, Tier: 10, Data: cpu}},
		Runs: runs, Through: 7, Now: 8, NextCursor: "c"}
	raw, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{command.HistoryMetrics, command.HistoryRuns} {
		var want command.HistoryResponse
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}
		if kind == command.HistoryRuns {
			want.Rows = nil
		} else {
			want.Runs = nil
		}
		if got, err := decodeHistory(raw, kind); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v, want %+v", kind, got, err, want)
		}
	}
	for _, bad := range []string{``, `null`, `[]`, `{"rows":`, `{"rows":{}}`, `{"rows":[1]}`, `{"rows":[{}`, `{"now":"x"}`, `{"now":1`} {
		if _, err := decodeHistory([]byte(bad), command.HistoryMetrics); !errors.Is(err, errHistoryUnread) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if got, err := decodeHistory([]byte(`{"rows":null,"now":3}`), command.HistoryMetrics); err != nil || got.Now != 3 {
		t.Errorf("no rows: %+v, %v", got, err)
	}
}

// Servers that don't answer keep no other waiting.
func TestSilentServersHoldNobodyUp(t *testing.T) {
	w := newHistoryWorld(t)
	w.run(10)
	var ids []string
	w.silent, w.release = 2*historySlots, make(chan struct{})
	for i := range 2 * historySlots {
		id := dbtest.ID(50 + i)
		dbtest.Exec(t, w.cloud.DB, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'silent', '2026-12-20 00:00:00')`, id, hsOrg)
		ids = append(ids, id)
	}
	a := w.process()
	defer close(w.release)
	for _, id := range ids {
		a.h.online(id)
	}
	for end := time.Now().Add(10 * time.Second); w.silentAsked() < len(ids) && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	a.h.online(hsSrv)
	for end := time.Now().Add(10 * time.Second); w.times().Runs.Equal(hsFrom); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a server waits for others that don't answer")
		}
	}
}

func (w *historyWorld) silentAsked() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.asked)
}

// While the server's clock is wrong, only the clock is asked for.
func TestWrongClockCostsLittle(t *testing.T) {
	for _, skew := range []time.Duration{time.Hour, -time.Hour} {
		t.Run(skew.String(), func(t *testing.T) { wrongClockCostsLittle(t, skew) })
	}
}

func wrongClockCostsLittle(t *testing.T, skew time.Duration) {
	w := newHistoryWorld(t)
	w.run(45)
	w.process()
	w.set(func() { w.skew = skew })
	w.connect()
	w.questions()
	for range 120 {
		w.lost() // a heartbeat is enough for the next question
		w.settle()
	}
	w.mu.Lock()
	asked := w.asked
	w.asked = nil
	w.mu.Unlock()
	if len(asked) < 10 || len(asked) > 20 {
		t.Errorf("asked %d times in two hours", len(asked))
	}
	for _, in := range asked {
		if in.Kind != command.HistoryRuns || w.now().Sub(time.UnixMilli(in.Since)) > 121*time.Minute || in.Since < hsT0.Add(45*time.Minute).UnixMilli() {
			t.Fatalf("asked for %+v", in)
		}
	}
	w.set(func() { w.skew = 0 })
	w.run(11)
	if got := w.questions(); len(got) != 1 {
		t.Errorf("asked %d times once the clock was right", len(got))
	}
	w.run(20)
	w.maintainCloud()
	if got := w.times().Metrics; got.Equal(hsFrom) {
		t.Error("the time has not moved")
	}
}

// What is asked again for the samples of an unknown app is not the runs, which
// are complete.
func TestUnknownAppAsksNoRunsAgain(t *testing.T) {
	w := newHistoryWorld(t)
	w.appStarts()
	w.run(20)
	w.process()
	w.connect()
	w.mu.Lock()
	w.asked = nil
	w.mu.Unlock()
	w.run(65)
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.asked) != 1 || w.asked[0].Kind != command.HistoryMetrics {
		t.Errorf("asked %+v, want the metrics once", w.asked)
	}
}

// A server that left the cloud is asked nothing, whatever its agent still sends:
// its history goes on without the cloud.
func TestServerThatLeftIsNotAsked(t *testing.T) {
	w := newHistoryWorld(t)
	servers, err := serverrepo.New(w.cloud.Tx, w.cloud.Driver, w.log)
	if err != nil {
		t.Fatal(err)
	}
	a := w.process()
	a.h.exists = serverExists(servers)
	w.connect()
	w.run(20)
	if len(w.questions()) == 0 {
		t.Fatal("it was never asked")
	}
	if first, err := servers.DisconnectServer(w.ctx, hsSrv); err != nil || !first {
		t.Fatal(first, err)
	}
	asked := len(w.types)
	w.disconnect()
	w.run(10)
	w.connect()
	w.run(90)
	if got := w.types[asked:]; len(got) != 0 {
		t.Errorf("a server that left was sent %v", got)
	}
}
