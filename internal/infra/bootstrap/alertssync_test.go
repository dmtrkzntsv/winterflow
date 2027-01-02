package bootstrap

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/status"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	alertrepo "winterflow/internal/infra/db/repository/alert"
	serverrepo "winterflow/internal/infra/db/repository/server"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/util"
)

var (
	alertsOrg, alertsOrg2             = dbtest.ID(1), dbtest.ID(2)
	alertsSrv, alertsOld, alertsOther = dbtest.ID(11), dbtest.ID(12), dbtest.ID(13) // alertsOld's agent has no alerts_sync
	alertsForeign                     = dbtest.ID(14)                               // of alertsOrg2
)

type alertsEnv struct {
	s    *alertsSync
	repo *alertrepo.Repo
	// rules is the repository the routes write through.
	rules   port.AlertRepository
	servers *serverrepo.Repo
	disp    *varsDispatcher
	db      *db.DB
	ahead   time.Duration // of the clock
}

func newAlertsEnv(t *testing.T) *alertsEnv {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, alertsOrg, alertsSrv)
	dbtest.SeedServer(t, d, alertsOrg2, alertsForeign)
	for _, id := range []string{alertsOld, alertsOther} {
		dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', '2027-01-01 12:00:00')`, id, alertsOrg)
	}
	repo, err := alertrepo.New(d.Tx, d.Driver, dbtest.Log, util.GenerateID)
	if err != nil {
		t.Fatal(err)
	}
	servers, err := serverrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	e := &alertsEnv{repo: repo, servers: servers, disp: &varsDispatcher{}, db: d}
	for _, id := range []string{alertsSrv, alertsOther, alertsForeign} {
		e.features(t, id, map[string]bool{command.FeatureAlertsSync: true})
	}
	e.features(t, alertsOld, map[string]bool{command.FeatureExec: true})
	e.s = newAlertsSync(context.Background(), e.disp, repo, servers.ServerHasFeature, dbtest.Log)
	e.s.retryDelay = time.Hour
	start := time.Now()
	e.s.now = func() time.Time { return start.Add(e.ahead) }
	e.rules = syncedAlerts{AlertRepository: repo, sync: e.s}
	return e
}

func (e *alertsEnv) features(t *testing.T, serverID string, f map[string]bool) {
	t.Helper()
	if _, err := e.servers.SaveCapabilities(dbtest.Ctx(t), serverID, nil, f); err != nil {
		t.Fatal(err)
	}
}

