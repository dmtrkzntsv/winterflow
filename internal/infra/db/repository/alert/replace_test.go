package alert

import (
	"reflect"
	"testing"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/db/dbtest"
)

// The cloud's rules take the place of what is there, in place: states stay with
// their rule, and nothing of another organization changes.
func TestReplaceRules(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	seen := func(n int, threshold float64) command.AlertRuleCopy {
		return command.AlertRuleCopy{ID: dbtest.ID(n), TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: threshold,
			DurationMinutes: 5, Enabled: true, CreatedAt: t0}
	}
	replace := func(rules []command.AlertRuleCopy, overrides ...command.AlertOverrideCopy) {
		t.Helper()
		if err := r.ReplaceRules(ctx, srv1, rules, overrides); err != nil {
			t.Fatal(err)
		}
	}
	// What a standalone had: a rule of its own with a channel.
	own := cpuRule(t, r, org1)
	other := cpuRule(t, r, org2)

	seventy, ten := 70.0, 10
	app := command.AlertOverrideCopy{RuleID: dbtest.ID(51), AppID: appA, Threshold: &seventy, DurationMinutes: &ten}
	replace([]command.AlertRuleCopy{seen(51, 90), seen(52, 95), {ID: dbtest.ID(53), TargetKind: alert.TargetServer, Metric: "new"}},
		app, command.AlertOverrideCopy{RuleID: dbtest.ID(52), Disabled: true}, command.AlertOverrideCopy{RuleID: dbtest.ID(53), Disabled: true})
	rules, err := r.ListRules(ctx, org1)
	if err != nil || len(rules) != 2 {
		t.Fatalf("rules %+v, %v; want two (not %s)", rules, err, own.ID)
	}
	want := alert.Rule{ID: dbtest.ID(51), OrgID: org1, TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90, DurationMinutes: 5, Enabled: true, CreatedAt: t0}
	if got, err := r.GetRule(ctx, org1, want.ID); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("rule %+v, %v; want %+v", got, err, want)
	}
	if got, err := r.ServerOverrides(ctx, srv1); err != nil || len(got) != 2 {
		t.Errorf("overrides %+v, %v; want those of known rules", got, err)
	}

	k := alert.Key{RuleID: want.ID, Target: alert.Target{ServerID: srv1}}
	if won, err := r.Fire(ctx, k, 97, 90, event(r, org1, k.RuleID, srv1, "", alert.EventFired, t0)); !won || err != nil {
		t.Fatal(won, err)
	}
	off := seen(51, 80)
	off.Enabled, off.DurationMinutes = false, 7
	app.Threshold, app.Disabled = nil, true
	replace([]command.AlertRuleCopy{off}, app)
	got, err := r.GetRule(ctx, org1, want.ID)
	if err != nil || got.Threshold != 80 || got.DurationMinutes != 7 || got.Enabled {
		t.Errorf("rule %+v, %v", got, err)
	}
	over, err := r.ServerOverrides(ctx, srv1)
	if err != nil || len(over) != 1 || over[0].Threshold != nil || !over[0].Disabled || over[0].AppID != appA {
		t.Errorf("overrides %+v, %v", over, err)
	}
	if states, err := r.FiringStates(ctx); err != nil || len(states) != 1 {
		t.Errorf("states %+v, %v; want the one of before", states, err)
	}

	replace(nil)
	if n := count(t, d, "alert_rules", "organization_id = ?", org1); n != "0" {
		t.Errorf("%s rules, want none", n)
	}
	if n := count(t, d, "alert_events", "organization_id = ?", org1); n != "1" {
		t.Errorf("%s entries, want the history", n)
	}
	if _, err := r.GetRule(ctx, org2, other.ID); err != nil {
		t.Errorf("the other organization's rule: %v", err)
	}
	if n, err := r.SeedDefaults(ctx); n != 0 || err != nil {
		t.Errorf("seeded %d, %v; want nobody", n, err)
	}
	if err := r.ReplaceRules(ctx, dbtest.ID(99), nil, nil); err == nil {
		t.Error("replaced the rules of no server")
	}
}
