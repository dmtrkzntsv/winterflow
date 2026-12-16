// Package serversettings implements port.ServerSettingsRepository: the
// API's copy of each agent's settings file (server_settings), the agent's
// whole answer as JSON. The agent's file stays authoritative.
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

// row is the stored JSON. It stays flat: the sections at the top level, as
// rows written before the server sections have them, and the rest of the
// answer beside them. The answer's ingress and monitoring (what runs) are
// stored as ingress_status and monitoring_status, since ingress and
// monitoring name the sections there. An older replica's write lacks
// everything but the sections.
type row struct {
	command.Settings
	Problems         []command.Problem         `json:"problems,omitempty"`
	Bases            map[string]string         `json:"bases,omitempty"`
	Rev              string                    `json:"rev,omitempty"`
	IngressStatus    *command.IngressStatus    `json:"ingress_status,omitempty"`
	MonitoringStatus *command.MonitoringStatus `json:"monitoring_status,omitempty"`
}

// IngressRunning reads whether the ingress runs from a stored row; ok is
// false when the row has no ingress state (an older agent, or a row that
// does not decode).
func IngressRunning(raw string) (running, ok bool) {
	var r struct {
		IngressStatus *command.IngressStatus `json:"ingress_status"`
	}
	if json.Unmarshal([]byte(raw), &r) != nil || r.IngressStatus == nil {
		return false, false
	}
	return r.IngressStatus.Running, true
}

// Put records the agent's answer, updated now.
func (r *Repo) Put(ctx context.Context, serverID string, answer command.SettingsResponse) error {
	raw, err := json.Marshal(row{
		Settings: answer.Settings, Problems: answer.Problems, Bases: answer.Bases, Rev: answer.Rev,
		IngressStatus: answer.Ingress, MonitoringStatus: answer.Monitoring,
	})
	if err != nil {
		return err
	}
	return r.q.UpsertServerSettings(ctx, r.tx.Querier(ctx), upsertParams{
		ServerID: serverID, Settings: string(raw), UpdatedAt: types.DateTime(time.Now().UTC()),
	})
}

// Get returns the recorded answer; ok is false when there is none.
func (r *Repo) Get(ctx context.Context, serverID string) (command.SettingsResponse, time.Time, bool, error) {
	got, err := r.q.GetServerSettings(ctx, r.tx.Querier(ctx), serverID)
	if errors.Is(err, sql.ErrNoRows) {
		return command.SettingsResponse{}, time.Time{}, false, nil
	}
	if err != nil {
		return command.SettingsResponse{}, time.Time{}, false, err
	}
	var s row
	if err := json.Unmarshal([]byte(got.Settings), &s); err != nil {
		return command.SettingsResponse{}, time.Time{}, false, fmt.Errorf("decode the settings of server %s: %w", serverID, err)
	}
	return command.SettingsResponse{
		Settings: s.Settings, Problems: s.Problems, Bases: s.Bases, Rev: s.Rev,
		Ingress: s.IngressStatus, Monitoring: s.MonitoringStatus,
	}, time.Time(got.UpdatedAt).UTC(), true, nil
}
