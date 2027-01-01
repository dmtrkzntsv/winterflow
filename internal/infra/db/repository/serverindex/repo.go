// Package serverindex implements port.ServerIndexRepository: a server's app,
// app-domain, domain and storage lists, stored together with the agent's
// revision they came from (server_index_revs). The agent's files stay
// authoritative.
package serverindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

// Row and parameter types are SQLite's; pgsql.go converts Postgres's
// identically shaped ones.
type (
	revRow       = sqlitegen.ServerIndexRev
	upsertParams = sqlitegen.UpsertServerIndexRevParams
)

type querier interface {
	LockServerForIndex(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	GetServerIndexRev(ctx context.Context, db backend.DBTX, serverID string) (revRow, error)
	UpsertServerIndexRev(ctx context.Context, db backend.DBTX, p upsertParams) error
	MarkServerIndexDirty(ctx context.Context, db backend.DBTX, serverID string) error
}

// Repo is the server_index_revs repository.
type Repo struct {
	tx         *backend.TxManager
	q          querier
	apps       port.AppRepository
	appDomains port.AppDomainRepository
	domains    port.ServerDomainRepository
	storages   port.ServerStorageRepository
}

var _ port.ServerIndexRepository = (*Repo)(nil)

// New builds the repository for driver (backend.SQLite or backend.Postgres)
// over the repositories of the four lists, which must use the same tx.
func New(tx *backend.TxManager, driver string, apps port.AppRepository, appDomains port.AppDomainRepository,
	domains port.ServerDomainRepository, storages port.ServerStorageRepository) (*Repo, error) {
	r := &Repo{tx: tx, apps: apps, appDomains: appDomains, domains: domains, storages: storages}
	switch driver {
	case backend.SQLite:
		r.q = sqliteQuerier{}
	case backend.Postgres:
		r.q = pgsqlQuerier{}
	default:
		return nil, fmt.Errorf("serverindex repository: unknown database driver %q", driver)
	}
	return r, nil
}

// Rev is the revision the stored lists came from; nil when none was stored
// yet or the lists are to be read again.
func (r *Repo) Rev(ctx context.Context, serverID string) (*command.IndexRev, error) {
	row, err := r.q.GetServerIndexRev(ctx, r.tx.Querier(ctx), serverID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || row.Dirty {
		return nil, err
	}
	return &command.IndexRev{Epoch: row.Epoch, Seq: row.Seq}, nil
}

// Apply replaces the lists and the revision in one transaction. Under the
// server row's lock it refuses, before any effect, lists from before the
// stored revision, also while that one is to be read again. Nothing is
// stored for a server that is gone.
//
// Known limit: lists of the very stored revision are taken, so a process that
// read them before an app's deletion and stores them after another process
// deleted the rows puts the app back until the next read, which then hides it
// (see SyncApps) instead of deleting it.
func (r *Repo) Apply(ctx context.Context, serverID string, l port.Lists) (out port.ListsApplied, err error) {
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		if _, err := r.q.LockServerForIndex(ctx, q, serverID); err != nil {
			return ignoreNoRows(err)
		}
		stored, err := r.q.GetServerIndexRev(ctx, q, serverID)
		if ignoreNoRows(err) != nil {
			return err
		}
		if err == nil && !stored.Dirty {
			out.Prev = &command.IndexRev{Epoch: stored.Epoch, Seq: stored.Seq}
		}
		if err == nil && l.Rev.Before(command.IndexRev{Epoch: stored.Epoch, Seq: stored.Seq}) {
			return nil
		}
		before, err := r.shown(ctx, serverID)
		if err != nil {
			return err
		}
		if err := r.apps.SyncApps(ctx, serverID, l.Apps, l.KeepApps); err != nil {
			return fmt.Errorf("apps: %w", err)
		}
		if err := r.appDomains.ReplaceForServer(ctx, serverID, l.Apps, l.KeepApps); err != nil {
			return fmt.Errorf("app domains: %w", err)
		}
		if err := r.domains.ReplaceForServer(ctx, serverID, l.Domains, l.KeepDomains); err != nil {
			return fmt.Errorf("domains: %w", err)
		}
		if err := r.storages.ReplaceForServer(ctx, serverID, l.Storages, l.KeepStorages); err != nil {
			return fmt.Errorf("storages: %w", err)
		}
		after, err := r.shown(ctx, serverID)
		if err != nil {
			return err
		}
		out.Stored, out.Changed = true, !reflect.DeepEqual(before, after)
		return r.q.UpsertServerIndexRev(ctx, q, upsertParams{ServerID: serverID, Epoch: l.Rev.Epoch, Seq: l.Rev.Seq})
	})
	if err != nil || !out.Stored {
		return port.ListsApplied{}, err
	}
	return out, nil
}

// shown is the four lists as their readers see them.
func (r *Repo) shown(ctx context.Context, serverID string) (out [4]any, err error) {
	if out[0], err = r.apps.GetApps(ctx, serverID); err != nil {
		return out, err
	}
	if out[1], err = r.appDomains.ListForServer(ctx, serverID); err != nil {
		return out, err
	}
	if out[2], err = r.domains.ListForServer(ctx, serverID); err != nil {
		return out, err
	}
	out[3], err = r.storages.ListForServer(ctx, serverID)
	return out, err
}

// Forget marks the stored lists to be read again. It takes the server row's
// lock first, as Apply does, so the two never wait for each other in a ring.
func (r *Repo) Forget(ctx context.Context, serverID string) error {
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		if _, err := r.q.LockServerForIndex(ctx, q, serverID); err != nil {
			return ignoreNoRows(err)
		}
		return r.q.MarkServerIndexDirty(ctx, q, serverID)
	})
}

func ignoreNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}
