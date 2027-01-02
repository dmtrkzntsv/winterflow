package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/service/alerting"
	"winterflow/internal/infra/alertrules"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/localdb"
	alertrepo "winterflow/internal/infra/db/repository/alert"
	"winterflow/internal/infra/transport/bus"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

// alertConsole is a connected server's local UI as its agent feeds it.
type alertConsole struct {
	*Deps
	in        ConsoleInput
	bus       bus.Bus
	evaluator *alerting.Evaluator
	stop      func()
}

// alertInput is the input of a local UI that has the organization's rules.
func alertInput(t *testing.T, serverID string) (ConsoleInput, string) {
	t.Helper()
	in, path := testConsole(t, serverID)
	in.AlertRules = alertrules.New(filepath.Join(in.Cfg.GetAgentDataDir(), "alerts"))
	return in, path
}

func startAlertConsole(t *testing.T, in ConsoleInput) *alertConsole {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := &alertConsole{in: in, bus: membus.NewBus(in.Log)}
	load := loadEvaluator
	loadEvaluator = func(e *alerting.Evaluator, ctx context.Context) error {
		c.evaluator = e
		return load(e, ctx)
	}
	defer func() { loadEvaluator = load }()
	deps, err := BootstrapConsole(ctx, c.bus, in)
	if err != nil {
		t.Fatal(err)
	}
	c.Deps = deps
	c.stop = sync.OnceFunc(func() {
		cancel()
		select {
		case <-deps.Console.Closed:
		case <-time.After(10 * time.Second):
			t.Error("the database stays open")
		}
	})
	t.Cleanup(c.stop)
	return c
}

// event is one of the agent's.
func (c *alertConsole) event(t *testing.T, kind bus.EventKind, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.bus.Publish(context.Background(), c.Cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: c.in.ServerID, Kind: kind, Payload: raw}); err != nil {
		t.Fatal(err)
	}
}

func (c *alertConsole) evaluate(t *testing.T) *alerting.Evaluator {
	t.Helper()
	if c.evaluator == nil {
		t.Fatal("nothing evaluates the rules here")
	}
	return c.evaluator
}

// cpu is one sample of the server, at minute n.
func (c *alertConsole) cpu(t *testing.T, n int, percent float64) {
	t.Helper()
	at := time.Now().Add(-30 * time.Minute).Truncate(time.Minute).Add(time.Duration(n) * time.Minute)
	c.evaluate(t).ObserveMetrics(t.Context(), c.in.ServerID, at, metrics.Values{"cpu": percent}, nil)
}

