package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/service/alerting"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	alertrepo "winterflow/internal/infra/db/repository/alert"
	serverrepo "winterflow/internal/infra/db/repository/server"
	"winterflow/internal/infra/transport/bus"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
	"winterflow/pkg/secretbox"
	"winterflow/pkg/util"
)

// fakeObserver records what the sink tells the alert evaluator.
type fakeObserver struct {
	mu    sync.Mutex
	calls []string
	apps  map[string]bool
	vals  map[string]metrics.Values
}

func (o *fakeObserver) add(c string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, c)
}

func (o *fakeObserver) ObserveHeartbeat(_ context.Context, id string) { o.add("heartbeat:" + id) }
func (o *fakeObserver) ObserveMetrics(_ context.Context, id string, _ time.Time, _ metrics.Values, apps map[string]metrics.Values) {
	o.mu.Lock()
	o.vals = apps
	o.mu.Unlock()
	o.add("metrics:" + id)
}
func (o *fakeObserver) ObserveAppStatus(_ context.Context, id string, problematic map[string]bool) {
	o.mu.Lock()
	o.apps = problematic
	o.mu.Unlock()
	o.add("status:" + id)
}
func (o *fakeObserver) Sweep(context.Context) { o.add("sweep") }
func (o *fakeObserver) ObserveMonitoring(_ context.Context, id string, metricsOn, diskScanOn bool) {
	o.add(fmt.Sprintf("monitoring:%s:%v:%v", id, metricsOn, diskScanOn))
}

func TestSinkDrivesTheAlertEvaluator(t *testing.T) {
	rec := &recorder{}
	sink, cache := newTestSink(rec, []string{"alice"})
	obs := &fakeObserver{}
	sink.alerts = obs
	sink.metrics = &fakeMetricsStore{}
	ctx := context.Background()

	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerOnline})
	caps, _ := json.Marshal(capabilitiesEvent{})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventCapabilities, Payload: caps})
	status, _ := json.Marshal(command.GetAppsStatusResponse{Apps: []command.AppStatus{
		{AppID: "a1", StatusCode: command.ContainerStatusProblematic},
		{AppID: "a2", StatusCode: command.ContainerStatusStopped},
	}})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventAppsStatus, Payload: status})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventAppsStatus, Payload: status}) // unchanged: still observed
	cpu := 5.0
	sample, _ := json.Marshal(metrics.Sample{TS: time.Now().Unix(), Server: metrics.ServerSample{CPU: &cpu},
		Apps: []metrics.AppSample{{AppID: "a1", CPU: &cpu}}})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerMetrics, Payload: sample})
	sink.sweep(ctx, cache, time.Now())

	// A registration without the settings server says monitoring runs.
	want := []string{"heartbeat:srv-1", "monitoring:srv-1:true:true", "heartbeat:srv-1", "status:srv-1", "status:srv-1",
		"metrics:srv-1", "sweep"}
	if !reflect.DeepEqual(obs.calls, want) {
		t.Fatalf("calls = %v", obs.calls)
	}
	if !reflect.DeepEqual(obs.apps, map[string]bool{"a1": true, "a2": false}) || obs.vals["a1"]["cpu"] != 5 {
		t.Fatalf("apps=%v vals=%v", obs.apps, obs.vals)
	}
}

func TestSinkWithMetricsOffStillHearsTheServer(t *testing.T) {
	sink, _ := newTestSink(&recorder{}, nil)
	obs := &fakeObserver{}
	sink.alerts = obs
	sink.handle(context.Background(), bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerMetrics, Payload: []byte(`{}`)})
	if !reflect.DeepEqual(obs.calls, []string{"heartbeat:srv-1"}) {
		t.Fatalf("calls = %v", obs.calls)
	}
}

// fakeAlertMaintainer counts maintenance calls.
type fakeAlertMaintainer struct {
	seeds, prunes int
	err           error
}

func (m *fakeAlertMaintainer) SeedDefaults(context.Context) (int, error) { m.seeds++; return 1, m.err }
func (m *fakeAlertMaintainer) PruneEvents(context.Context, time.Time) (int64, error) {
	m.prunes++
	return 3, m.err
}

func TestAlertMaintenanceTickSeedsAndPrunes(t *testing.T) {
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	m := &fakeAlertMaintainer{}
	alertMaintenanceTick(context.Background(), m, time.Now(), log)
	m.err = errors.New("db down") // logged, never fatal
	alertMaintenanceTick(context.Background(), m, time.Now(), log)
	if m.seeds != 2 || m.prunes != 2 {
		t.Fatalf("seeds=%d prunes=%d", m.seeds, m.prunes)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runAlertMaintenance(ctx, m, time.Hour, log); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenance loop ignored cancel")
	}
}

