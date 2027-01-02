package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	commandrunrepo "winterflow/internal/infra/db/repository/commandrun"
	metricrepo "winterflow/internal/infra/db/repository/metric"
	"winterflow/internal/infra/transport/grpc/proto"
)

var (
	histOrg, histSrv, histOther = dbtest.ID(1), dbtest.ID(11), dbtest.ID(12)
	histA, histB                = dbtest.ID(21), dbtest.ID(22)
	// histDay starts a bucket of every tier.
	histDay = time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
)

// historyEnv is a dispatcher that answers from a database, as a connected
// server's does.
type historyEnv struct {
	t       *testing.T
	d       *Dispatcher
	db      *db.DB
	metrics *metricrepo.Repo
	runs    *commandrunrepo.Repo
	now     time.Time
}

func newHistoryEnv(t *testing.T, now time.Time) *historyEnv {
	t.Helper()
	conn := dbtest.Open(t)
	dbtest.SeedServer(t, conn, histOrg, histSrv)
	dbtest.SeedServer(t, conn, dbtest.ID(2), histOther)
	dbtest.SeedApp(t, conn, histA, histSrv, "a")
	dbtest.SeedApp(t, conn, histB, histSrv, "b")
	e := &historyEnv{t: t, d: newTestDispatcher(t), db: conn, now: now}
	var err error
	if e.metrics, err = metricrepo.New(conn.Tx, conn.Driver, dbtest.Log); err != nil {
		t.Fatal(err)
	}
	if e.runs, err = commandrunrepo.New(conn.Tx, conn.Driver, dbtest.Log); err != nil {
		t.Fatal(err)
	}
	e.d.history.now = func() time.Time { return e.now }
	e.d.SetHistory(NewHistorySource(histSrv, e.metrics, e.runs))
	return e
}

func (e *historyEnv) put(serverID, appID string, tier metrics.Tier, start time.Time, samples int, data string) {
	e.t.Helper()
	dbtest.Exec(e.t, e.db, `INSERT INTO metric_samples (server_id, app_id, tier, bucket_start, samples, data) VALUES (?, ?, ?, ?, ?, ?)`,
		serverID, appID, int(tier), start.UTC().Format("2006-01-02 15:04:05"), samples, data)
}

func (e *historyEnv) putRuns(runs ...command.Run) {
	e.t.Helper()
	if unknown, err := e.runs.UpsertRuns(dbtest.Ctx(e.t), histSrv, runs); err != nil || unknown {
		e.t.Fatalf("UpsertRuns = %v, %v", unknown, err)
	}
}

func endedRun(appID, runID string, start, end time.Time) command.Run {
	code := 0
	return command.Run{RunID: runID, AppID: appID, Service: "web", Argv: []string{"true"}, Status: command.RunExited,
		ExitCode: &code, StartedAt: start, EndedAt: &end, TimeoutSeconds: 300, StartedBy: "ui:ana@example.com"}
}

func (e *historyEnv) send(in command.HistoryRequest) *proto.ResponseEnvelope {
	e.t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.d.Dispatch(context.Background(), envelope(string(command.TypeHistoryList), raw))
}

func (e *historyEnv) page(in command.HistoryRequest) command.HistoryResponse {
	e.t.Helper()
	resp := e.send(in)
	if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		e.t.Fatalf("history.list %+v: %s", in, resp.Base.Detail)
	}
	var out command.HistoryResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		e.t.Fatal(err)
	}
	if len(resp.Payload) > historyPageMax && len(out.Rows)+len(out.Runs) > 1 {
		e.t.Errorf("a page of %d bytes, at most %d allowed", len(resp.Payload), historyPageMax)
	}
	return out
}

