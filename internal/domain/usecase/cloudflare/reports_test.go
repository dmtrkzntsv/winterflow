package cloudflare

import (
	"reflect"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
)

func TestOnStateTellsOnlyChanges(t *testing.T) {
	e := newEnv(t)
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	e.out.takeEvents()
	e.woken()
	for seq, want := range []bool{true, false} {
		e.uc.OnState(e.ctx(), srv1, report(int64(seq+1), publishes(appA, to(blog, 20001))))
		if got := e.out.takeEvents(); (len(got) == 1 && got[0] == org1+" "+srv1) != want || e.woken() != want {
			t.Errorf("report %d: events %q", seq+1, got)
		}
	}
	if e.claims(org1)[blog].Port != 20001 {
		t.Error("no port")
	}
	e.uc.OnState(e.ctx(), "00000000-0000-7000-8000-00000000ffff", report(1, publishes(appA, to(shop, 1))))
	if len(e.sets()) != 0 || len(e.out.takeEvents()) != 0 {
		t.Error("an unknown server's report did something")
	}
}

func held(seq int64, ports ...int) command.TunnelState {
	st := report(seq, publishes(appA))
	st.Held = ports
	return st
}

func TestHeldPortsAcknowledgedWithoutClaims(t *testing.T) {
	for _, ports := range [][]int{{20001}, {0}} { // 0: every port, the agent's state was lost
		e := newEnv(t)
		e.uc.OnState(e.ctx(), srv1, held(7, ports...))
		e.idle()
		want := []command.TunnelSetRequest{{Ack: command.TunnelAck{Epoch: 1, Seq: 7}}}
		if got := e.sets(); !reflect.DeepEqual(got, want) || e.out.agents[0] != srv1 {
			t.Fatalf("held %v: sent %+v", ports, got)
		}
		// An older report is not answered.
		e.uc.OnState(e.ctx(), srv1, held(6, ports...))
		// One that repeats is, until the ports are gone.
		e.uc.OnState(e.ctx(), srv1, held(8, ports...))
		e.idle()
		if got := e.sets(); len(got) != 2 || got[1].Ack.Seq != 8 {
			t.Fatalf("held %v: sent %+v", ports, got)
		}
	}
}

// While something could still lead Cloudflare to a held port, only a pass may
// acknowledge it.
func TestHeldPortsLeftToTheWorker(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
		e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
		return e
	}
	refused := func(t *testing.T, e *env, ports ...int) {
		t.Helper()
		e.uc.OnState(e.ctx(), srv1, held(2, ports...))
		e.idle()
		if got := e.sets(); len(got) != 0 {
			t.Errorf("sent %+v", got)
		}
		if !e.due(srv1) && len(ports) > 0 {
			t.Error("the worker has nothing to do")
		}
	}
	// The claim is in its grace: it still has the port the report freed.
	t.Run("claim", func(t *testing.T) { refused(t, setup(t), 20001) })
	t.Run("claim, every port", func(t *testing.T) { refused(t, setup(t), 0) })
	t.Run("another port", func(t *testing.T) {
		e := setup(t)
		e.uc.OnState(e.ctx(), srv1, held(2, 20002))
		e.idle()
		if got := e.sets(); len(got) != 1 {
			t.Errorf("sent %+v", got)
		}
	})
	t.Run("tunnel", func(t *testing.T) {
		e := newEnv(t)
		e.connect()
		e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
		e.made(srv1, "t1")
		refused(t, e, 20001)
	})
	t.Run("pass under way", func(t *testing.T) {
		e := newEnv(t)
		e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
		if _, _, ok, err := e.repo.Acquire(e.ctx(), srv1, "w", t0, t0.Add(time.Minute)); !ok || err != nil {
			t.Fatal(ok, err)
		}
		e.uc.OnState(e.ctx(), srv1, held(2, 20001))
		e.idle()
		if got := e.sets(); len(got) != 0 {
			t.Errorf("sent %+v", got)
		}
	})
}

