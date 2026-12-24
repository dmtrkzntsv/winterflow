package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	cf "winterflow/internal/infra/cloudflare"
)

// hookedRepo runs a function after a call of a method.
type hookedRepo struct {
	port.CloudflareRepository
	after map[string]func()
}

func (h *hookedRepo) ran(method string) {
	if f := h.after[method]; f != nil {
		f()
	}
}

func (h *hookedRepo) Acquire(ctx context.Context, serverID, owner string, now, until time.Time) (port.Lease, bool, bool, error) {
	l, takeover, ok, err := h.CloudflareRepository.Acquire(ctx, serverID, owner, now, until)
	h.ran("Acquire")
	return l, takeover, ok, err
}

func (h *hookedRepo) Finish(ctx context.Context, l port.Lease, rev int64, next *time.Time, attempts int64, text string, verified bool) error {
	err := h.CloudflareRepository.Finish(ctx, l, rev, next, attempts, text, verified)
	h.ran("Finish")
	return err
}

func (h *hookedRepo) Renew(ctx context.Context, l port.Lease, until time.Time) error {
	err := h.CloudflareRepository.Renew(ctx, l, until)
	h.ran("Renew")
	return err
}

func (h *hookedRepo) SetConfigHash(ctx context.Context, l port.Lease, hash string) error {
	err := h.CloudflareRepository.SetConfigHash(ctx, l, hash)
	h.ran("SetConfigHash")
	return err
}

func (h *hookedRepo) SetTunnelIDs(ctx context.Context, l port.Lease, createID, tunnelID string) error {
	err := h.CloudflareRepository.SetTunnelIDs(ctx, l, createID, tunnelID)
	h.ran("SetTunnelIDs")
	return err
}

func (h *hookedRepo) SetHostname(ctx context.Context, l port.Lease, x model.CloudflareHostname) error {
	err := h.CloudflareRepository.SetHostname(ctx, l, x)
	h.ran("SetHostname")
	return err
}

// cut counts the calls a process makes to Cloudflare, the database and the
// agents, and ends the process at the n-th: before it, or right after it did
// its work. From then on no call goes through, whatever its context. With
// lost the process goes on, but does not learn that the n-th call, a change
// at Cloudflare, was made; with unmade it is not made either.
type cut struct {
	mu    sync.Mutex
	mode  string // "before", "after", "lost", "unmade"
	at    int
	n     int
	dead  bool
	names []string
}

var errDead = errors.New("the process is gone")

func (c *cut) alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.dead
}

func through[T any](c *cut, name string, write bool, call func() (T, error)) (T, error) {
	var none T
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		return none, errDead
	}
	survives := c.mode == "lost" || c.mode == "unmade"
	if !survives || write {
		c.n++
		c.names = append(c.names, name)
	}
	hit := c.n == c.at && (!survives || write)
	if hit && c.mode == "before" {
		c.dead = true
		c.mu.Unlock()
		return none, errDead
	}
	c.mu.Unlock()
	if hit && c.mode == "unmade" {
		return none, cf.Uncertain{Err: errors.New("no answer")}
	}
	v, err := call()
	if hit {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.mode == "lost" {
			return none, cf.Uncertain{Err: errors.New("no answer")}
		}
		c.dead = true
	}
	return v, err
}

type nothing struct{}

func do(c *cut, name string, write bool, call func() error) error {
	_, err := through(c, name, write, func() (nothing, error) { return nothing{}, call() })
	return err
}

type cutAPI struct {
	c *cut
	API
}

func (a cutAPI) Zones(ctx context.Context, token string) ([]cf.Zone, error) {
	return through(a.c, "Zones", false, func() ([]cf.Zone, error) { return a.API.Zones(ctx, token) })
}

func (a cutAPI) FindTunnel(ctx context.Context, token, account, name string) (string, error) {
	return through(a.c, "FindTunnel", false, func() (string, error) { return a.API.FindTunnel(ctx, token, account, name) })
}

func (a cutAPI) CreateTunnel(ctx context.Context, token, account, name string) (string, error) {
	return through(a.c, "CreateTunnel", true, func() (string, error) { return a.API.CreateTunnel(ctx, token, account, name) })
}