func (e *alertsEnv) rule(t *testing.T, r alert.Rule) alert.Rule {
	t.Helper()
	r.OrgID, r.Enabled, r.DurationMinutes = alertsOrg, true, 5
	r, err := e.rules.CreateRule(dbtest.Ctx(t), r)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// sent are the snapshots sent since the last call, by server.
func (e *alertsEnv) sent(t *testing.T) map[string]command.AlertsSyncRequest {
	t.Helper()
	e.disp.mu.Lock()
	defer e.disp.mu.Unlock()
	out := map[string]command.AlertsSyncRequest{}
	for _, in := range e.disp.sent {
		req, ok := in.Payload.(command.AlertsSyncRequest)
		if !ok || in.Type != command.TypeAlertsSync || in.UserID != "" || req.ServerID != in.AgentID {
			t.Fatalf("sent %+v", in)
		}
		if _, twice := out[in.AgentID]; twice {
			t.Fatalf("%s was sent two snapshots", in.AgentID)
		}
		if err := req.Validate(); err != nil {
			t.Fatalf("the agent refuses it: %v", err)
		}
		out[in.AgentID] = req
	}
	e.disp.sent = nil
	return out
}

// forget drops what was sent so far.
func (e *alertsEnv) forget() {
	e.disp.mu.Lock()
	defer e.disp.mu.Unlock()
	e.disp.sent = nil
}

func (e *alertsEnv) wantSent(t *testing.T, what string, servers ...string) map[string]command.AlertsSyncRequest {
	t.Helper()
	got := e.sent(t)
	slices.Sort(servers)
	if ids := slices.Sorted(maps.Keys(got)); !slices.Equal(ids, servers) {
		t.Fatalf("%s: sent to %v, want %v", what, ids, servers)
	}
	return got
}

func (e *alertsEnv) revision(t *testing.T) int64 {
	t.Helper()
	_, rev, err := e.repo.AlertsRevision(dbtest.Ctx(t), alertsSrv)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

// The encoded payload of an organization with channels has neither their names
// nor addresses, nor their ids, nor anything that says that there are any. What
// a rule and an override hold is listed here: a new field is a decision.
func TestAlertsSyncHoldsNoChannel(t *testing.T) {
	e := newAlertsEnv(t)
	ctx := dbtest.Ctx(t)
	ch, err := e.repo.CreateChannel(ctx, alert.Channel{OrgID: alertsOrg, Name: "Night pager", Service: "telegram",
		Fields: map[string]string{"chat": "chat-4711"}, URLEncrypted: "sealed-address", IsDefault: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	r := e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90, ChannelIDs: []string{ch.ID}})
	onlyRouted := e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricMemory, Threshold: 90})
	threshold := 70.0
	for _, o := range []alert.Override{
		{RuleID: r.ID, ServerID: alertsSrv, Threshold: &threshold, ChannelIDs: []string{ch.ID}},
		{RuleID: onlyRouted.ID, ServerID: alertsSrv, ChannelIDs: []string{ch.ID}}, // changes nothing but the channels
	} {
		if err := e.repo.SaveOverride(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	e.forget()
	e.s.online(alertsSrv)
	snap := e.wantSent(t, "online", alertsSrv)[alertsSrv]
	if len(snap.Rules) != 2 || len(snap.Overrides) != 1 || *snap.Overrides[0].Threshold != threshold {
		t.Fatalf("snapshot = %+v", snap)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"channel", "Night pager", "telegram", "chat-4711", "sealed-address", ch.ID, alertsOrg} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the payload names %q: %s", secret, raw)
		}
	}
	var fields struct{ Rules, Overrides []map[string]any }
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		of   map[string]any
		want []string
	}{
		{fields.Rules[0], []string{"created_at", "duration_minutes", "enabled", "id", "metric", "target_kind", "threshold"}},
		{fields.Overrides[0], []string{"app_id", "disabled", "duration_minutes", "rule_id", "threshold"}},
	} {
		if got := slices.Sorted(maps.Keys(c.of)); !slices.Equal(got, c.want) {
			t.Errorf("fields %v, want %v", got, c.want)
		}
	}
}

// A server learns the organization's rules and its own overrides, not which
// other servers and apps there are.
func TestOnlyThisServersOverrides(t *testing.T) {
	e := newAlertsEnv(t)
	app, otherApp := dbtest.ID(21), dbtest.ID(22)
	srvRule := e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90})
	appRule := e.rule(t, alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricMemory, Threshold: 1 << 30})
	minutes := 9
	for _, o := range []alert.Override{
		{RuleID: srvRule.ID, ServerID: alertsSrv, Disabled: true},
		{RuleID: appRule.ID, ServerID: alertsSrv, AppID: app, DurationMinutes: &minutes},
		{RuleID: srvRule.ID, ServerID: alertsOther, Disabled: true},
		{RuleID: appRule.ID, ServerID: alertsOther, AppID: otherApp, Disabled: true},
	} {
		if err := e.repo.SaveOverride(dbtest.Ctx(t), o); err != nil {
			t.Fatal(err)
		}
	}
	e.forget()
	e.s.online(alertsSrv)
	snap := e.wantSent(t, "online", alertsSrv)[alertsSrv]
	if snap.Revision != e.revision(t) || len(snap.Rules) != 2 {
		t.Fatalf("snapshot = %+v", snap)
	}
	byRule := map[string]command.AlertOverrideCopy{}
	for _, o := range snap.Overrides {
		byRule[o.RuleID] = o
	}
	if len(snap.Overrides) != 2 || !byRule[srvRule.ID].Disabled || byRule[srvRule.ID].AppID != "" ||
		byRule[appRule.ID].AppID != app || *byRule[appRule.ID].DurationMinutes != minutes {
		t.Fatalf("overrides = %+v", snap.Overrides)
	}
	raw, _ := json.Marshal(snap)
	for _, foreign := range []string{alertsOther, otherApp, alertsOld, alertsForeign} {
		if strings.Contains(string(raw), foreign) {
			t.Errorf("the payload names %s", foreign)
		}
	}
}

