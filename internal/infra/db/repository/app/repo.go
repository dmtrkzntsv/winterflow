// Package app implements port.AppRepository: the DB catalog of apps, a
// reconciled cache of what each agent reports (the agent filesystem is the
// source of truth).
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/repository/cloudflare"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
	"winterflow/internal/infra/db/types"
	"winterflow/pkg/logger"
)

type (
	appRow       = sqlitegen.App
	upsertParams = sqlitegen.UpsertAppParams
	renameParams = sqlitegen.RenameAppParams
	scopeParams  = sqlitegen.DeleteAppParams
	lockParams   = sqlitegen.LockAppOnServerParams

	presenceRow   = sqlitegen.ListAppPresenceRow
	missingParams = sqlitegen.MarkAppMissingParams
	unhideParams  = sqlitegen.UnhideAppParams
	holderParams  = sqlitegen.GetMissingAppServerParams
)

// missingKept is how long an app its agent no longer reports is kept, hidden,
// with its runs, metrics and alert history. An agent can fail to see an app
// for a while (its data disk is not mounted, its files do not read).
const missingKept = 30 * 24 * time.Hour

type querier interface {
	ListAppsByServer(ctx context.Context, db backend.DBTX, serverID string) ([]appRow, error)
	LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	ListAppPresence(ctx context.Context, db backend.DBTX, serverID string) ([]presenceRow, error)
	MarkAppMissing(ctx context.Context, db backend.DBTX, p missingParams) error
	UnhideApp(ctx context.Context, db backend.DBTX, p unhideParams) error
	GetMissingAppServer(ctx context.Context, db backend.DBTX, p holderParams) (string, error)
	GetApp(ctx context.Context, db backend.DBTX, appID string) (appRow, error)
	GetAppServer(ctx context.Context, db backend.DBTX, appID string) (string, error)
	UpsertApp(ctx context.Context, db backend.DBTX, p upsertParams) (int64, error)
	LockAppOnServer(ctx context.Context, db backend.DBTX, p lockParams) (string, error)
	DeleteApp(ctx context.Context, db backend.DBTX, p scopeParams) error
	RenameApp(ctx context.Context, db backend.DBTX, p renameParams) error
	DeleteMetricSamplesByApp(ctx context.Context, db backend.DBTX, p scopeParams) error
	DeleteAlertOverridesByApp(ctx context.Context, db backend.DBTX, p scopeParams) (int64, error)
	BumpServerAlertsRevision(ctx context.Context, db backend.DBTX, serverID string) error
	DeleteAlertStatesByApp(ctx context.Context, db backend.DBTX, p scopeParams) error
	DeleteAlertEventsByApp(ctx context.Context, db backend.DBTX, p scopeParams) error
}

// Repo is the apps repository.
type Repo struct {
	tx  *backend.TxManager
	q   querier
	log *logger.Logger
	// claims marks a deleted app's tunnel hostnames.
	claims *cloudflare.Repo
	// uuidIDs: ids are compared as uuid (Postgres).
	uuidIDs bool
	now     func() time.Time

	// leftOut are the ids of each server's latest list that are not stored
	// (storable), so that each is logged once.
	leftMu  sync.Mutex
	leftOut map[string]map[string]bool
}

var _ port.AppRepository = (*Repo)(nil)

// New builds the repository for driver (backend.SQLite or backend.Postgres).
func New(tx *backend.TxManager, driver string, log *logger.Logger) (*Repo, error) {
	claims, err := cloudflare.New(tx, driver, log)
	if err != nil {
		return nil, fmt.Errorf("app repository: %w", err)
	}
	switch driver {
	case backend.SQLite:
		return &Repo{tx: tx, q: sqliteQuerier{}, log: log, claims: claims, now: time.Now}, nil
	case backend.Postgres:
		return &Repo{tx: tx, q: pgsqlQuerier{}, log: log, claims: claims, uuidIDs: true, now: time.Now}, nil
	}
	return nil, fmt.Errorf("app repository: unknown database driver %q", driver)
}

