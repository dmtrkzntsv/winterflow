package commandrun

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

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

func (sqliteQuerier) ListLiveCommandRuns(ctx context.Context, db backend.DBTX, serverID string) ([]liveRow, error) {
	return sqlitegen.New(db).ListLiveCommandRuns(ctx, serverID)
}

func (sqliteQuerier) ListCommandRuns(ctx context.Context, db backend.DBTX, p listParams) ([]runRow, error) {
	return sqlitegen.New(db).ListCommandRuns(ctx, p)
}
