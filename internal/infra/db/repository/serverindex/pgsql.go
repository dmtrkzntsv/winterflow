package serverindex

import (
	"context"

	"winterflow/internal/infra/db/backend"
	pgsqlgen "winterflow/internal/infra/db/sqlc/gen/pgsql"
)

type pgsqlQuerier struct{}

var _ querier = pgsqlQuerier{}

func (pgsqlQuerier) LockServerForIndex(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return pgsqlgen.New(db).LockServerForIndex(ctx, serverID)
}

func (pgsqlQuerier) GetServerIndexRev(ctx context.Context, db backend.DBTX, serverID string) (revRow, error) {
	row, err := pgsqlgen.New(db).GetServerIndexRev(ctx, serverID)
	return revRow(row), err
}

func (pgsqlQuerier) UpsertServerIndexRev(ctx context.Context, db backend.DBTX, p upsertParams) error {
	return pgsqlgen.New(db).UpsertServerIndexRev(ctx, pgsqlgen.UpsertServerIndexRevParams(p))
}

func (pgsqlQuerier) MarkServerIndexDirty(ctx context.Context, db backend.DBTX, serverID string) error {
	return pgsqlgen.New(db).MarkServerIndexDirty(ctx, serverID)
}
