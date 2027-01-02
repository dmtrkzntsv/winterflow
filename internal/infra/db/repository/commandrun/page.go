package commandrun

import (
	"context"
	"encoding/json"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
)

// historyChunk is how many runs History reads at once: between two chunks the
// connection, SQLite's only one, is free for others.
const historyChunk = 200

// minID sorts before every uuid, and Postgres takes it for one.
const minID = "00000000-0000-0000-0000-000000000000"

// History answers a page of the server's ended runs; see
// port.CommandRunRepository. They are encoded while no connection is held.
func (r *Repo) History(ctx context.Context, serverID string, since, notBefore, through time.Time, after port.HistoryKey, maxBytes int) ([]command.Run, *port.HistoryKey, error) {
	out := []command.Run{}
	if !r.validID(serverID) {
		return out, nil, nil
	}
	size, last := 0, after
	// Before the first page no app id counts: the cursor is a millisecond early.
	p := recentParams{ServerID: serverID, FromMs: since.UnixMilli(), ToMs: through.UnixMilli(), NotBefore: notBefore.UnixMilli(),
		CEndedAt: since.UnixMilli() - 1, CAppID: minID, RowLimit: historyChunk}
	if after != (port.HistoryKey{}) {
		p.CEndedAt, p.CAppID, p.CRunID = after.At.UnixMilli(), after.AppID, after.RunID
	}
	for {
		p.FromMs = max(p.FromMs, p.CEndedAt)
		rows, err := r.q.ListServerEndedCommandRuns(ctx, r.tx.Querier(ctx), p)
		if err != nil {
			return nil, nil, err
		}
		for _, row := range rows {
			// One that can't be read is passed over: it would stop every
			// catch-up at this page.
			if run, n, err := historyRun(row); err != nil {
				if r.log != nil {
					r.log.Warn("command runs: a stored run can't be read and is left out", "server_id", serverID, "app_id", row.AppID, "run_id", row.RunID)
				}
			} else {
				if len(out) > 0 && size+n > maxBytes {
					return out, &last, nil
				}
				out, size = append(out, run), size+n
			}
			last = port.HistoryKey{At: fromMilli(*row.EndedAt), AppID: row.AppID, RunID: row.RunID}
		}
		if len(rows) < historyChunk {
			return out, nil, nil
		}
		p.CEndedAt, p.CAppID, p.CRunID = last.At.UnixMilli(), last.AppID, last.RunID
	}
}

// historyRun is a run as lists show it, which bounds it, and its length in a
// JSON array.
func historyRun(row runRow) (command.Run, int, error) {
	stored, err := hydrate(row)
	if err != nil {
		return command.Run{}, 0, err
	}
	run := command.CutRun(stored.Run)
	raw, err := json.Marshal(run)
	return run, len(raw) + 1, err
}
