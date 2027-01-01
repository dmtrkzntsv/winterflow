package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	apprepo "winterflow/internal/infra/db/repository/app"
	appdomainrepo "winterflow/internal/infra/db/repository/appdomain"
	cfrepo "winterflow/internal/infra/db/repository/cloudflare"
	"winterflow/internal/infra/db/repository/sharedvar"
	"winterflow/pkg/secretbox"
)

var (
	org1, org2       = dbtest.ID(1), dbtest.ID(2)
	srv1, srv2, srv3 = dbtest.ID(11), dbtest.ID(12), dbtest.ID(13) // srv1 and srv3 in org1, srv2 in org2
	appA, appB, appC = dbtest.ID(21), dbtest.ID(22), dbtest.ID(23) // Blog on srv1, Shop on srv3, Secret on srv2
	t0               = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
)

const (
	blog = "blog.example.com"
	shop = "shop.example.com"
)

type fakeMembers struct{}

func (fakeMembers) GetOrgUserIDs(_ context.Context, orgID string) ([]string, error) {
	return []string{"member of " + orgID}, nil
}

// fakeOut is the pages and the agents: it records what is sent to them.
type fakeOut struct {
	mu     sync.Mutex
	events []string // "org server"
	sets   []command.TunnelSetRequest
	agents []string
	// hold keeps the answers back while it is set.
	hold bool
	held []func(port.CommandResult)
}

func (f *fakeOut) Publish(userID string, n model.Notification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := n.Payload.(model.CloudflarePayload); ok && n.Type == model.NotificationCloudflare {
		f.events = append(f.events, strings.TrimPrefix(userID, "member of ")+" "+p.ServerID)
	}
}

func (f *fakeOut) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := in.Payload.(command.TunnelSetRequest)
	if in.Type != command.TypeTunnelSet || !ok || in.Wait != command.TunnelSetWait {
		return "", errors.New("not a tunnel.set")
	}
	f.sets, f.agents = append(f.sets, req), append(f.agents, in.AgentID)
	if f.hold {
		f.held = append(f.held, in.OnResult)
	} else {
		in.OnResult(port.CommandResult{Success: true, Payload: []byte("{}")})
	}
	return "req", nil
}

func (f *fakeOut) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, answer := range f.held {
		answer(port.CommandResult{Success: true})
	}
	f.hold, f.held = false, nil
}

func (f *fakeOut) takeEvents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.events
	f.events = nil
	return out
}

type fakeFeatures struct{ off bool }

func (f *fakeFeatures) ServerHasFeature(_ context.Context, _, name string) (bool, error) {
	return name == command.FeatureTunnel && !f.off, nil
}

// env is the usecase over a real database and a fake Cloudflare.
type env struct {
	t        *testing.T
	uc       *UseCase
	deps     Deps
	d        *db.DB
	repo     *cfrepo.Repo
	cf       *cftest.Server
	out      *fakeOut
	features *fakeFeatures
	mu       sync.Mutex
	now      time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box2', '2026-12-15 00:00:00')`, srv3, org1)
	dbtest.SeedApp(t, d, appA, srv1, "Blog")
	dbtest.SeedApp(t, d, appB, srv3, "Shop")
	dbtest.SeedApp(t, d, appC, srv2, "Secret")
	e := &env{t: t, d: d, cf: cftest.New(t), out: &fakeOut{}, features: &fakeFeatures{}, now: t0}
	var err error
	e.repo, err = cfrepo.New(d.Tx, d.Driver, dbtest.Log)
	e.must(err)
	e.repo.SetNow(e.clock)
	apps, err := apprepo.New(d.Tx, d.Driver, dbtest.Log)
	e.must(err)
	domains, err := appdomainrepo.New(d.Tx, d.Driver, dbtest.Log)
	e.must(err)
	servers, err := sharedvar.New(d.Tx, d.Driver, dbtest.Log)
	e.must(err)
	api, err := cf.New(e.cf.URL())
	e.must(err)
	box, err := secretbox.NewFor("test secret", "cloudflare")
	e.must(err)
	oauth, err := cf.NewOAuth(e.cf.OAuthURL(), cftest.OAuthClientID, cftest.OAuthClientSecret, "https://winterflow.example.com/auth/cloudflare/callback")
	e.must(err)
	e.deps = Deps{Repo: e.repo, Tx: d.Tx, API: api, Grants: e.repo, OAuth: oauth, Box: box, Servers: servers, Features: e.features, Apps: apps, Domains: domains, Dispatcher: e.out,
		Notifications: e.out, Members: fakeMembers{}, Log: dbtest.Log, Now: e.clock}
	e.uc = New(e.deps)
	return e
}

