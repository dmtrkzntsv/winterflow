package agent

import (
	"context"
	"encoding/json"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

// execEventsQueue bounds the exec.run events waiting for the sink.
const execEventsQueue = 64

// ExecEvents carries the run registry's changes upstream as exec.run
// events. Publish never waits (the registry calls it under its lock): an
// event that finds the queue full is dropped, and the revision in the next
// apps.status report tells the API to read the history instead.
type ExecEvents struct {
	ch  chan command.ExecRunEvent
	log *logger.Logger
}

func NewExecEvents(log *logger.Logger) *ExecEvents {
	return &ExecEvents{ch: make(chan command.ExecRunEvent, execEventsQueue), log: log}
}

// Publish queues ev, or drops it when the queue is full.
func (e *ExecEvents) Publish(ev command.ExecRunEvent) {
	select {
	case e.ch <- ev:
	default:
		e.log.Debug("exec.run event dropped: the queue is full", "app", ev.Run.AppID, "run", ev.Run.RunID, "seq", ev.Rev.Seq)
	}
}

// Run sends the queued events to sink, in order, until ctx is done. An
// event the sink does not take is dropped.
func (e *ExecEvents) Run(ctx context.Context, sink EventSink) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-e.ch:
			payload, err := json.Marshal(ev)
			if err != nil {
				e.log.Error("exec.run event: marshal failed", "error", err)
				continue
			}
			if err := sink(bus.EventExecRun, payload); err != nil {
				e.log.Debug("exec.run event: send failed", "app", ev.Run.AppID, "run", ev.Run.RunID, "error", err)
			}
		}
	}
}