// cancelAfterSave ends the request's context once its override is saved.
type cancelAfterSave struct {
	*alertrepo.Repo
	cancel func()
}

func (r cancelAfterSave) SaveOverride(ctx context.Context, o alert.Override) error {
	defer r.cancel()
	return r.Repo.SaveOverride(ctx, o)
}

func TestAlertsSyncAfterChangeOnlineAndDrift(t *testing.T) {
	e := newAlertsEnv(t)
	ctx := dbtest.Ctx(t)

	// Every change goes to all servers of the organization that can take it.
	r := e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90})
	o := alert.Override{RuleID: r.ID, ServerID: alertsOther, Disabled: true}
	last := e.wantSent(t, "create", alertsSrv, alertsOther)[alertsSrv].Revision
	for _, c := range []struct {
		what string
		do   func() error
	}{
		{"update", func() error { r.Threshold = 80; return e.rules.UpdateRule(ctx, r) }},
		{"save override", func() error { return e.rules.SaveOverride(ctx, o) }},
		{"delete override", func() error { return e.rules.DeleteOverride(ctx, o.Key()) }},
		{"delete", func() error { return e.rules.DeleteRule(ctx, alertsOrg, r.ID) }},
	} {
		if err := c.do(); err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		got := e.wantSent(t, c.what, alertsSrv, alertsOther)
		if rev := got[alertsSrv].Revision; rev <= last || got[alertsOther].Revision != rev {
			t.Fatalf("%s: revision %d after %d", c.what, rev, last)
		}
		last = got[alertsSrv].Revision
	}
	// A browser that went away after the save doesn't keep the change back.
	gone, leave := context.WithCancel(ctx)
	r = e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90})
	e.forget()
	o.RuleID = r.ID
	if err := (syncedAlerts{AlertRepository: cancelAfterSave{e.repo, leave}, sync: e.s}).SaveOverride(gone, o); err != nil {
		t.Fatal(err)
	}
	e.wantSent(t, "save of a browser that left", alertsSrv, alertsOther)
	if err := e.rules.DeleteRule(ctx, alertsOrg, r.ID); err != nil {
		t.Fatal(err)
	}
	e.forget()

	// One that failed is no change.
	if err := e.rules.DeleteRule(ctx, alertsOrg, r.ID); err == nil {
		t.Fatal("deleted twice")
	}
	e.wantSent(t, "failed delete")

	// Coming online: again once the agent's stream is there.
	e.s.online(alertsSrv)
	e.disp.mu.Lock()
	first := e.disp.sent[0]
	e.disp.mu.Unlock()
	e.wantSent(t, "online", alertsSrv)
	first.OnResult(port.CommandResult{Error: bus.ErrAgentNotConnected})
	e.s.heartbeat(alertsSrv)
	e.wantSent(t, "heartbeat", alertsSrv)

	// A report with another revision: once per revision.
	now := e.revision(t)
	e.s.revision(ctx, alertsSrv, now)
	e.wantSent(t, "the same revision")
	e.s.revision(ctx, alertsSrv, 0)
	e.s.revision(ctx, alertsSrv, 0)
	e.wantSent(t, "behind", alertsSrv)
	e.s.revision(ctx, alertsSrv, now) // it has them, and loses them again
	e.s.revision(ctx, alertsSrv, 0)
	e.wantSent(t, "behind again", alertsSrv)

	// A publish that failed is tried again with the next report.
	e.s.revision(ctx, alertsSrv, now)
	e.disp.setFail(true)
	e.s.revision(ctx, alertsSrv, 0)
	e.disp.setFail(false)
	e.s.revision(ctx, alertsSrv, 0)
	e.wantSent(t, "just after a failed publish")
	e.ahead = alertsRetryMin
	e.s.revision(ctx, alertsSrv, 0)
	e.wantSent(t, "a minute after a failed publish", alertsSrv)

	// A server ahead of a restored database would ignore what it is sent.
	e.s.revision(ctx, alertsSrv, now+10)
	if got := e.wantSent(t, "ahead", alertsSrv)[alertsSrv].Revision; got != now+11 || e.revision(t) != got {
		t.Fatalf("raised to %d, stored %d, want %d", got, e.revision(t), now+11)
	}
	// One number no database gave out must not use the revisions up.
	e.s.revision(ctx, alertsSrv, math.MaxInt64-1)
	e.wantSent(t, "an impossible revision")
	if got := e.revision(t); got != now+11 {
		t.Fatalf("revision = %d", got)
	}
	e.s.revision(ctx, dbtest.ID(99), 0)
	e.wantSent(t, "unknown server")
}

