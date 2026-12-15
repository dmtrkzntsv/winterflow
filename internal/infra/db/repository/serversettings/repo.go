// Package serversettings implements port.ServerSettingsRepository: the
// API's copy of each agent's settings file (server_settings), the JSON the
// agent answered. The agent's file stays authoritative.
package serversettings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
	"winterflow/internal/infra/db/types"
)

// Row and parameter types are SQLite's; pgsql.go converts Postgres's
// identically shaped ones.
type (
	settingsRow  = sqlitegen.ServerSetting
	upsertParams = sqlitegen.UpsertServerSettingsParams
)

type querier interface {
	UpsertServerSettings(ctx context.Context, db backend.DBTX, p upsertParams) error
	GetServerSettings(ctx context.Context, db backend.DBTX, serverID string) (settingsRow, error)
}

// Repo is the server_settings repository.
type Repo struct {
	tx *backend.TxManager
	q  querier
}

var _ port.ServerSettingsRepository = (*Repo)(nil)

// New builds the repository for driver (backend.SQLite or backend.Postgres).
func New(tx *backend.TxManager, driver string) (*Repo, error) {
	switch driver {
	case backend.SQLite:
		return &Repo{tx: tx, q: sqliteQuerier{}}, nil
	case backend.Postgres:
		return &Repo{tx: tx, q: pgsqlQuerier{}}, nil
	}
	return nil, fmt.Errorf("serversettings repository: unknown database driver %q", driver)
}

// Put records the settings the agent answered, updated now.
func (r *Repo) Put(ctx context.Context, serverID string, settings command.Settings) error {
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return r.q.UpsertServerSettings(ctx, r.tx.Querier(ctx), upsertParams{
		ServerID: serverID, Settings: string(raw), UpdatedAt: types.DateTime(time.Now().UTC()),
	})
}

// Get returns the recorded settings; ok is false when there are none.
func (r *Repo) Get(ctx context.Context, serverID string) (command.Settings, time.Time, bool, error) {
	row, err := r.q.GetServerSettings(ctx, r.tx.Querier(ctx), serverID)
	if errors.Is(err, sql.ErrNoRows) {
		return command.Settings{}, time.Time{}, false, nil
	}
	if err != nil {
		return command.Settings{}, time.Time{}, false, err
	}
	var s command.Settings
	if err := json.Unmarshal([]byte(row.Settings), &s); err != nil {
		return command.Settings{}, time.Time{}, false, fmt.Errorf("decode the settings of server %s: %w", serverID, err)
	}
	return s, time.Time(row.UpdatedAt).UTC(), true, nil
}
