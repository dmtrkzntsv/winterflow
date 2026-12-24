package cloudflare

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
)

func deleteIfClean(t *testing.T, r *Repo) bool {
	t.Helper()
	ok, err := r.DeleteConnectionIfClean(dbtest.Ctx(t), org1)
	must(t, err)
	return ok
}

// A pass that holds the token may still make something, though nothing is
// stored yet.
func TestDisconnectWaitsForPass(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	connect(t, r, org1)
	claim(t, r, srv1, appA, blog, t0)
	l := acquire(t, r, srv1, "w", t0)
	setState(t, r, "sealed", model.CloudflareConnDisconnecting, "")
	if deleteIfClean(t, r) {
		t.Fatal("deleted under a pass")
	}
	must(t, r.Finish(ctx, l, 1, nil, 0, "", false))
	if !deleteIfClean(t, r) {
		t.Fatal("kept after the pass")
	}
}

// A crashed worker's lease runs out; should that worker be only slow, it
// writes nothing any more.
func TestDisconnectFencesExpiredLease(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	connect(t, r, org1)
	claim(t, r, srv1, appA, blog, t0)
	l := acquire(t, r, srv1, "w", t0)
	setState(t, r, "sealed", model.CloudflareConnDisconnecting, "")
	r.now = func() time.Time { return t0.Add(2*time.Minute - time.Second) }
	if deleteIfClean(t, r) {
		t.Fatal("deleted before the lease ran out")
	}
	r.now = func() time.Time { return t0.Add(2 * time.Minute) }
	if !deleteIfClean(t, r) {
		t.Fatal("kept after the lease ran out")
	}
	connect(t, r, org1) // another account, say
	if err := r.SetTunnelIDs(ctx, l, "c1", ""); !errors.Is(err, port.ErrLeaseLost) {
		t.Fatalf("SetTunnelIDs = %v", err)
	}
}

func TestNoNewCreateIDWithoutConnection(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	claim(t, r, srv1, appA, shop, t0)
	l := acquire(t, r, srv1, "w", t0)
	record := func(hostname, createID, recordID string) error {
		h := claimOf(srv1, appA, hostname)
		h.CreateID, h.RecordID, h.State = createID, recordID, model.HostnamePending
		return r.SetHostname(ctx, l, h)
	}
	refused := func(name string) {
		t.Helper()
		before := []any{tunnel(t, r, srv1), host(t, r, srv1, shop)}
		if err := r.SetTunnelIDs(ctx, l, "new", ""); !errors.Is(err, port.ErrNotConnected) {
			t.Errorf("%s: SetTunnelIDs = %v", name, err)
		}
		if err := record(shop, "new", ""); !errors.Is(err, port.ErrNotConnected) {
			t.Errorf("%s: SetHostname = %v", name, err)
		}
		if after := []any{tunnel(t, r, srv1), host(t, r, srv1, shop)}; !reflect.DeepEqual(after, before) {
			t.Errorf("%s: stored %+v", name, after)
		}
	}
	refused("no connection")

	connect(t, r, org1)
	must(t, r.SetTunnelIDs(ctx, l, "c1", ""))
	setState(t, r, "sealed", model.CloudflareConnUnauthorized, "")
	must(t, record(blog, "c2", ""))
	setState(t, r, "sealed", model.CloudflareConnDisconnecting, "")
	refused("disconnecting")
	// What was under way is still written down, or nobody could remove it.
	must(t, r.SetTunnelIDs(ctx, l, "c1", "t1"))
	must(t, record(blog, "c2", "rec1"))
	must(t, record(shop, "", ""))
	if deleteIfClean(t, r) {
		t.Fatal("deleted with a tunnel and a record")
	}
	must(t, r.SetTunnelIDs(ctx, l, "", ""))
	must(t, record(blog, "", ""))
}

// A pass that stalled while its account was disconnected and another one
// connected would make a tunnel or a record with the old token.
func TestNoNewCreateIDForAnotherToken(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	connect(t, r, org1)
	claim(t, r, srv1, appA, blog, t0)
	l := acquire(t, r, srv1, "w", t0)
	must(t, r.SetTunnelIDs(ctx, l, "c1", ""))
	h := claimOf(srv1, appA, blog)
	h.CreateID, h.State = "c2", model.HostnamePending
	must(t, r.SetHostname(ctx, l, h))

	c, err := r.GetConnection(ctx, org1)
	must(t, err)
	c.AccountID, c.TokenEncrypted = "other", "sealed again"
	must(t, r.SaveConnection(ctx, c))
	none := l
	none.ConnToken = ""
	for _, l := range []port.Lease{l, none} {
		if err := r.SetTunnelIDs(ctx, l, "new", ""); !errors.Is(err, port.ErrNotConnected) {
			t.Errorf("token %q: SetTunnelIDs = %v", l.ConnToken, err)
		}
		h.CreateID = "new"
		if err := r.SetHostname(ctx, l, h); !errors.Is(err, port.ErrNotConnected) {
			t.Errorf("token %q: SetHostname = %v", l.ConnToken, err)
		}
	}
	if tn, h := tunnel(t, r, srv1), host(t, r, srv1, blog); tn.CreateID != "c1" || h.CreateID != "c2" {
		t.Errorf("stored %q and %q", tn.CreateID, h.CreateID)
	}
	// What was under way is still written down.
	must(t, r.SetTunnelIDs(ctx, l, "c1", "t1"))
	l.ConnToken = "sealed again"
	must(t, r.SetTunnelIDs(ctx, l, "c3", ""))
}