func (e *env) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

func (e *env) pass(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = e.now.Add(d)
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) ctx() context.Context { return dbtest.Ctx(e.t) }

// connect connects org1 to an account with example.com and example.org.
func (e *env) connect() (zoneID string) {
	e.t.Helper()
	zoneID = e.cf.AddZone("example.com")
	e.cf.AddZone("example.org")
	res, err := e.uc.Connect(e.ctx(), org1, e.cf.Token, "")
	if err != nil || len(res.Accounts) != 0 {
		e.t.Fatalf("Connect = %+v, %v", res, err)
	}
	return zoneID
}

func (e *env) conn() model.CloudflareConnection {
	e.t.Helper()
	c, err := e.repo.GetConnection(e.ctx(), org1)
	e.must(err)
	return c
}

// connState puts org1's connection in state.
func (e *env) connState(state model.CloudflareConnState) {
	e.t.Helper()
	if ok, err := e.repo.SetConnectionState(e.ctx(), org1, e.conn().TokenEncrypted, state, "x"); err != nil || !ok {
		e.t.Fatal(ok, err)
	}
}

func (e *env) claims(orgID string) map[string]model.CloudflareHostname {
	e.t.Helper()
	list, err := e.repo.ListHostnames(e.ctx(), orgID)
	e.must(err)
	out := map[string]model.CloudflareHostname{}
	for _, h := range list {
		out[h.Hostname] = h
	}
	return out
}

// made stores what a pass would have: the tunnel's id and the results of set.
func (e *env) made(serverID, tunnelID string, results ...model.CloudflareHostname) {
	e.t.Helper()
	e.worker(serverID, func(l port.Lease) {
		if tunnelID != "" {
			e.must(e.repo.SetTunnelIDs(e.ctx(), l, "aaaabbbbccccdddd", tunnelID))
		}
		for _, h := range results {
			e.must(e.repo.SetHostname(e.ctx(), l, h))
		}
	})
}

// worker runs fn as a pass that handles everything wanted so far.
func (e *env) worker(serverID string, fn func(l port.Lease)) {
	e.t.Helper()
	now := e.clock()
	l, _, ok, err := e.repo.Acquire(e.ctx(), serverID, "worker", now, now.Add(time.Minute))
	if err != nil || !ok {
		e.t.Fatalf("Acquire = %v, %v", ok, err)
	}
	t, err := e.repo.GetTunnel(e.ctx(), serverID)
	e.must(err)
	c, err := e.uc.connection(e.ctx(), t.OrgID)
	e.must(err)
	if c != nil {
		l.ConnToken = c.TokenEncrypted
	}
	if fn != nil {
		fn(l)
	}
	e.must(e.repo.Finish(e.ctx(), l, t.WantRev, nil, 0, "", false))
}

// due reports whether the server has work.
func (e *env) due(serverID string) bool {
	e.t.Helper()
	ids, err := e.repo.ListDue(e.ctx(), e.clock())
	e.must(err)
	return slices.Contains(ids, serverID)
}

// woken reports whether the worker was woken since the last look.
func (e *env) woken() bool {
	select {
	case <-e.uc.wake:
		return true
	default:
		return false
	}
}

func (e *env) sets() []command.TunnelSetRequest {
	e.out.mu.Lock()
	defer e.out.mu.Unlock()
	return slices.Clone(e.out.sets)
}

// idle waits until no tunnel.set is under way.
func (e *env) idle() {
	e.t.Helper()
	eventually(e.t, "tunnel.set done", func() bool {
		e.uc.mu.Lock()
		defer e.uc.mu.Unlock()
		return len(e.uc.sending) == 0
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func publishes(appID string, routes ...command.TunnelRoute) command.TunnelApp {
	return command.TunnelApp{AppID: appID, Routes: routes}
}

func to(hostname string, p int) command.TunnelRoute {
	return command.TunnelRoute{Hostname: hostname, Port: p}
}

func report(seq int64, apps ...command.TunnelApp) command.TunnelState {
	return command.TunnelState{Epoch: 1, Seq: seq, Apps: apps, Container: command.TunnelContainerNone}
}

// refusedWith checks a refusal of the user's request and what it says.
func refusedWith(t *testing.T, err error, texts ...string) {
	t.Helper()
	if !errors.Is(err, model.ErrRejected) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	for _, text := range texts {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("%q does not say %q", err, text)
		}
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
