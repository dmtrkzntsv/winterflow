package historysync

import (
	"context"

	"winterflow/internal/infra/db/backend"
	pgsqlgen "winterflow/internal/infra/db/sqlc/gen/pgsql"
)

type pgsqlQuerier struct{}

var _ querier = pgsqlQuerier{}

func (pgsqlQuerier) GetServerHistorySync(ctx context.Context, db backend.DBTX, serverID string) (syncRow, error) {
	row, err := pgsqlgen.New(db).GetServerHistorySync(ctx, serverID)
	return syncRow(row), err
}

func (pgsqlQuerier) AdvanceMetricsSync(ctx context.Context, db backend.DBTX, p metricsParams) error {
	return pgsqlgen.New(db).AdvanceMetricsSync(ctx, pgsqlgen.AdvanceMetricsSyncParams(p))
}

func (pgsqlQuerier) AdvanceRunsSync(ctx context.Context, db backend.DBTX, p runsParams) error {
	return pgsqlgen.New(db).AdvanceRunsSync(ctx, pgsqlgen.AdvanceRunsSyncParams(p))
}

func (pgsqlQuerier) AdvanceDayAsked(ctx context.Context, db backend.DBTX, p dayParams) error {
	return pgsqlgen.New(db).AdvanceDayAsked(ctx, pgsqlgen.AdvanceDayAskedParams(p))
}
