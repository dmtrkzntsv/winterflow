package port

import (
	"context"
	"time"

	"winterflow/internal/domain/command"
)

// The kinds of a server's history that are synced, each with its own time.
// HistoryDay's is when the whole last day was last asked for.
const (
	HistoryMetrics = command.HistoryMetrics
	HistoryRuns    = command.HistoryRuns
	HistoryDay     = "day"
)

// HistoryKey is a place in a server's recorded history, the cursor of its
// pages; the zero one is before everything. Metric buckets are ordered by
// Tier, At (the start) and AppID, ended runs by At (the end), AppID and RunID.
type HistoryKey struct {
	Tier  int
	At    time.Time
	AppID string
	RunID string
}

// HistorySync is how far a server's history is complete in the database, per
// kind: what is missing is asked from there on.
type HistorySync struct {
	Metrics time.Time
	Runs    time.Time
	// Day is when the samples of the whole last day were last asked for, and
	// stored completely.
	Day time.Time
	// Enrolled is when the server was claimed, to a whole second: what is
	// older is not this organization's.
	Enrolled time.Time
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
