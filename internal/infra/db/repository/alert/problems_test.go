package alert

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	serverrepo "winterflow/internal/infra/db/repository/server"
	serversettingsrepo "winterflow/internal/infra/db/repository/serversettings"
)

// withSettings gives serverID the settings_server feature (on or off) and a
// stored settings answer with rev.
func withSettings(t *testing.T, d *db.DB, serverID string, feature bool, rev string) {
	t.Helper()
	servers, err := serverrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := servers.SaveCapabilities(dbtest.Ctx(t), serverID, nil, map[string]bool{
		command.FeatureSettings: true, command.FeatureSettingsServer: feature,
	}); err != nil {
		t.Fatal(err)
	}
	putRev(t, d, serverID, rev)
}

// putRev stores a settings answer with rev.
func putRev(t *testing.T, d *db.DB, serverID, rev string) {
	t.Helper()
	settings, err := serversettingsrepo.New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.Put(dbtest.Ctx(t), serverID, command.SettingsResponse{
		Settings: command.Settings{Exec: command.DefaultExecSettings()}, Rev: rev,
	}); err != nil {
		t.Fatal(err)
	}
}

func ingressDown(msg string) command.Problem {
	return command.Problem{ID: "ingress.running", Section: "ingress", Key: "enabled", Severity: command.SeverityError, Message: msg}
}

func portsWarning() command.Problem {
	return command.Problem{ID: "value.ports.low", Section: "ports", Key: "low", Severity: command.SeverityWarning,
		Message: "The lowest app port isn't usable."}
}

func reconcile(t *testing.T, r *Repo, serverID, rev string, now time.Time, probs ...command.Problem) []alert.Event {
	t.Helper()
	events, applied, err := r.ReconcileProblems(dbtest.Ctx(t), serverID, rev, probs, now)
	if err != nil || !applied {
		t.Fatalf("reconcile: applied=%v err=%v", applied, err)
	}
	return events
}

func TestReconcileFiresOnce(t *testing.T) {
	r, d := newRepo(t)
	withSettings(t, d, srv1, true, "r1")
	other, err := New(d.Tx, d.Driver, dbtest.Log, ids())
	if err != nil {
		t.Fatal(err)
	}
	// A second replica mints other ids.
	var n atomic.Int64
	other.newID = func() string { return dbtest.ID(5000 + int(n.Add(1))) }

	var wg sync.WaitGroup
	fired := make([][]alert.Event, 2)
	for i, repo := range []*Repo{r, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			events, applied, err := repo.ReconcileProblems(dbtest.Ctx(t), srv1, "r1", []command.Problem{ingressDown("Ingress isn't running.")}, t0)
			if err != nil || !applied {
				t.Errorf("reconcile %d: applied=%v err=%v", i, applied, err)
			}
			fired[i] = events
		}()
	}
	wg.Wait()
	if n := len(fired[0]) + len(fired[1]); n != 1 {
		t.Fatalf("%d events returned, want 1: %+v", n, fired)
	}
	if n := count(t, d, "server_problems", "server_id = ?", srv1); n != "1" {
		t.Fatalf("problems = %s", n)
	}
	if n := count(t, d, "alert_events", "server_id = ? AND kind = 'fired'", srv1); n != "1" {
		t.Fatalf("fired events = %s", n)
	}

	resolved := reconcile(t, r, srv1, "r1", t0.Add(time.Minute))
	if len(resolved) != 1 || resolved[0].Kind != alert.EventResolved {
		t.Fatalf("resolved = %+v", resolved)
	}
	if again := reconcile(t, other, srv1, "r1", t0.Add(2*time.Minute)); len(again) != 0 {
		t.Fatalf("a second resolve wrote %+v", again)
	}

	// An event insert that fails leaves no row: here its id is taken.
	taken := resolved[0].ID
	r.newID = func() string { return taken }
	if _, _, err := r.ReconcileProblems(dbtest.Ctx(t), srv1, "r1", []command.Problem{portsWarning()}, t0); err == nil {
		t.Fatal("a failed event insert was not an error")
	}
	if n := count(t, d, "server_problems", "server_id = ?", srv1); n != "0" {
		t.Fatalf("problems after a failed event = %s", n)
	}
}

