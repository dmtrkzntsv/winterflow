package metric

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"winterflow/internal/domain/metrics"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/types"
)

// chunkRows is how many rows are written in one transaction: on Postgres it
// keeps the server's run records and app deletions waiting.
const chunkRows = 300

// SetClock replaces the clock that ImportSamples checks rows against, for the
// tests of other packages. It must be called before the repository is used.
func (r *Repo) SetClock(now func() time.Time) { r.now = now }

// ImportSamples stores rows the server kept while they could not reach the
// API: a minute only when it is missing (every one has a single sample), a
// coarser row also over one with fewer samples. Rows that fail
// metrics.ImportRow.Check are left out, which is logged once. It answers the
// apps of the other rows that the server does not have, whose rows are not
// stored. A server that is gone stores nothing. After an error some of the rows
// may be stored; the same rows can be sent again.
func (r *Repo) ImportSamples(ctx context.Context, serverID string, rows []metrics.ImportRow) ([]string, error) {
	rows = r.usable(serverID, rows)
	if len(rows) == 0 {
		return nil, nil
	}
	slices.SortFunc(rows, func(a, b metrics.ImportRow) int {
		return cmp.Or(cmp.Compare(a.Tier, b.Tier), cmp.Compare(a.AppID, b.AppID), a.Start.Compare(b.Start))
	})
	samples := make([]fullerParams, 0, len(rows))
	for _, row := range rows {
		samples = append(samples, fullerParams{
			ServerID: serverID, AppID: row.AppID, Tier: int64(row.Tier), BucketStart: types.DateTime(row.Start),
			Samples: int64(row.Samples), Data: string(row.Data), Imported: true,
		})
	}
	_, unknown, err := r.put(ctx, serverID, samples)
	if err != nil {
		return nil, err
	}
	slices.Sort(unknown)
	return slices.Compact(unknown), nil
}

// put writes rows of one server, which are in the order of tier, app and time,
// in transactions of chunkRows: each where it is missing or has more samples
// than the stored one. The comparison is the statement's own, since a rollup in
// another process may write the same bucket at this moment. It answers how
// many it wrote, and the app of each row whose app the server does not have.
//
// Each transaction locks the server's row, then its apps', then the samples in
// their order. Deletions of servers and apps, syncs and the rollup have the
// same order, and pruning deletes only rows that nothing here writes any more
// (importMargin), so none of them waits for another in a ring.
func (r *Repo) put(ctx context.Context, serverID string, rows []fullerParams) (written int, unknown []string, err error) {
	for chunk := range slices.Chunk(rows, chunkRows) {
		n, gone := 0, false
		err := r.tx.WithTx(ctx, func(ctx context.Context) error {
			q := r.tx.Querier(ctx)
			known, err := r.lockTargets(ctx, q, serverID)
			if err != nil {
				return err
			}
			if gone = known == nil; gone {
				return nil
			}
			for _, row := range chunk {
				if !known[row.AppID] {
					unknown = append(unknown, row.AppID)
					continue
				}
				changed, err := r.q.PutFullerMetricSample(ctx, q, row)
				if err != nil {
					return err
				}
				n += int(changed)
			}
			return nil
		})
		if err != nil {
			return written, unknown, err
		}
		if gone {
			return written, nil, nil
		}
		written += n
	}
	return written, unknown, nil
}

// usable is the rows that can be stored, in a slice of its own. Those that are
// only too old are left out without a word.
func (r *Repo) usable(serverID string, rows []metrics.ImportRow) []metrics.ImportRow {
	now := r.now()
	out := make([]metrics.ImportRow, 0, len(rows))
	refused, total := map[string]int{}, 0
	for _, row := range rows {
		switch err := row.Check(now); {
		case err == nil:
			out = append(out, row)
		case !errors.Is(err, metrics.ErrRowExpired):
			refused[err.Error()]++
			total++
		}
	}
	if total > 0 {
		r.log.Warn("metric_samples: rows of a server's history refused", "server_id", serverID, "rows", total, "reasons", refused)
	}
	return out
}

// lockTargets is whose samples can be stored: the server ("") and its apps,
// the missing ones too. On Postgres none of them can be deleted until the
// transaction ends. nil: the server is gone.
func (r *Repo) lockTargets(ctx context.Context, q backend.DBTX, serverID string) (map[string]bool, error) {
	if _, err := r.q.LockServerForRuns(ctx, q, serverID); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	ids, err := r.q.LockAppsForSamples(ctx, q, serverID)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{"": true}
	for _, id := range ids {
		known[id] = true
	}
	return known, nil
}

// Rebuild builds the server's closed buckets since since again, the one that
// since is in included, from the finer rows that are there now, finest first
// like Rollup: one that was built before all its rows had arrived is
// replaced. A bucket whose finer rows are partly past their retention comes
// out with fewer samples than the stored one, which then stays. It reports how
// many rows it wrote.
func (r *Repo) Rebuild(ctx context.Context, serverID string, since, now time.Time) (int, error) {
	total := 0
	for _, p := range metrics.RollupPairs {
		n, err := r.rebuildPair(ctx, serverID, p, since, now)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (r *Repo) rebuildPair(ctx context.Context, serverID string, p metrics.RollupPair, since, now time.Time) (int, error) {
	lower, upper := rollupWindow(p, now)
	if from := p.To.BucketStart(since); from.After(lower) {
		lower = from
	}
	if !upper.After(lower) {
		return 0, nil
	}
	// What is read here may change before it is written: a row that another
	// process stored fuller meanwhile stays, and who stores finer rows builds
	// the buckets again afterwards.
	q := r.tx.Querier(ctx)
	from, to := types.DateTime(lower), types.DateTime(upper)
	stored, err := r.q.ListServerMetricSampleCounts(ctx, q, countParams{
		ServerID: serverID, Tier: int64(p.To), FromTime: from, ToTime: to,
	})
	if err != nil {
		return 0, err
	}
	have := make(map[target]int, len(stored))
	for _, row := range stored {
		have[target{serverID, row.AppID, row.BucketStart.Time().UTC()}] = int(row.Samples)
	}
	apps, err := r.q.ListAppIDsByServer(ctx, q, serverID)
	if err != nil {
		return 0, err
	}
	slices.Sort(apps)

	// One target at a time, since all rows of a server with many apps can take
	// hundreds of megabytes.
	written := 0
	var rows []fullerParams
	flush := func() error {
		// Rows of apps that were deleted meanwhile are not written.
		n, _, err := r.put(ctx, serverID, rows)
		written += n
		rows = rows[:0]
		return err
	}
	for _, appID := range append([]string{""}, apps...) {
		src, err := r.q.ListTargetMetricSamplesInRange(ctx, q, targetRangeParams{
			ServerID: serverID, AppID: appID, Tier: int64(p.From), FromTime: from, ToTime: to,
		})
		if err != nil {
			return written, err
		}
		keys, groups := r.group(src, p.To, nil)
		for _, k := range keys {
			b := metrics.Rollup(k.start, groups[k])
			if b.Samples <= have[target{serverID, appID, k.start}] {
				continue
			}
			data, err := json.Marshal(b.Data)
			if err != nil {
				return written, err
			}
			rows = append(rows, fullerParams{
				ServerID: serverID, AppID: appID, Tier: int64(p.To), BucketStart: types.DateTime(b.Start),
				Samples: int64(b.Samples), Data: string(data),
			})
		}
		if len(rows) >= chunkRows {
			if err := flush(); err != nil {
				return written, err
			}
		}
	}
	return written, flush()
}