// read asks for every page, as an API does.
func (e *historyEnv) read(in command.HistoryRequest) (rows []command.HistoryRow, runs []command.Run, pages int) {
	e.t.Helper()
	for {
		out := e.page(in)
		rows, runs, pages = append(rows, out.Rows...), append(runs, out.Runs...), pages+1
		if out.NextCursor == "" {
			return rows, runs, pages
		}
		if out.NextCursor == in.Cursor || pages > 5000 {
			e.t.Fatal("the cursor does not move")
		}
		in.Through, in.Cursor = out.Through, out.NextCursor
	}
}

func rowKey(r command.HistoryRow) string {
	return fmt.Sprintf("%d %s %s", r.Tier, time.UnixMilli(r.Start).UTC().Format("2006-01-02 15:04:05"), r.AppID)
}

func rowKeys(rows []command.HistoryRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, rowKey(r))
	}
	return out
}

func runIDs(runs []command.Run) []string {
	out := []string{}
	for _, r := range runs {
		out = append(out, r.RunID)
	}
	return out
}

func pagesOf(t *testing.T, size int) {
	t.Helper()
	saved := historyPageMax
	historyPageMax = size
	t.Cleanup(func() { historyPageMax = saved })
}

// Rows of every tier, more than one read and one page take: each comes once, in
// order, as it is stored and as the API stores it.
func TestHistoryPagesEverythingOnce(t *testing.T) {
	for name, c := range map[string]struct {
		pageMax, sensors, minPages int
	}{
		// 1 MiB, by the rows of a server with many sensors.
		"full pages": {1 << 20, 40, 3},
		// One page of more rows than one read takes.
		"several reads": {1 << 20, 0, 1},
		// A few rows each: pages end within a minute's rows and at a tier's end.
		"small pages": {2000, 0, 80},
		// Not even one row fits, and still every page has one.
		"a row per page": {historyPageRoom + 1, 0, 1000},
	} {
		t.Run(name, func(t *testing.T) {
			pagesOf(t, c.pageMax)
			now := histDay.Add(30 * time.Hour)
			e := newHistoryEnv(t, now)
			sensors := ""
			for i := range c.sensors {
				name := fmt.Sprintf("%snct6798_systin_%d", metrics.TempPrefix, i)
				sensors += fmt.Sprintf(`,"%s":41.53125,"%s%s":43.0625`, name, name, metrics.MaxSuffix)
			}
			want := []string{}
			since := histDay.Add(24 * time.Hour)
			for _, tier := range metrics.Tiers {
				for i := range min(int(6*time.Hour/tier.Duration()), 350) {
					start := since.Add(time.Duration(i) * tier.Duration())
					if start.Add(tier.Duration()).After(now.Add(-historyLag)) {
						break // not closed yet
					}
					for _, app := range []string{"", histA, histB} {
						e.put(histSrv, app, tier, start, int(tier), fmt.Sprintf(`{"cpu":%d.5,"mem_used":1%s}`, i, sensors))
						want = append(want, rowKey(command.HistoryRow{Tier: int(tier), Start: start.UnixMilli(), AppID: app}))
					}
				}
			}
			// Another server's, a deleted app's, and a hidden one's.
			e.put(histOther, "", metrics.Tier1, since, 1, `{"cpu":1}`)
			e.put(histSrv, dbtest.ID(29), metrics.Tier1, since, 1, `{"cpu":1}`)
			dbtest.SeedApp(t, e.db, dbtest.ID(23), histSrv, "hidden")
			dbtest.Exec(t, e.db, `UPDATE apps SET missing_since = '2026-12-30 00:00:00' WHERE app_id = ?`, dbtest.ID(23))
			e.put(histSrv, dbtest.ID(23), metrics.Tier1, since, 1, `{"cpu":1}`)
			// And rows nobody can read: no page may stop at them.
			e.put(histSrv, "", metrics.Tier1, since.Add(-time.Minute), 1, `{"cpu":`)
			e.put(histSrv, histB, metrics.Tier20, since.Add(6*time.Hour-20*time.Minute), 1, `{}`)
			want = slices.DeleteFunc(want, func(k string) bool {
				return k == rowKey(command.HistoryRow{Tier: 20, Start: since.Add(6*time.Hour - 20*time.Minute).UnixMilli(), AppID: histB})
			})

			rows, _, pages := e.read(command.HistoryRequest{Kind: command.HistoryMetrics, Since: since.Add(-time.Minute).UnixMilli()})
			if got := rowKeys(rows); !slices.Equal(got, want) {
				t.Fatalf("%d rows, want %d; first difference at %d", len(got), len(want), firstDifference(got, want))
			}
			if len(rows) <= 500 || pages < c.minPages {
				t.Errorf("%d rows on %d pages prove nothing", len(rows), pages)
			}
			for _, r := range rows {
				in := metrics.ImportRow{AppID: r.AppID, Tier: metrics.Tier(r.Tier), Start: time.UnixMilli(r.Start), Samples: r.Samples, Data: r.Data}
				// Each is checked as soon as it is over: this is no test of
				// how long rows are kept.
				if err := in.Check(in.Start.Add(in.Tier.Duration())); err != nil {
					t.Fatalf("the API refuses %s: %v", rowKey(r), err)
				}
			}
		})
	}
}