// answer gives the agent's answer to the last command sent, and forgets it.
func (e *alertsEnv) answer(res port.CommandResult) {
	e.disp.mu.Lock()
	in := e.disp.sent[len(e.disp.sent)-1]
	e.disp.sent = nil
	e.disp.mu.Unlock()
	in.OnResult(res)
}

// A server that did not take the rules is sent them again, also without a
// change. One that never does costs one command every 10 minutes.
func TestRulesNotTakenAreSentAgain(t *testing.T) {
	refused := port.CommandResult{Error: "no space left on device"}
	for name, res := range map[string]port.CommandResult{"refused": refused, "not reached": {Error: bus.ErrAgentNotConnected}} {
		t.Run(name, func(t *testing.T) {
			e := newAlertsEnv(t)
			var at []time.Duration
			for ; e.ahead <= time.Hour; e.ahead += 30 * time.Second {
				e.s.revision(dbtest.Ctx(t), alertsSrv, 0)
				if len(e.disp.sent) > 0 {
					at = append(at, e.ahead/time.Minute)
					e.answer(res)
				}
			}
			if want := []time.Duration{0, 1, 3, 7, 15, 25, 35, 45, 55}; !slices.Equal(at, want) {
				t.Errorf("sent at minutes %d, want %d", at, want)
			}
		})
	}

	e := newAlertsEnv(t)
	ctx := dbtest.Ctx(t)
	// A change goes out at once. Refused, it waits like the others, and a
	// refusal within the pause doesn't make it longer.
	for range 3 {
		e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90})
		e.disp.mu.Lock()
		e.disp.sent = slices.DeleteFunc(e.disp.sent, func(in port.DispatchInput) bool { return in.AgentID != alertsSrv })
		n := len(e.disp.sent)
		e.disp.mu.Unlock()
		if n != 1 {
			t.Fatalf("a change sent %d commands, want 1", n)
		}
		e.answer(refused)
		e.s.revision(ctx, alertsSrv, 0)
		e.wantSent(t, "in the pause")
	}
	e.ahead += alertsRetryMin
	e.s.revision(ctx, alertsSrv, 0)
	e.wantSent(t, "after the pause", alertsSrv)
	// Taken: the next time it is behind counts from the start.
	e.s.revision(ctx, alertsSrv, e.revision(t))
	e.s.revision(ctx, alertsSrv, 0)
	e.wantSent(t, "behind again", alertsSrv)
}

