package metric

import (
	"context"
	"encoding/json"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/types"
)

// historyChunk is how many rows History reads at once: between two chunks the
// connection, SQLite's only one, is free for the minute's samples.
const historyChunk = 500

// History answers a page of the server's rows; see port.MetricRepository. The
// rows are checked and encoded while no connection is held.
func (r *Repo) History(ctx context.Context, serverID string, since, notBefore, through time.Time, after port.HistoryKey, maxBytes int) ([]command.HistoryRow, *port.HistoryKey, error) {
	out := []command.HistoryRow{}
	size, last := 0, after
	leftOut := map[string]int{}
	defer func() {
		if len(leftOut) > 0 {
			r.log.Warn("metric_samples: rows that no API takes are left out of the history", "server_id", serverID, "rows", leftOut)
		}
	}()
	for _, tier := range metrics.Tiers {
		if int(tier) < after.Tier {
			continue
		}
		// Buckets are aligned, so the first that ends after since is the one
		// that since is in. Stored times are whole seconds.
		from := later(tier.BucketStart(since), wholeSecond(notBefore))
		p := historyParams{ServerID: serverID, Tier: int64(tier), ToTime: types.DateTime(wholeSecond(through)), RowLimit: historyChunk,
			AfterTime: types.DateTime(from.Add(-time.Second))}
		if int(tier) == after.Tier {
			from = later(from, after.At)
			p.AfterTime, p.AfterApp = types.DateTime(after.At), after.AppID
		}
		for {
			p.FromTime = types.DateTime(from)
			rows, err := r.q.ListServerMetricHistory(ctx, r.tx.Querier(ctx), p)
			if err != nil {
				return nil, nil, err
			}
			for _, row := range rows {
				// One that the API would refuse, such as one from before rows
				// had limits, is passed over: it costs itself and no page.
				if h, n, err := historyRow(row); err != nil {
					leftOut[err.Error()]++
				} else {
					if len(out) > 0 && size+n > maxBytes {
						return out, &last, nil
					}
					out, size = append(out, h), size+n
				}
				last = port.HistoryKey{Tier: int(tier), At: row.BucketStart.Time(), AppID: row.AppID}
			}
			if len(rows) < historyChunk {
				break
			}
			from = last.At
			p.AfterTime, p.AfterApp = types.DateTime(last.At), last.AppID
		}
	}
	return out, nil, nil
}

// historyRow is a row as it is sent, and its length in a JSON array. A row
// that no API would store is an error.
func historyRow(row sampleRow) (command.HistoryRow, int, error) {
	h := command.HistoryRow{AppID: row.AppID, Tier: int(row.Tier), Start: row.BucketStart.Time().UnixMilli(),
		Samples: int(row.Samples), Data: json.RawMessage(row.Data)}
	if err := metrics.CheckData(h.Data); err != nil {
		return h, 0, err
	}
	raw, err := json.Marshal(h)
	return h, len(raw) + 1, err
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// wholeSecond is t, or the next full second: a whole second is before t, or
// not, exactly when it is before that.
func wholeSecond(t time.Time) time.Time {
	if s := t.Truncate(time.Second); s.Before(t) {
		return s.Add(time.Second)
	}
	return t
}
