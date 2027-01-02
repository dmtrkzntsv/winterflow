package alert

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/types"
)

func event(r *Repo, org, ruleID, server, app string, kind alert.EventKind, at time.Time) alert.Event {
	return alert.Event{
		ID: r.newID(), OrgID: org, RuleID: ruleID, ServerID: server, AppID: app, ServerName: "prod-1",
		TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Kind: kind, Value: 93, Threshold: 90,
		Title: "t", Message: "m", CreatedAt: at,
	}
}

func cpuRule(t *testing.T, r *Repo, org string) alert.Rule {
	t.Helper()
	rule, err := r.CreateRule(dbtest.Ctx(t), alert.Rule{OrgID: org, TargetKind: alert.TargetServer,
		Metric: alert.MetricCPU, Threshold: 90, DurationMinutes: 10, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return rule
}

func TestFireIsCompareAndSet(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule := cpuRule(t, r, org1)
	k := alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv1}}

	won, err := r.Fire(ctx, k, 93, 90, event(r, org1, rule.ID, srv1, "", alert.EventFired, t0))
	if err != nil || !won {
		t.Fatalf("first fire: won=%v err=%v", won, err)
	}
	// A second replica (or a replay) loses and writes no event.
	won, err = r.Fire(ctx, k, 95, 90, event(r, org1, rule.ID, srv1, "", alert.EventFired, t0.Add(time.Minute)))
	if err != nil || won {
		t.Fatalf("second fire: won=%v err=%v", won, err)
	}
	if n := count(t, d, "alert_events", "rule_id = ?", rule.ID); n != "1" {
		t.Fatalf("events = %s", n)
	}
	states, err := r.FiringStates(ctx)
	if err != nil || len(states) != 1 || states[0].Key != k || states[0].Metric != alert.MetricCPU ||
		states[0].Value != 93 || !states[0].Since.Equal(t0) {
		t.Fatalf("firing = %+v, %v", states, err)
	}
	active, _ := r.ListActive(ctx, org1)
	if len(active) != 1 || active[0].Threshold != 90 || active[0].TargetKind != alert.TargetServer {
		t.Fatalf("active = %+v", active)
	}
	if other, _ := r.ListActive(ctx, org2); len(other) != 0 {
		t.Fatalf("other org sees %+v", other)
	}
	counts, _ := r.CountFiring(ctx)
	if counts[srv1] != 1 || counts[srv2] != 0 {
		t.Fatalf("counts = %v", counts)
	}
}

func TestResolveIsCompareAndSet(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule := cpuRule(t, r, org1)
	k := alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv1}}

	// Nothing is firing: resolving is a no-op.
	if won, err := r.Resolve(ctx, k, 10, event(r, org1, rule.ID, srv1, "", alert.EventResolved, t0)); err != nil || won {
		t.Fatalf("resolve while ok: won=%v err=%v", won, err)
	}
	if _, err := r.Fire(ctx, k, 93, 90, event(r, org1, rule.ID, srv1, "", alert.EventFired, t0)); err != nil {
		t.Fatal(err)
	}
	if won, err := r.Resolve(ctx, k, 41, event(r, org1, rule.ID, srv1, "", alert.EventResolved, t0.Add(time.Minute))); err != nil || !won {
		t.Fatalf("resolve: won=%v err=%v", won, err)
	}
	if won, _ := r.Resolve(ctx, k, 40, event(r, org1, rule.ID, srv1, "", alert.EventResolved, t0.Add(2*time.Minute))); won {
		t.Fatal("second resolve won")
	}
	if n := count(t, d, "alert_events", "rule_id = ?", rule.ID); n != "2" {
		t.Fatalf("events = %s", n)
	}
	if states, _ := r.FiringStates(ctx); len(states) != 0 {
		t.Fatalf("still firing: %+v", states)
	}
	// It can fire again after resolving.
	if won, _ := r.Fire(ctx, k, 99, 90, event(r, org1, rule.ID, srv1, "", alert.EventFired, t0.Add(3*time.Minute))); !won {
		t.Fatal("re-fire lost")
	}
	if err := r.ClearState(ctx, k); err != nil {
		t.Fatal(err)
	}
	if states, _ := r.FiringStates(ctx); len(states) != 0 {
		t.Fatalf("cleared state still firing: %+v", states)
	}
}

