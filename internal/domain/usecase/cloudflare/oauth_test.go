package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
	"winterflow/internal/infra/db/dbtest"
)

const user1, user2 = "user-1", "user-2"

// back is user1's browser in org1 as it comes back from Cloudflare.
func (e *env) back(allow bool) OAuthReturn {
	e.t.Helper()
	start, err := e.uc.StartOAuth(e.ctx(), org1, user1)
	e.must(err)
	q, err := e.cf.Allow(start.URL, allow)
	e.must(err)
	return OAuthReturn{State: q.Get("state"), Code: q.Get("code"), Error: q.Get("error"), Flow: start.Flow, UserID: user1, OrgID: org1}
}

// allow is a whole sign-in at Cloudflare; it answers the grant.
func (e *env) allow() string {
	e.t.Helper()
	id, code := e.uc.FinishOAuth(e.ctx(), e.back(true))
	if id == "" || code != "" {
		e.t.Fatalf("FinishOAuth = %q, %q", id, code)
	}
	return id
}

// connectOAuth is connect with a grant.
func (e *env) connectOAuth() (zoneID string) {
	e.t.Helper()
	zoneID = e.cf.AddZone("example.com")
	e.cf.AddZone("example.org")
	e.link(e.allow())
	return zoneID
}

func (e *env) link(grantID string) {
	e.t.Helper()
	res, err := e.uc.ConnectOAuth(e.ctx(), org1, user1, grantID, "")
	if err != nil || len(res.Accounts) != 0 {
		e.t.Fatalf("ConnectOAuth = %+v, %v", res, err)
	}
}

func (e *env) grant(id string) model.CloudflareGrant {
	e.t.Helper()
	g, err := e.repo.GetGrant(e.ctx(), id)
	e.must(err)
	return g
}

func (e *env) noGrant(id string) {
	e.t.Helper()
	if _, err := e.repo.GetGrant(e.ctx(), id); !errors.Is(err, model.ErrNotFound) {
		e.t.Errorf("the grant is still there: %v", err)
	}
}

