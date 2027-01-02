package commandrun

import (
	"context"

	"winterflow/internal/infra/db/backend"
	pgsqlgen "winterflow/internal/infra/db/sqlc/gen/pgsql"
)

type pgsqlQuerier struct{}

var _ querier = pgsqlQuerier{}

func (pgsqlQuerier) LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return pgsqlgen.New(db).LockServerForRuns(ctx, serverID)
}

func (pgsqlQuerier) LockAppOnServer(ctx context.Context, db backend.DBTX, p lockParams) (string, error) {
	return pgsqlgen.New(db).LockAppOnServer(ctx, pgsqlgen.LockAppOnServerParams(p))
}

func (pgsqlQuerier) UpsertCommandRun(ctx context.Context, db backend.DBTX, p upsertParams) error {
	return pgsqlgen.New(db).UpsertCommandRun(ctx, pgsqlgen.UpsertCommandRunParams(p))
}

func (pgsqlQuerier) MarkCommandRunLost(ctx context.Context, db backend.DBTX, p lostParams) (int64, error) {
	return pgsqlgen.New(db).MarkCommandRunLost(ctx, pgsqlgen.MarkCommandRunLostParams(p))
}

func (pgsqlQuerier) PruneCommandRuns(ctx context.Context, db backend.DBTX, p pruneParams) (int64, error) {
	return pgsqlgen.New(db).PruneCommandRuns(ctx, pgsqlgen.PruneCommandRunsParams(p))
}

func (pgsqlQuerier) ListLiveCommandRunKeys(ctx context.Context, db backend.DBTX, serverID string) ([]liveRow, error) {
	rows, err := pgsqlgen.New(db).ListLiveCommandRunKeys(ctx, serverID)
	if err != nil {
		return nil, err
	}
	out := make([]liveRow, len(rows))
	for i, row := range rows {
		out[i] = liveRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) GetAppServer(ctx context.Context, db backend.DBTX, appID string) (string, error) {
	app, err := pgsqlgen.New(db).GetApp(ctx, appID)
	return app.ServerID, err
}

func (pgsqlQuerier) ListAppCommandRuns(ctx context.Context, db backend.DBTX, p appParams) ([]runRow, error) {
	rows, err := pgsqlgen.New(db).ListAppCommandRuns(ctx, pgsqlgen.ListAppCommandRunsParams(p))
	if err != nil {
		return nil, err
	}
	out := make([]runRow, len(rows))
	for i, row := range rows {
		out[i] = runRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) ListEndedCommandRuns(ctx context.Context, db backend.DBTX, p endedParams) ([]runRow, error) {
	rows, err := pgsqlgen.New(db).ListEndedCommandRuns(ctx, pgsqlgen.ListEndedCommandRunsParams(p))
	if err != nil {
		return nil, err
	}
	out := make([]runRow, len(rows))
	for i, row := range rows {
		out[i] = runRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) ListLiveCommandRuns(ctx context.Context, db backend.DBTX, p liveParams) ([]runRow, error) {
	rows, err := pgsqlgen.New(db).ListLiveCommandRuns(ctx, pgsqlgen.ListLiveCommandRunsParams(p))
	if err != nil {
		return nil, err
	}
	out := make([]runRow, len(rows))
	for i, row := range rows {
		out[i] = runRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) ListServerEndedCommandRuns(ctx context.Context, db backend.DBTX, p recentParams) ([]runRow, error) {
	rows, err := pgsqlgen.New(db).ListServerEndedCommandRuns(ctx, pgsqlgen.ListServerEndedCommandRunsParams(p))
	if err != nil {
		return nil, err
	}
	out := make([]runRow, len(rows))
	for i, row := range rows {
		out[i] = runRow(row)
	}
	return out, nil
}
