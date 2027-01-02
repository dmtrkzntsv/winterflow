package alert

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"winterflow/internal/domain/alert"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
)

// Every change of a rule or an override raises the organization's revision, and
// nothing else does; another organization's stays.
func TestAlertChangesRaiseTheRevision(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	rev := func(server string) int64 {
		t.Helper()
		_, n, err := r.AlertsRevision(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Above 0, which is what a server without any rules reports.
	if got := rev(srv1); got < 1 {
		t.Fatalf("revision of a new organization = %d", got)
	}
	var rule alert.Rule
	over := alert.Override{ServerID: srv1, Disabled: true}
	steps := []struct {
		name   string
		raises bool
		do     func(ctx context.Context) error
	}{
		{"seed", true, func(ctx context.Context) error { _, err := r.SeedDefaults(ctx); return err }},
		{"seed again", false, func(ctx context.Context) error { _, err := r.SeedDefaults(ctx); return err }},
		{"create", true, func(ctx context.Context) (err error) {
			rule, err = r.CreateRule(ctx, alert.Rule{OrgID: org1, TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 80, DurationMinutes: 5, Enabled: true})
			over.RuleID = rule.ID
			return err
		}},
		{"update", true, func(ctx context.Context) error { rule.Threshold = 70; return r.UpdateRule(ctx, rule) }},
		{"update of nothing", false, func(ctx context.Context) error {
			if err := r.UpdateRule(ctx, alert.Rule{ID: dbtest.ID(999), OrgID: org1}); !errors.Is(err, alert.ErrNotFound) {
				return errors.New("an unknown rule was updated")
			}
			return nil
		}},
		{"save override", true, func(ctx context.Context) error { return r.SaveOverride(ctx, over) }},
		{"delete override", true, func(ctx context.Context) error { return r.DeleteOverride(ctx, over.Key()) }},
		{"delete override again", false, func(ctx context.Context) error { return r.DeleteOverride(ctx, over.Key()) }},
		{"delete", true, func(ctx context.Context) error { return r.DeleteRule(ctx, org1, rule.ID) }},
	}
	for i, s := range steps {
		before, other := rev(srv1), rev(srv2)
		if err := s.do(ctx); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if got := rev(srv1); (got > before) != s.raises {
			t.Errorf("%s: revision %d -> %d, want a raise: %v", s.name, before, got, s.raises)
		}
		if got := rev(srv2); i > 0 && got != other {
			t.Errorf("%s: the other organization's revision %d -> %d", s.name, other, got)
		}
	}
}

// noRaise is a querier whose raises fail.
type noRaise struct{ querier }

var errNoRaise = errors.New("no raise")

func (noRaise) BumpAlertsRevision(context.Context, backend.DBTX, string) error { return errNoRaise }

func (noRaise) BumpServerAlertsRevision(context.Context, backend.DBTX, string) error {
	return errNoRaise
}

// A change and its raise are one transaction: when the raise fails, the change,
// which ran before it, is gone too.
func TestRuleChangesAreUndoneWithoutTheRaise(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule, err := r.CreateRule(ctx, alert.Rule{OrgID: org1, TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 80, DurationMinutes: 5, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	over := alert.Override{RuleID: rule.ID, ServerID: srv1, Disabled: true}
	if err := r.SaveOverride(ctx, over); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		t.Helper()
		rules, err := r.ListRules(ctx, org1)
		if err != nil {
			t.Fatal(err)
		}
		overrides, err := r.ServerOverrides(ctx, srv1)
		if err != nil {
			t.Fatal(err)
		}
		_, rev, err := r.AlertsRevision(ctx, srv1)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d %+v %+v", rev, rules, overrides)
	}
	before := state()
	r.q = noRaise{r.q}
	changed, enabled := rule, over
	changed.Threshold, enabled.Disabled = 10, false
	for _, c := range []struct {
		name string
		do   func() error
	}{
		{"create", func() error { _, err := r.CreateRule(ctx, rule); return err }},
		{"update", func() error { return r.UpdateRule(ctx, changed) }},
		{"save override", func() error { return r.SaveOverride(ctx, enabled) }},
		{"delete override", func() error { return r.DeleteOverride(ctx, over.Key()) }},
		{"delete", func() error { return r.DeleteRule(ctx, org1, rule.ID) }},
	} {
		if err := c.do(); !errors.Is(err, errNoRaise) {
			t.Fatalf("%s: %v, want the failed raise", c.name, err)
		}
		if got := state(); got != before {
			t.Errorf("%s was kept:\n%s\nwant\n%s", c.name, got, before)
		}
	}
}

func TestRaiseAlertsRevision(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	for _, step := range []struct{ raise, want int64 }{{50, 50}, {20, 50}} { // never lowered
		if err := r.RaiseAlertsRevision(ctx, org1, step.raise); err != nil {
			t.Fatal(err)
		}
		if org, got, err := r.AlertsRevision(ctx, srv1); err != nil || org != org1 || got != step.want {
			t.Fatalf("after %d: %q %d, %v", step.raise, org, got, err)
		}
	}
	if _, _, err := r.AlertsRevision(ctx, dbtest.ID(999)); !errors.Is(err, alert.ErrNotFound) {
		t.Fatalf("unknown server: %v", err)
	}
}

func TestServerOverridesAndServers(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	srv3 := dbtest.ID(13)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'third', '2026-10-11 12:00:00')`, srv3, org1)
	rule, err := r.CreateRule(ctx, alert.Rule{OrgID: org1, TargetKind: alert.TargetApp, Metric: alert.MetricCPU, Threshold: 80, DurationMinutes: 5, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []alert.Override{{ServerID: srv1, AppID: appA}, {ServerID: srv3, AppID: dbtest.ID(23)}} {
		o.RuleID, o.Disabled = rule.ID, true
		if err := r.SaveOverride(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.ServerOverrides(ctx, srv1)
	if err != nil || len(got) != 1 || got[0].ServerID != srv1 || got[0].AppID != appA || !got[0].Disabled {
		t.Fatalf("overrides = %+v, %v", got, err)
	}
	// Only the servers that have the feature, and have it on.
	dbtest.Exec(t, d, `INSERT INTO server_features (server_id, name, is_enabled) VALUES (?, 'f', TRUE), (?, 'f', FALSE), (?, 'f', TRUE)`, srv1, srv3, srv2)
	if ids, err := r.ServersWithFeature(ctx, org1, "f"); err != nil || len(ids) != 1 || ids[0] != srv1 {
		t.Fatalf("servers = %v, %v", ids, err)
	}
}
