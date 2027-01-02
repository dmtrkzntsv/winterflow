package commandrun

import (
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	apprepo "winterflow/internal/infra/db/repository/app"
)

var (
	org1, org2   = dbtest.ID(1), dbtest.ID(2)
	srv1, srv2   = dbtest.ID(11), dbtest.ID(12) // srv1 in org1, srv2 in org2
	srv3         = dbtest.ID(13)                // org1's second server
	appA, appB   = dbtest.ID(21), dbtest.ID(22) // on srv1
	appX         = dbtest.ID(23)                // on srv2
	appC         = dbtest.ID(24)                // on srv3
	user1, user2 = dbtest.ID(31), dbtest.ID(32) // members of org1, org2
	// t0 has nanoseconds on purpose: older agent records keep them.
	t0 = time.Date(2026, 12, 15, 10, 0, 0, 123456789, time.UTC)
)

func open(t *testing.T) (*Repo, *db.DB) {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box2', '2026-12-15 00:00:00')`, srv3, org1)
	dbtest.SeedMember(t, d, user1, org1)
	dbtest.SeedMember(t, d, user2, org2)
	dbtest.SeedApp(t, d, appA, srv1, "a")
	dbtest.SeedApp(t, d, appB, srv1, "b")
	dbtest.SeedApp(t, d, appX, srv2, "x")
	dbtest.SeedApp(t, d, appC, srv3, "c")
	r, err := New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	return r, d
}

func ms(t time.Time) time.Time { return time.UnixMilli(t.UnixMilli()).UTC() }

func live(appID, runID string, start time.Time) command.Run {
	return command.Run{
		RunID: runID, AppID: appID, Service: "web", Argv: []string{"echo", "hi"},
		Status: command.RunRunning, StartedAt: start, TimeoutSeconds: 300, StartedBy: "ui:ana@example.com",
	}
}

func ended(appID, runID string, start time.Time, status command.RunStatus) command.Run {
	r := live(appID, runID, start)
	end := start.Add(2 * time.Second)
	code := 0
	r.Status, r.EndedAt, r.ExitCode = status, &end, &code
	return r
}

func upsert(t *testing.T, r *Repo, serverID string, runs ...command.Run) {
	t.Helper()
	unknown, err := r.UpsertRuns(dbtest.Ctx(t), serverID, runs)
	if err != nil || unknown {
		t.Fatalf("UpsertRuns = %v, %v", unknown, err)
	}
}

// all lists every run user1 sees, live first, through the pages.
func all(t *testing.T, r *Repo, f port.CommandRunFilter) []port.CommandRun {
	t.Helper()
	var out []port.CommandRun
	for _, liveRuns := range []bool{true, false} {
		f.Live, f.Cursor = liveRuns, ""
		for {
			page, next, err := r.ListRuns(dbtest.Ctx(t), f)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, page...)
			if next == "" {
				break
			}
			f.Cursor = next
		}
	}
	return out
}

func one(t *testing.T, r *Repo, appID, runID string) (port.CommandRun, bool) {
	t.Helper()
	for _, run := range all(t, r, port.CommandRunFilter{UserID: user1, Limit: 100}) {
		if run.AppID == appID && run.RunID == runID {
			return run, true
		}
	}
	return port.CommandRun{}, false
}

func count(t *testing.T, d *db.DB, where string, args ...any) string {
	t.Helper()
	return dbtest.QueryString(t, d, `SELECT CAST(COUNT(*) AS TEXT) FROM command_runs WHERE `+where, args...)
}

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "mysql", dbtest.Log); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

