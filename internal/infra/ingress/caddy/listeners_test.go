package caddy

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"winterflow/internal/domain/model"
)

func serving() []*watchedListener {
	caddyMu.Lock()
	defer caddyMu.Unlock()
	return servingListeners
}

// Caddy closes the listeners a reload replaced on goroutines of its own; here
// that takes 300 ms. A reload returns once they are closed, so the next
// request reaches the new routing.
func TestReloadWaitsForReplacedListeners(t *testing.T) {
	dataDir, _, _ := testEnv(t)
	m, _ := newTestManager(t)
	var port int
	var l net.Listener
	m.load = func([]byte, bool) error {
		if old := l; old != nil {
			go func() {
				time.Sleep(300 * time.Millisecond)
				old.Close()
			}()
		}
		inner, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		port, l = inner.Addr().(*net.TCPAddr).Port, new(listenerWatch).WrapListener(inner)
		return nil
	}
	m.stop = func() error { return l.Close() }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	first := port
	if !listening(first) {
		t.Fatal("not running")
	}
	registerDomain(t, dataDir, "app.test", model.DomainTLSOff)
	if w := m.Reload(ctx); len(w) != 0 {
		t.Fatalf("reload = %v", w)
	}
	if port == first || !listening(port) {
		t.Fatal("the new listener does not accept")
	}
	if listening(first) {
		t.Fatal("the replaced listener still accepts once the reload returned")
	}
}

// Both servers' listeners are watched in the real Caddy, and a reload that
// changes nothing keeps them without waiting.
func TestReloadClosesCaddysReplacedListeners(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	registerDomain(t, dataDir, "*.test", model.DomainTLSOff)
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	for i := range 20 {
		before := serving()
		if len(before) != 2 {
			t.Fatalf("%d listeners are watched, want 2", len(before))
		}
		began := time.Now()
		m.Reload(ctx)
		if after := serving(); len(after) != 2 || after[0] != before[0] || time.Since(began) >= portsClosedWait {
			t.Fatal("a reload that changes nothing replaced the listeners or waited for them")
		}
		registerDomain(t, dataDir, fmt.Sprintf("d%d.example", i), model.DomainTLSOff)
		if w := m.Reload(ctx); len(w) != 0 {
			t.Fatalf("reload = %v", w)
		}
		for _, l := range before {
			select {
			case <-l.closed:
			default:
				t.Fatal("a replaced listener is still open once the reload returned")
			}
		}
		if got := getOnce(httpPort, fmt.Sprintf("d%d.example", i), "/"); got != 404 {
			t.Fatalf("the new domain: %d", got)
		}
	}
	m.Stop()
	if serving() != nil {
		t.Fatal("listeners are kept after the stop")
	}
}
