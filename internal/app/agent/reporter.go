package agent

import (
	"context"
	"encoding/json"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

// StatusSource builds the whole apps.status body: every deployed app's
// container status plus the shared-variables revision their stale sets were
// computed against, as one consistent pair (so the API never reads a
// just-applied revision beside the previous stale set). The API also
// re-pushes a missed vars.sync from that revision, without a polling timer.
// The Docker Compose orchestrator satisfies it; wrappers (the StatusSnapshot
// shared with the metrics reporter, the backup health decoration) pass the
// inner source's report through.
type StatusSource interface {
	StatusReport(ctx context.Context) (command.GetAppsStatusResponse, error)
}

// EventSink delivers one agent-initiated event upstream. The gRPC agent wraps
// SendEvent (distributed); standalone publishes straight onto the in-process
// events queue. An error means that the event was not delivered; the producers
// only log it, and the next interval sends the state again. nil means no more
// than that it was taken: behind a Fanout it says nothing about delivery, so
// nothing may be decided by it.
type EventSink func(kind bus.EventKind, payload []byte) error

// RunStatusReporter pushes an apps.status event immediately and then on every
// interval until ctx is done. It is the producer side of the live-status
// pipeline: events feed the API's status cache and are fanned out to browsers
// over SSE. Source errors (e.g. Docker briefly unavailable) skip the tick.
// It also reports whenever nudge delivers (a backup run ended, the backups
// were reloaded): a change the user has just been told about shows at once
// instead of at the next tick. Nudges that arrive while a report is being
// collected coalesce into one more; the status cache fans out only what
// changed. A nil nudge never fires.
func RunStatusReporter(ctx context.Context, src StatusSource, sink EventSink, interval time.Duration, nudge <-chan struct{}, log *logger.Logger) {
	report := func() {
		resp, err := src.StatusReport(ctx)
		if err != nil {
			log.Debug("status report: collect failed", "error", err)
			return
		}
		payload, err := json.Marshal(resp)
		if err != nil {
			log.Error("status report: marshal failed", "error", err)
			return
		}
		if err := sink(bus.EventAppsStatus, payload); err != nil {
			log.Debug("status report: send failed", "error", err)
		}
	}

	report()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			report()
		case <-nudge:
			report()
		}
	}
}