func TestOAuthConnects(t *testing.T) {
	r := newRig(t)
	r.connectOAuth()
	c := r.conn()
	if c.State != model.CloudflareConnActive || c.GrantID == "" || c.AccountName != "Example Account" || len(c.Zones) != 2 {
		t.Fatalf("connection = %+v", c)
	}
	v, err := r.uc.Connection(r.ctx(), org1)
	r.must(err)
	if v.Auth != AuthOAuth || !v.CanOAuth {
		t.Errorf("view = %+v", v)
	}
	text := asJSON(t, v)
	for _, secret := range append(r.cf.OAuthTokens(), c.TokenEncrypted, c.GrantID) {
		if strings.Contains(text, secret) {
			t.Errorf("the view holds a secret: %s", text)
		}
	}
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

// What is stored gives nobody access: tokens sealed, the browser's secrets
// hashed.
func TestOAuthStoresNoSecretPlain(t *testing.T) {
	e := newEnv(t)
	e.cf.AddZone("example.com")
	in := e.back(true)
	var flow string
	e.must(e.d.SQL.QueryRowContext(e.ctx(), `SELECT state_hash || ' ' || flow_hash FROM cloudflare_oauth_flows`).Scan(&flow))
	if strings.Contains(flow, in.State) || strings.Contains(flow, in.Flow) {
		t.Errorf("flow = %s", flow)
	}
	id, _ := e.uc.FinishOAuth(e.ctx(), in)
	g := e.grant(id)
	for _, token := range e.cf.OAuthTokens() {
		if strings.Contains(g.AccessEncrypted+g.RefreshEncrypted, token) {
			t.Error("a token is stored plain")
		}
	}
}

func TestOAuthRefusedReturns(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*env, *OAuthReturn)
		code   string
	}{
		"another browser":      {func(_ *env, in *OAuthReturn) { in.Flow = "other" }, OAuthExpired},
		"no cookie":            {func(_ *env, in *OAuthReturn) { in.Flow = "" }, OAuthExpired},
		"another user":         {func(_ *env, in *OAuthReturn) { in.UserID = user2 }, OAuthExpired},
		"signed out":           {func(_ *env, in *OAuthReturn) { in.UserID, in.OrgID = "", "" }, OAuthExpired},
		"another organization": {func(_ *env, in *OAuthReturn) { in.OrgID = org2 }, OAuthExpired},
		"another state":        {func(_ *env, in *OAuthReturn) { in.State = "other" }, OAuthExpired},
		"too late":             {func(e *env, _ *OAuthReturn) { e.pass(FlowTTL) }, OAuthExpired},
		"no code":              {func(_ *env, in *OAuthReturn) { in.Code = "" }, OAuthFailed},
		"another code":         {func(_ *env, in *OAuthReturn) { in.Code = "other" }, OAuthFailed},
		"another error":        {func(_ *env, in *OAuthReturn) { in.Error = "server_error" }, OAuthFailed},
		"cloudflare is down":   {func(e *env, _ *OAuthReturn) { e.cf.Fail("POST /oauth2/token", 1, 503) }, OAuthFailed},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			in := e.back(true)
			c.change(e, &in)
			if id, code := e.uc.FinishOAuth(e.ctx(), in); id != "" || code != c.code {
				t.Errorf("FinishOAuth = %q, %q, want %s", id, code, c.code)
			}
			if n := e.cf.Grants(); n != 0 {
				t.Errorf("%d grants at Cloudflare", n)
			}
		})
	}
	t.Run("denied", func(t *testing.T) {
		e := newEnv(t)
		if id, code := e.uc.FinishOAuth(e.ctx(), e.back(false)); id != "" || code != OAuthDenied {
			t.Errorf("FinishOAuth = %q, %q", id, code)
		}
	})
	t.Run("twice", func(t *testing.T) {
		e := newEnv(t)
		in := e.back(true)
		if id, _ := e.uc.FinishOAuth(e.ctx(), in); id == "" {
			t.Fatal("refused")
		}
		if id, code := e.uc.FinishOAuth(e.ctx(), in); id != "" || code != OAuthExpired {
			t.Errorf("again = %q, %q", id, code)
		}
	})
	t.Run("no refresh token", func(t *testing.T) {
		e := newEnv(t)
		e.cf.WithoutRefresh()
		if id, code := e.uc.FinishOAuth(e.ctx(), e.back(true)); id != "" || code != OAuthNoRefresh || e.cf.Grants() != 0 {
			t.Errorf("FinishOAuth = %q, %q, %d grants", id, code, e.cf.Grants())
		}
	})
}

func TestOAuthNotSetUp(t *testing.T) {
	e := newEnv(t)
	d := e.deps
	d.OAuth = nil
	u := New(d)
	_, err := u.StartOAuth(e.ctx(), org1, user1)
	refusedWith(t, err, "Use an API token instead")
	if id, code := u.FinishOAuth(e.ctx(), OAuthReturn{}); id != "" || code != OAuthFailed {
		t.Errorf("FinishOAuth = %q, %q", id, code)
	}
	if v, err := u.Connection(e.ctx(), org1); err != nil || v.CanOAuth || !v.CanConnect {
		t.Errorf("view = %+v, %v", v, err)
	}
	d = e.deps
	d.Box = nil
	u = New(d)
	for _, call := range []func() error{
		func() error { _, err := u.StartOAuth(e.ctx(), org1, user1); return err },
		func() error { _, err := u.ConnectOAuth(e.ctx(), org1, user1, "x", ""); return err },
	} {
		if err := call(); !errors.Is(err, errNoKey) {
			t.Errorf("without a key: %v", err)
		}
	}
	if v, err := u.Connection(e.ctx(), org1); err != nil || v.CanOAuth {
		t.Errorf("view = %+v, %v", v, err)
	}
}

