package metric

import (
	"context"

	"winterflow/internal/infra/db/backend"
	pgsqlgen "winterflow/internal/infra/db/sqlc/gen/pgsql"
)

type pgsqlQuerier struct{}

var _ querier = pgsqlQuerier{}

func (pgsqlQuerier) InsertMetricSample(ctx context.Context, db backend.DBTX, p insertParams) error {
	return pgsqlgen.New(db).InsertMetricSample(ctx, pgsqlgen.InsertMetricSampleParams(p))
}

func (pgsqlQuerier) ListMetricSamples(ctx context.Context, db backend.DBTX, p listParams) ([]sampleRow, error) {
	return convert(pgsqlgen.New(db).ListMetricSamples(ctx, pgsqlgen.ListMetricSamplesParams(p)))
}

func (pgsqlQuerier) ListServerAppMetricSamples(ctx context.Context, db backend.DBTX, p appsParams) ([]sampleRow, error) {
	return convert(pgsqlgen.New(db).ListServerAppMetricSamples(ctx, pgsqlgen.ListServerAppMetricSamplesParams(p)))
}

func (pgsqlQuerier) DeleteMetricSamplesBefore(ctx context.Context, db backend.DBTX, p pruneParams) (int64, error) {
	return pgsqlgen.New(db).DeleteMetricSamplesBefore(ctx, pgsqlgen.DeleteMetricSamplesBeforeParams(p))
}

func (pgsqlQuerier) ListMetricSamplesInRange(ctx context.Context, db backend.DBTX, p rangeParams) ([]sampleRow, error) {
	return convert(pgsqlgen.New(db).ListMetricSamplesInRange(ctx, pgsqlgen.ListMetricSamplesInRangeParams(p)))
}

func (pgsqlQuerier) ListAppIDsByServer(ctx context.Context, db backend.DBTX, serverID string) ([]string, error) {
	return pgsqlgen.New(db).ListAppIDsByServer(ctx, serverID)
}

func (pgsqlQuerier) PutFullerMetricSample(ctx context.Context, db backend.DBTX, p fullerParams) (int64, error) {
	return pgsqlgen.New(db).PutFullerMetricSample(ctx, pgsqlgen.PutFullerMetricSampleParams(p))
}

func (pgsqlQuerier) ListTargetMetricSamplesInRange(ctx context.Context, db backend.DBTX, p targetRangeParams) ([]sampleRow, error) {
	return convert(pgsqlgen.New(db).ListTargetMetricSamplesInRange(ctx, pgsqlgen.ListTargetMetricSamplesInRangeParams(p)))
}

func (pgsqlQuerier) ListServerMetricHistory(ctx context.Context, db backend.DBTX, p historyParams) ([]sampleRow, error) {
	return convert(pgsqlgen.New(db).ListServerMetricHistory(ctx, pgsqlgen.ListServerMetricHistoryParams(p)))
}

func (pgsqlQuerier) ListServerMetricSampleCounts(ctx context.Context, db backend.DBTX, p countParams) ([]countRow, error) {
	rows, err := pgsqlgen.New(db).ListServerMetricSampleCounts(ctx, pgsqlgen.ListServerMetricSampleCountsParams(p))
	if err != nil {
		return nil, err
	}
	out := make([]countRow, len(rows))
	for i, row := range rows {
		out[i] = countRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return pgsqlgen.New(db).LockServerForRuns(ctx, serverID)
}

func (pgsqlQuerier) LockAppsForSamples(ctx context.Context, db backend.DBTX, serverID string) ([]string, error) {
	return pgsqlgen.New(db).LockAppsForSamples(ctx, serverID)
}

func convert(rows []pgsqlgen.MetricSample, err error) ([]sampleRow, error) {
	if err != nil {
		return nil, err
	}
	out := make([]sampleRow, len(rows))
	for i, row := range rows {
		out[i] = sampleRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) LockServerForProblems(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return pgsqlgen.New(db).LockServerForProblems(ctx, serverID)
}

func (pgsqlQuerier) ListLiveMetricSamplesInRange(ctx context.Context, db backend.DBTX, p liveParams) ([]sampleRow, error) {
	return convert(pgsqlgen.New(db).ListLiveMetricSamplesInRange(ctx, pgsqlgen.ListLiveMetricSamplesInRangeParams(p)))
}
