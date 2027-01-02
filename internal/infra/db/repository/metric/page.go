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
				// One that can't be read is passed over, like in a chart:
				// it would stop every catch-up at this page.
				if h, n, ok := r.historyRow(row); ok {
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

// historyRow is a row as it is sent, and its length in a JSON array.
func (r *Repo) historyRow(row sampleRow) (command.HistoryRow, int, bool) {
	b, ok := r.hydrate(row)
	if !ok {
		return command.HistoryRow{}, 0, false
	}
	if len(b.Data) == 0 || len(row.Data) > metrics.MaxImportData {
		r.log.Warn("metric_samples: a row that no API takes is left out", "server_id", row.ServerID, "app_id", row.AppID, "bytes", len(row.Data))
		return command.HistoryRow{}, 0, false
	}
	h := command.HistoryRow{AppID: row.AppID, Tier: int(row.Tier), Start: row.BucketStart.Time().UnixMilli(),
		Samples: int(row.Samples), Data: json.RawMessage(row.Data)}
	raw, err := json.Marshal(h)
	return h, len(raw) + 1, err == nil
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
