package app

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

func (sqliteQuerier) ListAppsByServer(ctx context.Context, db backend.DBTX, serverID string) ([]appRow, error) {
	return sqlitegen.New(db).ListAppsByServer(ctx, serverID)
}

func (sqliteQuerier) LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return sqlitegen.New(db).LockServerForRuns(ctx, serverID)
}

func (sqliteQuerier) ListAppPresence(ctx context.Context, db backend.DBTX, serverID string) ([]presenceRow, error) {
	return sqlitegen.New(db).ListAppPresence(ctx, serverID)
}

func (sqliteQuerier) MarkAppMissing(ctx context.Context, db backend.DBTX, p missingParams) error {
	return sqlitegen.New(db).MarkAppMissing(ctx, p)
}

func (sqliteQuerier) UnhideApp(ctx context.Context, db backend.DBTX, p unhideParams) error {
	return sqlitegen.New(db).UnhideApp(ctx, p)
}

func (sqliteQuerier) GetMissingAppServer(ctx context.Context, db backend.DBTX, p holderParams) (string, error) {
	return sqlitegen.New(db).GetMissingAppServer(ctx, p)
}

func (sqliteQuerier) GetApp(ctx context.Context, db backend.DBTX, appID string) (appRow, error) {
	return sqlitegen.New(db).GetApp(ctx, appID)
}

func (sqliteQuerier) GetAppServer(ctx context.Context, db backend.DBTX, appID string) (string, error) {
	return sqlitegen.New(db).GetAppServer(ctx, appID)
}

func (sqliteQuerier) UpsertApp(ctx context.Context, db backend.DBTX, p upsertParams) (int64, error) {
	return sqlitegen.New(db).UpsertApp(ctx, p)
}

func (sqliteQuerier) DeleteApp(ctx context.Context, db backend.DBTX, p scopeParams) error {
	return sqlitegen.New(db).DeleteApp(ctx, sqlitegen.DeleteAppParams(p))
}

func (sqliteQuerier) RenameApp(ctx context.Context, db backend.DBTX, p renameParams) error {
	return sqlitegen.New(db).RenameApp(ctx, p)
}

func (sqliteQuerier) DeleteMetricSamplesByApp(ctx context.Context, db backend.DBTX, p scopeParams) error {
	return sqlitegen.New(db).DeleteMetricSamplesByApp(ctx, sqlitegen.DeleteMetricSamplesByAppParams(p))
}

func (sqliteQuerier) BumpServerAlertsRevision(ctx context.Context, db backend.DBTX, serverID string) error {
	return sqlitegen.New(db).BumpServerAlertsRevision(ctx, serverID)
}

func (sqliteQuerier) DeleteAlertOverridesByApp(ctx context.Context, db backend.DBTX, p scopeParams) (int64, error) {
	return sqlitegen.New(db).DeleteAlertOverridesByApp(ctx, sqlitegen.DeleteAlertOverridesByAppParams(p))
}

func (sqliteQuerier) DeleteAlertStatesByApp(ctx context.Context, db backend.DBTX, p scopeParams) error {
	return sqlitegen.New(db).DeleteAlertStatesByApp(ctx, sqlitegen.DeleteAlertStatesByAppParams(p))
}

func (sqliteQuerier) DeleteAlertEventsByApp(ctx context.Context, db backend.DBTX, p scopeParams) error {
	return sqlitegen.New(db).DeleteAlertEventsByApp(ctx, sqlitegen.DeleteAlertEventsByAppParams(p))
}

func (sqliteQuerier) LockAppOnServer(ctx context.Context, db backend.DBTX, p lockParams) (string, error) {
	return sqlitegen.New(db).LockAppOnServer(ctx, p)
}