func TestConnectOAuthRefuses(t *testing.T) {
	const gone = "can't be used any more"
	for name, c := range map[string]struct {
		org, user string
		before    func(*env, string)
	}{
		"another organization": {org2, user1, nil},
		"another user":         {org1, user2, nil},
		"too late":             {org1, user1, func(e *env, _ string) { e.pass(grantTTL) }},
		"used":                 {org1, user1, func(e *env, id string) { e.link(id) }},
		"used, disconnected since": {org1, user1, func(e *env, id string) {
			e.link(id)
			_, err := e.uc.Disconnect(e.ctx(), org1, false)
			e.must(err)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.cf.AddZone("example.com")
			id := e.allow()
			if c.before != nil {
				c.before(e, id)
			}
			_, err := e.uc.ConnectOAuth(e.ctx(), c.org, c.user, id, "")
			refusedWith(t, err, gone)
		})
	}
	e := newEnv(t)
	for _, id := range []string{"", "nope", "\x00"} {
		_, err := e.uc.ConnectOAuth(e.ctx(), org1, user1, id, "")
		refusedWith(t, err, gone)
	}
	// Refused for what the account has: the grant can be tried again.
	id := e.allow()
	_, err := e.uc.ConnectOAuth(e.ctx(), org1, user1, id, "")
	refusedWith(t, err, "has no domain, or Winterflow was not allowed")
	e.cf.AddZone("example.com")
	e.cf.Permit(cftest.PermDNSEdit, false)
	_, err = e.uc.ConnectOAuth(e.ctx(), org1, user1, id, "")
	refusedWith(t, err, "Winterflow's access to Cloudflare is missing", "Connect with Cloudflare again")
	e.cf.Permit(cftest.PermDNSEdit, true)
	_, err = e.uc.ConnectOAuth(e.ctx(), org1, user1, id, "nope")
	refusedWith(t, err, "Choose one of the accounts")
	if !errors.Is(err, ErrChooseAccount) {
		t.Errorf("err = %v", err)
	}
	e.link(id)
}

// Two tabs finish at once: one connects.
func TestGrantConnectsOnce(t *testing.T) {
	e := newEnv(t)
	e.cf.AddZone("example.com")
	id := e.allow()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() { _, errs[i] = e.uc.ConnectOAuth(context.Background(), org1, user1, id, "") })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Errorf("errs = %v", errs)
	}
}

func TestOAuthSwitchesFromAndToToken(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	first := r.allow()
	r.link(first)
	r.settle()
	r.wantLive(srv1, blog, 20001)
	// Connecting again replaces the grant; the one before is revoked.
	second := r.allow()
	r.link(second)
	r.settle()
	r.pass(grantTTL)
	r.look()
	r.noGrant(first)
	if r.cf.Grants() != 1 || r.conn().GrantID != second {
		t.Errorf("%d grants, connection %+v", r.cf.Grants(), r.conn())
	}
	if _, err := r.uc.Connect(r.ctx(), org1, r.cf.Token, ""); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.pass(grantTTL)
	r.look()
	r.noGrant(second)
	if c := r.conn(); r.cf.Grants() != 0 || c.GrantID != "" {
		t.Errorf("%d grants, connection %+v", r.cf.Grants(), c)
	}
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

// A grant nobody connected with is revoked, one in use never is.
func TestUnusedGrantsEnd(t *testing.T) {
	r := newRig(t)
	r.connectOAuth()
	used, left := r.conn().GrantID, r.allow()
	r.pass(grantTTL - time.Second)
	r.look()
	r.grant(left)
	r.pass(time.Second)
	r.cf.Fail("POST /oauth2/revoke", 1, 500)
	r.look()
	if g := r.grant(left); g.RevokingAt == nil {
		t.Errorf("grant = %+v", g)
	}
	r.look()
	r.noGrant(left)
	r.pass(48 * time.Hour)
	r.look()
	r.grant(used)
	if r.cf.Grants() != 1 {
		t.Errorf("%d grants", r.cf.Grants())
	}
}

// One that can't be revoked is forgotten after a day.
func TestGrantThatCannotBeRevoked(t *testing.T) {
	for name, change := range map[string]func(*Deps){
		"no client": func(d *Deps) { d.OAuth = nil },
		"no key":    func(d *Deps) { d.Box = nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			id := r.allow()
			d := r.deps
			change(&d)
			r.start(d)
			r.pass(grantTTL)
			r.look()
			r.grant(id)
			r.pass(revokeFor)
			r.look()
			r.noGrant(id)
		})
	}
}

func TestExpiredFlowsAreForgotten(t *testing.T) {
	r := newRig(t)
	r.back(true)
	r.pass(FlowTTL)
	r.look()
	var n int
	r.must(r.d.SQL.QueryRowContext(r.ctx(), `SELECT COUNT(*) FROM cloudflare_oauth_flows`).Scan(&n))
	if n != 0 {
		t.Errorf("%d flows left", n)
	}
}

