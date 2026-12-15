package agent

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

func TestExecEventsDropsWhenFull(t *testing.T) {
	e := NewExecEvents(logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}))
	block := make(chan struct{})
	var mu sync.Mutex
	var got []command.ExecRunEvent
	var kinds []bus.EventKind
	sink := func(kind bus.EventKind, payload []byte) error {
		<-block
		var ev command.ExecRunEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			t.Error(err)
		}
		mu.Lock()
		got = append(got, ev)
		kinds = append(kinds, kind)
		mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Run(ctx, sink)
	}()

	// The sink is blocked: Publish never waits, whatever the count.
	start := time.Now()
	for i := range 200 {
		e.Publish(command.ExecRunEvent{Run: command.Run{RunID: "run-0001"}, Rev: command.RunsRev{Epoch: "e", Seq: int64(i + 1)}})
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("publishing took %s", d)
	}
	close(block)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 64 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d events delivered", n)
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	// The queue holds 64, plus the one the sink was blocked on.
	if len(got) > 65 {
		t.Fatalf("%d events delivered, the queue holds 64", len(got))
	}
	for i, k := range kinds {
		if k != bus.EventExecRun {
			t.Fatalf("kind %s", k)
		}
		if i > 0 && got[i].Rev.Seq <= got[i-1].Rev.Seq {
			t.Fatalf("out of order: %d after %d", got[i].Rev.Seq, got[i-1].Rev.Seq)
		}
	}
	cancel()
	<-done
}
