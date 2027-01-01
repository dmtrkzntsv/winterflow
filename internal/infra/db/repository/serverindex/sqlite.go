package serverindex

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

func (sqliteQuerier) LockServerForIndex(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return sqlitegen.New(db).LockServerForIndex(ctx, serverID)
}

func (sqliteQuerier) GetServerIndexRev(ctx context.Context, db backend.DBTX, serverID string) (revRow, error) {
	return sqlitegen.New(db).GetServerIndexRev(ctx, serverID)
}

func (sqliteQuerier) UpsertServerIndexRev(ctx context.Context, db backend.DBTX, p upsertParams) error {
	return sqlitegen.New(db).UpsertServerIndexRev(ctx, p)
}

func (sqliteQuerier) MarkServerIndexDirty(ctx context.Context, db backend.DBTX, serverID string) error {
	return sqlitegen.New(db).MarkServerIndexDirty(ctx, serverID)
}