// The access token ends every hour; publishing goes on.
func TestAccessIsRenewed(t *testing.T) {
	r := newRig(t)
	r.connectOAuth()
	fence := r.conn().TokenEncrypted
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	for i := range 3 {
		r.pass(time.Hour)
		r.cf.ExpireAccess()
		r.must(r.uc.RefreshZones(r.ctx(), org1))
		r.settle()
		if g := r.grant(r.conn().GrantID); g.Gen != int64(i+2) {
			t.Errorf("round %d: generation %d", i, g.Gen)
		}
	}
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	r.wantLive(srv1, blog, 20001)
	r.wantLive(srv1, shop, 20002)
	if r.conn().TokenEncrypted != fence {
		t.Error("a renewal changed what the connection is compared by")
	}
}

// The access token ends in the middle of a pass, at every request there is.
func TestAccessEndsDuringPass(t *testing.T) {
	count := func(at int) int {
		r := newRig(t)
		r.connectOAuth()
		n := 0
		var mu sync.Mutex
		r.onCloudflare(func(string, string) {
			mu.Lock()
			defer mu.Unlock()
			if n++; n == at {
				r.cf.ExpireAccess()
			}
		})
		r.save(srv1, appA, to(blog, 20001))
		r.settle()
		r.onCloudflare(nil)
		r.wantLive(srv1, blog, 20001)
		if len(r.ours()) != 1 {
			t.Errorf("ended at request %d: tunnels %+v", at, r.ours())
		}
		if c := r.conn(); c.State != model.CloudflareConnActive {
			t.Errorf("ended at request %d: %+v", at, c)
		}
		return n
	}
	for at := range min(count(0), 12) {
		count(at + 1)
	}
}

func TestAccessEndedAtCloudflare(t *testing.T) {
	r := newRig(t)
	r.connectOAuth()
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	r.cf.EndGrants()
	refusedWith(t, r.uc.RefreshZones(r.ctx(), org1), "no longer accepts Winterflow's access")
	if c := r.conn(); c.State != model.CloudflareConnUnauthorized || !strings.Contains(c.Error, "no longer accepts Winterflow's access") {
		t.Fatalf("connection = %+v", c)
	}
	_, err := r.uc.Disconnect(r.ctx(), org1, false)
	refusedWith(t, err, "Connect again first, or disconnect anyway")
	r.link(r.allow())
	r.settle()
	r.wantLive(srv1, blog, 20001)
	// The same found by a pass.
	r.cf.EndGrants()
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	if c := r.conn(); c.State != model.CloudflareConnUnauthorized {
		t.Fatalf("connection = %+v", c)
	}
	if p := r.publication(srv1, shop); !strings.Contains(p.Error, "Connect again in Settings") {
		t.Errorf("publication = %+v", p)
	}
}

// A dead access may be answered with a plain 403: a refresh renews it, and
// ends the connection when that changes nothing.
func TestRefreshTakesForbiddenAsRefused(t *testing.T) {
	r := newRig(t)
	r.connectOAuth()
	r.cf.FailAs("GET /zones", 1, http.StatusForbidden, 10000)
	r.must(r.uc.RefreshZones(r.ctx(), org1))
	if g := r.grant(r.conn().GrantID); g.Gen != 2 {
		t.Errorf("generation %d, want a renewal", g.Gen)
	}
	r.cf.FailAs("GET /zones", 2, http.StatusForbidden, 10000)
	refusedWith(t, r.uc.RefreshZones(r.ctx(), org1), "no longer accepts Winterflow's access")
	if c := r.conn(); c.State != model.CloudflareConnUnauthorized {
		t.Errorf("connection = %+v", c)
	}
}

// Cloudflare out of order is not the end of the grant.
func TestRenewalFailsForNow(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	e.pass(time.Hour)
	e.cf.Fail("POST /oauth2/token", 1, 500)
	if err := e.uc.RefreshZones(e.ctx(), org1); err == nil || strings.Contains(err.Error(), "no longer accepts") {
		t.Fatalf("err = %v", err)
	}
	if c := e.conn(); c.State != model.CloudflareConnActive {
		t.Fatalf("connection = %+v", c)
	}
	e.must(e.uc.RefreshZones(e.ctx(), org1)) // the lease was given back
}

