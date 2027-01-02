package app

import (
	"context"

	"winterflow/internal/infra/db/backend"
	pgsqlgen "winterflow/internal/infra/db/sqlc/gen/pgsql"
)

type pgsqlQuerier struct{}

var _ querier = pgsqlQuerier{}

func (pgsqlQuerier) ListAppsByServer(ctx context.Context, db backend.DBTX, serverID string) ([]appRow, error) {
	rows, err := pgsqlgen.New(db).ListAppsByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	out := make([]appRow, len(rows))
	for i, row := range rows {
		out[i] = appRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error) {
	return pgsqlgen.New(db).LockServerForRuns(ctx, serverID)
}

func (pgsqlQuerier) ListAppPresence(ctx context.Context, db backend.DBTX, serverID string) ([]presenceRow, error) {
	rows, err := pgsqlgen.New(db).ListAppPresence(ctx, serverID)
	if err != nil {
		return nil, err
	}
	out := make([]presenceRow, len(rows))
	for i, row := range rows {
		out[i] = presenceRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) MarkAppMissing(ctx context.Context, db backend.DBTX, p missingParams) error {
	return pgsqlgen.New(db).MarkAppMissing(ctx, pgsqlgen.MarkAppMissingParams(p))
}

func (pgsqlQuerier) UnhideApp(ctx context.Context, db backend.DBTX, p unhideParams) error {
	return pgsqlgen.New(db).UnhideApp(ctx, pgsqlgen.UnhideAppParams(p))
}

func (pgsqlQuerier) GetMissingAppServer(ctx context.Context, db backend.DBTX, p holderParams) (string, error) {
	return pgsqlgen.New(db).GetMissingAppServer(ctx, pgsqlgen.GetMissingAppServerParams(p))
}

func (pgsqlQuerier) GetApp(ctx context.Context, db backend.DBTX, appID string) (appRow, error) {
	row, err := pgsqlgen.New(db).GetApp(ctx, appID)
	return appRow(row), err
}

func (pgsqlQuerier) GetAppServer(ctx context.Context, db backend.DBTX, appID string) (string, error) {
	return pgsqlgen.New(db).GetAppServer(ctx, appID)
}

func (pgsqlQuerier) UpsertApp(ctx context.Context, db backend.DBTX, p upsertParams) (int64, error) {
	return pgsqlgen.New(db).UpsertApp(ctx, pgsqlgen.UpsertAppParams(p))
}

func (pgsqlQuerier) DeleteApp(ctx context.Context, db backend.DBTX, p scopeParams) error {
	return pgsqlgen.New(db).DeleteApp(ctx, pgsqlgen.DeleteAppParams(p))
}

func (pgsqlQuerier) RenameApp(ctx context.Context, db backend.DBTX, p renameParams) error {
	return pgsqlgen.New(db).RenameApp(ctx, pgsqlgen.RenameAppParams(p))
}

func (pgsqlQuerier) DeleteMetricSamplesByApp(ctx context.Context, db backend.DBTX, p scopeParams) error {
	return pgsqlgen.New(db).DeleteMetricSamplesByApp(ctx, pgsqlgen.DeleteMetricSamplesByAppParams(p))
}

func (pgsqlQuerier) BumpServerAlertsRevision(ctx context.Context, db backend.DBTX, serverID string) error {
	return pgsqlgen.New(db).BumpServerAlertsRevision(ctx, serverID)
}

func (pgsqlQuerier) DeleteAlertOverridesByApp(ctx context.Context, db backend.DBTX, p scopeParams) (int64, error) {
	return pgsqlgen.New(db).DeleteAlertOverridesByApp(ctx, pgsqlgen.DeleteAlertOverridesByAppParams(p))
}

func (pgsqlQuerier) DeleteAlertStatesByApp(ctx context.Context, db backend.DBTX, p scopeParams) error {
	return pgsqlgen.New(db).DeleteAlertStatesByApp(ctx, pgsqlgen.DeleteAlertStatesByAppParams(p))
}

func (pgsqlQuerier) DeleteAlertEventsByApp(ctx context.Context, db backend.DBTX, p scopeParams) error {
	return pgsqlgen.New(db).DeleteAlertEventsByApp(ctx, pgsqlgen.DeleteAlertEventsByAppParams(p))
}

func (pgsqlQuerier) LockAppOnServer(ctx context.Context, db backend.DBTX, p lockParams) (string, error) {
	return pgsqlgen.New(db).LockAppOnServer(ctx, pgsqlgen.LockAppOnServerParams(p))
}
