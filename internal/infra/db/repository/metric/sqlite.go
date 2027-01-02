package metric

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

func (sqliteQuerier) InsertMetricSample(ctx context.Context, db backend.DBTX, p insertParams) error {
	return sqlitegen.New(db).InsertMetricSample(ctx, p)
}

func (sqliteQuerier) ListMetricSamples(ctx context.Context, db backend.DBTX, p listParams) ([]sampleRow, error) {
	return sqlitegen.New(db).ListMetricSamples(ctx, p)
}

func (sqliteQuerier) ListServerAppMetricSamples(ctx context.Context, db backend.DBTX, p appsParams) ([]sampleRow, error) {
	return sqlitegen.New(db).ListServerAppMetricSamples(ctx, p)
}

func (sqliteQuerier) DeleteMetricSamplesBefore(ctx context.Context, db backend.DBTX, p pruneParams) (int64, error) {
	return sqlitegen.New(db).DeleteMetricSamplesBefore(ctx, p)
}

func (sqliteQuerier) ListMetricSamplesInRange(ctx context.Context, db backend.DBTX, p rangeParams) ([]sampleRow, error) {
	return sqlitegen.New(db).ListMetricSamplesInRange(ctx, p)
}

func (sqliteQuerier) ListAppIDsByServer(ctx context.Context, db backend.DBTX, serverID string) ([]string, error) {
	return sqlitegen.New(db).ListAppIDsByServer(ctx, serverID)
}

func (sqliteQuerier) LockServerForProblems(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return sqlitegen.New(db).LockServerForProblems(ctx, serverID)
}

func (sqliteQuerier) PutFullerMetricSample(ctx context.Context, db backend.DBTX, p fullerParams) (int64, error) {
	return sqlitegen.New(db).PutFullerMetricSample(ctx, p)
}

func (sqliteQuerier) ListTargetMetricSamplesInRange(ctx context.Context, db backend.DBTX, p targetRangeParams) ([]sampleRow, error) {
	return sqlitegen.New(db).ListTargetMetricSamplesInRange(ctx, p)
}

func (sqliteQuerier) ListServerMetricHistory(ctx context.Context, db backend.DBTX, p historyParams) ([]sampleRow, error) {
	return sqlitegen.New(db).ListServerMetricHistory(ctx, p)
}

func (sqliteQuerier) ListServerMetricSampleCounts(ctx context.Context, db backend.DBTX, p countParams) ([]countRow, error) {
	return sqlitegen.New(db).ListServerMetricSampleCounts(ctx, p)
}

func (sqliteQuerier) LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return sqlitegen.New(db).LockServerForRuns(ctx, serverID)
}

func (sqliteQuerier) LockAppsForSamples(ctx context.Context, db backend.DBTX, serverID string) ([]string, error) {
	return sqlitegen.New(db).LockAppsForSamples(ctx, serverID)
}

func (sqliteQuerier) ListLiveMetricSamplesInRange(ctx context.Context, db backend.DBTX, p liveParams) ([]sampleRow, error) {
	return sqlitegen.New(db).ListLiveMetricSamplesInRange(ctx, p)
}