// An answer that got lost has used up the refresh token: the account has to
// be connected again, and the page says so.
func TestRenewalAnswerLost(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	e.pass(time.Hour)
	e.cf.DropAnswer("POST /oauth2/token", 1)
	if err := e.uc.RefreshZones(e.ctx(), org1); err == nil {
		t.Fatal("no error")
	}
	refusedWith(t, e.uc.RefreshZones(e.ctx(), org1), "no longer accepts Winterflow's access")
	if c := e.conn(); c.State != model.CloudflareConnUnauthorized {
		t.Fatalf("connection = %+v", c)
	}
}

// slowOAuth holds each renewal's answer back until it is told to go on.
type slowOAuth struct {
	OAuth
	asked, answer chan struct{}
}

func (s slowOAuth) Refresh(ctx context.Context, refresh string) (cf.Tokens, error) {
	t, err := s.OAuth.Refresh(ctx, refresh)
	s.asked <- struct{}{}
	<-s.answer
	return t, err
}

// Many need a new token at once, in two processes: one renews, all go on.
func TestOneRenewalAtATime(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	other := New(e.deps)
	e.pass(time.Hour)
	before := e.cf.Refreshes()
	c := e.conn()
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			u := e.uc
			if i%2 == 1 {
				u = other
			}
			if token, gen, err := u.bearer(context.Background(), c, 0); err != nil || token == "" || gen != 2 {
				t.Errorf("bearer = %d, %v", gen, err)
			}
		})
	}
	wg.Wait()
	if n := e.cf.Refreshes() - before; n != 1 {
		t.Errorf("%d renewals", n)
	}
}

// Whoever asked is gone before the answer is there: it is stored all the same.
func TestRenewalOutlivesItsCaller(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	slow := slowOAuth{e.deps.OAuth, make(chan struct{}), make(chan struct{})}
	d := e.deps
	d.OAuth = slow
	u := New(d)
	c := e.conn()
	e.pass(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = u.bearer(ctx, c, 0)
	}()
	<-slow.asked
	cancel()
	slow.answer <- struct{}{}
	<-done
	before := e.cf.Refreshes()
	if token, gen, err := e.uc.bearer(e.ctx(), c, 0); err != nil || gen != 2 || token == "" || e.cf.Refreshes() != before {
		t.Errorf("bearer = %d, %v", gen, err)
	}
}

// The lease ran out while the answer was under way: it is stored, and nobody
// takes the refusal another process got meanwhile for the grant's end.
func TestLateRenewalAnswer(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	c := e.conn()
	e.pass(time.Hour)
	slow := slowOAuth{e.deps.OAuth, make(chan struct{}), make(chan struct{})}
	d := e.deps
	d.OAuth = slow
	u := New(d)
	type result struct {
		gen int64
		err error
	}
	first := make(chan result, 1)
	go func() {
		_, gen, err := u.bearer(context.Background(), c, 0)
		first <- result{gen, err}
	}()
	<-slow.asked
	e.pass(renewLease)
	second := make(chan result, 1)
	go func() {
		_, gen, err := u.bearer(context.Background(), c, 0) // with the refresh token already used
		second <- result{gen, err}
	}()
	<-slow.asked
	slow.answer <- struct{}{}
	slow.answer <- struct{}{}
	a, b := <-first, <-second
	if a.err == nil && a.gen != 2 {
		t.Errorf("first = %+v", a)
	}
	if g := e.grant(c.GrantID); g.Gen != 2 || g.RevokingAt != nil {
		t.Errorf("grant = %+v; %+v, %+v", g, a, b)
	}
	// Which answer came first is open; the grant is not taken for ended when
	// its new tokens are there.
	if token, gen, err := e.uc.bearer(e.ctx(), c, 0); err != nil || gen != 2 || token == "" {
		t.Errorf("bearer = %d, %v", gen, err)
	}
}