// GetApps lists a server's apps by created_at, ties (second precision)
// broken by the time-ordered UUIDv7 id so both engines agree.
func (r *Repo) GetApps(ctx context.Context, serverID string) ([]model.App, error) {
	rows, err := r.q.ListAppsByServer(ctx, r.tx.Querier(ctx), serverID)
	if err != nil {
		return nil, err
	}
	out := make([]model.App, 0, len(rows))
	for _, row := range rows {
		out = append(out, hydrate(row))
	}
	return out, nil
}

// GetApp returns one app; model.ErrAppNotFound when there is none.
func (r *Repo) GetApp(ctx context.Context, appID string) (model.App, error) {
	if !r.validID(appID) {
		return model.App{}, model.ErrAppNotFound
	}
	row, err := r.q.GetApp(ctx, r.tx.Querier(ctx), appID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.App{}, model.ErrAppNotFound
		}
		return model.App{}, err
	}
	return hydrate(row), nil
}

// AppServer returns the server that has the app, one its agent no longer
// reports included; model.ErrAppNotFound when there is none.
func (r *Repo) AppServer(ctx context.Context, appID string) (string, error) {
	if !r.validID(appID) {
		return "", model.ErrAppNotFound
	}
	serverID, err := r.q.GetAppServer(ctx, r.tx.Querier(ctx), appID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", model.ErrAppNotFound
	}
	return serverID, err
}

// SaveApp upserts the catalog record. An existing row keeps its created_at;
// name, version, icon, color and template_id are replaced, and an app that
// was missing is back. Nothing happens when the app is another server's.
func (r *Repo) SaveApp(ctx context.Context, a model.App) error {
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		overrides, err := r.upsertApp(ctx, a)
		if err != nil {
			return err
		}
		return r.raiseAlerts(ctx, a.ServerID, overrides)
	})
}

// upsertApp is SaveApp in the caller's transaction. A row another server of
// the same organization keeps only as missing is dropped with its history:
// the app has moved here. Any other row of another server stays as it is.
// overrides says that alert overrides went with a dropped row: the caller then
// owes raiseAlerts.
func (r *Repo) upsertApp(ctx context.Context, a model.App) (overrides bool, err error) {
	q := r.tx.Querier(ctx)
	n, err := r.q.UpsertApp(ctx, q, r.upsertFor(a))
	if err != nil || n > 0 {
		return false, err
	}
	holder, err := r.q.GetMissingAppServer(ctx, q, holderParams{AppID: a.ID, ServerID: a.ServerID})
	if errors.Is(err, sql.ErrNoRows) {
		r.log.Warn("apps: an app of another server was not changed", "app_id", a.ID, "server_id", a.ServerID)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, overrides, err = r.deleteApp(ctx, holder, a.ID); err != nil {
		return false, err
	}
	_, err = r.q.UpsertApp(ctx, q, r.upsertFor(a))
	return overrides, err
}

// raiseAlerts raises the revision of the alert rules of serverID's organization
// when overrides went: its servers hold a copy of them. It locks the
// organization's row, so it comes last in a transaction, after every app's:
// another one may hold an app or an override and wait for the organization.
func (r *Repo) raiseAlerts(ctx context.Context, serverID string, overrides bool) error {
	if !overrides {
		return nil
	}
	return r.q.BumpServerAlertsRevision(ctx, r.tx.Querier(ctx), serverID)
}

// DeleteApp removes the app's row on serverID with its monitoring samples,
// alert overrides, states and history in one transaction; its runs go with
// the row (ON DELETE CASCADE). Nothing happens when serverID has no such app,
// so a delete addressed to one server never touches another's app. Its tunnel
// hostnames on serverID are marked as being removed, also when the API never
// had the app's row; an app that only went missing or moved keeps them
// (deleteApp).
func (r *Repo) DeleteApp(ctx context.Context, serverID, appID string) error {
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		held, overrides, err := r.deleteApp(ctx, serverID, appID)
		if err != nil {
			return err
		}
		if err := r.claims.RemoveForApp(ctx, serverID, held); err != nil {
			return err
		}
		return r.raiseAlerts(ctx, serverID, overrides)
	})
}