func (c *alertConsole) org(t *testing.T) string {
	t.Helper()
	org, err := c.AlertRepository.ServerOrgID(t.Context(), c.in.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	return org
}

func (c *alertConsole) events(t *testing.T) []alert.Event {
	t.Helper()
	list, err := c.AlertRepository.ListEvents(t.Context(), alert.EventQuery{OrgID: c.org(t), Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func (c *alertConsole) active(t *testing.T) []alert.Active {
	t.Helper()
	list, err := c.AlertRepository.ListActive(t.Context(), c.org(t))
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func (c *alertConsole) ruleIDs(t *testing.T) []string {
	t.Helper()
	list, err := c.AlertRepository.ListRules(t.Context(), c.org(t))
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, r := range list {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	return ids
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("still waiting: %s", what)
		}
	}
}

func ruleCopy(n int, kind alert.TargetKind, metric alert.Metric, threshold float64) command.AlertRuleCopy {
	return command.AlertRuleCopy{ID: dbtest.ID(n), TargetKind: kind, Metric: metric, Threshold: threshold,
		DurationMinutes: 1, Enabled: true, CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func sendRules(t *testing.T, in ConsoleInput, rev int64, rules ...command.AlertRuleCopy) {
	t.Helper()
	if _, err := in.AlertRules.Apply(command.AlertsSyncRequest{Revision: rev, ServerID: in.ServerID, Rules: rules}); err != nil {
		t.Fatal(err)
	}
}

// The rules the cloud sent are evaluated here, with nothing of the cloud
// around: the alert is in the local Inbox. So are the server's own problems.
func TestConsoleRaisesAlertWithoutTheCloud(t *testing.T) {
	in, _ := alertInput(t, dbtest.ID(1))
	in.CloudState = func() model.CloudState { return model.CloudState{State: model.CloudConnecting} }
	sendRules(t, in, 1, ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90),
		ruleCopy(52, alert.TargetServer, "from-a-newer-cloud", 1))
	c := startAlertConsole(t, in)
	if got := c.ruleIDs(t); !slices.Equal(got, []string{dbtest.ID(51)}) {
		t.Fatalf("rules %v, want the one this release knows", got)
	}
	cpu := 97.0
	c.event(t, bus.EventServerMetrics, metrics.Sample{Server: metrics.ServerSample{CPU: &cpu}})
	waitUntil(t, "an alert", func() bool { return len(c.active(t)) == 1 })
	if a := c.active(t)[0]; a.RuleID != dbtest.ID(51) || a.ServerID != in.ServerID || a.Metric != alert.MetricCPU {
		t.Errorf("alert %+v", a)
	}
	if evs := c.events(t); len(evs) != 1 || evs[0].Kind != alert.EventFired {
		t.Errorf("Inbox %+v, want the alert", evs)
	}

	answer := command.SettingsResponse{Rev: "r1", Problems: []command.Problem{
		{ID: "ingress.running", Section: "ingress", Severity: command.SeverityError, Message: "Port 80 is taken."}}}
	c.event(t, bus.EventCapabilities, capabilitiesEvent{Features: map[string]bool{command.FeatureSettingsServer: true}})
	waitUntil(t, "the feature", func() bool {
		ok, _ := c.ServerRepository.ServerHasFeature(t.Context(), in.ServerID, command.FeatureSettingsServer)
		return ok
	})
	if err := c.ServerSettingsRepository.Put(t.Context(), in.ServerID, answer); err != nil {
		t.Fatal(err)
	}
	c.event(t, bus.EventAgentSettings, command.AgentSettingsEvent{Rev: "r1", Metrics: true, DiskScan: true})
	waitUntil(t, "the problem", func() bool { return len(c.active(t)) == 2 && len(c.events(t)) == 2 })
}

// An empty list may be what the cloud sent: only the file tells. One that
// can't be read was sent, and one for another id was not for this server.
func TestConsoleKnowsWhetherRulesWereSent(t *testing.T) {
	in, _ := alertInput(t, dbtest.ID(1))
	c := startAlertConsole(t, in)
	if c.Console.AlertRulesSent() {
		t.Error("sent, without a file")
	}
	if _, err := in.AlertRules.Apply(command.AlertsSyncRequest{Revision: 1, ServerID: dbtest.ID(2)}); err != nil {
		t.Fatal(err)
	}
	if c.Console.AlertRulesSent() {
		t.Error("sent, with the rules of another server id")
	}
	sendRules(t, in, 1)
	if !c.Console.AlertRulesSent() {
		t.Error("an empty list that was sent reads as not sent")
	}
	if err := os.WriteFile(filepath.Join(in.Cfg.GetAgentDataDir(), "alerts", "snapshot.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.Console.AlertRulesSent() {
		t.Error("a file that can't be read reads as not sent")
	}
}

// A notifier could send: here there is none, and nobody to make one.
func TestConsoleSendsNoNotification(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "a-key")
	build := newAlertNotifier
	t.Cleanup(func() { newAlertNotifier = build })
	newAlertNotifier = func(alerting.ChannelStore, alerting.Sender, alerting.Opener, *logger.Logger) *alerting.Notifier {
		t.Fatal("a notifier was built")
		return nil
	}
	in, _ := alertInput(t, dbtest.ID(1))
	sendRules(t, in, 1, ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90))
	c := startAlertConsole(t, in)
	if c.AlertNotifier != nil || c.ChannelBox != nil {
		t.Error("the local UI can send")
	}
	c.cpu(t, 1, 97)
	evs := c.events(t)
	if len(evs) != 1 || len(evs[0].Deliveries) != 0 {
		t.Errorf("Inbox %+v, want one alert that went nowhere", evs)
	}
}

// Another threshold is the same rule: its alert goes on, without an entry. One
// that the cloud removed takes its alert with it, and leaves the history.
func TestRuleEditKeepsFiringState(t *testing.T) {
	in, _ := alertInput(t, dbtest.ID(1))
	rule := ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90)
	sendRules(t, in, 1, rule)
	c := startAlertConsole(t, in)
	c.cpu(t, 1, 97)
	before := c.active(t)
	if len(before) != 1 {
		t.Fatalf("active %+v, want one", before)
	}
	threshold := func() float64 {
		rules, err := c.AlertRepository.ListRules(t.Context(), c.org(t))
		if err != nil || len(rules) != 1 {
			t.Fatalf("rules %+v, %v", rules, err)
		}
		return rules[0].Threshold
	}
	rule.Threshold = 80
	sendRules(t, in, 2, rule)
	waitUntil(t, "the new threshold", func() bool { return threshold() == 80 })
	c.cpu(t, 2, 97)
	if after := c.active(t); len(after) != 1 || !after[0].Since.Equal(before[0].Since) {
		t.Errorf("active %+v, was %+v", after, before)
	}
	if evs := c.events(t); len(evs) != 1 {
		t.Errorf("%d entries, want the one of before", len(evs))
	}

	// The same across a start, when the file changed meanwhile.
	c.stop()
	rule.Threshold = 70
	sendRules(t, in, 3, rule)
	c = startAlertConsole(t, in)
	if got := threshold(); got != 70 {
		t.Errorf("threshold %v after a start, want 70", got)
	}
	c.cpu(t, 3, 97)
	if after := c.active(t); len(after) != 1 || !after[0].Since.Equal(before[0].Since) || len(c.events(t)) != 1 {
		t.Errorf("after a start: active %+v, %d entries", after, len(c.events(t)))
	}

	sendRules(t, in, 4)
	waitUntil(t, "no rules", func() bool { return len(c.ruleIDs(t)) == 0 })
	c.cpu(t, 4, 97)
	if got := c.active(t); len(got) != 0 {
		t.Errorf("an alert of a removed rule: %+v", got)
	}
	if len(c.events(t)) != 1 {
		t.Error("the history went with the rule")
	}
	// Back again, it is a new alert: nothing in memory holds the old one.
	sendRules(t, in, 5, rule)
	waitUntil(t, "the rule", func() bool { return len(c.ruleIDs(t)) == 1 })
	c.cpu(t, 5, 97)
	if got := c.active(t); len(got) != 1 {
		t.Errorf("active %+v, want one", got)
	}
}

// Connected again, perhaps to another organization: the rules of before go, and
// so do those without a file. The history stays.
func TestAnotherServersRulesAreRemoved(t *testing.T) {
	file := func(in ConsoleInput) string {
		return filepath.Join(in.Cfg.GetAgentDataDir(), "alerts", "snapshot.json")
	}
	for name, change := range map[string]func(t *testing.T, in *ConsoleInput){
		"another id": func(_ *testing.T, in *ConsoleInput) { in.ServerID = dbtest.ID(2) },
		"no file": func(t *testing.T, in *ConsoleInput) {
			if err := os.Remove(file(*in)); err != nil {
				t.Fatal(err)
			}
		},
		"another id, and a file that can't be read": func(t *testing.T, in *ConsoleInput) {
			in.ServerID = dbtest.ID(2)
			if err := os.WriteFile(file(*in), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			in, _ := alertInput(t, dbtest.ID(1))
			sendRules(t, in, 1, ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90))
			c := startAlertConsole(t, in)
			c.cpu(t, 1, 97)
			c.stop()
			change(t, &in)
			c = startAlertConsole(t, in)
			if got := c.ruleIDs(t); len(got) != 0 {
				t.Errorf("rules %v, want none", got)
			}
			if got := c.active(t); len(got) != 0 {
				t.Errorf("active %+v, want none", got)
			}
			if got := c.events(t); len(got) != 1 {
				t.Errorf("%d entries, want the one of before", len(got))
			}
			// The cloud sends them again, without a start.
			sendRules(t, in, 1, ruleCopy(53, alert.TargetServer, alert.MetricDisk, 90))
			waitUntil(t, "the new rules", func() bool { return slices.Equal(c.ruleIDs(t), []string{dbtest.ID(53)}) })
		})
	}
}

// A file that can't be read says nothing: the rules and their alerts stay, and
// the file is read again until it does, without the cloud and with one warning.
func TestUnreadableRulesKeepWhatIsThere(t *testing.T) {
	first := alertTakeRetry
	t.Cleanup(func() { alertTakeRetry = first })
	alertTakeRetry = time.Millisecond
	in, _ := alertInput(t, dbtest.ID(1))
	sendRules(t, in, 1, ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90))
	c := startAlertConsole(t, in)
	c.cpu(t, 1, 97)
	c.stop()
	sendRules(t, in, 2, ruleCopy(52, alert.TargetServer, alert.MetricDisk, 90))
	file := filepath.Join(in.Cfg.GetAgentDataDir(), "alerts", "snapshot.json")
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var logs bytes.Buffer
	in.Log = &logger.Logger{Logger: slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return logs.Write(p)
	}), nil))}
	c = startAlertConsole(t, in)
	time.Sleep(50 * time.Millisecond) // some more tries
	if got := c.ruleIDs(t); !slices.Equal(got, []string{dbtest.ID(51)}) {
		t.Errorf("rules %v, want the ones of before", got)
	}
	if a, evs := c.active(t), c.events(t); len(a) != 1 || len(evs) != 1 {
		t.Errorf("%d active, %d entries, want the alert of before", len(a), len(evs))
	}
	if err := os.WriteFile(file, good, 0o600); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the rules of the file", func() bool { return slices.Equal(c.ruleIDs(t), []string{dbtest.ID(52)}) })
	c.stop()
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(logs.String(), "alerts: take the rules"); n != 1 {
		t.Errorf("%d warnings, want one:\n%s", n, logs.String())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A copy is older than the file, which is what counts.
func TestRestoredDatabaseTakesTheRulesAgain(t *testing.T) {
	in, path := alertInput(t, dbtest.ID(1))
	sendRules(t, in, 1, ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90))
	c := startAlertConsole(t, in)
	if err := localdb.Copy(t.Context(), c.Database.Conn, path); err != nil {
		t.Fatal(err)
	}
	c.stop()
	sendRules(t, in, 2, ruleCopy(52, alert.TargetServer, alert.MetricDisk, 90))
	if err := os.WriteFile(path, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	c = startAlertConsole(t, in)
	if brokenDB(t, path) == "" {
		t.Fatal("the database was not restored")
	}
	if got := c.ruleIDs(t); !slices.Equal(got, []string{dbtest.ID(52)}) {
		t.Errorf("rules %v, want the file's", got)
	}
}

// jobs takes what would be sent.
type jobs []alerting.Job

func (j *jobs) Enqueue(job alerting.Job) bool {
	*j = append(*j, job)
	return true
}

// A restored copy is from before some alerts. One that was firing in it and still
// is was announced then, and is not announced again.
func TestRestoredDatabaseSendsNoOldAlert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	conn, err := db.Open(dbtest.Log, "sqlite://"+path)
	if err != nil {
		t.Fatal(err)
	}
	server, org := dbtest.ID(1), dbtest.ID(2)
	dbtest.SeedServer(t, conn, org, server)
	start := time.Now().Add(-30 * time.Minute).Truncate(time.Minute)
	evaluator := func(conn *db.DB, sent *jobs) (*alerting.Evaluator, *alertrepo.Repo) {
		repo, err := alertrepo.New(conn.Tx, conn.Driver, dbtest.Log, util.GenerateID)
		if err != nil {
			t.Fatal(err)
		}
		e := newEvaluator(t.Context(), alerting.Config{Store: repo, Queue: sent, Log: dbtest.Log})
		return e, repo
	}
	var before, after jobs
	e, repo := evaluator(conn, &before)
	if _, err := repo.CreateRule(t.Context(), alert.Rule{OrgID: org, TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90, DurationMinutes: 1, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	e.ObserveMetrics(t.Context(), server, start, metrics.Values{"cpu": 97}, nil)
	if len(before) != 1 {
		t.Fatalf("%d sent, want the alert", len(before))
	}
	if err := localdb.Copy(t.Context(), conn, path); err != nil {
		t.Fatal(err)
	}
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if _, err := localdb.Restore(t.Context(), path, nil, nil); err != nil {
		t.Fatal(err)
	}
	if conn, err = db.Open(dbtest.Log, "sqlite://"+path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Shutdown() })
	e, repo = evaluator(conn, &after)
	e.ObserveMetrics(t.Context(), server, start.Add(10*time.Minute), metrics.Values{"cpu": 97}, nil)
	active, err := repo.ListActive(t.Context(), org)
	if err != nil || len(active) != 1 || len(after) != 0 {
		t.Errorf("%d active, %v, sent again: %+v", len(active), err, after)
	}
}

// Minutes that came in later say nothing of now: the rules start with those the
// agent reported itself.
func TestConsoleRulesStartWithoutImportedMinutes(t *testing.T) {
	for name, imported := range map[string]bool{"imported": true, "live": false} {
		t.Run(name, func(t *testing.T) {
			in, _ := alertInput(t, dbtest.ID(1))
			rule := ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90)
			rule.DurationMinutes = 5
			sendRules(t, in, 1, rule)
			c := startAlertConsole(t, in)
			now := time.Now().UTC().Truncate(time.Minute)
			for i := 1; i <= 4; i++ {
				at := now.Add(-time.Duration(i) * time.Minute)
				var err error
				if imported {
					_, err = c.MetricRepository.ImportSamples(t.Context(), in.ServerID, []metrics.ImportRow{{Tier: metrics.Tier1, Start: at, Samples: 1, Data: json.RawMessage(`{"cpu":97}`)}})
				} else {
					_, err = c.MetricRepository.InsertSample(t.Context(), in.ServerID, at, metrics.Values{"cpu": 97}, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			c.stop()
			c = startAlertConsole(t, in)
			c.evaluate(t).ObserveMetrics(t.Context(), in.ServerID, now, metrics.Values{"cpu": 97}, nil)
			if got := len(c.active(t)); (got == 0) != imported {
				t.Errorf("%d active", got)
			}
		})
	}
}

// An organization without rules wants none: not here, and not once the server is
// a standalone, which gives every other one the defaults.
func TestNoDefaultRulesEver(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, in ConsoleInput){
		"no file yet":  func(*testing.T, ConsoleInput) {},
		"an empty set": func(t *testing.T, in ConsoleInput) { sendRules(t, in, 1) },
		"a file that can't be read": func(t *testing.T, in ConsoleInput) {
			sendRules(t, in, 1)
			if err := os.WriteFile(filepath.Join(in.Cfg.GetAgentDataDir(), "alerts", "snapshot.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			in, path := alertInput(t, dbtest.ID(1))
			prepare(t, in)
			c := startAlertConsole(t, in)
			org := c.org(t)
			if n, err := c.AlertRepository.SeedDefaults(t.Context()); n != 0 || err != nil {
				t.Errorf("seeded %d, %v", n, err)
			}
			if got := c.ruleIDs(t); len(got) != 0 {
				t.Errorf("rules %v, want none", got)
			}
			c.stop()
			conn, err := db.Open(dbtest.Log, "sqlite://"+path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Shutdown() }()
			standalone, err := alertrepo.New(conn.Tx, conn.Driver, dbtest.Log, util.GenerateID)
			if err != nil {
				t.Fatal(err)
			}
			alertMaintenanceTick(t.Context(), standalone, time.Now(), dbtest.Log)
			if rules, err := standalone.ListRules(t.Context(), org); err != nil || len(rules) != 0 {
				t.Errorf("as a standalone: %d rules, %v; want none", len(rules), err)
			}
		})
	}
}

// This server can't say that it is down. Its apps can.
func TestConsoleHasNoDownAlert(t *testing.T) {
	var ahead atomic.Int64
	now := alertNow
	t.Cleanup(func() { alertNow = now })
	alertNow = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	in, _ := alertInput(t, dbtest.ID(1))
	sendRules(t, in, 1, ruleCopy(51, alert.TargetServer, alert.MetricDown, 0), ruleCopy(52, alert.TargetApp, alert.MetricDown, 0))
	c := startAlertConsole(t, in)
	if got := c.ruleIDs(t); len(got) != 2 {
		t.Fatalf("rules %v, want both: they are shown", got)
	}
	app := dbtest.ID(21)
	dbtest.SeedApp(t, c.Database.Conn, app, in.ServerID, "Blog")
	c.evaluate(t).ObserveAppStatus(t.Context(), in.ServerID, map[string]bool{app: true})
	ahead.Store(int64(time.Hour))
	c.evaluate(t).Sweep(t.Context())
	if got := c.events(t); len(got) != 0 {
		t.Errorf("Inbox %+v after an hour of silence, want nothing", got)
	}
	c.evaluate(t).ObserveAppStatus(t.Context(), in.ServerID, map[string]bool{app: true})
	if got := c.active(t); len(got) != 1 || got[0].AppID != app {
		t.Errorf("active %+v, want the app's", got)
	}
}

// Rules that can't be stored are tried again, and the local UI runs meanwhile.
func TestRulesAreTakenAgainAfterAFailure(t *testing.T) {
	first := alertTakeRetry
	t.Cleanup(func() { alertTakeRetry = first })
	alertTakeRetry = time.Millisecond
	take := replaceAlertRules
	t.Cleanup(func() { replaceAlertRules = take })
	var calls atomic.Int32
	replaceAlertRules = func(r *alertrepo.Repo, ctx context.Context, serverID string, rules []command.AlertRuleCopy, overrides []command.AlertOverrideCopy) error {
		if calls.Add(1) < 3 {
			return errors.New("the disk is full")
		}
		return take(r, ctx, serverID, rules, overrides)
	}
	in, _ := alertInput(t, dbtest.ID(1))
	sendRules(t, in, 1, ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90))
	c := startAlertConsole(t, in)
	waitUntil(t, "the rules", func() bool { return len(c.ruleIDs(t)) == 1 })
}