// A grant that ended while it was being renewed: its new tokens are revoked.
func TestRenewalOfDeletedGrant(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	c := e.conn()
	e.pass(time.Hour)
	slow := slowOAuth{e.deps.OAuth, make(chan struct{}), make(chan struct{})}
	d := e.deps
	d.OAuth = slow
	u := New(d)
	done := make(chan error, 1)
	go func() { _, _, err := u.bearer(context.Background(), c, 0); done <- err }()
	<-slow.asked
	dbtest.Exec(t, e.d, `DELETE FROM cloudflare_grants WHERE grant_id = ?`, c.GrantID)
	slow.answer <- struct{}{}
	if err := <-done; !errors.Is(err, errAccessEnded) {
		t.Errorf("err = %v", err)
	}
	if n := e.cf.Grants(); n != 0 {
		t.Errorf("%d grants at Cloudflare", n)
	}
}

func TestOAuthClientTakenAway(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	d := e.deps
	d.OAuth = nil
	u := New(d)
	e.must(u.RefreshZones(e.ctx(), org1)) // the access token still works
	e.pass(time.Hour)
	refusedWith(t, u.RefreshZones(e.ctx(), org1), "CLOUDFLARE_OAUTH_CLIENT_ID")
	if c := e.conn(); c.State != model.CloudflareConnActive {
		t.Errorf("connection = %+v", c)
	}
}

func TestOAuthKeyChanged(t *testing.T) {
	r := newRig(t)
	r.connectOAuth()
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	d := r.deps
	d.Box = nil
	u := New(d)
	refusedWith(t, u.RefreshZones(r.ctx(), org1), "stored access to Cloudflare can't be read", "ENCRYPTION_KEY")
	_, err := u.Disconnect(r.ctx(), org1, false)
	refusedWith(t, err, "stored access to Cloudflare can't be read", "disconnect anyway")
	left, err := u.Disconnect(r.ctx(), org1, true)
	if err != nil || len(left) == 0 {
		t.Errorf("Disconnect = %v, %v", left, err)
	}
}

func TestOAuthDisconnects(t *testing.T) {
	r := newRig(t)
	r.connectOAuth()
	check := r.foreign()
	id := r.conn().GrantID
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	_, err := r.uc.Disconnect(r.ctx(), org1, false)
	r.must(err)
	r.settle()
	r.wantNothing()
	check()
	if _, err := r.repo.GetConnection(r.ctx(), org1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("the connection is still there: %v", err)
	}
	r.pass(grantTTL)
	r.look()
	r.noGrant(id)
	if r.cf.Grants() != 0 {
		t.Error("the grant was not revoked")
	}
}

func TestOAuthTexts(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	e.cf.Permit(cftest.PermZoneRead, false)
	_, missing := e.uc.ConnectOAuth(e.ctx(), org1, user1, e.allow(), "")
	refusedWith(t, missing, "Winterflow's access to Cloudflare")
	err := e.uc.RefreshZones(e.ctx(), org1)
	refusedWith(t, err, "no longer accepts Winterflow's access")
	for _, text := range []string{missing.Error(), err.Error(), errAccessGone, errAccessEnded.Error(), errAccessNotClean.Error(), errAccessNotRead.Error()} {
		if strings.Contains(text, "API token") {
			t.Errorf("speaks of a token: %s", text)
		}
	}
}

func TestTokensAreDroppedLate(t *testing.T) {
	e := newEnv(t)
	e.connectOAuth()
	if n := e.cf.Grants(); n != 1 {
		t.Fatalf("%d grants", n)
	}
	refresh, err := e.uc.d.Box.Open(e.grant(e.conn().GrantID).RefreshEncrypted)
	e.must(err)
	ctx, cancel := context.WithCancel(e.ctx())
	cancel()
	e.uc.dropTokens(ctx, cf.Tokens{Refresh: refresh})
	if n := e.cf.Grants(); n != 0 {
		t.Errorf("%d grants left", n)
	}
}

func TestAuthorizeURL(t *testing.T) {
	e := newEnv(t)
	a, err := e.uc.StartOAuth(e.ctx(), org1, user1)
	e.must(err)
	b, err := e.uc.StartOAuth(e.ctx(), org1, user1)
	e.must(err)
	u, err := url.Parse(a.URL)
	e.must(err)
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || len(q.Get("state")) < 43 || a.URL == b.URL || a.Flow == b.Flow || strings.Contains(a.URL, a.Flow) {
		t.Errorf("start = %+v", a)
	}
}
