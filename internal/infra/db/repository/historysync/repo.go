// Package historysync implements port.HistorySyncRepository over
// server_history_sync.
package historysync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

// Row and parameter types are SQLite's; pgsql.go converts Postgres's
// identically shaped ones.
type (
	syncRow       = sqlitegen.GetServerHistorySyncRow
	metricsParams = sqlitegen.AdvanceMetricsSyncParams
	runsParams    = sqlitegen.AdvanceRunsSyncParams
	dayParams     = sqlitegen.AdvanceDayAskedParams
)

type querier interface {
	GetServerHistorySync(ctx context.Context, db backend.DBTX, serverID string) (syncRow, error)
	AdvanceMetricsSync(ctx context.Context, db backend.DBTX, p metricsParams) error
	AdvanceRunsSync(ctx context.Context, db backend.DBTX, p runsParams) error
	AdvanceDayAsked(ctx context.Context, db backend.DBTX, p dayParams) error
}

// Repo is the server_history_sync repository.
type Repo struct {
	tx *backend.TxManager
	q  querier
}

var _ port.HistorySyncRepository = (*Repo)(nil)

// New builds the repository for driver (backend.SQLite or backend.Postgres).
func New(tx *backend.TxManager, driver string) (*Repo, error) {
	switch driver {
	case backend.SQLite:
		return &Repo{tx: tx, q: sqliteQuerier{}}, nil
	case backend.Postgres:
		return &Repo{tx: tx, q: pgsqlQuerier{}}, nil
	}
	return nil, fmt.Errorf("history sync repository: unknown database driver %q", driver)
}

// Get reads the times; none is before the server's enrollment.
func (r *Repo) Get(ctx context.Context, serverID string) (port.HistorySync, error) {
	row, err := r.q.GetServerHistorySync(ctx, r.tx.Querier(ctx), serverID)
	if errors.Is(err, sql.ErrNoRows) {
		return port.HistorySync{}, fmt.Errorf("server %s: %w", serverID, model.ErrNotFound)
	}
	if err != nil {
		return port.HistorySync{}, err
	}
	enrolled := row.CreatedAt.Time().UTC()
	since := func(ms *int64) time.Time {
		if ms == nil || time.UnixMilli(*ms).Before(enrolled) {
			return enrolled
		}
		return time.UnixMilli(*ms).UTC()
	}
	return port.HistorySync{Metrics: since(row.MetricsSyncedAt), Runs: since(row.RunsSyncedAt), Day: since(row.DayAskedAt), Enrolled: enrolled}, nil
}

// Advance moves one kind's time forward, in one statement.
func (r *Repo) Advance(ctx context.Context, serverID, kind string, to time.Time) error {
	q := r.tx.Querier(ctx)
	switch kind {
	case port.HistoryMetrics:
		return r.q.AdvanceMetricsSync(ctx, q, metricsParams{ServerID: serverID, SyncedAt: to.UnixMilli()})
	case port.HistoryRuns:
		return r.q.AdvanceRunsSync(ctx, q, runsParams{ServerID: serverID, SyncedAt: to.UnixMilli()})
	case port.HistoryDay:
		return r.q.AdvanceDayAsked(ctx, q, dayParams{ServerID: serverID, SyncedAt: to.UnixMilli()})
	}
	return fmt.Errorf("history sync: unknown kind %q", kind)
}