// A push that nobody answers counts as one not taken after a while: the
// dispatcher forgets it without a word, and the server would stay behind.
func TestRulesWithoutAnAnswerAreSentAgain(t *testing.T) {
	e := newAlertsEnv(t)
	var at []time.Duration
	for ; e.ahead <= time.Hour; e.ahead += 30 * time.Second {
		e.s.revision(dbtest.Ctx(t), alertsSrv, 0)
		if len(e.sent(t)) > 0 {
			at = append(at, e.ahead/time.Minute)
		}
	}
	// Each pause comes after the minute an answer is waited for.
	if want := []time.Duration{0, 2, 5, 10, 19, 30, 41, 52}; !slices.Equal(at, want) {
		t.Errorf("sent at minutes %d, want %d", at, want)
	}
}

// Nor does a push at connect or after a change keep a server behind, when it is
// the one that got lost.
func TestLostPushAtConnectOrAfterAChange(t *testing.T) {
	for name, push := range map[string]func(t *testing.T, e *alertsEnv){
		"connect": func(_ *testing.T, e *alertsEnv) { e.s.online(alertsSrv) },
		"change": func(t *testing.T, e *alertsEnv) {
			e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90})
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAlertsEnv(t)
			ctx := dbtest.Ctx(t)
			e.s.revision(ctx, alertsSrv, 0) // lost too
			e.ahead = alertsAnswerWait / 2
			push(t, e)
			e.forget()
			for ; e.ahead <= alertsAnswerWait+alertsRetryMin; e.ahead += 30 * time.Second {
				e.s.revision(ctx, alertsSrv, 0)
			}
			e.wantSent(t, "reports after it", alertsSrv)
		})
	}
}

// The answer to a push that was given up says nothing of the one after it.
func TestLateAnswerIsNotTheNextPushs(t *testing.T) {
	for name, res := range map[string]port.CommandResult{"taken": {Success: true}, "refused": {Error: "no space left on device"}} {
		t.Run(name, func(t *testing.T) {
			e := newAlertsEnv(t)
			ctx := dbtest.Ctx(t)
			e.s.revision(ctx, alertsSrv, 0)
			late := e.disp.sent[0].OnResult
			e.forget()
			e.ahead = alertsAnswerWait
			e.s.revision(ctx, alertsSrv, 0)
			e.wantSent(t, "given up, in the pause")
			e.ahead += alertsRetryMin
			late(res) // before the next push: the pause is no longer for it
			e.s.revision(ctx, alertsSrv, 0)
			e.wantSent(t, "after the pause", alertsSrv)
			late(res) // after it
			e.ahead += alertsAnswerWait - time.Second
			e.s.revision(ctx, alertsSrv, 0)
			e.wantSent(t, "while the second is waited for")
			if got := e.s.pushed[alertsSrv]; got.rev == 0 || got.pause != alertsRetryMin {
				t.Errorf("the late answer changed the second push: %+v", got)
			}
			// Once the server has the rules, it makes nothing of it.
			e.s.revision(ctx, alertsSrv, e.revision(t))
			late(res)
			if got, ok := e.s.pushed[alertsSrv]; ok {
				t.Errorf("a server that is not behind has %+v", got)
			}
		})
	}
}

// Rules that were there before the revision reach a server whose first sync was
// lost: it reports 0, and no organization has that.
func TestAlertsSyncOfUntouchedRules(t *testing.T) {
	e := newAlertsEnv(t)
	e.s.revision(dbtest.Ctx(t), alertsSrv, 0)
	e.wantSent(t, "first report", alertsSrv)
}