// deleteApp locks the app's row on serverID, then drops its samples and
// alert data and the row; ctx must carry the caller's transaction. An empty
// id is a no-op: app_id = "" marks the servers' own metric rows and alert
// targets. Every statement is scoped by server. held is the id the row had,
// appID when there was none; overrides says that alert overrides went with it:
// the caller then owes raiseAlerts.
func (r *Repo) deleteApp(ctx context.Context, serverID, appID string) (held string, overrides bool, err error) {
	if appID == "" || !r.validID(serverID) || !r.validID(appID) {
		return appID, false, nil
	}
	q := r.tx.Querier(ctx)
	held, err = r.q.LockAppOnServer(ctx, q, lockParams{AppID: appID, ServerID: serverID})
	if errors.Is(err, sql.ErrNoRows) {
		return appID, false, nil
	}
	if err != nil {
		return "", false, err
	}
	p := scopeParams{ServerID: serverID, AppID: held}
	for _, del := range []func(context.Context, backend.DBTX, scopeParams) error{
		r.q.DeleteMetricSamplesByApp,
		r.q.DeleteAlertStatesByApp,
		r.q.DeleteAlertEventsByApp,
	} {
		if err := del(ctx, q, p); err != nil {
			return "", false, err
		}
	}
	n, err := r.q.DeleteAlertOverridesByApp(ctx, q, p)
	if err != nil {
		return "", false, err
	}
	return held, n > 0, r.q.DeleteApp(ctx, q, p)
}

// validID reports whether id can name a row: Postgres compares app and
// server ids as uuid, so anything else could only fail the statement.
func (r *Repo) validID(id string) bool {
	if !r.uuidIDs {
		return true
	}
	_, err := uuid.Parse(id)
	return err == nil && len(id) == 36
}

// RenameApp sets the name of serverID's app (no error when it has none).
func (r *Repo) RenameApp(ctx context.Context, serverID, appID, name string) error {
	if !r.validID(serverID) || !r.validID(appID) {
		return nil
	}
	return r.q.RenameApp(ctx, r.tx.Querier(ctx), renameParams{Name: name, ServerID: serverID, AppID: appID})
}

// SyncApps makes the DB mirror the agent's reported apps for a server:
// upsert the reported ones and mark the server's others missing, in one
// transaction. A missing app is hidden from every reader with its history
// kept; it is deleted once it has been missing for missingKept. Its alert
// states go at once (again at each sync, since an evaluator may have fired
// one meanwhile): nothing would resolve them. An app in keep is there but
// could not be read: its row stays as it is, and is shown again if it was
// hidden. One whose id can't be stored is left out (storable). Nothing
// happens when there is no such server.
func (r *Repo) SyncApps(ctx context.Context, serverID string, apps []model.App, keep []string) error {
	if !r.validID(serverID) {
		return nil
	}
	apps = r.storable(serverID, apps)
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		// The server's row before its apps', the order its deletion locks
		// them in, so the two never deadlock.
		if _, err := r.q.LockServerForRuns(ctx, r.tx.Querier(ctx), serverID); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		reported := make(map[string]model.App, len(apps))
		for _, a := range apps {
			a.ServerID = serverID
			reported[a.ID] = a
		}
		unread := make(map[string]bool, len(keep))
		for _, id := range keep {
			unread[id] = true
		}
		stored, err := r.q.ListAppPresence(ctx, r.tx.Querier(ctx), serverID)
		if err != nil {
			return err
		}
		// One pass in app id order: apps rows are locked in that order, as
		// the run history's writes lock them, so the two never deadlock.
		ids := make([]string, 0, len(reported)+len(stored))
		for id := range reported {
			ids = append(ids, id)
		}
		missing := make(map[string]*types.DateTime, len(stored))
		for _, row := range stored {
			if _, ok := reported[row.AppID]; !ok {
				ids = append(ids, row.AppID)
				missing[row.AppID] = row.MissingSince
			}
		}
		now := r.now()
		overrides := false // some went with an app
		sort.Strings(ids)
		for _, id := range ids {
			if a, ok := reported[id]; ok {
				went, err := r.upsertApp(ctx, a)
				if err != nil {
					return err
				}
				overrides = overrides || went
				continue
			}
			if unread[id] {
				if missing[id] == nil {
					continue
				}
				if err := r.q.UnhideApp(ctx, r.tx.Querier(ctx), unhideParams{ServerID: serverID, AppID: id}); err != nil {
					return err
				}
				continue
			}
			if since := missing[id]; since != nil && now.Sub(since.Time()) > missingKept {
				_, went, err := r.deleteApp(ctx, serverID, id)
				if err != nil {
					return err
				}
				overrides = overrides || went
				continue
			}
			if err := r.markMissing(ctx, serverID, id, now); err != nil {
				return err
			}
		}
		// Once, and for a moved app too: it came from a server of the same
		// organization.
		return r.raiseAlerts(ctx, serverID, overrides)
	})
}

