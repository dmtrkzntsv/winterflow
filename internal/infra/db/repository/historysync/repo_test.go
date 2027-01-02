package historysync

import (
	"errors"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
)

var (
	org, srv, other = dbtest.ID(1), dbtest.ID(11), dbtest.ID(12)
	enrolled        = time.Date(2026, 12, 30, 8, 7, 6, 0, time.UTC)
)

func open(t *testing.T) (*Repo, *db.DB) {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.SeedOrg(t, d, org)
	for _, id := range []string{srv, other} {
		dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', '2026-12-30 08:07:06')`, id, org)
	}
	r, err := New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	return r, d
}

func check(t *testing.T, r *Repo, serverID string, metrics, runs time.Time) {
	t.Helper()
	got, err := r.Get(dbtest.Ctx(t), serverID)
	if err != nil {
		t.Fatal(err)
	}
	if want := (port.HistorySync{Metrics: metrics, Runs: runs, Day: got.Day, Enrolled: enrolled}); got != want {
		t.Errorf("times = %v, want %v", got, want)
	}
}

func advance(t *testing.T, r *Repo, serverID, kind string, to time.Time) {
	t.Helper()
	if err := r.Advance(dbtest.Ctx(t), serverID, kind, to); err != nil {
		t.Fatal(err)
	}
}

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "oracle"); err == nil {
		t.Fatal("no error")
	}
}

// Milliseconds of today are beyond 32 bits.
func TestSyncTimesHoldToday(t *testing.T) {
	r, _ := open(t)
	today := time.Date(2027, 1, 1, 21, 22, 23, 456789012, time.UTC)
	ms := time.Date(2027, 1, 1, 21, 22, 23, 456000000, time.UTC)
	advance(t, r, srv, port.HistoryMetrics, today)
	check(t, r, srv, ms, enrolled)
	advance(t, r, srv, port.HistoryRuns, today.Add(time.Second))
	check(t, r, srv, ms, ms.Add(time.Second))
	check(t, r, other, enrolled, enrolled)
}

func TestAdvanceNeverGoesBack(t *testing.T) {
	r, d := open(t)
	// A server starts at its enrollment, also when it is told an earlier time.
	check(t, r, srv, enrolled, enrolled)
	advance(t, r, srv, port.HistoryRuns, enrolled.Add(-time.Hour))
	check(t, r, srv, enrolled, enrolled)

	later := enrolled.Add(24 * time.Hour)
	for _, kind := range []string{port.HistoryMetrics, port.HistoryRuns} {
		advance(t, r, srv, kind, later)
		advance(t, r, srv, kind, later.Add(-time.Millisecond))
	}
	check(t, r, srv, later, later)
	advance(t, r, srv, port.HistoryMetrics, later.Add(time.Millisecond))
	check(t, r, srv, later.Add(time.Millisecond), later)

	day := func() time.Time {
		got, err := r.Get(dbtest.Ctx(t), srv)
		if err != nil {
			t.Fatal(err)
		}
		return got.Day
	}
	if got := day(); !got.Equal(enrolled) {
		t.Errorf("the last day was asked for at %v, want the enrollment", got)
	}
	advance(t, r, srv, port.HistoryDay, later)
	advance(t, r, srv, port.HistoryDay, enrolled)
	if got := day(); !got.Equal(later) {
		t.Errorf("the last day was asked for at %v, want %v", got, later)
	}
	check(t, r, srv, later.Add(time.Millisecond), later)

	if err := r.Advance(dbtest.Ctx(t), srv, "alerts", later); err == nil {
		t.Error("an unknown kind is accepted")
	}

	// A server deleted meanwhile has no times and is no failure to advance.
	dbtest.Exec(t, d, `DELETE FROM servers WHERE server_id = ?`, srv)
	advance(t, r, srv, port.HistoryMetrics, later)
	if _, err := r.Get(dbtest.Ctx(t), srv); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("Get of a deleted server: %v", err)
	}
	if n := dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM server_history_sync`); n != "0" {
		t.Errorf("%s rows left", n)
	}
}
