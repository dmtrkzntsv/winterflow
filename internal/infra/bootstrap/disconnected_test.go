package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentruntime "winterflow/internal/app/agent/runtime"
	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/service/alerting"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/transport/bus"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// testLeft is a server whose disconnect "leave-1" is finished, with the database
// at path, which is closed.
func testLeft(t *testing.T) (cfg *config.ServerConfig, path string) {
	t.Helper()
	id := dbtest.ID(1)
	conn, path, _ := openConnected(t, id)
	convert(t, conn, conversion(id, nil))
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	cfg = config.NewServerConfig("disconnected")
	dir := cfg.GetAgentDataDir()
	if err := serverstate.Commit(dir, serverstate.Disconnected{ID: "leave-1", ServerID: id, Email: leaverMail, PasswordHash: leaverHash()}, dir); err != nil {
		t.Fatal(err)
	}
	return cfg, path
}

// A server that left the cloud opens only the database it got then. Whatever
// else is there is an error, without a word on how to start over, and never a
// database in which the first one to come could register.
func TestDisconnectedOpensOnlyItsDatabase(t *testing.T) {
	cfg, path := testLeft(t)
	refused := func(when, want string) {
		t.Helper()
		conn, _, err := openStandaloneDB(t.Context(), dbtest.Log, cfg)
		if err == nil {
			_ = conn.Shutdown()
			t.Errorf("%s: opened", when)
			return
		}
		if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "start over") {
			t.Errorf("%s: %v, want %q", when, err, want)
		}
	}
	refused("before it is finished", "is not finished")
	if err := serverstate.Finish(cfg.GetAgentDataDir()); err != nil {
		t.Fatal(err)
	}

	conn, _ := openStandalone(t, cfg)
	owned(t, conn, dbtest.ID(1))
	if markOf(t, cfg) != serverstate.Owned {
		t.Error("it isn't marked as one with an owner")
	}
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// The mark may be lost as well: the disconnect alone says it has an owner.
	if err := os.Remove(filepath.Join(cfg.GetHubCertDir(), serverstate.MarkFile)); err != nil {
		t.Fatal(err)
	}
	away := path + ".away"
	if err := os.Rename(path, away); err != nil {
		t.Fatal(err)
	}
	refused("without a database", path)
	if _, err := os.Stat(path); err == nil {
		t.Error("a new database was made")
	}

	other, err := localdb.Open(t.Context(), path, localdb.Options{Log: dbtest.Log})
	if err != nil {
		t.Fatal(err)
	}
	in := conversion(dbtest.ID(1), nil)
	in.ID = "leave-0"
	convert(t, other, in)
	if err := other.Shutdown(); err != nil {
		t.Fatal(err)
	}
	refused("with an earlier disconnect's", "is not the one this server got")
}

// sentTitles is a sender that only notes what it would send, and to where.
type sentTitles chan string

func (s sentTitles) Send(_ context.Context, url, title, _ string) error {
	s <- url + " " + title
	return nil
}