func TestReconcileTextChangeNoEntry(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	withSettings(t, d, srv1, true, "r1")
	reconcile(t, r, srv1, "r1", t0, ingressDown("Ingress isn't running: port 80 is taken."))
	changed := ingressDown("Ingress isn't running: port 443 is taken.")
	changed.Severity, changed.Section = command.SeverityWarning, "file"
	if events := reconcile(t, r, srv1, "r1", t0.Add(time.Minute), changed); len(events) != 0 {
		t.Fatalf("a text change wrote %+v", events)
	}
	active, err := r.ListActive(ctx, org1)
	if err != nil || len(active) != 1 {
		t.Fatalf("active = %+v, %v", active, err)
	}
	a := active[0]
	if a.Title != changed.Message || a.Severity != "warning" || a.Metric != "settings.file" || !a.Since.Equal(t0) {
		t.Fatalf("active = %+v", a)
	}
	if n := count(t, d, "alert_events", "server_id = ?", srv1); n != "1" {
		t.Fatalf("events = %s", n)
	}
}

func TestReconcileResolves(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	withSettings(t, d, srv1, true, "r1")
	fired := reconcile(t, r, srv1, "r1", t0, ingressDown("Ingress isn't running."), portsWarning())
	if len(fired) != 2 {
		t.Fatalf("fired = %+v", fired)
	}
	resolved := reconcile(t, r, srv1, "r1", t0.Add(time.Minute), portsWarning())
	if len(resolved) != 1 {
		t.Fatalf("resolved = %+v", resolved)
	}
	ev := resolved[0]
	if ev.Kind != alert.EventResolved || ev.Title != "Ingress isn't running." || ev.Message != ev.Title ||
		ev.Severity != "error" || ev.Metric != "settings.ingress" || ev.TargetKind != alert.TargetServer ||
		ev.RuleID != "" || ev.OrgID != org1 || ev.ServerName != "box" || !ev.CreatedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("resolved event = %+v", ev)
	}
	active, _ := r.ListActive(ctx, org1)
	if len(active) != 1 || active[0].ProblemID != "value.ports.low" {
		t.Fatalf("active = %+v", active)
	}
}

func TestReconcileOldRevDoesNothing(t *testing.T) {
	r, d := newRepo(t)
	withSettings(t, d, srv1, true, "r2")
	events, applied, err := r.ReconcileProblems(dbtest.Ctx(t), srv1, "r1", []command.Problem{ingressDown("x.")}, t0)
	if err != nil || applied || len(events) != 0 {
		t.Fatalf("old rev: events=%+v applied=%v err=%v", events, applied, err)
	}
	if n := count(t, d, "server_problems", "server_id = ?", srv1); n != "0" {
		t.Fatalf("problems = %s", n)
	}
}

func TestReconcileWithoutFeatureDoesNothing(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	// No feature row at all, then the feature reported off.
	putRev(t, d, srv1, "r1")
	for _, step := range []string{"no feature row", "feature off"} {
		events, applied, err := r.ReconcileProblems(ctx, srv1, "r1", []command.Problem{ingressDown("x.")}, t0)
		if err != nil || applied || len(events) != 0 {
			t.Fatalf("%s: events=%+v applied=%v err=%v", step, events, applied, err)
		}
		withSettings(t, d, srv1, false, "r1")
	}
	// No settings row.
	withSettings(t, d, srv2, true, "r1")
	dbtest.Exec(t, d, `DELETE FROM server_settings WHERE server_id = ?`, srv2)
	if _, applied, err := r.ReconcileProblems(ctx, srv2, "r1", nil, t0); err != nil || applied {
		t.Fatalf("no settings: applied=%v err=%v", applied, err)
	}
	if n := count(t, d, "server_problems", "1 = 1"); n != "0" {
		t.Fatalf("problems = %s", n)
	}
}

