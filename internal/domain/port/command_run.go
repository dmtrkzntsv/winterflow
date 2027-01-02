package port

import (
	"context"
	"time"

	"winterflow/internal/domain/command"
)

// CommandRun is a stored run of an app command: the agent's record with
// the server it ran on. ContainerID, ExecID, StartFailed and UsesSecret are
// never stored and read empty. (It lives here, not in model: command
// imports model.)
type CommandRun struct {
	ServerID string `json:"server_id"`
	command.Run
}

// CommandRunFilter picks runs from the history: those on the servers of
// UserID's organizations (required), of one server or app when given, live
// or ended (Live), newest first after Cursor (from a previous page), at most
// Limit.
type CommandRunFilter struct {
	UserID, ServerID, AppID string
	Live                    bool
	Cursor                  string
	Limit                   int
}

// CommandRunRepository is the API's history of app command runs, a copy of
// the agents' run records kept while the app exists. An execution is the
// app id, the run id and the start time, compared in Unix milliseconds.
type CommandRunRepository interface {
	// UpsertRuns applies agent records of one server; unknownApp reports
	// that a record was dropped because the server has no such app. An end
	// that was seen is never replaced by lost; the reverse replaces.
	UpsertRuns(ctx context.Context, serverID string, runs []command.Run) (unknownApp bool, err error)
	// LiveRuns lists the server's runs stored as live.
	LiveRuns(ctx context.Context, serverID string) ([]command.RunKey, error)
	// MarkLost ends the runs among keys still stored as live with that
	// start as lost at at.
	MarkLost(ctx context.Context, serverID string, keys []command.RunKey, at time.Time) error
	// ListRuns answers a page of the history and the cursor of the next
	// one ("" at the end). A malformed cursor is model.ErrRejected.
	ListRuns(ctx context.Context, f CommandRunFilter) (runs []CommandRun, next string, err error)
	// History answers a page of one server's ended runs, by end, app and
	// run id, after after: those that ended at since or later, before
	// through, and started at notBefore or later. Apps, maxBytes and next
	// are as in MetricRepository.History.
	History(ctx context.Context, serverID string, since, notBefore, through time.Time, after HistoryKey, maxBytes int) (runs []command.Run, next *HistoryKey, err error)
}
