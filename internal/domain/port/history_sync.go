package port

import (
	"context"
	"time"
)

// The kinds of a server's history that are synced, each with its own time.
const (
	HistoryMetrics = "metrics"
	HistoryRuns    = "runs"
)

// HistorySync is how far a server's history is complete in the database, per
// kind: what is missing is asked from there on.
type HistorySync struct {
	Metrics time.Time
	Runs    time.Time
}

// HistorySyncRepository keeps those times (server_history_sync), to the
// millisecond. Several API processes may move them.
type HistorySyncRepository interface {
	// Get answers the server's enrollment for a kind that was never
	// advanced, model.ErrNotFound for a server that is gone.
	Get(ctx context.Context, serverID string) (HistorySync, error)
	// Advance moves one kind's time to to. It never goes back: an earlier
	// one changes nothing. A server that is gone is no error.
	Advance(ctx context.Context, serverID, kind string, to time.Time) error
}
