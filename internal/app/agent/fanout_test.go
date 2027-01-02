package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

// received is a receiver that keeps what it was given.
type received struct {
	mu  sync.Mutex
	got []string
}

func (r *received) sink(kind bus.EventKind, payload []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, string(kind)+" "+string(payload))
	return nil
}

func (r *received) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

func (r *received) waitFor(t *testing.T, n int) []string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if got := r.all(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d events, want %d", len(r.all()), n)
		}
	}
}

// runFanout runs f until the test ends, and waits for it then.
func runFanout(t *testing.T, f *Fanout) (stop context.CancelFunc, ended <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		awaitSignal(t, done, "the fanout's end")
	})
	return cancel, done
}

func fanoutLog() *logger.Logger {
	return logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
}

// send sends and fails when that takes long or answers an error.
func send(t *testing.T, f *Fanout, kind bus.EventKind, payload string) {
	t.Helper()
	sent := make(chan error, 1)
	go func() { sent <- f.Send(kind, []byte(payload)) }()
	select {
	case err := <-sent:
		if err != nil {
			t.Fatalf("Send = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Send waits for a receiver")
	}
}

// A receiver that never answers loses only its own events: the other gets every
// one, in order, however many there are.
func TestSlowReceiverDoesNotDelayOther(t *testing.T) {
	for name, hungFirst := range map[string]bool{"first": true, "last": false} {
		t.Run(name, func(t *testing.T) {
			letGo := make(chan struct{})
			t.Cleanup(func() { close(letGo) })
			hung := func(bus.EventKind, []byte) error { <-letGo; return nil }
			var cloud received
			sinks := []EventSink{cloud.sink, hung}
			if hungFirst {
				slices.Reverse(sinks)
			}
			f := NewFanout(fanoutLog(), sinks...)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			go f.Run(ctx)
			var want []string
			for i := range 5 * fanoutQueue {
				send(t, f, bus.EventExecRun, fmt.Sprint(i))
				want = append(want, fmt.Sprintf("exec.run %d", i))
				if i%(fanoutQueue/2) == 0 {
					cloud.waitFor(t, i+1) // its own queue has to hold them too
				}
			}
			if got := cloud.waitFor(t, len(want)); !slices.Equal(got, want) {
				t.Errorf("got %v", got)
			}
		})
	}
}

// Without a stream the cloud's receiver refuses everything. Neither the sender
// nor the local UI notices.
func TestNoStreamDoesNotFailLocal(t *testing.T) {
	var local received
	f := NewFanout(fanoutLog(), func(bus.EventKind, []byte) error { return errors.New("no active stream") }, local.sink)
	runFanout(t, f)
	send(t, f, bus.EventAppsStatus, "1")
	send(t, f, bus.EventExecRun, "2")
	if got := local.waitFor(t, 2); !slices.Equal(got, []string{"apps.status 1", "exec.run 2"}) {
		t.Errorf("got %v", got)
	}
}

// A full queue lets the oldest go.
func TestFanoutDropsTheOldest(t *testing.T) {
	var got received
	f := NewFanout(fanoutLog(), got.sink)
	var want []string
	for i := range fanoutQueue + 10 {
		send(t, f, bus.EventExecRun, fmt.Sprint(i))
		if i >= 10 {
			want = append(want, fmt.Sprintf("exec.run %d", i))
		}
	}
	runFanout(t, f)
	send(t, f, bus.EventServerMetrics, "last") // the first 64 may be gone already, or not
	all := got.waitFor(t, fanoutQueue)
	for deadline := time.Now().Add(10 * time.Second); all[len(all)-1] != "server.metrics last"; all = got.all() {
		if time.Now().After(deadline) {
			t.Fatal("the last event is missing")
		}
		time.Sleep(time.Millisecond)
	}
	all = all[:len(all)-1]
	if !slices.Equal(all, want) && !slices.Equal(all, want[1:]) {
		t.Errorf("got %v", all)
	}
}

// Of a state only the newest waits, and it outlives any number of other events:
// a receiver that was slow is never left with an older one.
func TestFanoutKeepsTheNewestState(t *testing.T) {
	var got received
	f := NewFanout(fanoutLog(), got.sink)
	send(t, f, bus.EventExecRun, "first")
	for _, v := range []string{"old", "new"} {
		for _, kind := range []bus.EventKind{bus.EventAppsStatus, bus.EventAgentSettings, bus.EventTunnelState} {
			send(t, f, kind, v)
		}
	}
	send(t, f, bus.EventVarsReloaded, "a")
	send(t, f, bus.EventVarsReloaded, "b")
	for i := range fanoutQueue - 3 {
		send(t, f, bus.EventExecRun, fmt.Sprint(i))
	}
	runFanout(t, f)
	all := got.waitFor(t, fanoutQueue)
	want := []string{"apps.status new", "agent.settings new", "tunnel.state new", "exec.run 0", "exec.run 1"}
	if len(all) != fanoutQueue || !slices.Equal(all[:5], want) {
		t.Errorf("%d events, first %v; want %d, first %v", len(all), all[:5], fanoutQueue, want)
	}
}

// The workers end with the context, and one whose receiver hangs when it comes
// back. What still waits is not sent any more.
func TestFanoutEnds(t *testing.T) {
	entered, letGo := make(chan struct{}, 8), make(chan struct{})
	hung := func(bus.EventKind, []byte) error { entered <- struct{}{}; <-letGo; return nil }
	var other received
	f := NewFanout(fanoutLog(), hung, other.sink)
	stop, ended := runFanout(t, f)
	send(t, f, bus.EventExecRun, "1")
	send(t, f, bus.EventExecRun, "2")
	awaitSignal(t, entered, "the first event")
	other.waitFor(t, 2)
	stop()
	close(letGo)
	awaitSignal(t, ended, "the end")
	if len(entered) != 0 {
		t.Error("an event was sent after the end")
	}
	send(t, f, bus.EventExecRun, "3") // harmless
}
