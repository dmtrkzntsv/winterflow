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

// Everything here locks the server's row, then its apps', then writes rows by
// tier, app and time: the order deletions, syncs and the rollup have too, so
// that none of them waits for another in a ring.

// SetClock replaces the clock that ImportSamples checks rows against, for the
// tests of other packages. It must be called before the repository is used.
func (r *Repo) SetClock(now func() time.Time) { r.now = now }

// ImportSamples stores rows the server kept while they could not reach the
// API: a minute only when it is missing (every one has a single sample), a
// coarser row also over one with fewer samples. Rows that fail
// metrics.ImportRow.Check are left out, which is logged once. It answers the
// apps of the other rows that the server does not have, whose rows are not
// stored. A server that is gone stores nothing.
func (r *Repo) ImportSamples(ctx context.Context, serverID string, rows []metrics.ImportRow) ([]string, error) {
	rows = r.usable(serverID, rows)
	if len(rows) == 0 {
		return nil, nil
	}
	slices.SortFunc(rows, func(a, b metrics.ImportRow) int {
		return cmp.Or(cmp.Compare(a.Tier, b.Tier), cmp.Compare(a.AppID, b.AppID), a.Start.Compare(b.Start))
	})
	var unknown []string
	err := r.tx.WithTx(ctx, func(ctx context.Context) error {
		unknown = nil
		q := r.tx.Querier(ctx)
		known, err := r.lockTargets(ctx, q, serverID)
		if err != nil || known == nil {
			return err
		}
		for _, row := range rows {
			if !known[row.AppID] {
				unknown = append(unknown, row.AppID)
				continue
			}
			if _, err := r.q.PutFullerMetricSample(ctx, q, fullerParams{
				ServerID: serverID, AppID: row.AppID, Tier: int64(row.Tier), BucketStart: types.DateTime(row.Start),
				Samples: int64(row.Samples), Data: string(row.Data),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(unknown)
	return slices.Compact(unknown), nil
}

// usable is the rows that can be stored, in a slice of its own.
func (r *Repo) usable(serverID string, rows []metrics.ImportRow) []metrics.ImportRow {
	now := r.now()
	out := make([]metrics.ImportRow, 0, len(rows))
	refused := map[string]int{}
	for _, row := range rows {
		if err := row.Check(now); err != nil {
			refused[err.Error()]++
			continue
		}
		out = append(out, row)
	}
	if len(refused) > 0 {
		r.log.Warn("metric_samples: rows of a server's history refused", "server_id", serverID, "rows", len(rows)-len(out), "reasons", refused)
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
	written := 0
	err := r.tx.WithTx(ctx, func(ctx context.Context) error {
		written = 0
		q := r.tx.Querier(ctx)
		known, err := r.lockTargets(ctx, q, serverID)
		if err != nil || known == nil {
			return err
		}
		src, err := r.q.ListServerMetricSamplesInRange(ctx, q, serverRangeParams{
			ServerID: serverID, Tier: int64(p.From), FromTime: types.DateTime(lower), ToTime: types.DateTime(upper),
		})
		if err != nil {
			return err
		}
		keys, groups := r.group(src, p.To, nil)
		for _, k := range keys {
			if !known[k.appID] {
				continue
			}
			b := metrics.Rollup(k.start, groups[k])
			data, err := json.Marshal(b.Data)
			if err != nil {
				return err
			}
			// The comparison is the statement's own: a rollup in another
			// process may write the same bucket at this moment.
			n, err := r.q.PutFullerMetricSample(ctx, q, fullerParams{
				ServerID: serverID, AppID: k.appID, Tier: int64(p.To), BucketStart: types.DateTime(b.Start),
				Samples: int64(b.Samples), Data: string(data),
			})
			if err != nil {
				return err
			}
			written += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return written, nil
}