func (a cutAPI) TunnelToken(ctx context.Context, token, account, id string) (string, error) {
	return through(a.c, "TunnelToken", false, func() (string, error) { return a.API.TunnelToken(ctx, token, account, id) })
}

func (a cutAPI) PutConfig(ctx context.Context, token, account, id string, rules []cf.Rule) error {
	return do(a.c, "PutConfig", true, func() error { return a.API.PutConfig(ctx, token, account, id, rules) })
}

func (a cutAPI) GetConfig(ctx context.Context, token, account, id string) ([]cf.Rule, error) {
	return through(a.c, "GetConfig", false, func() ([]cf.Rule, error) { return a.API.GetConfig(ctx, token, account, id) })
}

func (a cutAPI) DeleteTunnel(ctx context.Context, token, account, id string) error {
	return do(a.c, "DeleteTunnel at Cloudflare", true, func() error { return a.API.DeleteTunnel(ctx, token, account, id) })
}

func (a cutAPI) Records(ctx context.Context, token, zone, name string) ([]model.DNSRecord, error) {
	return through(a.c, "Records", false, func() ([]model.DNSRecord, error) { return a.API.Records(ctx, token, zone, name) })
}

func (a cutAPI) CreateRecord(ctx context.Context, token, zone string, rec model.DNSRecord) (model.DNSRecord, error) {
	return through(a.c, "CreateRecord", true, func() (model.DNSRecord, error) { return a.API.CreateRecord(ctx, token, zone, rec) })
}

func (a cutAPI) ReplaceRecords(ctx context.Context, token, zone string, ids []string, rec model.DNSRecord) (model.DNSRecord, error) {
	return through(a.c, "ReplaceRecords", true, func() (model.DNSRecord, error) { return a.API.ReplaceRecords(ctx, token, zone, ids, rec) })
}

func (a cutAPI) DeleteRecord(ctx context.Context, token, zone, id string) error {
	return do(a.c, "DeleteRecord", true, func() error { return a.API.DeleteRecord(ctx, token, zone, id) })
}

type cutAgents struct {
	c *cut
	port.CommandDispatcher
}

func (a cutAgents) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	return through(a.c, "Dispatch", false, func() (string, error) { return a.CommandDispatcher.Dispatch(ctx, in) })
}

// cutRepo counts every method the worker and the reports use.
type cutRepo struct {
	c *cut
	port.CloudflareRepository
}

func (r cutRepo) GetConnection(ctx context.Context, orgID string) (model.CloudflareConnection, error) {
	return through(r.c, "GetConnection", false, func() (model.CloudflareConnection, error) { return r.CloudflareRepository.GetConnection(ctx, orgID) })
}

func (r cutRepo) SetConnectionState(ctx context.Context, orgID, token string, s model.CloudflareConnState, text string) (bool, error) {
	return through(r.c, "SetConnectionState", false, func() (bool, error) { return r.CloudflareRepository.SetConnectionState(ctx, orgID, token, s, text) })
}

func (r cutRepo) DeleteConnectionIfClean(ctx context.Context, orgID string) (bool, error) {
	return through(r.c, "DeleteConnectionIfClean", false, func() (bool, error) { return r.CloudflareRepository.DeleteConnectionIfClean(ctx, orgID) })
}

func (r cutRepo) DisconnectingOrgs(ctx context.Context) ([]string, error) {
	return through(r.c, "DisconnectingOrgs", false, func() ([]string, error) { return r.CloudflareRepository.DisconnectingOrgs(ctx) })
}

func (r cutRepo) ListHostnames(ctx context.Context, orgID string) ([]model.CloudflareHostname, error) {
	return through(r.c, "ListHostnames", false, func() ([]model.CloudflareHostname, error) { return r.CloudflareRepository.ListHostnames(ctx, orgID) })
}

func (r cutRepo) ListServerHostnames(ctx context.Context, serverID string) ([]model.CloudflareHostname, error) {
	return through(r.c, "ListServerHostnames", false, func() ([]model.CloudflareHostname, error) {
		return r.CloudflareRepository.ListServerHostnames(ctx, serverID)
	})
}