func TestListEventsFiltersAndPages(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule := cpuRule(t, r, org1)
	k := alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv1}}
	// Alternate fire/resolve: 6 events, one per minute, newest last.
	for i := 0; i < 6; i++ {
		at := t0.Add(time.Duration(i) * time.Minute)
		if i%2 == 0 {
			_, _ = r.Fire(ctx, k, 93, 90, event(r, org1, rule.ID, srv1, "", alert.EventFired, at))
		} else {
			_, _ = r.Resolve(ctx, k, 41, event(r, org1, rule.ID, srv1, "", alert.EventResolved, at))
		}
	}
	page, err := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Limit: 4})
	if err != nil || len(page) != 4 || !page[0].CreatedAt.Equal(t0.Add(5*time.Minute)) || page[0].Deliveries == nil {
		t.Fatalf("page 1 = %+v, %v", page, err)
	}
	last := page[len(page)-1]
	rest, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Limit: 4, BeforeAt: last.CreatedAt, BeforeID: last.ID})
	if len(rest) != 2 || !rest[1].CreatedAt.Equal(t0) {
		t.Fatalf("page 2 = %+v", rest)
	}
	fired, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Kind: alert.EventFired, Limit: 50})
	if len(fired) != 3 {
		t.Fatalf("fired = %d", len(fired))
	}
	for _, q := range []alert.EventQuery{
		{OrgID: org2, Limit: 50},
		{OrgID: org1, ServerID: srv2, Limit: 50},
		{OrgID: org1, AppID: appA, Limit: 50},
		{OrgID: org1, RuleID: dbtest.ID(77), Limit: 50},
	} {
		if got, _ := r.ListEvents(ctx, q); len(got) != 0 {
			t.Errorf("%+v matched %d", q, len(got))
		}
	}
	if got, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, ServerID: srv1, RuleID: rule.ID, Limit: 50}); len(got) != 6 {
		t.Errorf("server+rule filter = %d", len(got))
	}

	ds := []alert.Delivery{{ChannelID: "c1", ChannelName: "Ops", OK: false, Error: "boom"}}
	if err := r.SetDeliveries(ctx, page[0].ID, ds); err != nil {
		t.Fatal(err)
	}
	again, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Limit: 1})
	if len(again[0].Deliveries) != 1 || again[0].Deliveries[0].Error != "boom" {
		t.Fatalf("deliveries = %+v", again[0].Deliveries)
	}
}