func TestOldAgentGetsNone(t *testing.T) {
	e := newAlertsEnv(t)
	e.s.online(alertsOld)
	e.s.heartbeat(alertsOld)
	e.wantSent(t, "online")
	e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90})
	e.wantSent(t, "change", alertsSrv, alertsOther)

	// Its reports say nothing of a revision.
	sink, _ := newTestSink(&recorder{}, nil)
	sink.cache = status.NewCache(time.Minute)
	sink.rules = e.s
	report := func(payload string) {
		sink.handle(dbtest.Ctx(t), bus.EventMessage{ServerID: alertsOld, Kind: bus.EventAppsStatus, Payload: []byte(payload)})
	}
	report(`{"apps":[],"vars_revision":1}`)
	e.wantSent(t, "old report")
	report(`{"apps":[],"alerts_revision":0}`) // updated since
	e.wantSent(t, "report", alertsOld)

	// A downgraded agent has the feature no more.
	e.features(t, alertsSrv, map[string]bool{command.FeatureExec: true})
	e.s.online(alertsSrv)
	e.wantSent(t, "downgraded")
}

// Whatever one server reports, the organization's next changes still count and
// still reach a server that missed them.
func TestAlertsSyncSurvivesAnyReport(t *testing.T) {
	for _, held := range []int64{maxAlertsRevision - 2, maxAlertsRevision - 1, maxAlertsRevision, maxAlertsRevision + 1, math.MaxInt64, math.MinInt64} {
		t.Run(strconv.FormatInt(held, 10), func(t *testing.T) {
			e := newAlertsEnv(t)
			ctx := dbtest.Ctx(t)
			e.s.revision(ctx, alertsSrv, held)
			if got := e.revision(t); got < 1 || got > maxAlertsRevision {
				t.Fatalf("the report left the revision at %d", got)
			}
			for range 3 {
				before := e.revision(t)
				e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90})
				now := e.revision(t)
				if now != before+1 {
					t.Fatalf("a change moved the revision from %d to %d", before, now)
				}
				e.forget() // the other server missed it
				e.s.revision(ctx, alertsOther, before)
				if got := e.wantSent(t, "missed change", alertsOther)[alertsOther].Revision; got != now {
					t.Fatalf("sent %d, want %d", got, now)
				}
				e.s.revision(ctx, alertsOther, now)
				e.wantSent(t, "caught up")
			}
			// The one that reported it can't push the revision on either.
			at := e.revision(t)
			e.s.revision(ctx, alertsSrv, math.MaxInt64)
			e.s.revision(ctx, alertsSrv, maxAlertsRevision+100)
			if got := e.revision(t); got != at {
				t.Fatalf("a later report moved the revision from %d to %d", at, got)
			}
		})
	}
}

// A server that left the cloud runs its own rules. What its agent still
// reports, and the organization's changes, send it none, and its revision
// raises nothing.
func TestServerThatLeftGetsNoRules(t *testing.T) {
	e := newAlertsEnv(t)
	ctx := dbtest.Ctx(t)
	r := e.rule(t, alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90})
	e.forget()
	rev := e.revision(t)
	e.s.revision(ctx, alertsOther, rev-1)
	e.wantSent(t, "before it left", alertsOther)
	if first, err := e.servers.DisconnectServer(ctx, alertsOther); err != nil || !first {
		t.Fatal(first, err)
	}
	if got := dbtest.QueryString(t, e.db, `SELECT CAST(count(*) AS TEXT) FROM server_features WHERE server_id = ? AND is_enabled`, alertsOther); got != "1" {
		t.Fatalf("%s features: it would be left out for having none", got)
	}
	e.ahead += time.Hour
	e.s.online(alertsOther)
	e.s.heartbeat(alertsOther)
	e.s.revision(ctx, alertsOther, 0)
	e.s.revision(ctx, alertsOther, rev+50)
	e.wantSent(t, "late reports")
	if got := e.revision(t); got != rev {
		t.Errorf("a late report moved the revision from %d to %d", rev, got)
	}
	if len(e.s.pushed) != 0 || len(e.s.pending) != 0 {
		t.Errorf("kept: %v, %v", e.s.pushed, e.s.pending)
	}
	if err := e.rules.SaveOverride(ctx, alert.Override{RuleID: r.ID, ServerID: alertsSrv, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	e.wantSent(t, "a change", alertsSrv)
}