func running(seq int64, tunnelID, container string) command.TunnelState {
	st := report(seq, publishes(appA, to(blog, 20001)))
	st.TunnelID, st.Container = tunnelID, container
	return st
}

func TestStrayConnectorIsRemoved(t *testing.T) {
	for _, container := range []string{command.TunnelContainerRunning, command.TunnelContainerUnmanaged} {
		e := newEnv(t)
		e.connect()
		// Current: left alone.
		e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
		e.made(srv1, "t2")
		e.uc.OnState(e.ctx(), srv1, running(2, "t2", container))
		e.idle()
		if got := e.sets(); len(got) != 0 {
			t.Fatalf("%s: sent %+v", container, got)
		}
		// Another one: removed, without acknowledging anything.
		st := running(3, "t1", container)
		st.Held = []int{20005}
		e.uc.OnState(e.ctx(), srv1, st)
		e.idle()
		if got := e.sets(); !reflect.DeepEqual(got, []command.TunnelSetRequest{{Remove: "t1"}}) {
			t.Fatalf("%s: sent %+v", container, got)
		}
		// Also on a server that has no tunnel, or no row at all.
		st = report(1)
		st.TunnelID, st.Container = "t9", container
		e.uc.OnState(e.ctx(), srv3, st)
		e.idle()
		if got := e.sets(); len(got) != 2 || got[1] != (command.TunnelSetRequest{Remove: "t9"}) || e.out.agents[1] != srv3 {
			t.Fatalf("%s: sent %+v", container, got)
		}
	}
}

// After a forced disconnect the old connector may still lead to the held
// ports: they are acknowledged only once it is gone.
func TestStrayConnectorHoldsBackTheAcknowledgement(t *testing.T) {
	e := newEnv(t)
	st := held(1, 20001)
	st.TunnelID, st.Container = "t1", command.TunnelContainerUnmanaged
	e.uc.OnState(e.ctx(), srv1, st)
	e.idle()
	e.uc.OnState(e.ctx(), srv1, held(2, 20001))
	e.idle()
	want := []command.TunnelSetRequest{{Remove: "t1"}, {Ack: command.TunnelAck{Epoch: 1, Seq: 2}}}
	if got := e.sets(); !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %+v, want %+v", got, want)
	}
}

func TestOneTunnelSetAtATime(t *testing.T) {
	e := newEnv(t)
	e.out.hold = true
	stray := func(seq int64, id string) command.TunnelState {
		st := report(seq)
		st.TunnelID = id
		return st
	}
	e.uc.OnState(e.ctx(), srv1, stray(1, "t1"))
	eventually(t, "sent", func() bool { return len(e.sets()) == 1 })
	e.uc.OnState(e.ctx(), srv1, stray(2, "t1"))
	e.uc.OnState(e.ctx(), srv3, stray(1, "t3")) // another server does not wait
	eventually(t, "sent", func() bool { return len(e.sets()) == 2 })
	e.out.release()
	e.idle()
	e.uc.OnState(e.ctx(), srv1, stray(3, "t1"))
	e.idle()
	if got := e.sets(); len(got) != 3 || e.out.agents[2] != srv1 {
		t.Fatalf("sent %+v to %q", got, e.out.agents)
	}
}

