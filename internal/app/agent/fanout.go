package agent

import (
	"context"
	"slices"
	"sync"

	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

// fanoutQueue bounds the events waiting for one receiver.
const fanoutQueue = 64

// Fanout delivers the agent's events to several receivers: the cloud and the
// server's own local UI. Each has a queue and a goroutine of its own, so one
// that is slow, hangs or fails delays neither the other nor the sender.
//
// A full queue drops its oldest event. Of a state (isState) only the newest
// waits, and the queue never drops it, so a receiver that was slow does not stay
// on an old one. A newer state goes to the end of the queue: behind a receiver
// that stays slower than the other events come, it can wait for long.
//
// That holds up to the receiver's sink. The cloud's sends on the stream and
// waits for it, so a cloud that is connected gets every state the queue gives
// out. The local UI's never waits: it puts the event on the bus, whose buffer
// drops the newest one when it is full, a state too. The next report, at most a
// minute later, makes up for that.
//
// What a receiver refused is not kept for it: Runtime.Announce sends the state
// again once it is back.
type Fanout struct {
	receivers []*fanoutReceiver
}

// NewFanout queues events for sinks from now on; Run delivers them. A payload is
// shared by all receivers, so none may change it.
func NewFanout(log *logger.Logger, sinks ...EventSink) *Fanout {
	f := &Fanout{}
	for i, sink := range sinks {
		f.receivers = append(f.receivers, &fanoutReceiver{n: i, sink: sink, log: log, wakeup: make(chan struct{}, 1)})
	}
	return f
}

// Send is an EventSink that never blocks or fails: what becomes of the event is
// each receiver's own affair.
func (f *Fanout) Send(kind bus.EventKind, payload []byte) error {
	for _, r := range f.receivers {
		r.put(fanoutEvent{kind, payload})
	}
	return nil
}

// Run delivers the events until ctx is done. It returns once every receiver has,
// which one that hangs puts off.
func (f *Fanout) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, r := range f.receivers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.run(ctx)
		}()
	}
	wg.Wait()
}

type fanoutEvent struct {
	kind    bus.EventKind
	payload []byte
}

// isState reports whether an event of the kind tells everything that the ones
// before it did.
func isState(kind bus.EventKind) bool {
	return kind == bus.EventAppsStatus || kind == bus.EventAgentSettings || kind == bus.EventTunnelState
}

type fanoutReceiver struct {
	n      int // its place among the sinks, for the log
	sink   EventSink
	log    *logger.Logger
	wakeup chan struct{}

	mu    sync.Mutex
	queue []fanoutEvent
}

func (r *fanoutReceiver) put(ev fanoutEvent) {
	r.mu.Lock()
	var dropped bus.EventKind
	if isState(ev.kind) {
		r.queue = slices.DeleteFunc(r.queue, func(old fanoutEvent) bool { return old.kind == ev.kind })
	}
	if len(r.queue) >= fanoutQueue {
		// There is always one: the states are three at most.
		i := slices.IndexFunc(r.queue, func(old fanoutEvent) bool { return !isState(old.kind) })
		dropped = r.queue[i].kind
		r.queue = slices.Delete(r.queue, i, i+1)
	}
	r.queue = append(r.queue, ev)
	r.mu.Unlock()
	if dropped != "" {
		r.log.Debug("agent event dropped: the receiver's queue is full", "receiver", r.n, "kind", dropped)
	}
	wake(r.wakeup)
}

func (r *fanoutReceiver) take() (fanoutEvent, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queue) == 0 {
		return fanoutEvent{}, false
	}
	ev := r.queue[0]
	r.queue = slices.Delete(r.queue, 0, 1)
	return ev, true
}

func (r *fanoutReceiver) run(ctx context.Context) {
	for ctx.Err() == nil {
		ev, ok := r.take()
		if !ok {
			select {
			case <-ctx.Done():
			case <-r.wakeup:
			}
			continue
		}
		if err := r.sink(ev.kind, ev.payload); err != nil {
			r.log.Debug("agent event not delivered", "receiver", r.n, "kind", ev.kind, "error", err)
		}
	}
}