// Every field round-trips; the agent-side ones are not stored, a secret
// variable's value never is, and times read back in milliseconds.
func TestUpsertRunsRoundTrip(t *testing.T) {
	r, _ := open(t)
	in := ended(appA, "run-0001", t0, command.RunExited)
	code := 3
	in.ExitCode = &code
	in.Command, in.User, in.Workdir, in.ArgvTruncated = "migrate", "app", "/srv", true
	in.OutputBytes, in.Truncated, in.OutputLost, in.Error = 4096, true, true, "boom"
	in.StartedByUser = "ana@example.com"
	in.Variables = []command.RunVariable{{Name: "MODE", Value: "fast"}, {Name: "PASS", Value: "leaked", Secret: true}}
	in.ContainerID, in.ExecID, in.StartFailed, in.UsesSecret = "c1", "e1", true, true
	upsert(t, r, srv1, in)

	got, ok := one(t, r, appA, "run-0001")
	if !ok {
		t.Fatal("run not stored")
	}
	want := in
	want.StartedAt = ms(in.StartedAt)
	end := ms(*in.EndedAt)
	want.EndedAt = &end
	want.Variables = []command.RunVariable{{Name: "MODE", Value: "fast"}, {Name: "PASS", Secret: true}}
	want.ContainerID, want.ExecID, want.StartFailed, want.UsesSecret = "", "", false, false
	if got.ServerID != srv1 || !reflect.DeepEqual(got.Run, want) {
		t.Fatalf("stored\n %+v\nwant\n %+v", got, want)
	}
	if got.StartedAt.Location() != time.UTC || got.EndedAt.Location() != time.UTC {
		t.Fatal("times not UTC")
	}
}

func TestUpsertRuns(t *testing.T) {
	later := t0.Add(300 * time.Millisecond) // a second start within one second
	cases := []struct {
		name     string
		stored   command.Run
		incoming command.Run
		want     command.Run
	}{
		{"ended overwrites live", live(appA, "run-r001", t0), ended(appA, "run-r001", t0, command.RunExited), ended(appA, "run-r001", t0, command.RunExited)},
		{"ended overwrites ended", ended(appA, "run-r001", t0, command.RunLost), ended(appA, "run-r001", t0, command.RunExited), ended(appA, "run-r001", t0, command.RunExited)},
		{"live changes nothing on ended", ended(appA, "run-r001", t0, command.RunExited), live(appA, "run-r001", t0), ended(appA, "run-r001", t0, command.RunExited)},
		{"live overwrites live", func() command.Run { s := live(appA, "run-r001", t0); s.Status = command.RunStarting; return s }(), live(appA, "run-r001", t0), live(appA, "run-r001", t0)},
		{"later start replaces ended", ended(appA, "run-r001", t0, command.RunExited), live(appA, "run-r001", later), live(appA, "run-r001", later)},
		{"earlier start changes nothing", live(appA, "run-r001", later), ended(appA, "run-r001", t0, command.RunExited), live(appA, "run-r001", later)},
		{"same millisecond is the same start", live(appA, "run-r001", t0), ended(appA, "run-r001", ms(t0), command.RunStopped), ended(appA, "run-r001", ms(t0), command.RunStopped)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := open(t)
			upsert(t, r, srv1, tc.stored)
			upsert(t, r, srv1, tc.incoming)
			got, ok := one(t, r, appA, "run-r001")
			if !ok {
				t.Fatal("row gone")
			}
			if got.Status != tc.want.Status || !got.StartedAt.Equal(ms(tc.want.StartedAt)) ||
				(got.EndedAt == nil) != (tc.want.EndedAt == nil) {
				t.Fatalf("got %s started %v ended %v, want %s started %v ended %v",
					got.Status, got.StartedAt, got.EndedAt, tc.want.Status, ms(tc.want.StartedAt), tc.want.EndedAt)
			}
		})
	}
}

