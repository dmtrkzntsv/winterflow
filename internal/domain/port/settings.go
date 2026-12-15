package port

import (
	"context"
	"time"

	"winterflow/internal/domain/command"
)

// ServerSettingsRepository is the API's copy of each agent's settings file
// (the agent's file is the source of truth), written from the agent's answer
// to settings.get or settings.save.
type ServerSettingsRepository interface {
	// Put records the settings the agent answered, updated now.
	Put(ctx context.Context, serverID string, settings command.Settings) error
	// Get returns the recorded settings; ok is false when the agent never
	// reported any.
	Get(ctx context.Context, serverID string) (settings command.Settings, updatedAt time.Time, ok bool, err error)
}
