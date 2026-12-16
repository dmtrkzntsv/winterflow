package port

import (
	"context"
	"time"

	"winterflow/internal/domain/command"
)

// ServerSettingsRepository is the API's copy of each agent's settings file
// (the agent's file is the source of truth), written from the agent's whole
// answer to settings.get or settings.save.
type ServerSettingsRepository interface {
	// Put records the agent's answer, updated now.
	Put(ctx context.Context, serverID string, answer command.SettingsResponse) error
	// Get returns the recorded answer; ok is false when the agent never
	// reported one. What an older agent or API replica did not write reads
	// as absent.
	Get(ctx context.Context, serverID string) (answer command.SettingsResponse, updatedAt time.Time, ok bool, err error)
}