// End to end through WireCore: the default rules are seeded at startup and
// the alert deps are wired; without ENCRYPTION_KEY there is no channel box.
func TestWireCoreWiresAlerts(t *testing.T) {
	t.Setenv("DATABASE_URL", dbtest.SQLiteURL(t))
	noEncryptionKey(t)
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	cfg := config.NewServerConfig("standalone")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := db.Open(log, cfg.GetDbURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Shutdown() })
	deps, _ := WireCore(ctx, membus.NewBus(log), conn, cfg, log)
	if deps.AlertRepository == nil || deps.AlertNotifier == nil || deps.ChannelBox != nil {
		t.Fatalf("alert deps: repo=%v notifier=%v box=%v", deps.AlertRepository, deps.AlertNotifier, deps.ChannelBox)
	}
}

// syncBuffer is a log sink safe for the goroutines WireCore starts.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func wireCoreForTest(t *testing.T, log *logger.Logger) *Deps {
	t.Helper()
	t.Setenv("DATABASE_URL", dbtest.SQLiteURL(t))
	cfg := config.NewServerConfig("standalone")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, err := db.Open(log, cfg.GetDbURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Shutdown() })
	deps, _ := WireCore(ctx, membus.NewBus(log), conn, cfg, log)
	return deps
}

// The alert warm start reads before the metrics maintenance starts, so
// the first rollup cannot hold SQLite's connection during Load.
func TestWireCoreWarmsAlertsBeforeMetricsMaintenance(t *testing.T) {
	t.Setenv("METRICS_ENABLED", "true")
	var mu sync.Mutex
	var order []string
	record := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, s)
	}
	prevLoad, prevStart := loadEvaluator, startMetricsMaintenance
	t.Cleanup(func() { loadEvaluator, startMetricsMaintenance = prevLoad, prevStart })
	loadEvaluator = func(e *alerting.Evaluator, ctx context.Context) error {
		record("load")
		return prevLoad(e, ctx)
	}
	startMetricsMaintenance = func(context.Context, metricsMaintainer, *metrics.LatestStore, *logger.Logger) {
		record("metrics")
	}
	wireCoreForTest(t, logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}))
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(order, []string{"load", "metrics"}) {
		t.Fatalf("order = %v", order)
	}
}

// The channel-box warning carries the actual error.
func TestWireCoreLogsChannelBoxError(t *testing.T) {
	noEncryptionKey(t)
	var out syncBuffer
	log := &logger.Logger{Logger: slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	wireCoreForTest(t, log)
	if got := out.String(); !strings.Contains(got, secretbox.ErrNoSecret.Error()) {
		t.Fatalf("warning lacks the error: %s", got)
	}
}

// noEncryptionKey clears ENCRYPTION_KEY and its legacy name for the test.
func noEncryptionKey(t *testing.T) {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", "")
	t.Setenv(config.LegacyEncryptionKeyEnv, "")
}

// warnLog is a logger whose warnings land in the returned buffer.
func warnLog() (*logger.Logger, *syncBuffer) {
	var out syncBuffer
	return &logger.Logger{Logger: slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelWarn}))}, &out
}

// ENCRYPTION_KEY builds the channel box without a deprecation warning.
func TestWireCoreUsesEncryptionKey(t *testing.T) {
	noEncryptionKey(t)
	t.Setenv("ENCRYPTION_KEY", "new-key")
	legacyKeyWarning = sync.Once{}
	t.Cleanup(func() { legacyKeyWarning = sync.Once{} })
	log, out := warnLog()
	deps := wireCoreForTest(t, log)
	if deps.ChannelBox == nil {
		t.Fatal("no channel box with ENCRYPTION_KEY set")
	}
	if strings.Contains(out.String(), "deprecated") {
		t.Fatalf("unexpected deprecation warning: %s", out.String())
	}
}

// A legacy JWT_SECRET alone still builds the box, with a deprecation
// warning logged once per process however often the alerts are wired.
func TestWireCoreLegacyKeyWarnsOnce(t *testing.T) {
	noEncryptionKey(t)
	t.Setenv(config.LegacyEncryptionKeyEnv, "old-key")
	legacyKeyWarning = sync.Once{}
	t.Cleanup(func() { legacyKeyWarning = sync.Once{} })
	log, out := warnLog()
	for range 2 {
		if deps := wireCoreForTest(t, log); deps.ChannelBox == nil {
			t.Fatal("no channel box with the legacy key set")
		}
	}
	const want = "JWT_SECRET is deprecated; rename it to ENCRYPTION_KEY"
	if n := strings.Count(out.String(), want); n != 1 {
		t.Fatalf("deprecation warning logged %d times, want 1: %s", n, out.String())
	}
}