// storable is a server's reported apps without those whose id can't be stored:
// any folder in the agent's apps folder is an app to it, also a copy made by
// hand, while on Postgres an app id is a uuid. Each is logged once for as long
// as it is reported.
func (r *Repo) storable(serverID string, apps []model.App) []model.App {
	if !r.uuidIDs {
		return apps
	}
	out := make([]model.App, 0, len(apps))
	left := map[string]bool{}
	for _, a := range apps {
		if r.validID(a.ID) {
			out = append(out, a)
		} else {
			left[a.ID] = true
		}
	}
	r.leftMu.Lock()
	defer r.leftMu.Unlock()
	for id := range left {
		if !r.leftOut[serverID][id] {
			r.log.Warn("apps: an app whose id is not a UUID can't be stored and is left out; is its folder a copy of an app's?",
				"server_id", serverID, "app_id", id)
		}
	}
	if len(left) == 0 {
		delete(r.leftOut, serverID)
		return out
	}
	if r.leftOut == nil {
		r.leftOut = map[string]map[string]bool{}
	}
	r.leftOut[serverID] = left
	return out
}

// markMissing hides an app (one already missing keeps its time) and drops
// its alert states; ctx must carry the caller's transaction.
func (r *Repo) markMissing(ctx context.Context, serverID, appID string, now time.Time) error {
	q := r.tx.Querier(ctx)
	at := types.DateTime(now.UTC())
	if err := r.q.MarkAppMissing(ctx, q, missingParams{MissingSince: &at, ServerID: serverID, AppID: appID}); err != nil {
		return err
	}
	return r.q.DeleteAlertStatesByApp(ctx, q, scopeParams{ServerID: serverID, AppID: appID})
}

// upsertFor maps an app to its row: a zero CreatedAt becomes now, an empty
// TemplateID, or one that can't be stored (it is in a file of the agent's),
// NULL.
func (r *Repo) upsertFor(a model.App) upsertParams {
	p := upsertParams{
		AppID:     a.ID,
		ServerID:  a.ServerID,
		Name:      a.Name,
		Version:   a.Version,
		Icon:      a.Icon,
		Color:     a.Color,
		CreatedAt: types.DateTime(a.CreatedAt),
	}
	if a.CreatedAt.IsZero() {
		p.CreatedAt = types.NewDateTime()
	}
	if a.TemplateID != "" && r.validID(a.TemplateID) {
		id := a.TemplateID
		p.TemplateID = &id
	}
	return p
}

func hydrate(row appRow) model.App {
	a := model.App{
		ID:        row.AppID,
		ServerID:  row.ServerID,
		Version:   row.Version,
		Name:      row.Name,
		Icon:      row.Icon,
		Color:     row.Color,
		CreatedAt: row.CreatedAt.Time(),
	}
	if row.TemplateID != nil {
		a.TemplateID = *row.TemplateID
	}
	return a
}