func TestRulelessEventRoundTrip(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	withSettings(t, d, srv1, true, "r1")
	rule := cpuRule(t, r, org1)
	if _, err := r.Fire(ctx, alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv1}}, 93, 90,
		event(r, org1, rule.ID, srv1, "", alert.EventFired, t0)); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, srv1, "r1", t0.Add(time.Minute), ingressDown("Ingress isn't running."))
	reconcile(t, r, srv1, "r1", t0.Add(2*time.Minute))
	if n := count(t, d, "alert_events", "rule_id = ?", "00000000-0000-0000-0000-000000000000"); n != "2" {
		t.Fatalf("stored rule-less events = %s", n)
	}

	all, err := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Limit: 10})
	if err != nil || len(all) != 3 {
		t.Fatalf("events = %+v, %v", all, err)
	}
	if all[0].RuleID != "" || all[0].Kind != alert.EventResolved || all[0].Severity != "error" ||
		all[1].RuleID != "" || all[1].Kind != alert.EventFired || all[1].Title != "Ingress isn't running." ||
		all[2].RuleID != rule.ID || all[2].Severity != "" {
		t.Fatalf("events = %+v", all)
	}
	fired, err := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, ServerID: srv1, Kind: alert.EventFired, Limit: 10})
	if err != nil || len(fired) != 2 || fired[0].RuleID != "" || fired[1].RuleID != rule.ID {
		t.Fatalf("fired on the server = %+v, %v", fired, err)
	}
	resolved, err := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, ServerID: srv1, Kind: alert.EventResolved, Limit: 10})
	if err != nil || len(resolved) != 1 || resolved[0].RuleID != "" || resolved[0].Metric != "settings.ingress" {
		t.Fatalf("resolved on the server = %+v, %v", resolved, err)
	}
	if other, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, ServerID: srv2, Limit: 10}); len(other) != 0 {
		t.Fatalf("another server's events = %+v", other)
	}
}

func TestReconcileInfoIgnored(t *testing.T) {
	r, d := newRepo(t)
	withSettings(t, d, srv1, true, "r1")
	info := command.Problem{ID: "env.unused", Section: "file", Severity: command.SeverityInfo, Message: "Env lines are no longer used."}
	if events := reconcile(t, r, srv1, "r1", t0, info); len(events) != 0 {
		t.Fatalf("info wrote %+v", events)
	}
	// A problem that turns info closes.
	reconcile(t, r, srv1, "r1", t0, ingressDown("x."))
	gone := ingressDown("x.")
	gone.Severity = command.SeverityInfo
	if events := reconcile(t, r, srv1, "r1", t0, gone); len(events) != 1 || events[0].Kind != alert.EventResolved {
		t.Fatalf("events = %+v", events)
	}
	if n := count(t, d, "server_problems", "1 = 1"); n != "0" {
		t.Fatalf("problems = %s", n)
	}
}

// Problems an agent should never send are left out, not a failure of the
// whole reconcile.
func TestReconcileSkipsUnusableProblems(t *testing.T) {
	r, d := newRepo(t)
	withSettings(t, d, srv1, true, "r1")
	long := make([]byte, 301)
	for i := range long {
		long[i] = 'a'
	}
	events := reconcile(t, r, srv1, "r1", t0,
		ingressDown("first."),
		ingressDown("the same id again."),
		command.Problem{ID: string(long), Section: "ports", Severity: command.SeverityError, Message: "x."},
		command.Problem{ID: "a", Section: "a-section-that-is-too-long", Severity: command.SeverityError, Message: "x."},
		command.Problem{ID: "b", Section: "ports", Severity: "fatal", Message: "x."},
		command.Problem{ID: "c", Section: "ports", Severity: command.SeverityError, Message: "a \x00 nul."},
		command.Problem{ID: "", Section: "ports", Severity: command.SeverityError, Message: "x."},
	)
	if len(events) != 1 || events[0].Title != "first." {
		t.Fatalf("events = %+v", events)
	}
	if n := count(t, d, "server_problems", "1 = 1"); n != "1" {
		t.Fatalf("problems = %s", n)
	}
}