// The connection is being deleted while a pass on a server that had no tunnel
// row at that moment stores its create id: the write waits, then is refused.
func TestCreateIDWaitsForDisconnect(t *testing.T) {
	r, d := open(t)
	if d.Driver != backend.Postgres {
		t.Skip("one connection on SQLite: nothing waits")
	}
	ctx := dbtest.Ctx(t)
	for name, write := range map[string]func(l port.Lease) error{
		"SetTunnelIDs": func(l port.Lease) error { return r.SetTunnelIDs(ctx, l, "c1", "") },
		"SetHostname": func(l port.Lease) error {
			h := claimOf(srv1, appA, blog)
			h.CreateID = "c1"
			return r.SetHostname(ctx, l, h)
		},
	} {
		connect(t, r, org1)
		setState(t, r, "sealed", model.CloudflareConnDisconnecting, "")
		got := make(chan error, 1)
		var l port.Lease
		must(t, d.Tx.WithTx(ctx, func(txCtx context.Context) error {
			if ok, err := r.DeleteConnectionIfClean(txCtx, org1); err != nil || !ok {
				t.Fatalf("%s: delete = %v, %v", name, ok, err)
			}
			claim(t, r, srv1, appA, blog, t0)
			l = acquire(t, r, srv1, "w", t0)
			go func() { got <- write(l) }()
			waitForLocks(t, d, 1)
			return nil
		}))
		if err := <-got; !errors.Is(err, port.ErrNotConnected) {
			t.Errorf("%s = %v", name, err)
		}
		dbtest.Exec(t, d, `DELETE FROM cloudflare_hostnames`)
		dbtest.Exec(t, d, `DELETE FROM cloudflare_tunnels`)
	}
}

func TestSetZonesAcceptsTokenAgain(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	connect(t, r, org1)
	for state, want := range map[model.CloudflareConnState]model.CloudflareConnection{
		model.CloudflareConnUnauthorized:  {State: model.CloudflareConnActive},
		model.CloudflareConnActive:        {State: model.CloudflareConnActive, Error: "text"},
		model.CloudflareConnDisconnecting: {State: model.CloudflareConnDisconnecting, Error: "text"},
	} {
		connect(t, r, org1)
		setState(t, r, "sealed", state, "text")
		if ok, err := r.SetZones(ctx, org1, "sealed", nil, t0); err != nil || !ok {
			t.Fatal(ok, err)
		}
		c, err := r.GetConnection(ctx, org1)
		must(t, err)
		if c.State != want.State || c.Error != want.Error {
			t.Errorf("%s: became %s %q", state, c.State, c.Error)
		}
	}
}

func TestDisconnectingOrgs(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	want := func(orgs ...string) {
		t.Helper()
		got, err := r.DisconnectingOrgs(ctx)
		must(t, err)
		if !slices.Equal(got, orgs) {
			t.Fatalf("orgs = %q, want %q", got, orgs)
		}
	}
	want()
	connect(t, r, org2)
	connect(t, r, org1)
	want()
	setState(t, r, "sealed", model.CloudflareConnUnauthorized, "")
	want()
	setState(t, r, "sealed", model.CloudflareConnDisconnecting, "")
	want(org1)
	if ok, err := r.SetConnectionState(ctx, org2, "sealed", model.CloudflareConnDisconnecting, ""); err != nil || !ok {
		t.Fatal(ok, err)
	}
	want(org1, org2)
	if !deleteIfClean(t, r) {
		t.Fatal("not deleted")
	}
	want(org2)
}

// The first claim on another server, and its pass, come in between: the forced
// disconnect has read the org's tunnels, but not yet deleted the connection.
func TestForceDisconnectFindsNewServer(t *testing.T) {
	r, d := open(t)
	if d.Driver != backend.Postgres {
		t.Skip("one connection on SQLite: nothing runs at once")
	}
	ctx := dbtest.Ctx(t)
	connect(t, r, org1)
	claim(t, r, srv1, appA, blog, t0)
	type result struct {
		left []string
		err  error
	}
	done := make(chan result, 1)
	h := claimOf(srv3, appB, shop)
	h.CreateID = "c4"
	var l port.Lease
	must(t, d.Tx.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := r.Claim(txCtx, h, t0); err != nil {
			return err
		}
		var ok bool
		var err error
		if l, _, ok, err = r.Acquire(txCtx, srv3, "w", t0, t0.Add(time.Minute)); err != nil || !ok {
			t.Fatal(ok, err)
		}
		l.ConnToken = "sealed"
		if err := errors.Join(r.SetTunnelIDs(txCtx, l, "c3", ""), r.SetHostname(txCtx, l, h)); err != nil {
			return err
		}
		go func() {
			left, err := r.ForceDisconnect(ctx, org1)
			done <- result{left, err}
		}()
		waitForLocks(t, d, 1)
		return nil
	}))
	got := <-done
	if want := []string{"tunnel winterflow-c3", "DNS record " + shop}; got.err != nil || !slices.Equal(got.left, want) {
		t.Errorf("left = %q, %v, want %q", got.left, got.err, want)
	}
	if err := r.SetTunnelIDs(ctx, l, "c3", "t3"); !errors.Is(err, port.ErrLeaseLost) {
		t.Errorf("the pass was not fenced off: %v", err)
	}
	if tn, c := tunnel(t, r, srv3), host(t, r, srv3, shop); tn.CreateID != "" || c.CreateID != "" {
		t.Errorf("kept %+v and %+v", tn, c)
	}
	if _, err := r.GetConnection(ctx, org1); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("connection: %v", err)
	}
}
