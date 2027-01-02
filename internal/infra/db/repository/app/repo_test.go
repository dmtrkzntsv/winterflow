package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/pkg/logger"
)

var (
	org1, org2 = dbtest.ID(1), dbtest.ID(2)
	srv1, srv2 = dbtest.ID(11), dbtest.ID(12)
	appA, appB = dbtest.ID(21), dbtest.ID(22) // appA < appB < appC
	appC       = dbtest.ID(23)
	tmpl       = dbtest.ID(90)
)

func newRepo(t *testing.T) (*Repo, *db.DB) {
	t.Helper()
	d := dbtest.Open(t)
	// Apps reference a server row; seed one.
	dbtest.SeedServer(t, d, org1, srv1)
	r, err := New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	return r, d
}

func mustGet(t *testing.T, ctx context.Context, r *Repo, id string) model.App {
	t.Helper()
	got, err := r.GetApp(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func mustList(t *testing.T, ctx context.Context, r *Repo, serverID string) []model.App {
	t.Helper()
	got, err := r.GetApps(ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "mysql", dbtest.Log); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

// The list of a server deleted meanwhile is dropped: its row is locked first,
// and there is none.
func TestSyncAppsOfADeletedServer(t *testing.T) {
	repo, d := newRepo(t)
	if err := repo.SyncApps(dbtest.Ctx(t), srv2, []model.App{{ID: appA, Name: "a"}}, nil); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM apps`); n != "0" {
		t.Fatalf("%s apps stored", n)
	}
}

// An id no row can have names no app; Postgres would refuse the statement.
func TestAppServerOfAnyID(t *testing.T) {
	repo, _ := newRepo(t)
	for _, id := range []string{"web", "", appA} {
		if srv, err := repo.AppServer(dbtest.Ctx(t), id); srv != "" || !errors.Is(err, model.ErrAppNotFound) {
			t.Errorf("AppServer(%q) = %q, %v", id, srv, err)
		}
	}
}

func TestAppCRUDRoundTrip(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)

	a := model.App{ID: appA, ServerID: srv1, Name: "grafana", Version: "1", Icon: "chart", Color: "#123456", TemplateID: tmpl}
	if err := repo.SaveApp(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetApp(ctx, appA)
	if err != nil || got.Name != "grafana" || got.ServerID != srv1 || got.TemplateID != tmpl || got.CreatedAt.IsZero() {
		t.Fatalf("GetApp = %+v, %v", got, err)
	}

	// Upsert on conflict: same id, new name, template cleared.
	a.Name, a.TemplateID = "grafana-2", ""
	if err := repo.SaveApp(ctx, a); err != nil {
		t.Fatal(err)
	}
	got = mustGet(t, ctx, repo, appA)
	if got.Name != "grafana-2" || got.TemplateID != "" {
		t.Fatalf("upsert = %+v", got)
	}

	if err := repo.RenameApp(ctx, srv1, appA, "renamed"); err != nil {
		t.Fatal(err)
	}
	got = mustGet(t, ctx, repo, appA)
	if got.Name != "renamed" {
		t.Fatalf("renamed = %q", got.Name)
	}

	list, err := repo.GetApps(ctx, srv1)
	if err != nil || len(list) != 1 {
		t.Fatalf("GetApps = %+v, %v", list, err)
	}

	if err := repo.DeleteApp(ctx, srv1, appA); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetApp(ctx, appA); !errors.Is(err, model.ErrAppNotFound) {
		t.Fatalf("after delete err = %v", err)
	}
}

// The upsert keeps the stored created_at: only name, version, icon, color
// and template_id change.
func TestSaveAppKeepsCreatedAt(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv1, Name: "a", CreatedAt: first}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv1, Name: "b", Version: "2", Icon: "x", Color: "#ffffff", CreatedAt: first.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	got := mustGet(t, ctx, repo, appA)
	if got.ServerID != srv1 || !got.CreatedAt.Equal(first) || got.Name != "b" || got.Version != "2" || got.Icon != "x" || got.Color != "#ffffff" {
		t.Fatalf("after second save = %+v", got)
	}
}

func TestSyncAppsMirrorsAgentState(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org2, srv2)
	for _, a := range []model.App{
		{ID: appA, ServerID: srv1, Name: "keep"},
		{ID: appB, ServerID: srv1, Name: "drop"},
		{ID: appC, ServerID: srv2, Name: "other server"},
	} {
		if err := repo.SaveApp(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	newApp := dbtest.ID(24)
	// Agent reports: keep (renamed) + a new app; "drop" is gone.
	if err := repo.SyncApps(ctx, srv1, []model.App{
		{ID: appA, Name: "keep-updated"},
		{ID: newApp, Name: "brand-new"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	list, err := repo.GetApps(ctx, srv1)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, a := range list {
		names[a.ID] = a.Name
	}
	if len(list) != 2 || names[appA] != "keep-updated" || names[newApp] != "brand-new" {
		t.Fatalf("after sync: %v", names)
	}
	if other := mustList(t, ctx, repo, srv2); len(other) != 1 {
		t.Fatalf("another server's apps touched: %+v", other)
	}
}

func TestSyncAppsEmptyReportHidesAll(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	if err := repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv1, Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SyncApps(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if list := mustList(t, ctx, repo, srv1); len(list) != 0 {
		t.Fatalf("want empty after empty sync, got %v", list)
	}
}

// GetApps breaks created_at ties (second precision) by app id, so both
// databases list apps saved in the same second in the same order.
func TestGetAppsOrdersTiesByID(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	at := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{appB, appA, appC} {
		if err := repo.SaveApp(ctx, model.App{ID: id, ServerID: srv1, Name: id, Icon: "i", Color: "#000000", CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := repo.GetApps(ctx, srv1)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range list {
		got = append(got, a.ID)
	}
	if strings.Join(got, ",") != strings.Join([]string{appA, appB, appC}, ",") {
		t.Fatalf("order = %v", got)
	}
}

// created_at is stored as naive UTC "2006-01-02 15:04:05" text on SQLite
// (the Bun-era format) and read back as the same instant in UTC.
func TestCreatedAtStorage(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	at := time.Date(2026, 7, 2, 15, 4, 5, 0, time.FixedZone("UTC+3", 3*3600))
	if err := repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv1, Name: "a", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if d.Driver == backend.SQLite {
		if raw := dbtest.QueryString(t, d, `SELECT CAST(created_at AS TEXT) FROM apps`); raw != "2026-07-02 12:04:05" {
			t.Fatalf("stored created_at = %q", raw)
		}
	}
	got := mustGet(t, ctx, repo, appA)
	if !got.CreatedAt.Equal(at) || got.CreatedAt.Location() != time.UTC {
		t.Fatalf("read back %v (%v)", got.CreatedAt, got.CreatedAt.Location())
	}
}

// seedSample writes one tier-1 metric row straight into metric_samples.
func seedSample(t *testing.T, d *db.DB, serverID, appID string) {
	t.Helper()
	dbtest.Exec(t, d, `INSERT INTO metric_samples (server_id, app_id, tier, bucket_start, samples, data) VALUES (?, ?, 1, ?, 1, '{}')`,
		serverID, appID, "2026-10-11 00:00:00")
}

func samples(t *testing.T, d *db.DB, appID string) string {
	t.Helper()
	return dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM metric_samples WHERE app_id = ?`, appID)
}

func TestDeleteAppRemovesItsMetricSamples(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	for _, id := range []string{appA, appB} {
		if err := repo.SaveApp(ctx, model.App{ID: id, ServerID: srv1, Name: id}); err != nil {
			t.Fatal(err)
		}
		seedSample(t, d, srv1, id)
	}
	seedSample(t, d, srv1, "") // the server's own row

	if err := repo.DeleteApp(ctx, srv1, appA); err != nil {
		t.Fatal(err)
	}
	if got := samples(t, d, appA); got != "0" {
		t.Fatalf("deleted app keeps %s samples", got)
	}
	if samples(t, d, appB) != "1" || samples(t, d, "") != "1" {
		t.Fatal("other targets' samples touched")
	}

	// A reconcile that no longer lists appB keeps its samples until it has
	// been missing for missingKept.
	if err := repo.SyncApps(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := samples(t, d, appB); got != "1" {
		t.Fatalf("missing app has %s samples, want 1", got)
	}
	repo.now = func() time.Time { return time.Now().Add(missingKept + time.Minute) }
	if err := repo.SyncApps(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := samples(t, d, appB); got != "0" {
		t.Fatalf("expired app keeps %s samples", got)
	}
}

// An empty app id addresses no app: it must not reach the samples delete,
// where app_id = "" matches every server's own rows.
func TestDeleteAppWithEmptyIDKeepsServerSamples(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	seedSample(t, d, srv1, "")
	if err := repo.DeleteApp(ctx, srv1, ""); err != nil {
		t.Fatal(err)
	}
	if got := samples(t, d, ""); got != "1" {
		t.Fatalf("server samples after DeleteApp(\"\") = %s, want 1", got)
	}
}

// seedAlertData writes a rule plus an override, a state and an event for
// target (server, app) with raw SQL (the alert repository is another
// package).
func seedAlertData(t *testing.T, d *db.DB, orgID, ruleID, serverID, appID string) {
	t.Helper()
	dbtest.Exec(t, d, `INSERT INTO alert_rules (rule_id, organization_id, target_kind, metric, threshold, duration_minutes, enabled, created_at)
		VALUES (?, ?, 'app', 'cpu', 90, 10, TRUE, '2026-10-11 12:00:00') ON CONFLICT DO NOTHING`, ruleID, orgID)
	dbtest.Exec(t, d, `INSERT INTO alert_overrides (rule_id, server_id, app_id, disabled) VALUES (?, ?, ?, TRUE)`, ruleID, serverID, appID)
	dbtest.Exec(t, d, `INSERT INTO alert_states (rule_id, server_id, app_id, state, since) VALUES (?, ?, ?, 'firing', '2026-10-11 12:00:00')`,
		ruleID, serverID, appID)
	dbtest.Exec(t, d, `INSERT INTO alert_events (event_id, organization_id, rule_id, server_id, app_id, target_kind, metric, kind, title, message, created_at)
		VALUES (?, ?, ?, ?, ?, 'app', 'cpu', 'fired', 't', 'm', '2026-10-11 12:00:00')`, appID, orgID, ruleID, serverID, appID)
}

// The overrides that go with an app change what its organization's servers were
// sent; an app without any changes nothing.
func TestDeleteAppRaisesTheAlertsRevision(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	for _, id := range []string{appA, appB} {
		if err := repo.SaveApp(ctx, model.App{ID: id, ServerID: srv1, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	seedAlertData(t, d, org1, dbtest.ID(40), srv1, appA)
	rev := func() string {
		return dbtest.QueryString(t, d, `SELECT CAST(alerts_revision AS TEXT) FROM organizations WHERE organization_id = ?`, org1)
	}
	for _, step := range []struct{ app, want string }{{appB, "1"}, {appA, "2"}} {
		if err := repo.DeleteApp(ctx, srv1, step.app); err != nil {
			t.Fatal(err)
		}
		if got := rev(); got != step.want {
			t.Fatalf("revision after deleting %s = %s, want %s", step.app, got, step.want)
		}
	}
}

// orderQuerier records the statements that lock an app's or the organization's
// row, and fails the raise when told to.
type orderQuerier struct {
	querier
	calls     []string
	failRaise bool
}

func (q *orderQuerier) UpsertApp(ctx context.Context, db backend.DBTX, p upsertParams) (int64, error) {
	q.calls = append(q.calls, "app")
	return q.querier.UpsertApp(ctx, db, p)
}

func (q *orderQuerier) LockAppOnServer(ctx context.Context, db backend.DBTX, p lockParams) (string, error) {
	q.calls = append(q.calls, "app")
	return q.querier.LockAppOnServer(ctx, db, p)
}

func (q *orderQuerier) BumpServerAlertsRevision(ctx context.Context, db backend.DBTX, serverID string) error {
	q.calls = append(q.calls, "raise")
	if q.failRaise {
		return errors.New("no raise")
	}
	return q.querier.BumpServerAlertsRevision(ctx, db, serverID)
}

// A list that removes an expired app and takes over a moved one, both with
// overrides, raises the revision once and locks no app after the organization.
// One whose raise fails changes nothing.
func TestSyncAppsRaisesTheAlertsRevisionLast(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'second', '2026-10-11 12:00:00')`, srv2, org1)
	for _, a := range []model.App{{ID: appA, ServerID: srv1}, {ID: appB, ServerID: srv2}} {
		a.Name = a.ID
		if err := repo.SaveApp(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	seedAlertData(t, d, org1, dbtest.ID(40), srv1, appA)
	seedAlertData(t, d, org1, dbtest.ID(41), srv2, appB)
	dbtest.Exec(t, d, `UPDATE apps SET missing_since = '2026-01-01 12:00:00'`)
	repo.now = func() time.Time { return time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC) }
	state := func() string {
		return dbtest.QueryString(t, d, `SELECT CAST((SELECT alerts_revision FROM organizations WHERE organization_id = ?) AS TEXT)
			|| ' ' || CAST((SELECT COUNT(*) FROM alert_overrides) AS TEXT) || ' ' || CAST((SELECT COUNT(*) FROM apps) AS TEXT)`, org1)
	}
	q := &orderQuerier{querier: repo.q, failRaise: true}
	repo.q = q
	list := []model.App{{ID: appB, Name: "moved"}, {ID: appC, Name: "new"}}
	before := state()
	if err := repo.SyncApps(ctx, srv1, list, nil); err == nil {
		t.Fatal("the raise failed and the list was stored")
	}
	if got := state(); got != before {
		t.Fatalf("revision, overrides, apps = %s after a failed raise, want %s", got, before)
	}
	q.calls, q.failRaise = nil, false
	if err := repo.SyncApps(ctx, srv1, list, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(q.calls); slices.Index(q.calls, "raise") != n-1 {
		t.Errorf("statements = %v, want one raise, at the end", q.calls)
	}
	if got := state(); got != "2 0 2" {
		t.Errorf("revision, overrides, apps = %s, want 2 0 2", got)
	}
	// Nothing went this time.
	if err := repo.SyncApps(ctx, srv1, list, nil); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "2 0 2" {
		t.Errorf("the same list again: %s", got)
	}
}

// An app whose overrides can't be counted in the revision is not deleted.
func TestDeleteAppIsOneTransactionWithTheRaise(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	if err := repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv1, Name: "a"}); err != nil {
		t.Fatal(err)
	}
	seedAlertData(t, d, org1, dbtest.ID(40), srv1, appA)
	repo.q = &orderQuerier{querier: repo.q, failRaise: true}
	if err := repo.DeleteApp(ctx, srv1, appA); err == nil {
		t.Fatal("deleted without the raise")
	}
	mustGet(t, ctx, repo, appA)
	if n := dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM alert_overrides`); n != "1" {
		t.Fatalf("%s overrides left", n)
	}
}

func TestDeleteAppRemovesItsAlertData(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	rule := dbtest.ID(40)
	for _, id := range []string{appA, appB} {
		if err := repo.SaveApp(ctx, model.App{ID: id, ServerID: srv1, Name: id}); err != nil {
			t.Fatal(err)
		}
		seedAlertData(t, d, org1, rule, srv1, id)
	}
	alertRows := func(appID string) string {
		return dbtest.QueryString(t, d, `SELECT CAST(
			(SELECT COUNT(*) FROM alert_overrides WHERE app_id = ?) +
			(SELECT COUNT(*) FROM alert_states WHERE app_id = ?) +
			(SELECT COUNT(*) FROM alert_events WHERE app_id = ?) AS TEXT)`, appID, appID, appID)
	}
	if err := repo.DeleteApp(ctx, srv1, appA); err != nil {
		t.Fatal(err)
	}
	if got := alertRows(appA); got != "0" {
		t.Fatalf("deleted app keeps %s alert rows", got)
	}
	if got := alertRows(appB); got != "3" {
		t.Fatalf("other app's alert rows = %s, want 3", got)
	}
	if err := repo.SyncApps(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Its state goes at once (nothing would resolve it), its override and
	// history only with the app.
	states := dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM alert_states WHERE app_id = ?`, appB)
	if got := alertRows(appB); got != "2" || states != "0" {
		t.Fatalf("missing app has %s alert rows, %s states", got, states)
	}
	repo.now = func() time.Time { return time.Now().Add(missingKept + time.Minute) }
	if err := repo.SyncApps(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := alertRows(appB); got != "0" {
		t.Fatalf("expired app keeps %s alert rows", got)
	}
}

// A delete addressed to the wrong server removes nothing: not the app, its
// samples, alert data, domain rows or runs.
func TestDeleteAppOtherServer(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org2, srv2)
	if err := repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv1, Name: "a"}); err != nil {
		t.Fatal(err)
	}
	seedSample(t, d, srv1, appA)
	seedAlertData(t, d, org1, dbtest.ID(40), srv1, appA)
	dbtest.Exec(t, d, `INSERT INTO app_domains (domain, app_id, server_id, kind, updated_at) VALUES ('a.example.com', ?, ?, 'route', '2026-12-15 00:00:00')`, appA, srv1)
	dbtest.Exec(t, d, `INSERT INTO command_runs (server_id, app_id, run_id, command, service, argv, argv_truncated, run_user, workdir, variables,
		status, started_at, timeout_seconds, output_bytes, truncated, output_lost, error, started_by, started_by_user)
		VALUES (?, ?, 'run-0001', '', 'web', '[]', FALSE, '', '', '[]', 'running', 1, 300, 0, FALSE, FALSE, '', 'ui:x', '')`, srv1, appA)

	if err := repo.DeleteApp(ctx, srv2, appA); err != nil {
		t.Fatal(err)
	}
	mustGet(t, ctx, repo, appA)
	for table, want := range map[string]string{
		"metric_samples": "1", "alert_overrides": "1", "alert_states": "1", "alert_events": "1",
		"app_domains": "1", "command_runs": "1",
	} {
		if got := dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM `+table+` WHERE app_id = ?`, appA); got != want {
			t.Fatalf("%s: %s rows, want %s", table, got, want)
		}
	}
}

// A save, a sync or a rename addressed to one server never changes
// another's app.
func TestWritesOtherServer(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org2, srv2)
	if err := repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv1, Name: "a", Version: "1"}); err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func() error{
		"save": func() error { return repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv2, Name: "b"}) },
		"sync": func() error {
			return repo.SyncApps(ctx, srv2, []model.App{{ID: appA, Name: "b"}, {ID: appB, Name: "own"}}, nil)
		},
		"rename":        func() error { return repo.RenameApp(ctx, srv2, appA, "b") },
		"rename no app": func() error { return repo.RenameApp(ctx, srv1, "not-an-id", "b") },
	} {
		if err := write(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := mustGet(t, ctx, repo, appA); got.ServerID != srv1 || got.Name != "a" || got.Version != "1" {
			t.Fatalf("%s changed another server's app: %+v", name, got)
		}
	}
	if own := mustList(t, ctx, repo, srv2); len(own) != 1 || own[0].ID != appB {
		t.Fatalf("the sync's own app: %+v", own)
	}
}

