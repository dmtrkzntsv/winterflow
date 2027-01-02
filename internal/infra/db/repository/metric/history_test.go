package metric

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/metrics"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/pkg/logger"
)

// appT is on srv2, the twin that missed nothing.
var appT = dbtest.ID(23)

func at(r *Repo, now time.Time) { r.SetClock(func() time.Time { return now }) }

func offer(appID string, tier metrics.Tier, start time.Time, samples int, data string) metrics.ImportRow {
	return metrics.ImportRow{AppID: appID, Tier: tier, Start: start, Samples: samples, Data: json.RawMessage(data)}
}

func mustImport(t *testing.T, ctx context.Context, r *Repo, serverID string, rows ...metrics.ImportRow) {
	t.Helper()
	if unknown, err := r.ImportSamples(ctx, serverID, rows); err != nil || len(unknown) != 0 {
		t.Fatalf("ImportSamples = %v, %v", unknown, err)
	}
}

func mustRollup(t *testing.T, ctx context.Context, r *Repo, now time.Time) {
	t.Helper()
	if _, err := r.Rollup(ctx, now); err != nil {
		t.Fatal(err)
	}
}

func series(t *testing.T, ctx context.Context, r *Repo, serverID, appID string, tier metrics.Tier) []metrics.Bucket {
	t.Helper()
	got, err := r.Series(ctx, serverID, appID, tier, t0.Add(-60*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestImportReplacesOnlyWithMoreSamples(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	at(repo, t0.Add(40*time.Minute))
	mustInsert(t, ctx, repo, srv1, t0, metrics.Values{"cpu": 1}, nil)
	for _, c := range []struct {
		name    string
		tier    metrics.Tier
		samples int
		data    string
		want    float64
	}{
		{"an existing minute wins", metrics.Tier1, 1, `{"cpu":2}`, 1},
		{"a missing coarser row is stored", metrics.Tier10, 5, `{"cpu":3,"cpu_max":4}`, 3},
		{"fewer samples change nothing", metrics.Tier10, 4, `{"cpu":5}`, 3},
		{"as many samples change nothing", metrics.Tier10, 5, `{"cpu":6}`, 3},
		{"more samples replace", metrics.Tier10, 9, `{"cpu":7}`, 7},
		{"the older answer again changes nothing", metrics.Tier10, 5, `{"cpu":3,"cpu_max":4}`, 7},
	} {
		mustImport(t, ctx, repo, srv1, offer("", c.tier, t0, c.samples, c.data))
		if got := series(t, ctx, repo, srv1, "", c.tier); len(got) != 1 || got[0].Data["cpu"] != c.want {
			t.Errorf("%s: %+v, want cpu %v", c.name, got, c.want)
		}
	}
	// Nothing of the replaced row is left.
	if got := series(t, ctx, repo, srv1, "", metrics.Tier10); got[0].Samples != 9 || len(got[0].Data) != 1 {
		t.Errorf("the replacing row = %+v", got[0])
	}
}

func TestImportReportsUnknownApps(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedApp(t, d, appT, srv2, "t")
	// An app its agent doesn't report at the moment keeps its history.
	dbtest.Exec(t, d, `UPDATE apps SET missing_since = '2026-10-10 00:00:00' WHERE app_id = ?`, appB)
	ctx := dbtest.Ctx(t)
	at(repo, t0.Add(40*time.Minute))
	row := func(app string, minute int) metrics.ImportRow {
		return offer(app, metrics.Tier1, t0.Add(time.Duration(minute)*time.Minute), 1, `{"cpu":1}`)
	}
	unknown, err := repo.ImportSamples(ctx, srv1, []metrics.ImportRow{
		row(appGone, 0), row("", 0), row(appT, 0), row(appA, 0), row(appGone, 1), row(appB, 1),
		offer(dbtest.ID(28), metrics.Tier1, t0, 1, `not json`), // refused, so nothing waits for its app
	})
	if err != nil || !reflect.DeepEqual(unknown, []string{appT, appGone}) {
		t.Fatalf("unknown = %v, %v; want %s and %s once each", unknown, err, appT, appGone)
	}
	if got := count(t, d, "server_id = ?", srv1); got != "3" {
		t.Fatalf("%s rows stored, want the server's, appA's and appB's", got)
	}
	if got := count(t, d, "server_id = ?", srv2); got != "0" {
		t.Fatalf("%s rows stored for another server", got)
	}

	// A server that is gone stores nothing and is no failure.
	if unknown, err := repo.ImportSamples(ctx, dbtest.ID(19), []metrics.ImportRow{row("", 0), row(appA, 0)}); err != nil || unknown != nil {
		t.Fatalf("a server that is gone: %v, %v", unknown, err)
	}
	if n, err := repo.Rebuild(ctx, dbtest.ID(19), t0, t0.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("a server that is gone: rebuilt %d, %v", n, err)
	}
}

// twin is a history in which srv1 misses minutes that srv2 has.
type twin struct {
	*Repo
	t   *testing.T
	ctx context.Context
}

// minute's values are fractions that don't add up exactly, so that a sum in
// another order shows, and a field that only some minutes have.
func minuteValues(i int) (server, app metrics.Values) {
	server = metrics.Values{"cpu": 0.1 + float64(i%7)/3, "mem_used": float64(i) * 1.1}
	if i%4 == 0 {
		server["temp"] = 40 + float64(i)/7
	}
	app = metrics.Values{"cpu": float64(i%5) / 9}
	if i%3 == 0 {
		app[metrics.UnavailableField] = 1
	}
	return server, app
}

func newTwin(t *testing.T) twin {
	repo, d := newRepo(t)
	dbtest.SeedApp(t, d, appT, srv2, "t")
	return twin{repo, t, dbtest.Ctx(t)}
}

// run lives minutes [from, to) after t0: srv2 stores each, srv1 those that
// seen says, and the rollup runs every 10 minutes.
func (w twin) run(from, to int, seen func(i int) bool) {
	w.t.Helper()
	for i := from; i < to; i++ {
		now := t0.Add(time.Duration(i) * time.Minute)
		server, app := minuteValues(i)
		mustInsert(w.t, w.ctx, w.Repo, srv2, now, server, map[string]metrics.Values{appT: app})
		if seen(i) {
			mustInsert(w.t, w.ctx, w.Repo, srv1, now, server, map[string]metrics.Values{appA: app})
		}
		if i%10 == 9 {
			mustRollup(w.t, w.ctx, w.Repo, now.Add(time.Minute))
		}
	}
}

// fill gives srv1 what the twin has of the tiers, as its agent's answer.
func (w twin) fill(now time.Time, tiers ...metrics.Tier) {
	w.t.Helper()
	at(w.Repo, now)
	var rows []metrics.ImportRow
	for _, tier := range tiers {
		for from, to := range map[string]string{"": "", appT: appA} {
			for _, b := range series(w.t, w.ctx, w.Repo, srv2, from, tier) {
				if b.Start.Before(now.Add(-tier.Retention())) {
					continue
				}
				data, err := json.Marshal(b.Data)
				if err != nil {
					w.t.Fatal(err)
				}
				rows = append(rows, metrics.ImportRow{AppID: to, Tier: tier, Start: b.Start, Samples: b.Samples, Data: data})
			}
		}
	}
	mustImport(w.t, w.ctx, w.Repo, srv1, rows...)
}

// equal reports whether srv1 has the twin's rows, and how many, at tier.
func (w twin) equal(tier metrics.Tier) (bool, int) {
	w.t.Helper()
	ours, theirs := series(w.t, w.ctx, w.Repo, srv1, "", tier), series(w.t, w.ctx, w.Repo, srv2, "", tier)
	app, appTwin := series(w.t, w.ctx, w.Repo, srv1, appA, tier), series(w.t, w.ctx, w.Repo, srv2, appT, tier)
	return reflect.DeepEqual(ours, theirs) && reflect.DeepEqual(app, appTwin), len(theirs)
}

func (w twin) check(want map[metrics.Tier]int) {
	w.t.Helper()
	for tier, rows := range want {
		if same, n := w.equal(tier); !same || n != rows {
			w.t.Errorf("tier %d: equal to the twin's: %v, which has %d rows, want %d\n ours   %+v\n theirs %+v", tier, same, n, rows,
				series(w.t, w.ctx, w.Repo, srv1, "", tier), series(w.t, w.ctx, w.Repo, srv2, "", tier))
		}
	}
}

func TestRebuildAfterLateMinutes(t *testing.T) {
	always := func(int) bool { return true }

	// The coarse buckets are built from half of a 10-minute bucket, and the
	// other minutes arrive before the long ones close.
	t.Run("before the long buckets close", func(t *testing.T) {
		w := newTwin(t)
		w.run(0, 45, func(i int) bool { return i < 15 || i >= 20 })
		now := t0.Add(45 * time.Minute)
		for _, tier := range []metrics.Tier{metrics.Tier10, metrics.Tier20} {
			if same, _ := w.equal(tier); same {
				t.Fatalf("tier %d has no hole to fill", tier)
			}
		}
		w.fill(now, metrics.Tier1)
		// A rollup in between leaves the half buckets as they are.
		mustRollup(t, w.ctx, w.Repo, now)
		if same, _ := w.equal(metrics.Tier10); same {
			t.Fatal("the rollup replaced a row")
		}
		// 00:10 and its 20-minute bucket, for the server and the app.
		since := t0.Add(15 * time.Minute)
		if n, err := w.Rebuild(w.ctx, srv1, since, now); err != nil || n != 4 {
			t.Fatalf("Rebuild = %d, %v; want 4 rows", n, err)
		}
		w.check(map[metrics.Tier]int{metrics.Tier1: 45, metrics.Tier10: 4, metrics.Tier20: 2})
		if n, err := w.Rebuild(w.ctx, srv1, since, now); err != nil || n != 0 {
			t.Fatalf("Rebuild once more = %d, %v; want nothing", n, err)
		}
		w.run(45, 490, always)
		w.check(map[metrics.Tier]int{metrics.Tier10: 48, metrics.Tier20: 24, metrics.Tier120: 4, metrics.Tier480: 1})
	})

	// Every resolution has closed with the hole in it.
	t.Run("after the long buckets closed", func(t *testing.T) {
		w := newTwin(t)
		w.run(0, 490, func(i int) bool { return i < 455 || i >= 475 })
		now := t0.Add(490 * time.Minute)
		for _, tier := range metrics.Tiers {
			if same, _ := w.equal(tier); same {
				t.Fatalf("tier %d has no hole to fill", tier)
			}
		}
		w.fill(now, metrics.Tier1)
		// Without 07:35 to 07:54: 07:30, 07:40 and 07:50, then two, one and
		// one longer buckets, for the server and the app.
		if n, err := w.Rebuild(w.ctx, srv1, t0.Add(455*time.Minute), now); err != nil || n != 14 {
			t.Fatalf("Rebuild = %d, %v; want 14 rows", n, err)
		}
		w.check(map[metrics.Tier]int{metrics.Tier1: 490, metrics.Tier10: 48, metrics.Tier20: 24, metrics.Tier120: 4, metrics.Tier480: 1})
	})

	// The minutes are older than their retention: the agent's 10-minute
	// rows are what the coarser ones are built from.
	t.Run("from rows of ten minutes", func(t *testing.T) {
		w := newTwin(t)
		w.run(0, 490, func(i int) bool { return i < 105 || i >= 275 })
		now := t0.Add(490 * time.Minute)
		w.fill(now, metrics.Tier1, metrics.Tier10)
		if _, err := w.Rebuild(w.ctx, srv1, t0.Add(105*time.Minute), now); err != nil {
			t.Fatal(err)
		}
		w.check(map[metrics.Tier]int{metrics.Tier10: 48, metrics.Tier20: 24, metrics.Tier120: 4, metrics.Tier480: 1})
	})
}

// What is left of the finer rows never thins out a row that was whole.
func TestRebuildKeepsAFullerRow(t *testing.T) {
	w := newTwin(t)
	w.run(0, 65, func(int) bool { return true })
	now := t0.Add(65 * time.Minute)
	mustRollup(t, w.ctx, w.Repo, now)
	before := series(t, w.ctx, w.Repo, srv1, "", metrics.Tier10)
	if _, err := w.Prune(w.ctx, now); err != nil { // 00:00-00:04 are gone
		t.Fatal(err)
	}
	if n, err := w.Rebuild(w.ctx, srv1, t0, now); err != nil || n != 0 {
		t.Fatalf("Rebuild = %d, %v; want nothing", n, err)
	}
	if got := series(t, w.ctx, w.Repo, srv1, "", metrics.Tier10); !reflect.DeepEqual(got, before) {
		t.Fatalf("tier 10 = %+v, want %+v", got, before)
	}
}

func TestRebuildTouchesOnlyThatServer(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedApp(t, d, appT, srv2, "t")
	ctx := dbtest.Ctx(t)
	now := t0.Add(45 * time.Minute)
	late := func(from, to int) {
		for i := from; i < to; i++ {
			mustInsert(t, ctx, repo, srv1, t0.Add(time.Duration(i)*time.Minute), metrics.Values{"cpu": 1}, map[string]metrics.Values{appA: {"cpu": 1}, appB: {"cpu": 1}})
			mustInsert(t, ctx, repo, srv2, t0.Add(time.Duration(i)*time.Minute), metrics.Values{"cpu": 1}, map[string]metrics.Values{appT: {"cpu": 1}})
		}
	}
	late(0, 5)
	mustRollup(t, ctx, repo, t0.Add(25*time.Minute))
	late(5, 30)
	// A minute that only the other server has must not count here.
	dbtest.Exec(t, d, `DELETE FROM metric_samples WHERE server_id = ? AND app_id = '' AND tier = 1 AND bucket_start = '2026-10-11 00:07:00'`, srv1)
	// Its rows linger for a moment after an app is deleted.
	dbtest.Exec(t, d, `DELETE FROM apps WHERE app_id = ?`, appB)
	// 00:00, 00:10 and 00:20 and the two of 20 minutes, server and appA.
	if n, err := repo.Rebuild(ctx, srv1, t0, now); err != nil || n != 10 {
		t.Fatalf("Rebuild = %d, %v; want 10 rows", n, err)
	}
	if got := count(t, d, "server_id = ? AND tier > 1 AND samples >= 10", srv1); got != "9" {
		t.Errorf("srv1 has %s whole buckets, want 9", got)
	}
	if got := series(t, ctx, repo, srv1, "", metrics.Tier10); got[0].Samples != 9 {
		t.Errorf("srv1's first bucket has %d samples, want its own 9", got[0].Samples)
	}
	if got := count(t, d, "server_id = ? AND tier > 1 AND samples = 5", srv2); got != "4" {
		t.Errorf("srv2 has %s half buckets, want its 4", got)
	}
	if got := count(t, d, "server_id = ? AND tier > 1", srv2); got != "4" {
		t.Errorf("srv2 has %s buckets, want 4", got)
	}
	if got := count(t, d, "app_id = ? AND tier > 1 AND samples > 5", appB); got != "0" {
		t.Errorf("%s buckets built for a deleted app", got)
	}
}

// Rows that share no field must not add up to ever larger ones.
func TestRebuildBoundsARow(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	now := t0.Add(50 * time.Minute)
	at(repo, now)
	var rows []metrics.ImportRow
	for i := 0; i < 48; i++ {
		v := metrics.Values{"cpu": 1}
		for j := 0; j < 100; j++ {
			v[fmt.Sprintf("%02d_%03d_%s", i, j, strings.Repeat("n", 100))] = 0.1
		}
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, offer("", metrics.Tier1, t0.Add(time.Duration(i)*time.Minute), 1, string(data)))
	}
	mustImport(t, ctx, repo, srv1, rows...)
	if n, err := repo.Rebuild(ctx, srv1, t0, now); err != nil || n != 6 {
		t.Fatalf("Rebuild = %d, %v; want 6 rows", n, err)
	}
	if got := count(t, d, "length(data) > 65536"); got != "0" {
		t.Errorf("%s rows are larger than 64 KiB", got)
	}
	for _, tier := range []metrics.Tier{metrics.Tier10, metrics.Tier20} {
		for _, b := range series(t, ctx, repo, srv1, "", tier) {
			if b.Data["cpu"] != 1 || b.Samples != int(tier) {
				t.Errorf("tier %d: %d samples, cpu %v", tier, b.Samples, b.Data["cpu"])
			}
		}
	}
}

// statements counts what is written, per transaction.
type statements struct {
	querier
	puts []int
}

func (s *statements) LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	s.puts = append(s.puts, 0)
	return s.querier.LockServerForRuns(ctx, db, serverID)
}

func (s *statements) PutFullerMetricSample(ctx context.Context, db backend.DBTX, p fullerParams) (int64, error) {
	s.puts[len(s.puts)-1]++
	return s.querier.PutFullerMetricSample(ctx, db, p)
}

// The locks that keep the server's apps are held for some hundred rows only.
func TestImportWritesInChunks(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	at(repo, t0.Add(40*time.Minute))
	seen := &statements{querier: repo.q}
	repo.q = seen
	var rows []metrics.ImportRow
	for i := 0; i < 2*chunkRows+50; i++ {
		rows = append(rows, offer([]string{"", appA, appGone}[i%3], metrics.Tier1, t0.Add(time.Duration(i%30)*time.Minute), 1, `{"cpu":1}`))
	}
	unknown, err := repo.ImportSamples(ctx, srv1, rows)
	if err != nil || !reflect.DeepEqual(unknown, []string{appGone}) {
		t.Fatalf("ImportSamples = %v, %v", unknown, err)
	}
	if len(seen.puts) != 3 {
		t.Errorf("rows per transaction = %v, want 3 transactions", seen.puts)
	}
	if got := count(t, d, "1 = 1"); got != "20" {
		t.Errorf("%s rows, want 10 minutes of the server and of appA", got)
	}
}

func TestRebuildWritesOnlyWhatChanged(t *testing.T) {
	w := newTwin(t)
	w.run(0, 45, func(i int) bool { return i < 15 || i >= 20 })
	now := t0.Add(45 * time.Minute)
	w.fill(now, metrics.Tier1)
	seen := &statements{querier: w.q}
	w.q = seen
	// The two buckets with the hole, and the two that no rollup built yet.
	for _, want := range []int{8, 0} {
		seen.puts = nil
		if n, err := w.Rebuild(w.ctx, srv1, t0, now); err != nil || n != want {
			t.Fatalf("Rebuild = %d, %v; want %d", n, err, want)
		}
		total := 0
		for _, n := range seen.puts {
			total += n
		}
		if total != want || (want == 0 && len(seen.puts) != 0) {
			t.Errorf("rows sent per transaction = %v, want %d in all", seen.puts, want)
		}
	}
}

// reads is the most rows one read of a rebuild had.
type reads struct {
	querier
	most int
}

func (r *reads) ListTargetMetricSamplesInRange(ctx context.Context, db backend.DBTX, p targetRangeParams) ([]sampleRow, error) {
	rows, err := r.querier.ListTargetMetricSamplesInRange(ctx, db, p)
	r.most = max(r.most, len(rows))
	return rows, err
}

// A server's rows can be too many to be read at once, so the apps are read one
// by one; what they come to is still written together.
func TestRebuildReadsAnAppAtATime(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	now := t0.Add(45 * time.Minute)
	apps := map[string]metrics.Values{}
	for i := 0; i < 20; i++ {
		id := dbtest.ID(100 + i)
		dbtest.SeedApp(t, d, id, srv1, fmt.Sprint("x", i))
		apps[id] = metrics.Values{"cpu": float64(i)}
	}
	for i := 0; i < 40; i++ {
		mustInsert(t, ctx, repo, srv1, t0.Add(time.Duration(i)*time.Minute), metrics.Values{"cpu": 1}, apps)
	}
	read, wrote := &reads{querier: repo.q}, &statements{}
	wrote.querier = read
	repo.q = wrote
	// Four buckets of 10 minutes and two of 20 for the server and each app.
	if n, err := repo.Rebuild(ctx, srv1, t0, now); err != nil || n != 21*6 {
		t.Fatalf("Rebuild = %d, %v; want %d", n, err, 21*6)
	}
	if read.most != 40 {
		t.Errorf("a read had %d rows, want the 40 minutes of one app", read.most)
	}
	if len(wrote.puts) != 2 {
		t.Errorf("rows per transaction = %v, want one transaction a step", wrote.puts)
	}
}

func TestImportRefusesNonsense(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	var out bytes.Buffer
	repo.log = &logger.Logger{Logger: slog.New(slog.NewTextHandler(&out, nil))}
	now := t0.Add(20*24*time.Hour + 30*time.Minute)
	at(repo, now)
	day := t0.Add(20 * 24 * time.Hour)
	good := offer("", metrics.Tier10, day, 10, `{"cpu":1}`)
	with := func(change func(r *metrics.ImportRow)) metrics.ImportRow {
		r := good
		change(&r)
		return r
	}
	bad := map[string]metrics.ImportRow{
		"unknown tier":            with(func(r *metrics.ImportRow) { r.Tier = 30 }),
		"no tier":                 with(func(r *metrics.ImportRow) { r.Tier = 0 }),
		"misaligned start":        with(func(r *metrics.ImportRow) { r.Start = day.Add(time.Minute) }),
		"start within a second":   with(func(r *metrics.ImportRow) { r.Start = day.Add(time.Millisecond) }),
		"after now":               with(func(r *metrics.ImportRow) { r.Start = day.Add(40 * time.Minute) }),
		"a bucket still open":     with(func(r *metrics.ImportRow) { r.Tier, r.Samples = metrics.Tier120, 30 }),
		"older than retention":    with(func(r *metrics.ImportRow) { r.Start = day.Add(-12 * time.Hour) }),
		"about to be pruned":      with(func(r *metrics.ImportRow) { r.Tier, r.Samples, r.Start = metrics.Tier1, 1, now.Add(-58*time.Minute) }),
		"a null":                  with(func(r *metrics.ImportRow) { r.Data = json.RawMessage(`{"cpu":null}`) }),
		"the chart's time":        with(func(r *metrics.ImportRow) { r.Data = json.RawMessage(`{"t":1}`) }),
		"larger than 64 KiB":      with(func(r *metrics.ImportRow) { r.Data = json.RawMessage(`{"cpu":1` + strings.Repeat(" ", 64<<10) + `}`) }),
		"no samples":              with(func(r *metrics.ImportRow) { r.Samples = 0 }),
		"more samples than fit":   with(func(r *metrics.ImportRow) { r.Samples = 11 }),
		"samples beyond a column": with(func(r *metrics.ImportRow) { r.Samples = 1 << 40 }),
		"data that is no JSON":    with(func(r *metrics.ImportRow) { r.Data = json.RawMessage(`{"cpu":`) }),
		"data that is no object":  with(func(r *metrics.ImportRow) { r.Data = json.RawMessage(`null`) }),
		"data without a value":    with(func(r *metrics.ImportRow) { r.Data = json.RawMessage(`{}`) }),
		"data with a text":        with(func(r *metrics.ImportRow) { r.Data = json.RawMessage(`{"cpu":"secret"}`) }),
		"data that is no UTF-8":   with(func(r *metrics.ImportRow) { r.Data = json.RawMessage("{\"cpu\xff\":1}") }),
	}
	for name, row := range bad {
		mustImport(t, ctx, repo, srv1, row)
		if got := count(t, d, "1 = 1"); got != "0" {
			t.Errorf("%s: stored", name)
			dbtest.Exec(t, d, `DELETE FROM metric_samples`)
		}
	}

	// One bad row doesn't keep the others out, and all are one log line.
	out.Reset()
	rows := []metrics.ImportRow{good}
	for _, row := range bad {
		rows = append(rows, row)
	}
	mustImport(t, ctx, repo, srv1, rows...)
	if got := count(t, d, "1 = 1"); got != "1" {
		t.Errorf("%s rows stored, want the good one", got)
	}
	if lines := strings.Count(strings.TrimSpace(out.String()), "\n") + 1; lines != 1 || !strings.Contains(out.String(), srv1) {
		t.Errorf("logged %d lines:\n%s", lines, out.String())
	}
	if strings.Contains(out.String(), "secret") {
		t.Errorf("the log quotes a row: %s", out.String())
	}

	// A row that is no longer kept is ordinary: an agent prunes once an hour.
	out.Reset()
	mustImport(t, ctx, repo, srv1, bad["older than retention"], bad["about to be pruned"])
	if out.Len() != 0 {
		t.Errorf("logged for expired rows: %s", out.String())
	}

	// An agent's clock may be ahead by as much as its live samples' may.
	ahead := day.Add(33 * time.Minute)
	mustImport(t, ctx, repo, srv1, offer("", metrics.Tier1, ahead, 1, `{"cpu":1}`))
	if got := series(t, ctx, repo, srv1, "", metrics.Tier1); len(got) != 1 || !got[0].Start.Equal(ahead) {
		t.Errorf("a minute of a clock slightly ahead: %+v", got)
	}
}