// Lost is only concluded: an end that was seen stays, whichever record comes
// first and whether the run was known live before.
func TestLostNeverReplacesASeenEnd(t *testing.T) {
	const id = "run-r001"
	lost := ended(appA, id, t0, command.RunLost)
	lost.ExitCode = nil
	// What was stored before the two ends: nothing (a run of the history), or
	// the run while it was live.
	for name, before := range map[string][]command.Run{"historical": nil, "live": {live(appA, id, t0)}} {
		for _, seen := range []command.RunStatus{command.RunExited, command.RunStopped, command.RunTimedOut} {
			for order, records := range map[string][]command.Run{
				"lost last":  {ended(appA, id, t0, seen), lost},
				"lost first": {lost, ended(appA, id, t0, seen)},
			} {
				t.Run(name+" "+string(seen)+" "+order, func(t *testing.T) {
					r, _ := open(t)
					for _, run := range append(append([]command.Run{}, before...), records...) {
						upsert(t, r, srv1, run)
					}
					if got, ok := one(t, r, appA, id); !ok || got.Status != seen || got.ExitCode == nil {
						t.Fatalf("stored %+v, want %s", got.Run, seen)
					}
				})
			}
		}
	}
	t.Run("lost by the API's own conclusion", func(t *testing.T) {
		r, _ := open(t)
		upsert(t, r, srv1, live(appA, id, t0))
		key := []command.RunKey{{AppID: appA, RunID: id, StartedAt: t0}}
		for _, want := range []command.RunStatus{command.RunLost, command.RunExited, command.RunExited} {
			if want == command.RunExited {
				upsert(t, r, srv1, ended(appA, id, t0, want))
			}
			if err := r.MarkLost(dbtest.Ctx(t), srv1, key, t0.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if got, _ := one(t, r, appA, id); got.Status != want || (want == command.RunExited && got.Error != "") {
				t.Fatalf("stored %+v, want %s", got.Run, want)
			}
		}
	})
	t.Run("a later start is another run", func(t *testing.T) {
		r, _ := open(t)
		upsert(t, r, srv1, ended(appA, id, t0, command.RunExited))
		upsert(t, r, srv1, ended(appA, id, t0.Add(time.Minute), command.RunLost))
		if got, _ := one(t, r, appA, id); got.Status != command.RunLost {
			t.Fatalf("stored %+v, want the later run", got.Run)
		}
	})
}

// A record an agent already holds with a NUL byte is stored cleaned (Postgres
// refuses the byte, which would fail the whole page), its long user and
// workdir cut; one with a run id or status no agent makes is dropped. Neither
// fails the call nor reads as an unknown app.
func TestUpsertRunsCleansAgentText(t *testing.T) {
	r, d := open(t)
	dirty := ended(appA, "run-dirty1", t0, command.RunExited)
	dirty.Command, dirty.Service, dirty.Argv = "mi\x00grate", "we\x00b", []string{"ec\x00ho", "hi\x00"}
	dirty.User = "a\x00" + strings.Repeat("u", 5000)
	dirty.Workdir = "/" + strings.Repeat("\u00e9", 3000) // 6001 bytes
	dirty.Error, dirty.StartedBy, dirty.StartedByUser = "bo\x00om", "ui:\x00ana", "ana\x00@example.com"
	dirty.Variables = []command.RunVariable{{Name: "MO\x00DE", Value: "fa\x00st"}, {Name: "PA\x00SS", Value: "x", Secret: true}}
	badID := live(appA, "../bad", t0)
	badStatus := live(appA, "run-badst1", t0)
	badStatus.Status = "weird"
	good := live(appB, "run-good01", t0)
	upsert(t, r, srv1, dirty, badID, badStatus, good)

	if got := count(t, d, "1 = 1"); got != "2" {
		t.Fatalf("%s rows stored, want 2", got)
	}
	if _, ok := one(t, r, appB, "run-good01"); !ok {
		t.Fatal("the good record was not stored")
	}
	got, ok := one(t, r, appA, "run-dirty1")
	if !ok {
		t.Fatal("the cleaned record was not stored")
	}
	want := []string{got.Command, got.Service, got.Argv[0], got.Argv[1], got.Error, got.StartedBy, got.StartedByUser,
		got.Variables[0].Name, got.Variables[0].Value, got.Variables[1].Name}
	if !reflect.DeepEqual(want, []string{"migrate", "web", "echo", "hi", "boom", "ui:ana", "ana@example.com", "MODE", "fast", "PASS"}) {
		t.Fatalf("cleaned fields = %q", want)
	}
	if got.Variables[1].Value != "" {
		t.Fatal("a secret variable kept a value")
	}
	if got.User != "a"+strings.Repeat("u", 4095) {
		t.Fatalf("user is %d bytes, want 4096 without the NUL", len(got.User))
	}
	if len(got.Workdir) != 4095 || !utf8.ValidString(got.Workdir) || got.Workdir != "/"+strings.Repeat("\u00e9", 2047) {
		t.Fatalf("workdir is %d bytes (valid UTF-8 %v), want 4095 cut on a character", len(got.Workdir), utf8.ValidString(got.Workdir))
	}
}

func TestUpsertRunsUnknownApp(t *testing.T) {
	r, d := open(t)
	ctx := dbtest.Ctx(t)
	unknown, err := r.UpsertRuns(ctx, srv1, []command.Run{
		live(dbtest.ID(99), "run-unknown", t0), // no such app
		live(appX, "run-othr", t0),             // srv2's app
		live("not-a-uuid", "run-bad1", t0),
		live(appA, "run-kept", t0),
	})
	if err != nil || !unknown {
		t.Fatalf("UpsertRuns = %v, %v; want unknownApp", unknown, err)
	}
	if got := count(t, d, "1 = 1"); got != "1" {
		t.Fatalf("%s rows stored, want 1", got)
	}
	if _, ok := one(t, r, appA, "run-kept"); !ok {
		t.Fatal("the known app's run was dropped")
	}

	// A late event of an app deleted a moment ago brings nothing back.
	apps, err := apprepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	if err := apps.DeleteApp(ctx, srv1, appB); err != nil {
		t.Fatal(err)
	}
	unknown, err = r.UpsertRuns(ctx, srv1, []command.Run{ended(appB, "run-late", t0, command.RunExited)})
	if err != nil || !unknown {
		t.Fatalf("late event = %v, %v", unknown, err)
	}
	if got := count(t, d, "app_id = ?", appB); got != "0" {
		t.Fatalf("deleted app has %s rows", got)
	}
}

func TestRunsDeletedWithApp(t *testing.T) {
	seed := func(t *testing.T) (*Repo, *db.DB, *apprepo.Repo) {
		r, d := open(t)
		upsert(t, r, srv1, live(appA, "run-r00a", t0), ended(appB, "run-r00b", t0, command.RunExited))
		apps, err := apprepo.New(d.Tx, d.Driver, dbtest.Log)
		if err != nil {
			t.Fatal(err)
		}
		return r, d, apps
	}
	t.Run("DeleteApp", func(t *testing.T) {
		_, d, apps := seed(t)
		if err := apps.DeleteApp(dbtest.Ctx(t), srv1, appA); err != nil {
			t.Fatal(err)
		}
		if count(t, d, "app_id = ?", appA) != "0" || count(t, d, "app_id = ?", appB) != "1" {
			t.Fatal("runs not removed with their app only")
		}
	})
	t.Run("SyncApps", func(t *testing.T) {
		// An app its agent no longer reports is hidden with its runs, and
		// both come back with it. Runs are still stored and ended meanwhile.
		r, _, apps := seed(t)
		sync := func(reported ...model.App) {
			t.Helper()
			if err := apps.SyncApps(dbtest.Ctx(t), srv1, reported, nil); err != nil {
				t.Fatal(err)
			}
		}
		shown := func() (n int) {
			t.Helper()
			for _, f := range []port.CommandRunFilter{{}, {Live: true}, {AppID: appA}, {AppID: appA, Live: true}} {
				f.UserID, f.Limit = user1, 100
				for _, run := range all(t, r, f) {
					if run.AppID == appA {
						n++
					}
				}
			}
			return n
		}
		a, b := model.App{ID: appA, Name: "a"}, model.App{ID: appB, Name: "b"}
		before := shown()
		sync(b)
		if n := shown(); before == 0 || n != 0 {
			t.Fatalf("a missing app's runs: %d shown, %d before", n, before)
		}
		if _, ok := one(t, r, appB, "run-r00b"); !ok {
			t.Fatal("another app's run is hidden")
		}
		if keys, err := r.LiveRuns(dbtest.Ctx(t), srv1); err != nil || len(keys) != 1 {
			t.Fatalf("live runs of a missing app: %v %v", keys, err)
		}
		if err := r.MarkLost(dbtest.Ctx(t), srv1, []command.RunKey{{AppID: appA, RunID: "run-r00a", StartedAt: t0}}, t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		sync(a, b)
		if got, ok := one(t, r, appA, "run-r00a"); !ok || got.Status != command.RunLost {
			t.Fatalf("the run did not come back: %+v %v", got, ok)
		}
	})
	t.Run("server", func(t *testing.T) {
		_, d, _ := seed(t)
		dbtest.Exec(t, d, `DELETE FROM servers WHERE server_id = ?`, srv1)
		if got := count(t, d, "1 = 1"); got != "0" {
			t.Fatalf("%s runs outlive their server", got)
		}
	})
}

func TestMarkLost(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	upsert(t, r, srv1, live(appA, "run-r001", t0), live(appA, "run-r002", t0), live(appA, "run-r003", t0),
		ended(appA, "run-r004", t0, command.RunExited), live(appB, "run-r005", t0))
	at := t0.Add(time.Minute)
	err := r.MarkLost(ctx, srv1, []command.RunKey{
		{AppID: appA, RunID: "run-r001", StartedAt: t0},                             // nanoseconds: still the same start
		{AppID: appA, RunID: "run-r002", StartedAt: t0.Add(time.Millisecond)},       // another start
		{AppID: appA, RunID: "run-r004", StartedAt: t0},                             // ended already
		{AppID: dbtest.ID(99), RunID: "run-r006", StartedAt: t0},                    // unknown app
		{AppID: "not-a-uuid", RunID: "run-r007", StartedAt: t0},                     // not an app id
		{AppID: appX, RunID: "run-r008", StartedAt: t0},                             // another server's app
		{AppID: appB, RunID: "run-r005", StartedAt: time.UnixMilli(t0.UnixMilli())}, // milliseconds
	}, at)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		app, run string
		lost     bool
	}{{appA, "run-r001", true}, {appA, "run-r002", false}, {appA, "run-r003", false}, {appA, "run-r004", false}, {appB, "run-r005", true}} {
		got, _ := one(t, r, c.app, c.run)
		isLost := got.Status == command.RunLost
		if isLost != c.lost {
			t.Fatalf("%s lost = %v, want %v (%+v)", c.run, isLost, c.lost, got)
		}
		if c.lost && (got.EndedAt == nil || !got.EndedAt.Equal(ms(at)) ||
			got.Error != "the agent no longer knows this run; its end was not seen") {
			t.Fatalf("%s = %+v", c.run, got)
		}
	}
	if got, _ := one(t, r, appA, "run-r004"); got.Status != command.RunExited || got.Error != "" {
		t.Fatalf("ended run touched: %+v", got)
	}

	keys, err := r.LiveRuns(ctx, srv1)
	if err != nil {
		t.Fatal(err)
	}
	want := []command.RunKey{{AppID: appA, RunID: "run-r002", StartedAt: ms(t0)}, {AppID: appA, RunID: "run-r003", StartedAt: ms(t0)}}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("LiveRuns = %+v, want %+v", keys, want)
	}
}