func TestProblemsGoWithServer(t *testing.T) {
	r, d := newRepo(t)
	withSettings(t, d, srv1, true, "r1")
	reconcile(t, r, srv1, "r1", t0, ingressDown("x."))
	dbtest.Exec(t, d, `DELETE FROM servers WHERE server_id = ?`, srv1)
	if n := count(t, d, "server_problems", "1 = 1"); n != "0" {
		t.Fatalf("problems = %s", n)
	}
}

func TestActiveAndCountIncludeProblems(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	withSettings(t, d, srv1, true, "r1")
	rule := cpuRule(t, r, org1)
	if _, err := r.Fire(ctx, alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv1}}, 93, 90,
		event(r, org1, rule.ID, srv1, "", alert.EventFired, t0.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, srv1, "r1", t0, portsWarning())
	reconcile(t, r, srv1, "r1", t0.Add(2*time.Minute), portsWarning(), ingressDown("Ingress isn't running."))

	active, err := r.ListActive(ctx, org1)
	if err != nil || len(active) != 3 {
		t.Fatalf("active = %+v, %v", active, err)
	}
	if active[0].ProblemID != "ingress.running" || active[0].Severity != "error" || active[0].RuleID != "" ||
		active[0].TargetKind != alert.TargetServer || active[0].ServerName != "box" || active[0].Title != "Ingress isn't running." {
		t.Fatalf("newest = %+v", active[0])
	}
	if active[1].RuleID != rule.ID || active[1].ProblemID != "" || active[1].Severity != "" {
		t.Fatalf("second = %+v", active[1])
	}
	if active[2].ProblemID != "value.ports.low" || active[2].Severity != "warning" || active[2].Metric != "settings.ports" {
		t.Fatalf("oldest = %+v", active[2])
	}
	counts, err := r.CountFiring(ctx)
	if err != nil || counts[srv1] != 2 {
		t.Fatalf("counts = %v, %v (want the rule and the error)", counts, err)
	}
	if states, _ := r.FiringStates(ctx); len(states) != 1 {
		t.Fatalf("firing states = %+v", states)
	}
}

func TestProblemsOtherOrgHidden(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	withSettings(t, d, srv2, true, "r1")
	reconcile(t, r, srv2, "r1", t0, ingressDown("x."))
	reconcile(t, r, srv2, "r1", t0.Add(time.Minute))
	reconcile(t, r, srv2, "r1", t0.Add(2*time.Minute), ingressDown("x."))

	if active, _ := r.ListActive(ctx, org1); len(active) != 0 {
		t.Fatalf("org1 sees %+v", active)
	}
	if events, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org1, Limit: 10}); len(events) != 0 {
		t.Fatalf("org1's history holds %+v", events)
	}
	if events, _ := r.ListEvents(ctx, alert.EventQuery{OrgID: org2, Limit: 10}); len(events) != 3 {
		t.Fatalf("org2's history = %+v", events)
	}
	counts, _ := r.CountFiring(ctx)
	if counts[srv1] != 0 || counts[srv2] != 1 {
		t.Fatalf("counts = %v", counts)
	}
}

func TestDowngradeRemovesProblemsWithoutEvent(t *testing.T) {
	r, d := newRepo(t)
	withSettings(t, d, srv1, true, "r1")
	withSettings(t, d, srv2, true, "r1")
	reconcile(t, r, srv1, "r1", t0, ingressDown("x."), portsWarning())
	reconcile(t, r, srv2, "r1", t0, ingressDown("x."))
	// Still reported: kept.
	withSettings(t, d, srv1, true, "r1")
	if n := count(t, d, "server_problems", "server_id = ?", srv1); n != "2" {
		t.Fatalf("problems after a report with the feature = %s", n)
	}
	servers, err := serverrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	older := map[string]bool{command.FeatureSettings: true}
	if removed, err := servers.SaveCapabilities(dbtest.Ctx(t), srv1, nil, older); err != nil || !removed {
		t.Fatalf("downgrade: removed=%v err=%v", removed, err)
	}
	if n := count(t, d, "server_problems", "server_id = ?", srv1); n != "0" {
		t.Fatalf("problems after a downgrade = %s", n)
	}
	// The older agent's next connect removes nothing.
	if removed, err := servers.SaveCapabilities(dbtest.Ctx(t), srv1, nil, older); err != nil || removed {
		t.Fatalf("reconnect: removed=%v err=%v", removed, err)
	}
	if n := count(t, d, "alert_events", "server_id = ?", srv1); n != "2" {
		t.Fatalf("events after a downgrade = %s, want the two fired only", n)
	}
	if n := count(t, d, "server_problems", "server_id = ?", srv2); n != "1" {
		t.Fatalf("another server's problems = %s", n)
	}
}