// What a server stored before rows had limits costs that row alone: the rows
// around it come, and the API stores every one that comes.
func TestHistoryLeavesOutRowsNoAPITakes(t *testing.T) {
	many := map[string]float64{}
	for i := range 129 {
		many[fmt.Sprintf("field%d", i)] = 1
	}
	tooMany, err := json.Marshal(many)
	if err != nil {
		t.Fatal(err)
	}
	bad := []string{
		`{"cpu":null}`,
		`{"cpu":1,"mem_used":null}`,
		`{"cpu":1,"` + strings.Repeat("x", 129) + `":1}`,
		`{"cpu":1,"":1}`,
		`{"cpu":1,"t":1}`,
		"{\"cpu\":1,\"\xff\":1}",
		`{"cpu":1e999}`,
		`{"cpu":"1"}`,
		`null`,
		`{}`,
		string(tooMany),
		`{"cpu":1` + strings.Repeat(" ", metrics.MaxImportData) + `}`,
	}
	for name, size := range map[string]int{"one page": 1 << 20, "a row per page": historyPageRoom + 1} {
		t.Run(name, func(t *testing.T) {
			pagesOf(t, size)
			e := newHistoryEnv(t, histDay.Add(20*time.Minute))
			want := []string{}
			for i, data := range bad {
				// A good row, a bad one of the same minute, and last a bad one.
				start := histDay.Add(time.Duration(i) * time.Minute)
				e.put(histSrv, "", metrics.Tier1, start, 1, `{"cpu":1}`)
				e.put(histSrv, histA, metrics.Tier1, start, 1, data)
				want = append(want, rowKey(command.HistoryRow{Tier: 1, Start: start.UnixMilli()}))
			}
			all, _, _ := e.read(command.HistoryRequest{Kind: command.HistoryMetrics, Since: histDay.UnixMilli()})
			var minutes []command.HistoryRow
			for _, r := range all {
				if r.Tier == 1 {
					minutes = append(minutes, r)
				}
				in := metrics.ImportRow{AppID: r.AppID, Tier: metrics.Tier(r.Tier), Start: time.UnixMilli(r.Start), Samples: r.Samples, Data: r.Data}
				if err := in.Check(e.now); err != nil {
					t.Errorf("the API refuses %s: %v", rowKey(r), err)
				}
			}
			if got := rowKeys(minutes); !slices.Equal(got, want) {
				t.Errorf("minutes = %v, want %v", got, want)
			}
		})
	}
}

