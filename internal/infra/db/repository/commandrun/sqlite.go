package commandrun

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

func (sqliteQuerier) LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return sqlitegen.New(db).LockServerForRuns(ctx, serverID)
}

func (sqliteQuerier) LockAppOnServer(ctx context.Context, db backend.DBTX, p lockParams) (string, error) {
	return sqlitegen.New(db).LockAppOnServer(ctx, p)
}

func (sqliteQuerier) UpsertCommandRun(ctx context.Context, db backend.DBTX, p upsertParams) error {
	return sqlitegen.New(db).UpsertCommandRun(ctx, p)
}

func (sqliteQuerier) MarkCommandRunLost(ctx context.Context, db backend.DBTX, p lostParams) (int64, error) {
	return sqlitegen.New(db).MarkCommandRunLost(ctx, p)
}

func (sqliteQuerier) PruneCommandRuns(ctx context.Context, db backend.DBTX, p pruneParams) (int64, error) {
	return sqlitegen.New(db).PruneCommandRuns(ctx, p)
}

func (sqliteQuerier) ListLiveCommandRunKeys(ctx context.Context, db backend.DBTX, serverID string) ([]liveRow, error) {
	return sqlitegen.New(db).ListLiveCommandRunKeys(ctx, serverID)
}

func (sqliteQuerier) GetAppServer(ctx context.Context, db backend.DBTX, appID string) (string, error) {
	app, err := sqlitegen.New(db).GetApp(ctx, appID)
	return app.ServerID, err
}

func (sqliteQuerier) ListAppCommandRuns(ctx context.Context, db backend.DBTX, p appParams) ([]runRow, error) {
	return sqlitegen.New(db).ListAppCommandRuns(ctx, p)
}

func (sqliteQuerier) ListEndedCommandRuns(ctx context.Context, db backend.DBTX, p endedParams) ([]runRow, error) {
	return sqlitegen.New(db).ListEndedCommandRuns(ctx, p)
}

func (sqliteQuerier) ListLiveCommandRuns(ctx context.Context, db backend.DBTX, p liveParams) ([]runRow, error) {
	return sqlitegen.New(db).ListLiveCommandRuns(ctx, p)
}

func (sqliteQuerier) ListServerEndedCommandRuns(ctx context.Context, db backend.DBTX, p recentParams) ([]runRow, error) {
	return sqlitegen.New(db).ListServerEndedCommandRuns(ctx, p)
}