func (r cutRepo) ApplyReport(ctx context.Context, orgID, serverID string, st command.TunnelState, now time.Time) (bool, error) {
	return through(r.c, "ApplyReport", false, func() (bool, error) { return r.CloudflareRepository.ApplyReport(ctx, orgID, serverID, st, now) })
}

func (r cutRepo) ClearReplace(ctx context.Context, l port.Lease, hostname string, recs []model.DNSRecord) (bool, error) {
	return through(r.c, "ClearReplace", false, func() (bool, error) { return r.CloudflareRepository.ClearReplace(ctx, l, hostname, recs) })
}

func (r cutRepo) Bump(ctx context.Context, serverID string) error {
	return do(r.c, "Bump", false, func() error { return r.CloudflareRepository.Bump(ctx, serverID) })
}

func (r cutRepo) GetTunnel(ctx context.Context, serverID string) (model.CloudflareTunnel, error) {
	return through(r.c, "GetTunnel", false, func() (model.CloudflareTunnel, error) { return r.CloudflareRepository.GetTunnel(ctx, serverID) })
}

func (r cutRepo) ListDue(ctx context.Context, now time.Time) ([]string, error) {
	return through(r.c, "ListDue", false, func() ([]string, error) { return r.CloudflareRepository.ListDue(ctx, now) })
}

func (r cutRepo) Acquire(ctx context.Context, serverID, owner string, now, until time.Time) (l port.Lease, takeover, ok bool, err error) {
	err = do(r.c, "Acquire", false, func() (err error) {
		l, takeover, ok, err = r.CloudflareRepository.Acquire(ctx, serverID, owner, now, until)
		return err
	})
	return l, takeover, ok, err
}

func (r cutRepo) Renew(ctx context.Context, l port.Lease, until time.Time) error {
	return do(r.c, "Renew", false, func() error { return r.CloudflareRepository.Renew(ctx, l, until) })
}

func (r cutRepo) Finish(ctx context.Context, l port.Lease, rev int64, next *time.Time, attempts int64, text string, verified bool) error {
	return do(r.c, "Finish", false, func() error { return r.CloudflareRepository.Finish(ctx, l, rev, next, attempts, text, verified) })
}

func (r cutRepo) SetTunnelIDs(ctx context.Context, l port.Lease, createID, tunnelID string) error {
	return do(r.c, "SetTunnelIDs", false, func() error { return r.CloudflareRepository.SetTunnelIDs(ctx, l, createID, tunnelID) })
}

func (r cutRepo) SetConfigHash(ctx context.Context, l port.Lease, hash string) error {
	return do(r.c, "SetConfigHash", false, func() error { return r.CloudflareRepository.SetConfigHash(ctx, l, hash) })
}

func (r cutRepo) SetHostname(ctx context.Context, l port.Lease, h model.CloudflareHostname) error {
	return do(r.c, "SetHostname", false, func() error { return r.CloudflareRepository.SetHostname(ctx, l, h) })
}

func (r cutRepo) ClearRecord(ctx context.Context, l port.Lease, hostname, recordID string) error {
	return do(r.c, "ClearRecord", false, func() error { return r.CloudflareRepository.ClearRecord(ctx, l, hostname, recordID) })
}

func (r cutRepo) ClearTunnel(ctx context.Context, l port.Lease, tunnelID string) error {
	return do(r.c, "ClearTunnel", false, func() error { return r.CloudflareRepository.ClearTunnel(ctx, l, tunnelID) })
}

func (r cutRepo) DeleteHostname(ctx context.Context, l port.Lease, hostname string, rev int64) (bool, error) {
	return through(r.c, "DeleteHostname", false, func() (bool, error) { return r.CloudflareRepository.DeleteHostname(ctx, l, hostname, rev) })
}

func (r cutRepo) DeleteTunnel(ctx context.Context, l port.Lease, rev int64) (bool, error) {
	return through(r.c, "DeleteTunnel", false, func() (bool, error) { return r.CloudflareRepository.DeleteTunnel(ctx, l, rev) })
}