// ENCRYPTION_KEY beside a different JWT_SECRET: the legacy value is ignored
// with one warning that names neither value; an equal one warns nothing.
func TestWireCoreWarnsOnceWhenLegacyKeyIgnored(t *testing.T) {
	noEncryptionKey(t)
	t.Setenv("ENCRYPTION_KEY", "new-key-value")
	t.Setenv(config.LegacyEncryptionKeyEnv, "old-key-value")
	legacyKeyWarning = sync.Once{}
	t.Cleanup(func() { legacyKeyWarning = sync.Once{} })
	log, out := warnLog()
	for range 2 {
		wireCoreForTest(t, log)
	}
	const want = "JWT_SECRET is ignored: ENCRYPTION_KEY is set to a different value"
	if n := strings.Count(out.String(), want); n != 1 {
		t.Fatalf("ignored warning logged %d times, want 1: %s", n, out.String())
	}
	if strings.Contains(out.String(), "new-key-value") || strings.Contains(out.String(), "old-key-value") {
		t.Fatalf("a key value was logged: %s", out.String())
	}

	t.Setenv(config.LegacyEncryptionKeyEnv, "new-key-value")
	legacyKeyWarning = sync.Once{}
	log, out = warnLog()
	wireCoreForTest(t, log)
	if strings.Contains(out.String(), "JWT_SECRET") {
		t.Fatalf("equal keys warned: %s", out.String())
	}
}

// A channel URL sealed under the legacy JWT_SECRET opens after the value is
// renamed to ENCRYPTION_KEY: the key derivation did not change.
func TestChannelSealedUnderLegacyKeyOpensAfterRename(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef"
	noEncryptionKey(t)
	t.Setenv(config.LegacyEncryptionKeyEnv, secret)
	log, _ := warnLog()
	sealed, err := wireCoreForTest(t, log).ChannelBox.Seal("ntfy://ntfy.sh/topic")
	if err != nil {
		t.Fatal(err)
	}
	noEncryptionKey(t)
	t.Setenv("ENCRYPTION_KEY", secret)
	got, err := wireCoreForTest(t, log).ChannelBox.Open(sealed)
	if err != nil || got != "ntfy://ntfy.sh/topic" {
		t.Fatalf("Open after rename = %q, %v", got, err)
	}
}

// The evaluator judges silence by the database's list of servers, so one that
// left the cloud is silent for good without an alert, and one that is only
// silent still gets its own.
func TestDisconnectedServerRaisesNoDownAlert(t *testing.T) {
	d := dbtest.Open(t)
	ctx := dbtest.Ctx(t)
	org1, org2, left, silent := dbtest.ID(1), dbtest.ID(2), dbtest.ID(11), dbtest.ID(12)
	dbtest.SeedServer(t, d, org1, left)
	dbtest.SeedServer(t, d, org2, silent)
	for i, org := range []string{org1, org2} {
		dbtest.Exec(t, d, `INSERT INTO alert_rules (rule_id, organization_id, target_kind, metric, duration_minutes, created_at)
			VALUES (?, ?, 'server', 'down', 5, '2026-01-01 00:00:00')`, dbtest.ID(60+i), org)
	}
	repo, err := alertrepo.New(d.Tx, d.Driver, dbtest.Log, util.GenerateID)
	if err != nil {
		t.Fatal(err)
	}
	servers, err := serverrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ev := alerting.NewEvaluator(alerting.Config{Store: repo, DownGrace: statusTTL, Log: dbtest.Log, Now: func() time.Time { return now }})
	ev.ObserveHeartbeat(ctx, left)
	ev.ObserveHeartbeat(ctx, silent)
	if _, err := servers.DisconnectServer(ctx, left); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		now = now.Add(time.Minute)
		ev.Sweep(ctx)
	}
	for server, want := range map[string]string{left: "0", silent: "1"} {
		if got := dbtest.QueryString(t, d, `SELECT CAST(count(*) AS TEXT) FROM alert_events WHERE server_id = ?`, server); got != want {
			t.Errorf("%s has %s alerts, want %s", server, got, want)
		}
	}
}

// A server that leaves the cloud between two sweeps says nothing any more:
// the evaluator still has it in its directory and counts its silence, and
// that is no "server is down".
func TestDisconnectBetweenSweepsIsNotDown(t *testing.T) {
	d := dbtest.Open(t)
	ctx := dbtest.Ctx(t)
	org, srv := dbtest.ID(1), dbtest.ID(11)
	dbtest.SeedServer(t, d, org, srv)
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	store, err := alertrepo.New(d.Tx, d.Driver, log, util.GenerateID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateRule(ctx, alert.Rule{OrgID: org, TargetKind: alert.TargetServer, Metric: alert.MetricDown,
		DurationMinutes: 5, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	servers, err := serverrepo.New(d.Tx, d.Driver, log)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now, told := start, 0
	ev := alerting.NewEvaluator(alerting.Config{Store: store, DownGrace: 90 * time.Second, Log: log,
		Now: func() time.Time { return now }, Publish: func(context.Context, string, alert.Notice) { told++ }})
	if err := ev.Load(ctx); err != nil {
		t.Fatal(err)
	}
	ev.ObserveHeartbeat(ctx, srv)
	now = start.Add(4*time.Minute + 40*time.Second)
	ev.Sweep(ctx)
	if _, err := servers.DisconnectServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	now = start.Add(5*time.Minute + 10*time.Second)
	ev.Sweep(ctx)
	rows := func(table string) string {
		return dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM `+table)
	}
	if e, s := rows("alert_events"), rows("alert_states"); e != "0" || s != "0" || told != 0 {
		t.Fatalf("%s events, %s states, %d notices", e, s, told)
	}
}
