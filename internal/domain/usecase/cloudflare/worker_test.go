package cloudflare

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
)

// run starts Run and stops it with the test.
func (r *rig) run() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	uc := r.uc
	go func() {
		defer close(done)
		uc.Run(ctx)
	}()
	r.t.Cleanup(func() {
		cancel()
		<-done
	})
}

func TestRunPublishesOnWake(t *testing.T) {
	r := newRig(t)
	r.deps.Timing = Timing{Tick: time.Hour}
	r.start(r.deps)
	r.connect()
	r.run()
	r.save(srv1, appA, to(blog, 20001))
	r.report() // wakes the worker
	eventually(t, "published", func() bool { return r.claims(org1)[blog].State == model.HostnameActive })
	r.uc.Wake()
	eventually(t, "finished", func() bool { return !r.due(srv1) && r.tunnelRow(srv1).LeaseOwner == "" })
	r.report()
	r.wantLive(srv1, blog, 20001)
}

// A failed pass is tried again when its wait is over, not at the next tick.
func TestRunRetries(t *testing.T) {
	r := newRig(t)
	r.deps.Now = time.Now
	r.repo.SetNow(time.Now)
	r.deps.Timing = Timing{Tick: time.Hour, RetryMin: time.Second}
	r.start(r.deps)
	r.connect()
	r.cf.Fail("POST /accounts", 1, 500)
	r.run()
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	eventually(t, "published", func() bool { return r.claims(org1)[blog].State == model.HostnameActive })
}

