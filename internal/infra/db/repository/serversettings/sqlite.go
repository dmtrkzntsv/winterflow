package serversettings

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

func (sqliteQuerier) UpsertServerSettings(ctx context.Context, db backend.DBTX, p upsertParams) error {
	return sqlitegen.New(db).UpsertServerSettings(ctx, p)
}

func (sqliteQuerier) GetServerSettings(ctx context.Context, db backend.DBTX, serverID string) (settingsRow, error) {
	return sqlitegen.New(db).GetServerSettings(ctx, serverID)
}