// The alerts of a server that left the cloud are a standalone's: the cloud's
// rules go on with what fires, they notify once there is a channel, "server
// down" is raised, no default rules join them, and nobody is sent the rules.
func TestDisconnectedServerRunsItsAlerts(t *testing.T) {
	in, path := alertInput(t, dbtest.ID(1))
	sendRules(t, in, 1, ruleCopy(51, alert.TargetServer, alert.MetricCPU, 90), ruleCopy(52, alert.TargetServer, alert.MetricDown, 0))
	c := startAlertConsole(t, in)
	c.event(t, bus.EventCapabilities, capabilitiesEvent{Features: map[string]bool{command.FeatureAlertsSync: true, command.FeatureHistory: true}})
	c.cpu(t, 1, 97)
	before := c.active(t)
	if len(before) != 1 {
		t.Fatalf("active %+v, want one", before)
	}
	c.stop()

	conn, err := localdb.Open(t.Context(), path, localdb.Options{Log: dbtest.Log})
	if err != nil {
		t.Fatal(err)
	}
	rules, _, err := in.AlertRules.Read()
	if err != nil {
		t.Fatal(err)
	}
	leave := conversion(in.ServerID, nil)
	leave.AlertRules = &rules
	convert(t, conn, leave)
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	dir := in.Cfg.GetAgentDataDir()
	if err := serverstate.Commit(dir, serverstate.Disconnected{ID: leave.ID, ServerID: in.ServerID, Email: leaverMail, PasswordHash: leaverHash()}, dir); err != nil {
		t.Fatal(err)
	}
	if err := serverstate.Finish(dir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ENCRYPTION_KEY", "a-key")
	sent := make(sentTitles, 8)
	build, load, clock := newAlertNotifier, loadEvaluator, alertNow
	t.Cleanup(func() { newAlertNotifier, loadEvaluator, alertNow = build, load, clock })
	newAlertNotifier = func(store alerting.ChannelStore, _ alerting.Sender, box alerting.Opener, log *logger.Logger) *alerting.Notifier {
		return build(store, sent, box, log)
	}
	left := &alertConsole{in: in, bus: membus.NewBus(dbtest.Log)}
	loadEvaluator = func(e *alerting.Evaluator, ctx context.Context) error {
		left.evaluator = e
		return load(e, ctx)
	}
	var ahead atomic.Int64
	alertNow = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	ctx, cancel := context.WithCancel(context.Background())
	cfg := config.NewServerConfig("disconnected")
	commands, _, err := left.bus.Subscribe(ctx, cfg.GetBusRequestQueue())
	if err != nil {
		t.Fatal(err)
	}
	left.Deps, err = BootstrapLocal(ctx, &agentruntime.Runtime{Board: agentsettings.NewBoard(dbtest.Log)}, left.bus, cfg, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = left.Database.Conn.Shutdown()
	})

	alertMaintenanceTick(ctx, left.AlertRepository.(syncedAlerts).AlertRepository.(alertMaintainer), time.Now(), dbtest.Log)
	if got := left.ruleIDs(t); !slices.Equal(got, []string{dbtest.ID(51), dbtest.ID(52)}) {
		t.Errorf("rules %v, want the cloud's two", got)
	}
	left.cpu(t, 2, 97)
	if after := left.active(t); len(after) != 1 || !after[0].Since.Equal(before[0].Since) || len(left.events(t)) != 1 {
		t.Errorf("active %+v, was %+v, %d entries", after, before, len(left.events(t)))
	}

	sealed, err := left.ChannelBox.Seal("generic://pager")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := left.AlertRepository.CreateChannel(ctx, alert.Channel{OrgID: left.org(t), Name: "Pager", Service: "generic",
		URLEncrypted: sealed, IsDefault: true, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	notified := func(what string) {
		t.Helper()
		select {
		case got := <-sent:
			if !strings.HasPrefix(got, "generic://pager ") {
				t.Errorf("%s went to %q", what, got)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s: nothing was sent", what)
		}
	}
	for n := 3; n < 9; n++ {
		left.cpu(t, n, 5)
	}
	if got := left.active(t); len(got) != 0 {
		t.Errorf("active %+v after the load went", got)
	}
	notified("the end of the alert")

	left.evaluate(t).ObserveHeartbeat(ctx, in.ServerID)
	ahead.Store(int64(time.Hour))
	left.evaluate(t).Sweep(ctx)
	if got := left.active(t); len(got) != 1 || got[0].RuleID != dbtest.ID(52) {
		t.Errorf("active %+v after an hour of silence, want the server", got)
	}
	notified("the server being down")

	// The agent it is now doesn't know the command.
	left.event(t, bus.EventCapabilities, capabilitiesEvent{Features: map[string]bool{command.FeatureExec: true}})
	waitUntil(t, "the features", func() bool {
		ok, _ := left.ServerRepository.ServerHasFeature(ctx, in.ServerID, command.FeatureAlertsSync)
		return !ok
	})
	if err := left.AlertRepository.DeleteRule(ctx, left.org(t), dbtest.ID(51)); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case m := <-commands:
			if strings.Contains(m.Payload, string(command.TypeAlertsSync)) || strings.Contains(m.Payload, string(command.TypeHistoryList)) {
				t.Errorf("sent to itself: %s", m.Payload)
			}
			continue
		case <-time.After(200 * time.Millisecond):
		}
		break
	}
}

// The caller catches a panic and tries again, which needs the database closed.
func TestBootstrapLocalClosesTheDatabaseAfterAPanic(t *testing.T) {
	cfg, _ := testLeft(t)
	if err := serverstate.Finish(cfg.GetAgentDataDir()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	boot := func(rt *agentruntime.Runtime) (deps *Deps, err error, panicked bool) {
		defer func() { panicked = recover() != nil }()
		deps, err = BootstrapLocal(ctx, rt, membus.NewBus(dbtest.Log), cfg, dbtest.Log)
		return deps, err, false
	}
	if _, _, panicked := boot(&agentruntime.Runtime{}); !panicked { // has no board
		t.Fatal("it did not panic")
	}
	deps, err, _ := boot(&agentruntime.Runtime{Board: agentsettings.NewBoard(dbtest.Log)})
	if err != nil {
		t.Fatalf("the next try: %v", err)
	}
	cancel()
	deps.Database.Close()
}