func firstDifference(a, b []string) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// What can be built from the minutes by now is built before the first page,
// and not again on the others.
func TestHistoryRunsRollupFirst(t *testing.T) {
	pagesOf(t, historyPageRoom+200)
	e := newHistoryEnv(t, histDay.Add(22*time.Minute))
	for i := range 22 {
		if _, err := e.metrics.InsertSample(dbtest.Ctx(t), histSrv, histDay.Add(time.Duration(i)*time.Minute), metrics.Values{"cpu": float64(i)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	in := command.HistoryRequest{Kind: command.HistoryMetrics, Since: histDay.UnixMilli()}
	first := e.page(in)
	if n := dbtest.QueryString(t, e.db, `SELECT CAST(COUNT(*) AS TEXT) FROM metric_samples WHERE tier > 1`); n != "3" {
		t.Fatalf("%s coarser rows after the first page, want two of 10 minutes and one of 20", n)
	}
	dbtest.Exec(t, e.db, `DELETE FROM metric_samples WHERE tier = 20`)
	in.Through, in.Cursor = first.Through, first.NextCursor
	e.page(in)
	if n := dbtest.QueryString(t, e.db, `SELECT CAST(COUNT(*) AS TEXT) FROM metric_samples WHERE tier = 20`); n != "0" {
		t.Error("a later page built rows too")
	}

	rows, _, _ := e.read(command.HistoryRequest{Kind: command.HistoryMetrics, Since: histDay.Add(20 * time.Minute).UnixMilli()})
	if len(rows) != 0 {
		t.Errorf("minutes on their way were sent: %v", rowKeys(rows))
	}
	rows, _, _ = e.read(command.HistoryRequest{Kind: command.HistoryMetrics, Since: histDay.Add(19 * time.Minute).UnixMilli()})
	want := []string{"1 2026-12-30 00:19:00 ", "10 2026-12-30 00:10:00 ", "20 2026-12-30 00:00:00 "}
	if got := rowKeys(rows); !slices.Equal(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

func TestHistoryThroughIsFixed(t *testing.T) {
	for _, kind := range []string{command.HistoryMetrics, command.HistoryRuns} {
		pagesOf(t, historyPageRoom+1)
		start := histDay.Add(time.Hour + 500*time.Millisecond)
		e := newHistoryEnv(t, start)
		through := start.Add(-2 * time.Minute)
		for i := range 3 {
			e.put(histSrv, "", metrics.Tier1, histDay.Add(time.Duration(56+i)*time.Minute), 1, `{"cpu":1}`)
		}
		e.putRuns(endedRun(histA, "run-00000001", histDay, through.Add(-2*time.Millisecond)),
			endedRun(histA, "run-00000002", histDay, through.Add(-time.Millisecond)),
			endedRun(histA, "run-00000003", histDay, through))
		in := command.HistoryRequest{Kind: kind, Since: histDay.Add(55 * time.Minute).UnixMilli()}
		n := 0
		for {
			out := e.page(in)
			if out.Through != through.UnixMilli() || out.Now != e.now.UnixMilli() {
				t.Fatalf("%s: through %d, now %d; want %d, %d", kind, out.Through, out.Now, through.UnixMilli(), e.now.UnixMilli())
			}
			n += len(out.Rows) + len(out.Runs)
			if out.NextCursor == "" {
				break
			}
			in.Through, in.Cursor = out.Through, out.NextCursor
			e.now = e.now.Add(10 * time.Minute) // what ends meanwhile is for the next question
		}
		// The minute 00:58 starts before 00:58:00.5; the run that ended then
		// is left to the next question, which starts there.
		if want := map[string]int{command.HistoryMetrics: 3, command.HistoryRuns: 2}[kind]; n != want {
			t.Errorf("%s: %d sent, want %d", kind, n, want)
		}
		if _, runs, _ := e.read(command.HistoryRequest{Kind: command.HistoryRuns, Since: through.UnixMilli()}); !slices.Equal(runIDs(runs), []string{"run-00000003"}) {
			t.Errorf("from there on: %v", runIDs(runs))
		}
	}
}

// A bucket that holds time from before the enrollment is left out, in every
// tier, however late in it the enrollment was.
func TestHistoryLeavesOutBucketsFromBefore(t *testing.T) {
	now := histDay.Add(25 * time.Hour)
	for name, c := range map[string]struct {
		enrolled time.Time
		want     []string
	}{
		"inside": {histDay.Add(9*time.Hour + 30*time.Second), []string{
			"1 2026-12-30 09:01:00 ", "10 2026-12-30 09:10:00 ", "20 2026-12-30 09:20:00 ", "120 2026-12-30 10:00:00 ", "480 2026-12-30 16:00:00 "}},
		// Not on a second: the bucket at its start holds half a second more.
		"a moment after a start": {histDay.Add(8*time.Hour + 500*time.Millisecond), []string{
			"1 2026-12-30 08:01:00 ", "10 2026-12-30 08:10:00 ", "20 2026-12-30 08:20:00 ", "120 2026-12-30 10:00:00 ", "480 2026-12-30 16:00:00 "}},
		"at a start": {histDay.Add(8 * time.Hour), []string{
			"1 2026-12-30 08:00:00 ", "10 2026-12-30 08:00:00 ", "20 2026-12-30 08:00:00 ", "120 2026-12-30 08:00:00 ", "480 2026-12-30 08:00:00 "}},
	} {
		e := newHistoryEnv(t, now)
		for _, tier := range metrics.Tiers {
			for start := histDay.Add(8 * time.Hour); start.Before(histDay.Add(10*time.Hour+time.Minute)) || start.Equal(histDay.Add(16*time.Hour)); start = start.Add(tier.Duration()) {
				e.put(histSrv, "", tier, start, 1, `{"cpu":1}`)
			}
		}
		rows, _, _ := e.read(command.HistoryRequest{Kind: command.HistoryMetrics, Since: c.enrolled.UnixMilli(), NotBefore: c.enrolled.UnixMilli()})
		first := []string{}
		for i, r := range rows {
			if i == 0 || rows[i-1].Tier != r.Tier {
				first = append(first, rowKey(r))
			}
		}
		if !slices.Equal(first, c.want) {
			t.Errorf("%s: the tiers begin with %v, want %v", name, first, c.want)
		}
	}
}

func TestHistoryEndedRunsByEnd(t *testing.T) {
	e := newHistoryEnv(t, histDay.Add(12*time.Hour))
	since := histDay.Add(6 * time.Hour)
	live := endedRun(histA, "run-live0000", histDay, since)
	live.Status, live.EndedAt, live.ExitCode = command.RunRunning, nil, nil
	e.putRuns(live,
		endedRun(histA, "run-early000", histDay, since.Add(-time.Millisecond)),
		endedRun(histA, "run-atsince0", histDay, since),
		// It started long before since and ended after the others.
		endedRun(histA, "run-longest0", histDay, since.Add(3*time.Hour)),
		endedRun(histB, "run-short000", since.Add(time.Hour), since.Add(time.Hour+time.Second)),
		endedRun(histA, "run-tooclose", since, e.now.Add(-time.Minute)))
	// Many that ended in one millisecond, over several pages.
	want := []string{"run-atsince0", "run-short000"}
	for _, app := range []string{histA, histB} {
		for i := range 130 {
			id := fmt.Sprintf("run-%s-%04d", app[len(app)-2:], i)
			e.putRuns(endedRun(app, id, since, since.Add(2*time.Hour)))
			want = append(want, id)
		}
	}
	want = append(want, "run-longest0")
	for size, minPages := range map[int]int{1 << 20: 1, 1200: 50} {
		pagesOf(t, size)
		_, runs, pages := e.read(command.HistoryRequest{Kind: command.HistoryRuns, Since: since.UnixMilli()})
		if got := runIDs(runs); !slices.Equal(got, want) {
			t.Errorf("pages of %d: runs = %v, want %v", size, got, want)
		}
		if pages < minPages {
			t.Errorf("pages of %d: only %d", size, pages)
		}
	}
}

func TestHistoryRunsAroundTheEnrollment(t *testing.T) {
	e := newHistoryEnv(t, histDay.Add(time.Hour))
	enrolled := histDay.Add(30*time.Minute + 400*time.Millisecond)
	e.putRuns(endedRun(histA, "run-before00", enrolled.Add(-time.Millisecond), enrolled.Add(time.Minute)),
		endedRun(histA, "run-after000", enrolled, enrolled.Add(time.Minute)))
	_, runs, _ := e.read(command.HistoryRequest{Kind: command.HistoryRuns, Since: enrolled.UnixMilli(), NotBefore: enrolled.UnixMilli()})
	if got := runIDs(runs); !slices.Equal(got, []string{"run-after000"}) {
		t.Errorf("runs = %v, want only the one that started at the enrollment", got)
	}
}

func TestHistoryNotFromTheLocalUI(t *testing.T) {
	e := newHistoryEnv(t, histDay)
	resp := NewLocalRunner(e.d).Dispatch(context.Background(), envelope(string(command.TypeHistoryList), []byte(`{"kind":"metrics"}`)))
	if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || resp.Base.Detail != "This is managed in Winterflow cloud." {
		t.Errorf("answer = %+v", resp.Base)
	}
}

func TestHistoryWithoutDatabase(t *testing.T) {
	const closed = "This server's history can't be read at the moment."
	e := newHistoryEnv(t, histDay)
	in := command.HistoryRequest{Kind: command.HistoryRuns}
	source := NewHistorySource(histSrv, e.metrics, e.runs)
	refused := func(when string) {
		t.Helper()
		if resp := e.send(in); resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || resp.Base.Detail != closed {
			t.Errorf("%s: answer = %+v", when, resp.Base)
		}
	}
	e.d = newTestDispatcher(t)
	refused("before it is open")
	first := e.d.SetHistory(source)
	second := e.d.SetHistory(source)
	first() // the database before this one closes late
	e.page(in)
	second()
	refused("after it closed")

	// It closes while a page is read.
	var unset func()
	unset = e.d.SetHistory(closingSource{func() { unset() }})
	refused("while it closes")
}

// A page that is being read ends with its database: in its rollup it has a
// transaction, and the database opens again only once that is over.
func TestHistoryUnsetEndsAPage(t *testing.T) {
	e := newHistoryEnv(t, histDay)
	reading := make(chan struct{})
	unset := e.d.SetHistory(busySource{reading: reading})
	answer := make(chan *proto.ResponseEnvelope, 1)
	go func() { answer <- e.send(command.HistoryRequest{Kind: command.HistoryMetrics}) }()
	<-reading
	unset()
	select {
	case resp := <-answer:
		if resp.Base.Detail != errNoHistory.Error() {
			t.Errorf("answer = %+v", resp.Base)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the page goes on after its database closed")
	}
}

// busySource is a database whose rollup ends only when it is cancelled.
type busySource struct {
	HistorySource
	reading chan struct{}
}

func (s busySource) Rollup(ctx context.Context, _ time.Time) (int, error) {
	close(s.reading)
	<-ctx.Done()
	return 0, ctx.Err()
}

// closingSource is a database that closes when it is read.
type closingSource struct{ close func() }

func (s closingSource) Rollup(context.Context, time.Time) (int, error) { return 0, nil }
func (s closingSource) Metrics(context.Context, time.Time, time.Time, time.Time, HistoryKey, int) ([]command.HistoryRow, *HistoryKey, error) {
	return nil, nil, errors.New("not asked")
}
func (s closingSource) Runs(context.Context, time.Time, time.Time, time.Time, HistoryKey, int) ([]command.Run, *HistoryKey, error) {
	s.close()
	return nil, nil, errors.New("sql: database is closed")
}

// A stored run names its secrets and nothing else of them, so a page can't
// have more; the ids Docker knows it by are not stored either.
func TestHistoryRunHasNoSecret(t *testing.T) {
	e := newHistoryEnv(t, histDay.Add(time.Hour))
	run := endedRun(histA, "run-00000001", histDay, histDay.Add(time.Minute))
	run.Argv = []string{"login", "{PASS}"}
	run.Variables = []command.RunVariable{{Name: "USER_NAME", Value: "ana"}, {Name: "PASS", Value: "hunter2", Secret: true}}
	run.UsesSecret, run.ContainerID, run.ExecID = true, "container-77", "exec-88"
	e.putRuns(run)
	resp := e.send(command.HistoryRequest{Kind: command.HistoryRuns})
	for _, word := range []string{"hunter2", "container-77", "exec-88", "uses_secret"} {
		if strings.Contains(string(resp.Payload), word) {
			t.Errorf("the page has %q: %s", word, resp.Payload)
		}
	}
	runs := e.page(command.HistoryRequest{Kind: command.HistoryRuns}).Runs
	want := []command.RunVariable{{Name: "USER_NAME", Value: "ana"}, {Name: "PASS", Secret: true}}
	if len(runs) != 1 || !reflect.DeepEqual(runs[0].Variables, want) || !slices.Equal(runs[0].Argv, run.Argv) {
		t.Fatalf("runs = %+v", runs)
	}
	// The API stores what it gets: the same row comes out of its database.
	other := newHistoryEnv(t, e.now)
	other.putRuns(runs...)
	if again := other.page(command.HistoryRequest{Kind: command.HistoryRuns}).Runs; !reflect.DeepEqual(again, runs) {
		t.Errorf("stored again: %+v, want %+v", again, runs)
	}
}

// A run that can't be read stops no page, and a long one is cut.
func TestHistoryRunsThatDontFit(t *testing.T) {
	e := newHistoryEnv(t, histDay.Add(time.Hour))
	long := endedRun(histA, "run-00000002", histDay, histDay.Add(2*time.Minute))
	long.Argv = []string{strings.Repeat("a", 4000)}
	e.putRuns(endedRun(histA, "run-00000001", histDay, histDay.Add(time.Minute)), long)
	dbtest.Exec(t, e.db, `UPDATE command_runs SET argv = '[' WHERE run_id = 'run-00000001'`)
	_, runs, _ := e.read(command.HistoryRequest{Kind: command.HistoryRuns})
	if len(runs) != 1 || runs[0].RunID != "run-00000002" || !runs[0].ArgvTruncated || len(runs[0].Argv[0]) != command.RunArgvMax {
		t.Errorf("runs = %+v", runs)
	}
}

func TestHistoryRefusesForeignCursors(t *testing.T) {
	e := newHistoryEnv(t, histDay.Add(time.Hour))
	for name, c := range map[string]struct{ kind, cursor string }{
		"no base64":           {command.HistoryRuns, "?"},
		"no json":             {command.HistoryRuns, "eHg"},
		"the other kind's":    {command.HistoryRuns, encodeHistoryCursor(command.HistoryMetrics, HistoryKey{Tier: 1, At: histDay})},
		"a tier there is not": {command.HistoryMetrics, encodeHistoryCursor(command.HistoryMetrics, HistoryKey{Tier: 7, At: histDay})},
		"a run without an id": {command.HistoryRuns, encodeHistoryCursor(command.HistoryRuns, HistoryKey{At: histDay, AppID: histA})},
		"a time out of range": {command.HistoryMetrics, encodeHistoryCursor(command.HistoryMetrics, HistoryKey{Tier: 1, At: time.UnixMilli(-1)})},
	} {
		resp := e.send(command.HistoryRequest{Kind: c.kind, Through: 1, Cursor: c.cursor})
		if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || !strings.Contains(resp.Base.Detail, "cursor") {
			t.Errorf("%s: answer = %+v", name, resp.Base)
		}
	}
	if resp := e.send(command.HistoryRequest{Kind: "alerts"}); cmp.Or(resp.Base.Detail, "") != `invalid payload: unknown kind of history "alerts"` {
		t.Errorf("unknown kind: %+v", resp.Base)
	}
}
