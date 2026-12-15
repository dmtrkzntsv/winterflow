package serversettings

import (
	"context"

	"winterflow/internal/infra/db/backend"
	pgsqlgen "winterflow/internal/infra/db/sqlc/gen/pgsql"
)

type pgsqlQuerier struct{}

var _ querier = pgsqlQuerier{}

func (pgsqlQuerier) UpsertServerSettings(ctx context.Context, db backend.DBTX, p upsertParams) error {
	return pgsqlgen.New(db).UpsertServerSettings(ctx, pgsqlgen.UpsertServerSettingsParams(p))
}

func (pgsqlQuerier) GetServerSettings(ctx context.Context, db backend.DBTX, serverID string) (settingsRow, error) {
	row, err := pgsqlgen.New(db).GetServerSettings(ctx, serverID)
	return settingsRow(row), err
}