func TestIdleWorkerCallsNothing(t *testing.T) {
	r := published(t)
	n, sets := r.asked(), len(r.agents[srv1].seen())
	c := &cut{at: -1}
	r.deps.Timing = Timing{Tick: 5 * time.Millisecond}
	r.start(r.under(c))
	r.run()
	eventually(t, "twenty looks", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.n >= 40
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.ContainsFunc(c.names, func(s string) bool { return s != "ListDue" && s != "DisconnectingOrgs" }) {
		t.Errorf("an idle worker calls %q", c.names)
	}
	if r.asked() != n || len(r.agents[srv1].seen()) != sets {
		t.Error("Cloudflare or the agent was asked")
	}
}

// second connects org2 and publishes from its server.
func (r *rig) second(hostname string) {
	r.t.Helper()
	if _, err := r.uc.Connect(r.ctx(), org2, r.cf.Token, ""); err != nil {
		r.t.Fatal(err)
	}
	r.save(srv2, appC, to(hostname, 20020))
}

// An agent that does not answer holds up its organization, not the others.
func TestSlowOrganizationHoldsUpNobodyElse(t *testing.T) {
	r := newRig(t)
	r.deps.Timing = Timing{Tick: 10 * time.Millisecond}
	r.start(r.deps)
	r.connect()
	r.second("secret.example.org")
	block := make(chan struct{})
	r.agents[srv2].block = block
	defer close(block)
	r.report()
	r.run()
	eventually(t, "the silent agent is waited for", func() bool { return r.tunnelRow(srv2).ConfigHash != "" })
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	eventually(t, "published", func() bool { return r.claims(org1)[blog].State == model.HostnameActive })
	if r.tunnelRow(srv2).LeaseOwner == "" {
		t.Error("the slow pass is over")
	}
}

// The servers of one organization share a token and its rate limit.
func TestServersOfOneOrganizationInTurn(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.save(srv3, appB, to(shop, 20002))
	r.report()
	r.onCloudflare(func(string, string) {
		if r.tunnelRow(srv1).LeaseOwner != "" && r.tunnelRow(srv3).LeaseOwner != "" {
			t.Error("both servers at once")
		}
	})
	r.look()
	r.onCloudflare(nil)
	r.settle()
	r.wantLive(srv1, blog, 20001)
	r.wantLive(srv3, shop, 20002)
}

func TestRateLimitWaits(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.second("secret.example.org")
	r.settle()
	r.save(srv1, appA, to(blog, 20001))
	r.save(srv3, appB, to(shop, 20002))
	r.report()
	r.cf.RateLimit(1, 10*time.Minute)
	n := r.asked()
	r.look()
	if r.asked() != n+1 {
		t.Errorf("%d requests, want the refused one", r.asked()-n)
	}
	if row := r.tunnelRow(srv1); !strings.Contains(row.Error, "limiting") || row.CreateID != "" {
		t.Errorf("row %+v", row)
	}
	for range 9 {
		// Neither a report nor a user's Retry shortens it.
		r.must(r.uc.Retry(r.ctx(), org1, srv1))
		r.pass(time.Minute)
		r.report()
		r.look()
	}
	if r.asked() != n+1 {
		t.Errorf("asked %d times during the wait", r.asked()-n-1)
	}
	// Another organization does not wait.
	r.save(srv2, appC, to("secret.example.org", 20020), to("other.example.org", 20021))
	r.report()
	r.look()
	if r.claims(org2)["other.example.org"].State != model.HostnameActive {
		t.Error("the other organization waited")
	}
	r.settle()
	r.wantLive(srv1, blog, 20001)
	r.wantLive(srv3, shop, 20002)
}

// The wait doubles, and a change cuts it short.
func TestBackoff(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.cf.Fail("POST /accounts", 1000, 500)
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	var waits []time.Duration
	for range 8 {
		r.look()
		row := r.tunnelRow(srv1)
		if row.NextAt == nil {
			t.Fatalf("row %+v", row)
		}
		wait := row.NextAt.Sub(r.clock())
		waits = append(waits, wait)
		r.pass(wait - time.Second)
		if r.due(srv1) {
			t.Error("due too early")
		}
		r.pass(time.Second)
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	if !slices.Equal(waits, want) {
		t.Errorf("waits %v, want %v", waits, want)
	}
	r.look()
	r.must(r.uc.Retry(r.ctx(), org1, srv1))
	if !r.due(srv1) {
		t.Error("Retry waits")
	}
}

// While a pass waits for an agent its lease is renewed; a lease that is lost
// ends the pass.
func TestLeaseIsKept(t *testing.T) {
	r := newRig(t)
	r.deps.Now = time.Now
	r.repo.SetNow(time.Now)
	r.deps.Timing = Timing{Lease: 3 * time.Second, Renew: 20 * time.Millisecond, MinLeft: time.Second, Tick: time.Hour}
	r.start(r.deps)
	r.connect()
	block := make(chan struct{})
	r.agents[srv1].block = block
	defer close(block)
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.look()
	}()
	eventually(t, "waiting for the agent", func() bool { return r.tunnelRow(srv1).ConfigHash != "" })
	first := *r.tunnelRow(srv1).LeaseUntil
	eventually(t, "renewed", func() bool { return r.tunnelRow(srv1).LeaseUntil.After(first) })
	r.connState(model.CloudflareConnDisconnecting)
	if _, err := r.uc.Disconnect(r.ctx(), org1, true); err != nil { // takes the lease away
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pass goes on without its lease")
	}
	if len(r.named(blog)) != 0 {
		t.Error("a record was made after the disconnect")
	}
}

// refusingRepo is a database that still reads but no longer writes.
type refusingRepo struct {
	port.CloudflareRepository
	tries atomic.Int64
}

func (f *refusingRepo) Acquire(context.Context, string, string, time.Time, time.Time) (port.Lease, bool, bool, error) {
	f.tries.Add(1)
	return port.Lease{}, false, false, errors.New("the disk is full")
}

func TestFailingDatabaseIsNotHammered(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	d := r.deps
	repo := &refusingRepo{CloudflareRepository: r.deps.Repo}
	d.Repo, d.Timing = repo, Timing{Tick: time.Hour}
	r.start(d)
	r.run()
	eventually(t, "a try", func() bool { return repo.tries.Load() > 0 })
	time.Sleep(200 * time.Millisecond)
	if n := repo.tries.Load(); n != 1 {
		t.Errorf("%d tries within one wait", n)
	}
}
