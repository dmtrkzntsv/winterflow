package historysync

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

func (sqliteQuerier) GetServerHistorySync(ctx context.Context, db backend.DBTX, serverID string) (syncRow, error) {
	return sqlitegen.New(db).GetServerHistorySync(ctx, serverID)
}

func (sqliteQuerier) AdvanceMetricsSync(ctx context.Context, db backend.DBTX, p metricsParams) error {
	return sqlitegen.New(db).AdvanceMetricsSync(ctx, p)
}

func (sqliteQuerier) AdvanceRunsSync(ctx context.Context, db backend.DBTX, p runsParams) error {
	return sqlitegen.New(db).AdvanceRunsSync(ctx, p)
}

func (sqliteQuerier) AdvanceDayAsked(ctx context.Context, db backend.DBTX, p dayParams) error {
	return sqlitegen.New(db).AdvanceDayAsked(ctx, p)
}