// The agent lost the token of the server's own tunnel. Its report repeats, and
// so does the pass, at a growing distance.
func TestUnmanagedConnectorAsksForAPass(t *testing.T) {
	e := newEnv(t)
	e.connect()
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
	e.made(srv1, "t1")
	e.uc.OnState(e.ctx(), srv1, running(2, "t1", command.TunnelContainerRunning))
	e.woken()
	if e.due(srv1) {
		t.Fatal("due already")
	}
	seq := int64(3)
	state := func(container string) bool {
		t.Helper()
		e.uc.OnState(e.ctx(), srv1, running(seq, "t1", container))
		seq++
		e.woken()
		return e.due(srv1)
	}
	var due []int
	for minute := range 16 {
		if state(command.TunnelContainerUnmanaged) {
			due = append(due, minute)
			e.worker(srv1, nil)
		}
		e.pass(time.Minute)
	}
	// Waits of 30 s, 1, 2, 4 and 8 minutes.
	if want := []int{0, 1, 2, 4, 8}; !reflect.DeepEqual(due, want) {
		t.Errorf("passes at %v, want %v", due, want)
	}

	// The very same report again counts like a new one.
	e.pass(time.Hour)
	seq--
	if !state(command.TunnelContainerUnmanaged) {
		t.Error("a repeated report asked for nothing")
	}
	e.worker(srv1, nil)

	// Answered: the next loss starts over.
	if state(command.TunnelContainerRunning) || !state(command.TunnelContainerUnmanaged) {
		t.Error("a new loss has to wait")
	}
	// A pass that failed keeps its own wait.
	e.worker(srv1, func(l port.Lease) {})
	e.pass(time.Hour)
	if !state(command.TunnelContainerUnmanaged) {
		t.Fatal("not due")
	}
	l, _, ok, err := e.repo.Acquire(e.ctx(), srv1, "w2", e.clock(), e.clock().Add(time.Minute))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	next := e.clock().Add(3 * time.Hour)
	e.must(e.repo.Finish(e.ctx(), l, 0, &next, 3, "failed", false))
	e.pass(2 * time.Hour)
	if state(command.TunnelContainerUnmanaged) {
		t.Error("the retry's wait was cut short")
	}
	if got := e.sets(); len(got) != 0 {
		t.Errorf("sent %+v", got)
	}
}

// The agent dropped a token it could not read, and the one sent since was not
// taken: its reports, all alike, name no tunnel.
func TestMissingTunnelAsksForAPass(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		e.connect()
		e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
		e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
		e.made(srv1, "t1", model.CloudflareHostname{Hostname: blog, CreateID: "c1", RecordID: "r1", State: model.HostnameActive})
		e.uc.OnState(e.ctx(), srv1, running(2, "t1", command.TunnelContainerRunning))
		return e
	}
	// asked are the minutes at which a report made the server due.
	asked := func(e *env) (due []int) {
		for minute := range 16 {
			e.uc.OnState(e.ctx(), srv1, running(int64(minute+3), "", command.TunnelContainerNone))
			if e.due(srv1) {
				if !e.woken() {
					e.t.Error("the worker was not woken")
				}
				due = append(due, minute)
				e.worker(srv1, nil)
			}
			e.pass(time.Minute)
		}
		return due
	}

	t.Run("published", func(t *testing.T) {
		// The change itself, then after 0 s, 30 s, 1, 2, 4 and 8 minutes.
		if got, want := asked(setup(t)), []int{0, 1, 2, 3, 5, 9}; !reflect.DeepEqual(got, want) {
			t.Errorf("passes at %v, want %v", got, want)
		}
	})
	for name, change := range map[string]func(e *env) error{
		"being removed": func(e *env) error {
			_, err := e.repo.MarkRemoving(e.ctx(), org1, blog)
			return err
		},
		"disconnecting": func(e *env) error {
			_, err := e.uc.Disconnect(e.ctx(), org1, false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.must(change(e))
			if got := asked(e); !reflect.DeepEqual(got, []int{0}) { // the change itself
				t.Errorf("passes at %v", got)
			}
		})
	}
	t.Run("nothing published", func(t *testing.T) {
		e := newEnv(t)
		e.connect()
		e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
		e.made(srv1, "t1")
		e.uc.OnState(e.ctx(), srv1, running(2, "t1", command.TunnelContainerRunning))
		if got := asked(e); !reflect.DeepEqual(got, []int{0}) {
			t.Errorf("passes at %v", got)
		}
	})
}