func missingSince(t *testing.T, d *db.DB, appID string) string {
	t.Helper()
	return dbtest.QueryString(t, d, `SELECT COALESCE(CAST(missing_since AS TEXT), '') FROM apps WHERE app_id = ?`, appID)
}

// An app the agent stops reporting is hidden, keeps the time it went
// missing over later syncs and renames, and is back as it was with the next
// report or save; after missingKept it is deleted.
func TestSyncAppsMissingApp(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	at := func(after time.Duration) { repo.now = func() time.Time { return t0.Add(after) } }
	sync := func(apps ...model.App) {
		t.Helper()
		if err := repo.SyncApps(ctx, srv1, apps, nil); err != nil {
			t.Fatal(err)
		}
	}
	hidden := func() {
		t.Helper()
		if _, err := repo.GetApp(ctx, appA); !errors.Is(err, model.ErrAppNotFound) {
			t.Fatalf("GetApp of a missing app: %v", err)
		}
		if list := mustList(t, ctx, repo, srv1); len(list) != 0 {
			t.Fatalf("a missing app is listed: %+v", list)
		}
		// Its server is still known: its backups are no orphans.
		if srv, err := repo.AppServer(ctx, appA); err != nil || srv != srv1 {
			t.Fatalf("AppServer of a missing app = %q, %v", srv, err)
		}
	}
	a := model.App{ID: appA, ServerID: srv1, Name: "a", CreatedAt: t0.Add(-time.Hour)}
	for name, back := range map[string]func(){
		"report": func() { sync(a) },
		"save": func() {
			if err := repo.SaveApp(ctx, a); err != nil {
				t.Fatal(err)
			}
		},
	} {
		at(0)
		sync(a)
		sync()
		hidden()
		first := missingSince(t, d, appA)
		if first == "" {
			t.Fatal("no missing_since")
		}
		at(missingKept)
		sync()
		if err := repo.RenameApp(ctx, srv1, appA, "a"); err != nil {
			t.Fatal(err)
		}
		hidden()
		if got := missingSince(t, d, appA); got != first {
			t.Fatalf("missing_since moved from %s to %s", first, got)
		}
		back()
		if got := mustGet(t, ctx, repo, appA); !got.CreatedAt.Equal(a.CreatedAt) || missingSince(t, d, appA) != "" {
			t.Fatalf("%s: back as %+v", name, got)
		}
	}
	at(0)
	sync()
	at(missingKept + time.Second)
	sync()
	if n := dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM apps`); n != "0" {
		t.Fatalf("an expired app is kept (%s rows)", n)
	}
	if _, err := repo.AppServer(ctx, appA); !errors.Is(err, model.ErrAppNotFound) {
		t.Fatalf("AppServer of an expired app: %v", err)
	}
}

// An app moved to another server of the organization shows up there at
// once, without the history it had; one missing on another organization's
// server stays that server's.
func TestMissingAppMoves(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	srv3 := dbtest.ID(13)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', ?)`,
		srv3, org1, "2026-12-16 00:00:00")
	if err := repo.SaveApp(ctx, model.App{ID: appA, ServerID: srv1, Name: "a"}); err != nil {
		t.Fatal(err)
	}
	seedSample(t, d, srv1, appA)
	if err := repo.SyncApps(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := repo.SyncApps(ctx, srv2, []model.App{{ID: appA, Name: "theirs"}}, nil); err != nil {
		t.Fatal(err)
	}
	if len(mustList(t, ctx, repo, srv2)) != 0 || samples(t, d, appA) != "1" {
		t.Fatal("another organization took a missing app")
	}
	if err := repo.SyncApps(ctx, srv3, []model.App{{ID: appA, Name: "moved"}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, ctx, repo, appA); got.ServerID != srv3 || got.Name != "moved" || samples(t, d, appA) != "0" {
		t.Fatalf("moved app = %+v, %s samples", got, samples(t, d, appA))
	}
}

// seedClaim inserts a tunnel hostname claim of appID and its server's row.
func seedClaim(t *testing.T, d *db.DB, orgID, serverID, appID, hostname string) {
	t.Helper()
	dbtest.Exec(t, d, `INSERT INTO cloudflare_tunnels (server_id, org_id, want_rev, attempts, next_at) VALUES (?, ?, 3, 2, '2026-12-23 00:00:00')
		ON CONFLICT (server_id) DO NOTHING`, serverID, orgID)
	dbtest.Exec(t, d, `INSERT INTO cloudflare_hostnames (org_id, hostname, server_id, app_id, claimed_at, port, updated_at)
		VALUES (?, ?, ?, ?, '2026-12-23 00:00:00', 20001, '2026-12-23 00:00:00')`, orgID, hostname, serverID, appID)
}

// removingClaims lists the claims being removed and each server's want_rev.
func removingClaims(t *testing.T, d *db.DB) string {
	t.Helper()
	return dbtest.QueryString(t, d, `SELECT CAST(count(*) AS TEXT) FROM cloudflare_hostnames WHERE removing = TRUE`) + " " +
		dbtest.QueryString(t, d, `SELECT CAST(sum(want_rev) AS TEXT) FROM cloudflare_tunnels`)
}

func TestDeleteAppMarksClaims(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.SeedApp(t, d, appA, srv1, "a")
	seedClaim(t, d, org1, srv1, appA, "a.example.com")
	seedClaim(t, d, org1, srv1, appB, "b.example.com")
	seedClaim(t, d, org2, srv2, appA, "a.example.com")
	// Another server's delete, and an app without claims, touch nothing.
	for _, del := range [][2]string{{srv2, appC}, {srv1, appC}, {srv1, "x\x00"}} {
		if err := repo.DeleteApp(ctx, del[0], del[1]); err != nil {
			t.Fatal(err)
		}
	}
	if got := removingClaims(t, d); got != "0 6" {
		t.Fatalf("claims = %s", got)
	}
	if err := repo.DeleteApp(ctx, srv1, appA); err != nil {
		t.Fatal(err)
	}
	if got := removingClaims(t, d); got != "1 7" {
		t.Fatalf("claims = %s", got)
	}
	if got := dbtest.QueryString(t, d, `SELECT hostname || ' ' || server_id FROM cloudflare_hostnames WHERE removing = TRUE`); got != "a.example.com "+srv1 {
		t.Fatalf("marked %s", got)
	}
	if got := dbtest.QueryString(t, d, `SELECT CAST(attempts AS TEXT) FROM cloudflare_tunnels WHERE server_id = ? AND next_at IS NULL`, srv1); got != "0" {
		t.Fatalf("attempts = %s", got)
	}
	// An app the API never indexed is deleted all the same.
	if err := repo.DeleteApp(ctx, srv1, appB); err != nil {
		t.Fatal(err)
	}
	if got := removingClaims(t, d); got != "2 8" {
		t.Fatalf("claims = %s", got)
	}
}

// An app dropped after 30 days of silence, or moved, was not deleted by
// anybody: what it publishes stays.
func TestSyncAppsExpiryKeepsClaims(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedApp(t, d, appA, srv1, "a")
	seedClaim(t, d, org1, srv1, appA, "a.example.com")
	if err := repo.SyncApps(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	repo.now = func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }
	if err := repo.SyncApps(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.QueryString(t, d, `SELECT CAST(count(*) AS TEXT) FROM apps`); n != "0" {
		t.Fatalf("apps = %s", n)
	}
	if got := removingClaims(t, d); got != "0 3" {
		t.Fatalf("claims = %s", got)
	}
}

// Postgres compares ids as uuid: a delete that spells them in upper case
// deletes the app, and marks its claims. On SQLite such ids name nothing.
func TestDeleteAppOtherSpelling(t *testing.T) {
	const srv, app = "0a1b2c3d-0000-7000-8000-00000000abcd", "0a1b2c3d-0000-7000-8000-00000000abce"
	for _, ids := range [][2]string{{srv, strings.ToUpper(app)}, {strings.ToUpper(srv), app}, {strings.ToUpper(srv), strings.ToUpper(app)}} {
		d := dbtest.Open(t)
		dbtest.SeedServer(t, d, org1, srv)
		repo, err := New(d.Tx, d.Driver, dbtest.Log)
		if err != nil {
			t.Fatal(err)
		}
		dbtest.SeedApp(t, d, app, srv, "a")
		seedClaim(t, d, org1, srv, app, "a.example.com")
		seedSample(t, d, srv, app)
		if err := repo.DeleteApp(dbtest.Ctx(t), ids[0], ids[1]); err != nil {
			t.Fatal(err)
		}
		got := dbtest.QueryString(t, d, `SELECT CAST(count(*) AS TEXT) FROM apps`) + " " +
			dbtest.QueryString(t, d, `SELECT CAST(count(*) AS TEXT) FROM metric_samples`) + " " + removingClaims(t, d)
		want := "1 1 0 3"
		if d.Driver == backend.Postgres {
			want = "0 0 1 4"
		}
		if got != want {
			t.Errorf("%v: apps, samples, removing, want_rev = %s, want %s", ids, got, want)
		}
	}
}

// An app the agent has but could not read stays as it is: neither hidden nor
// deleted, its alert states kept. One hidden before is back (the agent has
// it), one the DB does not know is not made.
func TestKeptAppIsNotHidden(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	for _, id := range []string{appA, appB, appC} {
		if err := repo.SaveApp(ctx, model.App{ID: id, ServerID: srv1, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.SyncApps(ctx, srv1, []model.App{{ID: appA, Name: "a"}, {ID: appB, Name: "b"}}, nil); err != nil {
		t.Fatal(err)
	}
	// appC has been missing for longer than a missing app is kept.
	repo.now = func() time.Time { return time.Now().Add(missingKept + time.Hour) }
	unknown := dbtest.ID(25)
	if err := repo.SyncApps(ctx, srv1, []model.App{{ID: appA, Name: "a"}}, []string{appC, appB, unknown}); err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, a := range mustList(t, ctx, repo, srv1) {
		names[a.ID] = a.Name
	}
	if len(names) != 3 || names[appB] != "b" || names[appC] != appC {
		t.Fatalf("after a list that keeps two apps: %v", names)
	}
	if got := dbtest.QueryString(t, d, "SELECT CAST(COUNT(*) AS VARCHAR) FROM apps WHERE app_id = '"+unknown+"'"); got != "0" {
		t.Fatalf("an unknown app was made (%s rows)", got)
	}
}

// What the log says of apps this database can't store: each once for as long
// as it is there, and nothing on SQLite, which stores any id.
func TestSyncAppsLeavesOutIDsItCannotStore(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedServer(t, d, org2, srv2)
	ctx := dbtest.Ctx(t)
	var log bytes.Buffer
	repo.log = &logger.Logger{Logger: slog.New(slog.NewTextHandler(&log, nil))}
	bak, old := model.App{ID: appA + ".bak", Name: "bak"}, model.App{ID: "old", Name: "old"}
	a := model.App{ID: appA, Name: "a"}
	stored, lines := 3, []int{0, 0, 0, 0, 0, 0}
	if d.Driver == backend.Postgres {
		stored, lines = 1, []int{1, 0, 1, 1, 0, 1}
	}
	for i, step := range []struct {
		server string
		apps   []model.App
	}{
		{srv1, []model.App{bak, a}},
		{srv1, []model.App{bak, a}},
		{srv1, []model.App{bak, a, old}},
		{srv2, []model.App{{ID: "old", Name: "theirs"}}}, // on SQLite srv1 has it
		{srv1, []model.App{a}},
		{srv1, []model.App{a, bak}}, // back again
	} {
		log.Reset()
		if err := repo.SyncApps(ctx, step.server, step.apps, nil); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(log.String(), "can't be stored"); got != lines[i] {
			t.Errorf("step %d: %d lines, want %d: %s", i, got, lines[i], log.String())
		}
		if i == 2 && len(mustList(t, ctx, repo, srv1)) != stored {
			t.Errorf("apps = %+v", mustList(t, ctx, repo, srv1))
		}
	}
	if len(repo.leftOut[srv2]) != lines[0] {
		t.Errorf("left out = %v", repo.leftOut)
	}
	if err := repo.SyncApps(ctx, srv2, nil, nil); err != nil || len(repo.leftOut) != lines[0] {
		t.Errorf("left out = %v, %v", repo.leftOut, err)
	}
	if _, err := repo.GetApp(ctx, "no-such"); !errors.Is(err, model.ErrAppNotFound) {
		t.Errorf("an id that names nothing: %v", err)
	}
}