// A downgrade that comes while a reconcile runs either waits for it and
// removes what it wrote, or is waited for: nothing is left over. Postgres
// only: SQLite has one connection, so the two never overlap there.
func TestDowngradeDuringReconcile(t *testing.T) {
	r, d := newRepo(t)
	if d.Driver != backend.Postgres {
		t.Skip("needs concurrent transactions (Postgres)")
	}
	withSettings(t, d, srv1, true, "r1")
	servers, err := serverrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	locked, release := make(chan struct{}), make(chan struct{})
	r.afterLock = func() {
		close(locked)
		<-release
	}
	reconciled := make(chan error, 1)
	go func() {
		_, applied, err := r.ReconcileProblems(dbtest.Ctx(t), srv1, "r1", []command.Problem{ingressDown("x.")}, t0)
		if err == nil && !applied {
			t.Error("the reconcile did not apply")
		}
		reconciled <- err
	}()
	<-locked
	downgraded := make(chan error, 1)
	go func() {
		_, err := servers.SaveCapabilities(context.Background(), srv1, nil, map[string]bool{command.FeatureSettings: true})
		downgraded <- err
	}()
	select {
	case err := <-downgraded:
		close(release)
		t.Fatalf("the downgrade did not wait for the reconcile (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-reconciled; err != nil {
		t.Fatal(err)
	}
	if err := <-downgraded; err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, "server_problems", "1 = 1"); n != "0" {
		t.Fatalf("problems left over = %s", n)
	}
	// The feature is off now: a late reconcile changes nothing.
	r.afterLock = nil
	if _, applied, err := r.ReconcileProblems(dbtest.Ctx(t), srv1, "r1", []command.Problem{ingressDown("x.")}, t0); err != nil || applied {
		t.Fatalf("after the downgrade: applied=%v err=%v", applied, err)
	}
}