// under is r's dependencies counted by c.
func (r *rig) under(c *cut) Deps {
	d := r.deps
	d.API, d.Repo, d.Dispatcher = cutAPI{c, d.API}, cutRepo{c, d.Repo}, cutAgents{c, d.Dispatcher}
	return d
}

// picture is the state that has to come out the same: at Cloudflare, in the
// database and on the agent, with the made-up ids left out.
func (r *rig) picture() string {
	r.t.Helper()
	var b strings.Builder
	row := r.tunnelRow(srv1)
	for _, t := range r.cf.Tunnels() {
		mine := t.ID == row.TunnelID && t.Name == "winterflow-"+row.CreateID
		if mine {
			t.Name = "the server's"
		}
		fmt.Fprintf(&b, "tunnel %q %v\n", t.Name, r.cf.Config(t.ID))
	}
	var recs []string
	claims := r.claims(org1)
	for _, rec := range r.cf.Records("example.com") {
		h := claims[rec.Name]
		if h.RecordID == rec.ID && rec.Comment == "Managed by Winterflow ("+h.CreateID+")" {
			rec.Comment = "the claim's"
		}
		if row.TunnelID != "" {
			rec.Content = strings.Replace(rec.Content, row.TunnelID, "<tunnel>", 1)
		}
		recs = append(recs, fmt.Sprintf("record %s %s %s %v %q\n", rec.Name, rec.Type, rec.Content, rec.Proxied, rec.Comment))
	}
	slices.Sort(recs)
	b.WriteString(strings.Join(recs, ""))
	for _, name := range []string{blog, shop} {
		if h, ok := claims[name]; ok {
			fmt.Fprintf(&b, "claim %s port %d removing %v state %s record %v create %v conflict %d replace %d error %q\n", name, h.Port,
				h.Removing, h.State, h.RecordID != "", h.CreateID != "", len(h.Conflict), len(h.Replace), h.Error)
		}
	}
	conn, err := r.uc.connection(r.ctx(), org1)
	r.must(err)
	a := r.agents[srv1]
	fmt.Fprintf(&b, "connection %v, tunnel %v, config %v, error %q\n", conn != nil, row.TunnelID != "", row.ConfigHash != "", row.Error)
	fmt.Fprintf(&b, "agent runs the tunnel %v, runs one %v, ports %v", a.connector() == row.TunnelID, a.connector() != "", a.holds())
	return b.String()
}