func batch(appID string, from, n int, status command.RunStatus) []command.Run {
	runs := make([]command.Run, n)
	for i := range runs {
		k := from + i
		start := t0.Add(time.Duration(k) * time.Second)
		if status == command.RunRunning {
			runs[i] = live(appID, fmt.Sprintf("run-%05d", k), start)
		} else {
			runs[i] = ended(appID, fmt.Sprintf("run-%05d", k), start, status)
		}
	}
	return runs
}

func TestPruneRuns(t *testing.T) {
	r, d := open(t)
	ctx := dbtest.Ctx(t)
	upsert(t, r, srv1, batch(appA, 0, keepEnded, command.RunExited)...)
	upsert(t, r, srv1, batch(appB, 0, 3, command.RunExited)...)
	upsert(t, r, srv1, batch(appA, keepEnded, 2, command.RunRunning)...) // two live runs
	if got := count(t, d, "app_id = ? AND ended_at IS NOT NULL", appA); got != fmt.Sprint(keepEnded) {
		t.Fatalf("ended = %s", got)
	}

	// An ended batch prunes the oldest ended run.
	upsert(t, r, srv1, batch(appA, keepEnded, 1, command.RunExited)...)
	if got := count(t, d, "app_id = ? AND ended_at IS NOT NULL", appA); got != fmt.Sprint(keepEnded) {
		t.Fatalf("after an ended batch: %s ended", got)
	}
	if count(t, d, "app_id = ? AND run_id = 'run-00000'", appA) != "0" {
		t.Fatal("the oldest run was kept")
	}

	// So does MarkLost.
	if err := r.MarkLost(ctx, srv1, []command.RunKey{{AppID: appA, RunID: fmt.Sprintf("run-%05d", keepEnded+1), StartedAt: t0.Add(time.Duration(keepEnded+1) * time.Second)}}, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := count(t, d, "app_id = ? AND ended_at IS NOT NULL", appA); got != fmt.Sprint(keepEnded) {
		t.Fatalf("after MarkLost: %s ended", got)
	}
	if count(t, d, "app_id = ? AND run_id = 'run-00001'", appA) != "0" {
		t.Fatal("the oldest run was kept after MarkLost")
	}
	if got := count(t, d, "app_id = ?", appB); got != "3" {
		t.Fatalf("another app pruned: %s", got)
	}
}

// Two transactions ending different runs of an app that holds 999 ended
// runs: the app row lock serializes them, so the second prunes what the
// first added. Without it both would count 1000 and keep 1001.
func TestPruneRunsConcurrent(t *testing.T) {
	if dbtest.Driver(t) != backend.Postgres {
		t.Skip("Postgres only: SQLite runs one transaction at a time")
	}
	r, d := open(t)
	ctx := dbtest.Ctx(t)
	upsert(t, r, srv1, batch(appA, 0, keepEnded-1, command.RunExited)...)
	upsert(t, r, srv1, batch(appA, keepEnded-1, 2, command.RunRunning)...)

	// Hold both runs' rows so the writers wait at their upsert, then let
	// them go together.
	blocker, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx, `SELECT run_id FROM command_runs WHERE app_id = $1 AND ended_at IS NULL FOR UPDATE`, appA); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, run := range batch(appA, keepEnded-1, 2, command.RunExited) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = r.UpsertRuns(ctx, srv1, []command.Run{run})
		}()
	}
	time.Sleep(300 * time.Millisecond)
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if got := count(t, d, "app_id = ? AND ended_at IS NOT NULL", appA); got != fmt.Sprint(keepEnded) {
		t.Fatalf("ended = %s, want %d", got, keepEnded)
	}
}