// A downgrade whose transaction holds the feature row first makes a
// reconcile that starts meanwhile wait; once it commits, the reconcile
// sees the feature off and writes nothing. Postgres only.
func TestReconcileDuringDowngrade(t *testing.T) {
	r, d := newRepo(t)
	if d.Driver != backend.Postgres {
		t.Skip("needs concurrent transactions (Postgres)")
	}
	withSettings(t, d, srv1, true, "r1")
	servers, err := serverrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	downgraded := make(chan error, 1)
	go func() {
		downgraded <- d.Tx.WithTx(context.Background(), func(ctx context.Context) error {
			_, err := servers.SaveCapabilities(ctx, srv1, nil, map[string]bool{command.FeatureSettings: true})
			close(held)
			<-release
			return err
		})
	}()
	<-held
	type outcome struct {
		applied bool
		err     error
	}
	reconciled := make(chan outcome, 1)
	go func() {
		_, applied, err := r.ReconcileProblems(context.Background(), srv1, "r1", []command.Problem{ingressDown("x.")}, t0)
		reconciled <- outcome{applied, err}
	}()
	select {
	case o := <-reconciled:
		close(release)
		t.Fatalf("the reconcile did not wait for the downgrade (applied %v, err %v)", o.applied, o.err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-downgraded; err != nil {
		t.Fatal(err)
	}
	if o := <-reconciled; o.err != nil || o.applied {
		t.Fatalf("after the downgrade: applied=%v err=%v", o.applied, o.err)
	}
	if n := count(t, d, "server_problems", "1 = 1"); n != "0" {
		t.Fatalf("problems left over = %s", n)
	}
	if n := count(t, d, "alert_events", "1 = 1"); n != "0" {
		t.Fatalf("events left over = %s", n)
	}
}

// A server deleted while a reconcile holds its rows waits for it; the
// reconcile's writes never deadlock against the delete's cascade.
// Postgres only.
func TestReconcileDuringServerDelete(t *testing.T) {
	r, d := newRepo(t)
	if d.Driver != backend.Postgres {
		t.Skip("needs concurrent transactions (Postgres)")
	}
	withSettings(t, d, srv1, true, "r1")
	servers, err := serverrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	locked, release := make(chan struct{}), make(chan struct{})
	r.afterLock = func() {
		close(locked)
		<-release
	}
	reconciled := make(chan error, 1)
	go func() {
		_, _, err := r.ReconcileProblems(context.Background(), srv1, "r1", []command.Problem{ingressDown("x.")}, t0)
		reconciled <- err
	}()
	<-locked
	deleted := make(chan error, 1)
	go func() { deleted <- servers.DeleteServer(context.Background(), srv1) }()
	select {
	case err := <-deleted:
		close(release)
		t.Fatalf("the delete did not wait for the reconcile (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-reconciled; err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n := count(t, d, "server_problems", "1 = 1"); n != "0" {
		t.Fatalf("problems left over = %s", n)
	}
}

// A server deleted first leaves a reconcile that waited for it with
// nothing to apply. Postgres only.
func TestReconcileAfterServerDelete(t *testing.T) {
	r, d := newRepo(t)
	if d.Driver != backend.Postgres {
		t.Skip("needs concurrent transactions (Postgres)")
	}
	withSettings(t, d, srv1, true, "r1")
	servers, err := serverrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	deleted := make(chan error, 1)
	go func() {
		deleted <- d.Tx.WithTx(context.Background(), func(ctx context.Context) error {
			err := servers.DeleteServer(ctx, srv1)
			close(held)
			<-release
			return err
		})
	}()
	<-held
	type outcome struct {
		applied bool
		err     error
	}
	reconciled := make(chan outcome, 1)
	go func() {
		_, applied, err := r.ReconcileProblems(context.Background(), srv1, "r1", []command.Problem{ingressDown("x.")}, t0)
		reconciled <- outcome{applied, err}
	}()
	select {
	case o := <-reconciled:
		close(release)
		t.Fatalf("the reconcile did not wait for the delete (applied %v, err %v)", o.applied, o.err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if o := <-reconciled; o.err != nil || o.applied {
		t.Fatalf("after the delete: applied=%v err=%v", o.applied, o.err)
	}
	if n := count(t, d, "server_problems", "1 = 1"); n != "0" {
		t.Fatalf("problems left over = %s", n)
	}
}

// A server that left the cloud is nobody's alert: not in the directory the
// evaluator judges silence by, its late problems are not stored, and a late
// firing of another process is not shown.
func TestDisconnectedServerHasNoAlerts(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	withSettings(t, d, srv1, true, "r1")
	rule := cpuRule(t, r, org1)
	dbtest.Exec(t, d, `UPDATE servers SET disconnected_at = '2027-01-01 00:00:00' WHERE server_id = ?`, srv1)

	dir, err := r.Directory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := dir.Servers[srv1]; ok || len(dir.Servers) != 1 {
		t.Errorf("directory = %+v", dir.Servers)
	}
	if _, applied, err := r.ReconcileProblems(ctx, srv1, "r1", []command.Problem{ingressDown("x.")}, t0); err != nil || applied {
		t.Errorf("late problems: %v, %v", applied, err)
	}
	if _, err := r.Fire(ctx, alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv1}}, 93, 90,
		event(r, org1, rule.ID, srv1, "", alert.EventFired, t0)); err != nil {
		t.Fatal(err)
	}
	if active, err := r.ListActive(ctx, org1); err != nil || len(active) != 0 {
		t.Errorf("active = %+v, %v", active, err)
	}
	if counts, err := r.CountFiring(ctx); err != nil || counts[srv1] != 0 {
		t.Errorf("counts = %v, %v", counts, err)
	}
}