// crashScenarios start from a settled server; act is what the user does.
var crashScenarios = []struct {
	name  string
	setup func(r *rig)
	act   func(r *rig)
	check func(r *rig)
}{
	{
		name: "publish",
		act:  func(r *rig) { r.save(srv1, appA, to(blog, 20001)) },
		check: func(r *rig) {
			r.wantLive(srv1, blog, 20001)
			if len(r.ours()) != 1 {
				r.t.Errorf("tunnels %+v", r.ours())
			}
		},
	},
	{
		name:  "unpublish one of two",
		setup: func(r *rig) { r.save(srv1, appA, to(blog, 20001), to(shop, 20002)) },
		act:   func(r *rig) { r.save(srv1, appA, to(blog, 20001)) },
		check: func(r *rig) {
			r.wantLive(srv1, blog, 20001)
			if _, ok := r.claims(org1)[shop]; ok || len(r.named(shop)) != 0 || !slices.Equal(r.agents[srv1].holds(), []int{20001}) {
				r.t.Errorf("claim %v, records %v, held %v", ok, r.named(shop), r.agents[srv1].holds())
			}
		},
	},
	{
		name:  "unpublish the last",
		setup: func(r *rig) { r.save(srv1, appA, to(blog, 20001)) },
		act:   func(r *rig) { r.save(srv1, appA) },
		check: func(r *rig) {
			r.wantNothing()
			if len(r.claims(org1)) != 0 || r.agents[srv1].connector() != "" || len(r.agents[srv1].holds()) != 0 {
				r.t.Errorf("claims %v, connector %q, held %v", r.claims(org1), r.agents[srv1].connector(), r.agents[srv1].holds())
			}
		},
	},
	{
		name: "replace",
		setup: func(r *rig) {
			r.cf.AddRecord("example.com", model.DNSRecord{Type: "A", Name: shop, Content: "203.0.113.7"})
			r.cf.AddRecord("example.com", model.DNSRecord{Type: "AAAA", Name: shop, Content: "2001:db8::7"})
			r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
		},
		act: func(r *rig) {
			r.must(r.uc.Replace(r.ctx(), org1, srv1, shop, r.claims(org1)[shop].Conflict))
		},
		check: func(r *rig) {
			r.wantLive(srv1, blog, 20001)
			r.wantLive(srv1, shop, 20002)
		},
	},
	{
		name:  "disconnect",
		setup: func(r *rig) { r.save(srv1, appA, to(blog, 20001), to(shop, 20002)) },
		act: func(r *rig) {
			_, err := r.uc.Disconnect(r.ctx(), org1, false)
			r.must(err)
		},
		check: func(r *rig) {
			r.wantNothing()
			r.wantStatus(srv1, blog, StatusDisconnected)
			if len(r.claims(org1)) != 2 || r.agents[srv1].connector() != "" {
				r.t.Errorf("claims %v, connector %q", r.claims(org1), r.agents[srv1].connector())
			}
		},
	},
	{
		name:  "the tunnel deleted by hand",
		setup: func(r *rig) { r.save(srv1, appA, to(blog, 20001), to(shop, 20002)) },
		act: func(r *rig) {
			r.must(r.api.DeleteTunnel(r.ctx(), r.cf.Token, r.cf.AccountID, r.tunnelRow(srv1).TunnelID))
			r.pass(25 * time.Hour)
		},
		check: func(r *rig) {
			r.wantLive(srv1, blog, 20001)
			r.wantLive(srv1, shop, 20002)
			if len(r.ours()) != 1 {
				r.t.Errorf("tunnels %+v", r.ours())
			}
		},
	},
	{
		name:  "the server removed",
		setup: func(r *rig) { r.save(srv1, appA, to(blog, 20001), to(shop, 20002)) },
		act:   func(r *rig) { r.removeServer(srv1) },
		check: func(r *rig) {
			r.wantNothing()
			if len(r.claims(org1)) != 0 || r.tunnelRow(srv1).OrgID != "" {
				r.t.Errorf("claims %v, row %+v", r.claims(org1), r.tunnelRow(srv1))
			}
		},
	},
}

// TestCrashBetweenSteps ends the process before, and right after, every call
// it makes to Cloudflare, the database and the agent, and has every change at
// Cloudflare lose its answer, made or not. A new process always gets to the state an
// undisturbed one reaches. The fake agent checks each command meanwhile.
func TestCrashBetweenSteps(t *testing.T) {
	for _, s := range crashScenarios {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			run := func(t *testing.T, c *cut) string {
				r := newRig(t)
				r.connect()
				check := r.foreign()
				if s.setup != nil {
					s.setup(r)
					r.settle()
				}
				s.act(r)
				r.start(r.under(c))
				r.settleWhile(c.alive)
				died := !c.alive()
				r.start(r.deps)
				if died {
					r.pass(3 * time.Minute) // the lease ran out
				}
				r.settle()
				check()
				s.check(r)
				return r.picture()
			}
			whole := &cut{mode: "before", at: -1}
			want := run(t, whole)
			if t.Failed() {
				t.Fatalf("undisturbed:\n%s\ncalls %q", want, whole.names)
			}
			writes := &cut{mode: "lost", at: -1}
			run(t, writes)
			if whole.n < 15 || writes.n < 1 {
				t.Fatalf("%d calls, %d changes: %q", whole.n, writes.n, whole.names)
			}
			t.Logf("%d calls, %d changes at Cloudflare", whole.n, writes.n)
			for mode, total := range map[string]int{"before": whole.n, "after": whole.n, "lost": writes.n, "unmade": writes.n} {
				for n := 1; n <= total; n++ {
					c := &cut{mode: mode, at: n}
					if got := run(t, c); t.Failed() || got != want {
						t.Fatalf("%s call %d of %q:\n%s\nwant\n%s", mode, n, c.names, got, want)
					}
				}
			}
		})
	}
}