func TestPruneEventsByAgeAndCap(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule := cpuRule(t, r, org1)
	old := t0.Add(-EventRetention - time.Hour)
	ev := event(r, org1, rule.ID, srv1, "", alert.EventFired, old)
	if err := r.insertEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	// EventsPerOrg+3 recent events, one second apart.
	for i := 0; i < EventsPerOrg+3; i++ {
		if err := r.insertEvent(ctx, event(r, org1, rule.ID, srv1, "", alert.EventFired, t0.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	n, err := r.PruneEvents(ctx, t0.Add(time.Hour))
	if err != nil || n != 4 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if got := count(t, d, "alert_events", "organization_id = ?", org1); got != fmt.Sprint(EventsPerOrg) {
		t.Fatalf("kept %s", got)
	}
	// The oldest recent ones went; the newest stayed.
	if got := count(t, d, "alert_events", "created_at < ?", stamp(t0.Add(3*time.Second))); got != "0" {
		t.Fatalf("old recent events kept: %s", got)
	}
}

func TestDirectory(t *testing.T) {
	r, d := newRepo(t)
	dir, err := r.Directory(dbtest.Ctx(t))
	if err != nil || len(dir.Servers) != 2 || dir.Servers[srv1].OrgID != org1 ||
		dir.Apps[appA].ServerID != srv1 || dir.Apps[appA].Name != "nextcloud" {
		t.Fatalf("directory = %+v, %v", dir, err)
	}
	// An app its agent no longer reports is no target.
	dbtest.Exec(t, d, `UPDATE apps SET missing_since = '2026-12-16 00:00:00' WHERE app_id = ?`, appA)
	dir, err = r.Directory(dbtest.Ctx(t))
	if _, ok := dir.Apps[appA]; err != nil || ok {
		t.Fatalf("a missing app is in the directory: %+v, %v", dir, err)
	}
}

// ListActive carries the target names (no directory scan needed), and a
// disabled rule's lingering firing row counts nowhere.
func TestListActiveNamesAndSkipsDisabledRules(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	srvRule := cpuRule(t, r, org1)
	appRule, err := r.CreateRule(ctx, alert.Rule{OrgID: org1, TargetKind: alert.TargetApp,
		Metric: alert.MetricCPU, Threshold: 80, DurationMinutes: 5, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Fire(ctx, alert.Key{RuleID: srvRule.ID, Target: alert.Target{ServerID: srv1}}, 93, 90,
		event(r, org1, srvRule.ID, srv1, "", alert.EventFired, t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Fire(ctx, alert.Key{RuleID: appRule.ID, Target: alert.Target{ServerID: srv1, AppID: appA}}, 85, 80,
		event(r, org1, appRule.ID, srv1, appA, alert.EventFired, t0.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	active, err := r.ListActive(ctx, org1)
	if err != nil || len(active) != 2 {
		t.Fatalf("active = %+v, %v", active, err)
	}
	if a := active[0]; a.AppID != appA || a.ServerName != "box" || a.AppName != "nextcloud" {
		t.Fatalf("app alert = %+v", a)
	}
	if a := active[1]; a.AppID != "" || a.ServerName != "box" || a.AppName != "" {
		t.Fatalf("server alert = %+v", a)
	}

	srvRule.Enabled = false
	if err := r.UpdateRule(ctx, srvRule); err != nil {
		t.Fatal(err)
	}
	active, _ = r.ListActive(ctx, org1)
	if len(active) != 1 || active[0].RuleID != appRule.ID {
		t.Fatalf("active after disable = %+v", active)
	}
	if counts, _ := r.CountFiring(ctx); counts[srv1] != 1 {
		t.Fatalf("counts after disable = %v", counts)
	}
}

// ClearServerStates drops one server's firing states of its scope without
// an event; down alerts, other servers' states and settings problems stay.
func TestClearServerStates(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	srv3 := dbtest.ID(13)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', ?)`,
		srv3, org1, types.NewDateTime())
	rule := func(org string, kind alert.TargetKind, m alert.Metric) alert.Rule {
		t.Helper()
		got, err := r.CreateRule(ctx, alert.Rule{OrgID: org, TargetKind: kind, Metric: m, Threshold: 1,
			DurationMinutes: 5, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	cpu := rule(org1, alert.TargetServer, alert.MetricCPU)
	hostDisk := rule(org1, alert.TargetServer, alert.MetricDisk)
	down := rule(org1, alert.TargetServer, alert.MetricDown)
	appDisk := rule(org1, alert.TargetApp, alert.MetricDisk)
	appMem := rule(org1, alert.TargetApp, alert.MetricMemory)
	appDown := rule(org1, alert.TargetApp, alert.MetricDown)
	otherCPU := rule(org2, alert.TargetServer, alert.MetricCPU)
	key := func(r alert.Rule, server, app string) alert.Key {
		return alert.Key{RuleID: r.ID, Target: alert.Target{ServerID: server, AppID: app}}
	}
	keys := map[string]alert.Key{
		"cpu": key(cpu, srv1, ""), "host disk": key(hostDisk, srv1, ""), "down": key(down, srv1, ""),
		"app disk": key(appDisk, srv1, appA), "app memory": key(appMem, srv1, appA), "app down": key(appDown, srv1, appA),
		"other server cpu": key(cpu, srv3, ""), "other org cpu": key(otherCPU, srv2, ""),
	}
	for name, k := range keys {
		if won, err := r.Fire(ctx, k, 2, 1, event(r, org1, k.RuleID, k.ServerID, k.AppID, alert.EventFired, t0)); err != nil || !won {
			t.Fatalf("fire %s: won=%v err=%v", name, won, err)
		}
	}
	withSettings(t, d, srv1, true, "r1")
	reconcile(t, r, srv1, "r1", t0, ingressDown("x."))
	firing := func() map[string]bool {
		t.Helper()
		states, err := r.FiringStates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, s := range states {
			for name, k := range keys {
				if s.Key == k {
					out[name] = true
				}
			}
		}
		return out
	}
	all := func(names ...string) map[string]bool {
		out := map[string]bool{}
		for _, n := range names {
			out[n] = true
		}
		return out
	}

	if err := r.ClearServerStates(ctx, srv1, true); err != nil {
		t.Fatal(err)
	}
	if got, want := firing(), all("cpu", "host disk", "down", "app memory", "app down", "other server cpu", "other org cpu"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after the app disk clear: %v", got)
	}
	if err := r.ClearServerStates(ctx, srv1, false); err != nil {
		t.Fatal(err)
	}
	if got, want := firing(), all("down", "app down", "other server cpu", "other org cpu"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after the whole clear: %v", got)
	}
	// Nothing left to clear: still fine.
	if err := r.ClearServerStates(ctx, srv1, false); err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, "alert_events", "1 = 1"); n != fmt.Sprint(len(keys)+1) {
		t.Fatalf("events = %s, want no new one", n)
	}
	if n := count(t, d, "server_problems", "server_id = ?", srv1); n != "1" {
		t.Fatalf("problems = %s", n)
	}
}

// The history leaves out an app its agent no longer reports, until it is
// back; a server's own events stay.
func TestListEventsHidesMissingApp(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule := cpuRule(t, r, org1)
	for _, app := range []string{"", appA} {
		k := alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv1, AppID: app}}
		if _, err := r.Fire(ctx, k, 93, 90, event(r, org1, rule.ID, srv1, app, alert.EventFired, t0)); err != nil {
			t.Fatal(err)
		}
	}
	listed := func() int {
		t.Helper()
		evs, err := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}
	if n := listed(); n != 2 {
		t.Fatalf("%d events", n)
	}
	dbtest.Exec(t, d, `UPDATE apps SET missing_since = '2026-12-16 00:00:00' WHERE app_id = ?`, appA)
	if n := listed(); n != 1 {
		t.Fatalf("%d events with a missing app", n)
	}
	dbtest.Exec(t, d, `UPDATE apps SET missing_since = NULL WHERE app_id = ?`, appA)
	if n := listed(); n != 2 {
		t.Fatalf("%d events once it is back", n)
	}
}

func TestArchiveEvents(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule := cpuRule(t, r, org1)
	// Three events of srv1, one of srv2, one of another org.
	var ids []string
	for i, srv := range []string{srv1, srv1, srv1, srv2} {
		ev := event(r, org1, rule.ID, srv, "", alert.EventFired, t0.Add(time.Duration(i)*time.Minute))
		if err := r.insertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ev.ID)
	}
	foreign := event(r, org2, cpuRule(t, r, org2).ID, srv1, "", alert.EventFired, t0)
	if err := r.insertEvent(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	at := t0.Add(time.Hour)
	active := func(org string, archived bool) int {
		t.Helper()
		got, err := r.ListEvents(ctx, alert.EventQuery{OrgID: org, Archived: archived, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}

	// By id: another org's event and an unknown id change nothing, a
	// second archive of the same event counts nothing.
	if n, err := r.SetArchived(ctx, org1, []string{ids[0], foreign.ID, "nope"}, true, at); err != nil || n != 1 {
		t.Fatalf("archive = %d, %v", n, err)
	}
	if n, _ := r.SetArchived(ctx, org1, []string{ids[0]}, true, at); n != 0 {
		t.Fatalf("archive again = %d", n)
	}
	if n, err := r.CountActive(ctx, org1); err != nil || n != 3 {
		t.Fatalf("active = %d, %v", n, err)
	}
	if active(org1, false) != 3 || active(org1, true) != 1 || active(org2, false) != 1 {
		t.Fatal("archive by id moved the wrong events")
	}
	got, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Archived: true, Limit: 1})
	if got[0].ArchivedAt == nil || !got[0].ArchivedAt.Equal(at) {
		t.Fatalf("archived_at = %v", got[0].ArchivedAt)
	}
	if n, _ := r.SetArchived(ctx, org1, []string{ids[0]}, false, at); n != 1 || active(org1, false) != 4 {
		t.Fatalf("restore = %d", n)
	}

	// All: up to a time, of one server, never another org's.
	if n, err := r.ArchiveAll(ctx, org1, srv1, alert.EventResolved, t0.Add(time.Hour), "~", at); err != nil || n != 0 {
		t.Fatalf("archive all resolved = %d, %v", n, err)
	}
	if n, err := r.ArchiveAll(ctx, org1, srv1, alert.EventFired, t0.Add(time.Minute), ids[1], at); err != nil || n != 2 {
		t.Fatalf("archive all srv1 up to t0+1m = %d, %v", n, err)
	}
	if n, _ := r.ArchiveAll(ctx, org1, "", "", t0.Add(time.Hour), "~", at); n != 2 {
		t.Fatalf("archive the rest = %d", n)
	}
	if active(org1, false) != 0 || active(org1, true) != 4 || active(org2, false) != 1 {
		t.Fatal("archive all moved the wrong events")
	}

	// Two events in one second: a cutoff at the first leaves the later one.
	first := event(r, org1, rule.ID, srv1, "", alert.EventFired, t0.Add(2*time.Hour))
	second := event(r, org1, rule.ID, srv1, "", alert.EventFired, t0.Add(2*time.Hour))
	for _, ev := range []alert.Event{first, second} {
		if err := r.insertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := r.ArchiveAll(ctx, org1, "", "", first.CreatedAt, first.ID, at); n != 1 {
		t.Fatalf("archive up to the first of one second = %d", n)
	}
	left, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Limit: 50})
	if len(left) != 1 || left[0].ID != second.ID {
		t.Fatalf("left active = %+v", left)
	}
}

// A server that left the cloud, or is gone, fires and resolves nothing: an
// evaluation that began before it left writes no state and no event.
func TestTransitionsOfAServerThatLeft(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule := cpuRule(t, r, org1)
	k := alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv1}}
	if won, err := r.Fire(ctx, k, 93, 90, event(r, org1, rule.ID, srv1, "", alert.EventFired, t0)); err != nil || !won {
		t.Fatalf("fire: %v, %v", won, err)
	}
	dbtest.Exec(t, d, `UPDATE servers SET disconnected_at = '2027-01-01 00:00:00' WHERE server_id = ?`, srv1)
	if won, err := r.Resolve(ctx, k, 1, event(r, org1, rule.ID, srv1, "", alert.EventResolved, t0)); won || !errors.Is(err, model.ErrNotFound) {
		t.Errorf("resolve: %v, %v", won, err)
	}
	dbtest.Exec(t, d, `DELETE FROM alert_states`)
	for _, id := range []string{srv1, dbtest.ID(99)} {
		k.ServerID = id
		if won, err := r.Fire(ctx, k, 93, 90, event(r, org1, rule.ID, id, "", alert.EventFired, t0)); won || !errors.Is(err, model.ErrNotFound) {
			t.Errorf("fire of %s: %v, %v", id, won, err)
		}
	}
	if s, e := count(t, d, "alert_states", "1 = 1"), count(t, d, "alert_events", "1 = 1"); s != "0" || e != "1" {
		t.Errorf("%s states, %s events", s, e)
	}
}