func TestListRuns(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	// Runs share one start across apps and servers, ended and live.
	later := t0.Add(time.Hour)
	upsert(t, r, srv1, ended(appA, "run-same-1", t0, command.RunExited), ended(appA, "run-same-2", t0, command.RunExited),
		ended(appA, "run-same-0", t0, command.RunExited), ended(appB, "run-same-3", t0, command.RunExited),
		live(appA, "run-live-1", later), live(appA, "run-live-0", later), live(appB, "run-live-2", later),
		ended(appA, "run-old-1", t0.Add(-time.Hour), command.RunExited))
	upsert(t, r, srv3, ended(appC, "run-same-4", t0, command.RunExited), ended(appC, "run-same-5", t0, command.RunExited),
		live(appC, "run-live-3", later))
	upsert(t, r, srv2, ended(appX, "other-org", t0, command.RunExited), live(appX, "other-live", t0))

	ids := func(runs []port.CommandRun) []string {
		var out []string
		for _, run := range runs {
			out = append(out, run.RunID)
		}
		return out
	}
	// list reads every page at the given size: each row exactly once, in
	// order, across page borders.
	list := func(f port.CommandRunFilter, size int) []string {
		t.Helper()
		f.Limit = size
		var got []port.CommandRun
		for pages := 0; ; pages++ {
			if pages > 20 {
				t.Fatalf("%+v: cursor does not advance", f)
			}
			page, next, err := r.ListRuns(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) > size {
				t.Fatalf("page of %d", len(page))
			}
			got = append(got, page...)
			if next == "" {
				break
			}
			f.Cursor = next
		}
		return ids(got)
	}

	// Order: started_at, server_id, app_id, run_id, all descending.
	for _, c := range []struct {
		name string
		f    port.CommandRunFilter
		want []string
	}{
		{"ended", port.CommandRunFilter{UserID: user1}, []string{"run-same-5", "run-same-4", "run-same-3", "run-same-2", "run-same-1", "run-same-0", "run-old-1"}},
		{"live", port.CommandRunFilter{UserID: user1, Live: true}, []string{"run-live-3", "run-live-2", "run-live-1", "run-live-0"}},
		{"server", port.CommandRunFilter{UserID: user1, ServerID: srv3}, []string{"run-same-5", "run-same-4"}},
		{"server live", port.CommandRunFilter{UserID: user1, ServerID: srv1, Live: true}, []string{"run-live-2", "run-live-1", "run-live-0"}},
		{"app", port.CommandRunFilter{UserID: user1, AppID: appB}, []string{"run-same-3"}},
		{"app live", port.CommandRunFilter{UserID: user1, AppID: appA, Live: true}, []string{"run-live-1", "run-live-0"}},
		{"server and app", port.CommandRunFilter{UserID: user1, ServerID: srv1, AppID: appA}, []string{"run-same-2", "run-same-1", "run-same-0", "run-old-1"}},
		{"app on another server", port.CommandRunFilter{UserID: user1, ServerID: srv3, AppID: appA}, nil},
		{"unknown app", port.CommandRunFilter{UserID: user1, AppID: dbtest.ID(98)}, nil},
		{"another org's server", port.CommandRunFilter{UserID: user1, ServerID: srv2}, nil},
		{"another org's app", port.CommandRunFilter{UserID: user1, AppID: appX}, nil},
		{"another org's app live", port.CommandRunFilter{UserID: user1, AppID: appX, Live: true}, nil},
		{"not an id", port.CommandRunFilter{UserID: user1, ServerID: "nope"}, nil},
		{"other org", port.CommandRunFilter{UserID: user2}, []string{"other-org"}},
		{"other org live", port.CommandRunFilter{UserID: user2, Live: true}, []string{"other-live"}},
		{"no member", port.CommandRunFilter{UserID: dbtest.ID(77)}, nil},
	} {
		for _, size := range []int{1, 2, 50} {
			if got := list(c.f, size); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("%s (pages of %d) = %v, want %v", c.name, size, got, c.want)
			}
		}
	}

	// A cursor from the all-apps order still bounds one app's page: after
	// same-3 (appB) at t0, appA's runs at t0 come next.
	page, next, err := r.ListRuns(ctx, port.CommandRunFilter{UserID: user1, Limit: 3})
	if err != nil || next == "" || !reflect.DeepEqual(ids(page), []string{"run-same-5", "run-same-4", "run-same-3"}) {
		t.Fatalf("first page = %v, %q, %v", ids(page), next, err)
	}
	for _, c := range []struct {
		app  string
		want []string
	}{{appA, []string{"run-same-2", "run-same-1", "run-same-0", "run-old-1"}}, {appB, nil}, {appC, nil}} {
		got, _, err := r.ListRuns(ctx, port.CommandRunFilter{UserID: user1, AppID: c.app, Cursor: next, Limit: 50})
		if err != nil || !reflect.DeepEqual(ids(got), c.want) {
			t.Fatalf("app %s after the cursor = %v, %v; want %v", c.app, ids(got), err, c.want)
		}
	}

	bad := []string{
		"%%%",
		base64.RawURLEncoding.EncodeToString([]byte("garbage")),
		base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`[1,%q,%q]`, srv1, appA))),
		base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`[1,%q,%q,""]`, srv1, appA))),
	}
	if dbtest.Driver(t) == backend.Postgres {
		// Ids compared as uuid: anything else is refused, not a database error.
		bad = append(bad, base64.RawURLEncoding.EncodeToString([]byte(`[1,"nope","nope","r"]`)))
	}
	for _, c := range bad {
		if _, _, err := r.ListRuns(ctx, port.CommandRunFilter{UserID: user1, Cursor: c}); !errors.Is(err, model.ErrRejected) {
			t.Fatalf("cursor %q: %v", c, err)
		}
	}
	if _, _, err := r.ListRuns(ctx, port.CommandRunFilter{}); err == nil {
		t.Fatal("no user: listed")
	}
}

// A server that left the cloud gets no runs any more, and its stored ones
// stay as they are.
func TestUpsertRunsOfAServerThatLeft(t *testing.T) {
	r, d := open(t)
	upsert(t, r, srv1, live(appA, "run-0001", t0))
	dbtest.Exec(t, d, `UPDATE servers SET disconnected_at = '2027-01-01 00:00:00' WHERE server_id = ?`, srv1)
	if _, err := r.UpsertRuns(dbtest.Ctx(t), srv1, []command.Run{
		ended(appA, "run-0001", t0, command.RunExited), live(appB, "run-0002", t0)}); err != nil {
		t.Fatal(err)
	}
	if got := count(t, d, "ended_at IS NULL"); got != "1" || count(t, d, "1 = 1") != "1" {
		t.Fatalf("%s live runs of %s", got, count(t, d, "1 = 1"))
	}
}
