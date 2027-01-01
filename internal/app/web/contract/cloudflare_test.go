package contract_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	happ "winterflow/internal/app/web/handler/app"
	hcloudflare "winterflow/internal/app/web/handler/cloudflare"
	"winterflow/internal/app/web/handler/server"
	htpl "winterflow/internal/app/web/handler/templates"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/cloudflare"
	"winterflow/internal/infra/bootstrap"
	cfclient "winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/crypto"
	"winterflow/pkg/crypto/cryptotest"
)

// tunnelAgent is a server's agent as far as the Cloudflare tunnel goes,
// behind the fake agent: a save gives each hostname with via a host port, a
// report says what the apps publish and what the connector serves, and
// tunnel.set runs or removes the connector.
type tunnelAgent struct {
	e      *env
	cf     *cftest.Server
	sid    string
	keyDir string

	mu     sync.Mutex
	seq    int64
	port   int
	apps   map[string][]command.TunnelRoute
	config map[string][]byte
	held   map[int]int64 // port -> the first report without it
	ack    int64
	tunnel string
	bad    []string
	tokens []string // the tunnel tokens, decrypted
}

// cfEnv is an owner whose server has an agent that knows tunnels, in front of
// a fake Cloudflare with example.com and example.org.
type cfEnv struct {
	*env
	cf    *cftest.Server
	owner *client
	sid   string
	ta    *tunnelAgent
}

// cfTiming makes the worker look and try again at once.
var cfTiming = cloudflare.Timing{Tick: 50 * time.Millisecond, RetryMin: 50 * time.Millisecond, LookAgain: 50 * time.Millisecond}

func newCFEnv(t *testing.T) *cfEnv {
	t.Helper()
	return newCFEnvTiming(t, cfTiming)
}

func newCFEnvTiming(t *testing.T, timing cloudflare.Timing) *cfEnv {
	t.Helper()
	fake := cftest.New(t) // before the env: its worker stops first
	fake.AddZone("example.com")
	fake.AddZone("example.org")
	oauth, err := cfclient.NewOAuth(fake.OAuthURL(), cftest.OAuthClientID, cftest.OAuthClientSecret, "http://localhost:3000/auth/cloudflare/callback")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, bootstrap.WithCloudflare(fake.URL(), timing), bootstrap.WithCloudflareOAuth(oauth))
	ce := &cfEnv{env: e, cf: fake, owner: e.claim(t)}
	ce.sid = ce.owner.serverID(t)
	ta := &tunnelAgent{e: e, cf: fake, sid: ce.sid, keyDir: t.TempDir(), port: 20000,
		apps: map[string][]command.TunnelRoute{}, config: map[string][]byte{}, held: map[int]int64{}}
	ce.ta = ta
	point, err := cryptotest.AgentKey(t, ta.keyDir).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.deps.ServerRepository.SaveCapabilities(e.dbCtx(t), ce.sid,
		map[string]string{"public_key": base64.StdEncoding.EncodeToString(point)},
		map[string]bool{command.FeatureExec: true, command.FeatureSettings: true, command.FeatureTunnel: true}); err != nil {
		t.Fatal(err)
	}
	e.agent.on(command.TypeAppSave, ta.save)
	e.agent.on(command.TypeAppGet, ta.get)
	e.agent.on(command.TypeAppDelete, func(raw json.RawMessage) reply {
		id := decode[command.DeleteAppRequest](raw).AppID
		ta.edit(id)
		return reply{Payload: command.DeleteAppResponse{AppID: id}}
	})
	e.agent.on(command.TypeTunnelSet, ta.set)
	t.Cleanup(func() { ce.checkSecrets(t) }) // before the env's own cleanups
	return ce
}

func (a *tunnelAgent) save(raw json.RawMessage) reply {
	in := decode[command.SaveAppRequest](raw)
	var cfg struct {
		Ingress struct {
			Domains []model.IngressDomain `json:"domains"`
		} `json:"ingress"`
	}
	_ = json.Unmarshal(in.App.Config, &cfg)
	var hosts []string
	for _, d := range cfg.Ingress.Domains {
		if d.Via == model.ViaCloudflare {
			hosts = append(hosts, d.Domain)
		}
	}
	a.edit(in.App.AppID, hosts...)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.config[in.App.AppID] = in.App.Config
	return reply{Payload: command.SaveAppResponse{AppID: in.App.AppID, Revision: "rev-1"}}
}

func (a *tunnelAgent) get(raw json.RawMessage) reply {
	id := decode[command.GetAppRequest](raw).AppID
	a.mu.Lock()
	defer a.mu.Unlock()
	return reply{Payload: command.GetAppResponse{App: command.AppPayload{AppID: id, Config: a.config[id],
		Variables: []command.ContentItem{}, Files: []command.ContentItem{}}}}
}

// edit gives the app these tunnel hostnames, keeping the ports of those it had.
func (a *tunnelAgent) edit(appID string, hosts ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.apps[appID]
	routes := []command.TunnelRoute{}
	for _, h := range hosts {
		if i := slices.IndexFunc(old, func(r command.TunnelRoute) bool { return r.Hostname == h }); i >= 0 {
			routes = append(routes, old[i])
			continue
		}
		a.port++
		routes = append(routes, command.TunnelRoute{Hostname: h, Port: a.port})
	}
	for _, r := range old {
		if !slices.Contains(routes, r) {
			a.held[r.Port] = a.seq + 1
		}
	}
	a.apps[appID] = routes
}

// forget makes the app vanish from the server's disk: no report names it.
func (a *tunnelAgent) forget(appID string) {
	a.edit(appID)
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.apps, appID)
}

func (a *tunnelAgent) set(raw json.RawMessage) reply {
	in := decode[command.TunnelSetRequest](raw)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ack = max(a.ack, in.Ack.Seq)
	if in.Remove != "" && in.Remove == a.tunnel {
		a.tunnel = ""
	}
	if in.TunnelID != "" {
		plain, err := crypto.DecryptWithPrivateKey(a.keyDir+"/agent.key", in.Token)
		if err != nil || plain == "" || strings.Contains(string(raw), plain) {
			a.bad = append(a.bad, fmt.Sprintf("tunnel.set for %s does not carry the token as this server's ciphertext: %v", in.TunnelID, err))
		}
		a.tokens = append(a.tokens, plain)
		a.tunnel = in.TunnelID
		a.cf.Connect(in.TunnelID)
	}
	return reply{Payload: command.TunnelSetResponse{}}
}

// report publishes the agent's next tunnel.state.
func (a *tunnelAgent) report(t *testing.T) {
	t.Helper()
	a.mu.Lock()
	a.seq++
	st := command.TunnelState{Epoch: 1, Seq: a.seq, TunnelID: a.tunnel, Container: command.TunnelContainerNone}
	for id, routes := range a.apps {
		st.Apps = append(st.Apps, command.TunnelApp{AppID: id, Routes: slices.Clone(routes)})
	}
	slices.SortFunc(st.Apps, func(x, y command.TunnelApp) int { return strings.Compare(x.AppID, y.AppID) })
	rules := a.cf.Config(a.tunnel)
	for p, freed := range a.held {
		if a.ack >= freed && !slices.ContainsFunc(rules, func(r cfclient.Rule) bool { return strings.HasSuffix(r.Service, ":"+strconv.Itoa(p)) }) {
			delete(a.held, p)
			continue
		}
		st.Held = append(st.Held, p)
	}
	slices.Sort(st.Held)
	if a.tunnel != "" {
		st.Container = command.TunnelContainerRunning
		if slices.ContainsFunc(a.cf.Tunnels(), func(tn cftest.Tunnel) bool { return tn.ID == a.tunnel }) {
			st.Connections = 4
			for _, r := range rules {
				if r.Hostname != "" {
					st.Serving = append(st.Serving, r.Hostname)
				}
			}
		}
	}
	a.mu.Unlock()
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	a.e.publishEvent(t, bus.EventMessage{ServerID: a.sid, Kind: bus.EventTunnelState, Payload: raw})
}

// until lets the agent report until cond holds.
func (ce *cfEnv) until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * resultTimeout)
	for {
		ce.ta.report(t)
		for range 5 {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s; publications %s", what, ce.owner.get(t, "/api/v1/cloudflare/get-publications", sq(ce.sid)).Body)
		}
	}
}

// checkSecrets: neither the API token nor a tunnel token is in an event, a
// command or a stored command result.
func (ce *cfEnv) checkSecrets(t *testing.T) {
	t.Helper()
	ce.ta.mu.Lock()
	defer ce.ta.mu.Unlock()
	for _, b := range ce.ta.bad {
		t.Error(b)
	}
	ce.owner.stream.mu.Lock()
	for _, ev := range ce.owner.stream.events {
		noCFToken(t, "an event", ev.Raw)
		for _, tok := range ce.ta.tokens {
			if strings.Contains(string(ev.Raw), tok) {
				t.Errorf("an event carries a tunnel's token: %s", ev.Raw)
			}
		}
	}
	ce.owner.stream.mu.Unlock()
	ce.agent.mu.Lock()
	for _, c := range ce.agent.calls {
		noCFToken(t, "a "+string(c.Type)+" command", c.Payload)
	}
	ce.agent.mu.Unlock()
	var n int
	if err := ce.conn.SQL.QueryRowContext(ce.dbCtx(t), `SELECT COUNT(*) FROM command_results WHERE kind = 'tunnel.set'
		OR result LIKE '%cftest-token%' OR error LIKE '%cftest-token%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d command result(s) of a tunnel or with the API token (%v)", n, err)
	}
}

func noCFToken(t *testing.T, where string, raw []byte) {
	t.Helper()
	for _, secret := range []string{"cftest-token", "cftest-access", "cftest-refresh", cftest.OAuthClientSecret} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("%s carries %s: %s", where, secret, raw)
		}
	}
}

// answer checks a Cloudflare answer: no token, and null only for zones_at.
func answer(t *testing.T, r *response, v any) *response {
	t.Helper()
	noCFToken(t, "an answer", r.Body)
	for _, key := range []string{"left", "zones", "publications", "conflict", "accounts"} {
		if strings.Contains(string(r.Body), `"`+key+`":null`) {
			t.Errorf("%s is null: %s", key, r.Body)
		}
	}
	if v != nil {
		r.data(t, v)
	}
	return r
}

func (ce *cfEnv) connectCall(token, account string) call {
	return fromIP("203.0.113.7", post("/api/v1/cloudflare/connect", hcloudflare.ConnectRequest{Token: token, AccountID: account}))
}

func (ce *cfEnv) connect(t *testing.T) {
	t.Helper()
	answer(t, ce.owner.do(t, ce.connectCall(ce.cf.Token, "")).expect(t, http.StatusOK), nil)
}

func (ce *cfEnv) connection(t *testing.T, c *client) cloudflare.ConnectionView {
	t.Helper()
	var v cloudflare.ConnectionView
	answer(t, c.get(t, "/api/v1/cloudflare/get-connection", nil).expect(t, http.StatusOK), &v)
	return v
}

func (ce *cfEnv) publications(t *testing.T) cloudflare.PublicationsView {
	t.Helper()
	var v cloudflare.PublicationsView
	answer(t, ce.owner.get(t, "/api/v1/cloudflare/get-publications", sq(ce.sid)).expect(t, http.StatusOK), &v)
	return v
}

func (ce *cfEnv) publication(t *testing.T, hostname string) cloudflare.Publication {
	t.Helper()
	for _, p := range ce.publications(t).Publications {
		if p.Hostname == hostname {
			return p
		}
	}
	return cloudflare.Publication{}
}

func (ce *cfEnv) waitStatus(t *testing.T, hostname string, want cloudflare.PublicationStatus) cloudflare.Publication {
	t.Helper()
	var p cloudflare.Publication
	ce.until(t, hostname+" is "+string(want), func() bool {
		p = ce.publication(t, hostname)
		return p.Status == want
	})
	return p
}

// saveVia is a save-app of the app ("" for a new one) with these hostnames
// published through Cloudflare.
func saveVia(sid, appID, name string, hosts ...string) call {
	ing := model.Ingress{Domains: []model.IngressDomain{}, Redirects: []model.IngressRedirect{}}
	for _, h := range hosts {
		ing.Domains = append(ing.Domains, model.IngressDomain{Domain: h, UpstreamPort: 8080, Via: model.ViaCloudflare})
	}
	raw, _ := json.Marshal(map[string]any{"ingress": ing})
	return post("/api/v1/app/save-app", happ.SaveAppRequest{ServerID: sid, App: model.App{ID: appID, Name: name}, Config: raw})
}

// publish saves an app with the hostnames and answers its id.
func (ce *cfEnv) publish(t *testing.T, appID, name string, hosts ...string) string {
	t.Helper()
	var saved command.SaveAppResponse
	ce.owner.succeed(t, saveVia(ce.sid, appID, name, hosts...), &saved)
	return saved.AppID
}

// nextSecond waits out the second the last claims were made in: a save that
// leaves out a hostname claimed in its own second leaves it its grace.
func nextSecond() {
	now := time.Now()
	time.Sleep(now.Truncate(time.Second).Add(time.Second).Sub(now))
}

// named are the zone's records of that name.
func (ce *cfEnv) named(hostname string) []model.DNSRecord {
	zone := hostname[strings.Index(hostname, ".")+1:]
	return slices.DeleteFunc(ce.cf.Records(zone), func(r model.DNSRecord) bool { return r.Name != hostname })
}

// wantRecord: hostname has exactly the record that leads to the one tunnel.
func (ce *cfEnv) wantRecord(t *testing.T, hostname string) {
	t.Helper()
	tunnels, recs := ce.cf.Tunnels(), ce.named(hostname)
	if len(tunnels) != 1 || len(recs) != 1 || recs[0].Type != "CNAME" || !recs[0].Proxied ||
		recs[0].Content != tunnels[0].ID+".cfargotunnel.com" {
		t.Fatalf("tunnels %+v, records of %s: %+v", tunnels, hostname, recs)
	}
}

func TestCloudflareConnectAndPublish(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	owner := ce.owner

	if v := ce.connection(t, owner); v.Connected || !v.CanConnect || v.State != "" {
		t.Fatalf("before connecting = %+v", v)
	}
	// A token Cloudflare refuses is a mistake in the form, not a session that
	// ended.
	r := answer(t, owner.do(t, ce.connectCall("cftest-token-of-somebody-else", "")).expect(t, http.StatusBadRequest), nil)
	if !strings.Contains(string(r.Body), "does not accept this API token") {
		t.Fatalf("refused token = %s", r.Body)
	}
	if r := answer(t, owner.do(t, ce.connectCall(ce.cf.Token, "")).expect(t, http.StatusOK), nil); !strings.Contains(string(r.Body), `"data":{}`) {
		t.Fatalf("connect = %s", r.Body)
	}
	v := ce.connection(t, owner)
	if !v.Connected || v.State != model.CloudflareConnActive || v.AccountName == "" || v.ZonesAt == nil || len(v.Zones) != 2 || v.Zones[0].Name != "example.com" {
		t.Fatalf("connected = %+v", v)
	}

	check := func(app, hostname string) hcloudflare.HostnameCheck {
		var c hcloudflare.HostnameCheck
		answer(t, owner.get(t, "/api/v1/cloudflare/check-hostname",
			url.Values{"server_id": {ce.sid}, "app_id": {app}, "hostname": {hostname}}).expect(t, http.StatusOK), &c)
		return c
	}
	if c := check("", "blog.example.com"); !c.Usable || c.Reason != "" {
		t.Fatalf("a free name = %+v", c)
	}
	for hostname, why := range map[string]string{"a.b.example.com": "two levels", "blog.example.net": "not on a connected domain", "not a name": "Enter a name"} {
		if c := check("", hostname); c.Usable || !strings.Contains(c.Reason, why) {
			t.Errorf("%s = %+v, want %q", hostname, c, why)
		}
	}

	// No domain is registered on the server: only ingress hostnames need one.
	app := ce.publish(t, "", "Blog", "blog.example.com")
	if p := ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive); p.AppID != app || p.ServerID != ce.sid {
		t.Fatalf("live = %+v", p)
	}
	ce.wantRecord(t, "blog.example.com")
	if v := ce.publications(t); !v.Connected || v.State != model.CloudflareConnActive || v.Connector.Container != command.TunnelContainerRunning || v.Connector.Connections != 4 {
		t.Fatalf("publications = %+v", v)
	}
	if v := ce.connection(t, owner); len(v.Publications) != 1 || v.Publications[0].Status != cloudflare.StatusLive {
		t.Fatalf("connection's publications = %+v", v.Publications)
	}
	awaitEvent(t, owner, "a cloudflare event of the server", func(ev event) bool {
		var p model.CloudflarePayload
		return ev.Type == model.NotificationCloudflare && json.Unmarshal(ev.Payload, &p) == nil && p.ServerID == ce.sid
	})
	if c := check(anApp, "blog.example.com"); c.Usable || !strings.Contains(c.Reason, `already published by the app "Blog"`) {
		t.Fatalf("a taken name = %+v", c)
	}
	if c := check(app, "blog.example.com"); !c.Usable {
		t.Fatalf("its own name = %+v", c)
	}
	q := aq(ce.sid)
	var other cloudflare.PublicationsView
	answer(t, owner.get(t, "/api/v1/cloudflare/get-publications", q).expect(t, http.StatusOK), &other)
	if len(other.Publications) != 0 {
		t.Fatalf("another app's publications = %+v", other.Publications)
	}

	ce.cf.AddZone("example.net")
	answer(t, owner.post(t, "/api/v1/cloudflare/refresh-domains", nil).expect(t, http.StatusOK), nil)
	if v := ce.connection(t, owner); len(v.Zones) != 3 {
		t.Fatalf("zones after a refresh = %+v", v.Zones)
	}
	answer(t, owner.post(t, "/api/v1/cloudflare/retry", hcloudflare.RetryRequest{ServerID: ce.sid}).expect(t, http.StatusOK), nil)
}

// TestCloudflareWithoutTick: what a user or an agent changes is handled at
// once, not at the worker's next look.
func TestCloudflareWithoutTick(t *testing.T) {
	t.Parallel()
	timing := cfTiming
	timing.Tick = time.Hour
	ce := newCFEnvTiming(t, timing)
	ce.connect(t)
	app := ce.publish(t, "", "Blog", "blog.example.com")
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)
	ce.wantRecord(t, "blog.example.com")
	nextSecond()
	ce.publish(t, app, "Blog")
	ce.waitStatus(t, "blog.example.com", "")
	if recs := ce.named("blog.example.com"); len(recs) != 0 {
		t.Fatalf("records after unpublishing = %+v", recs)
	}
}

// TestCloudflareBadAPIURL: an address that is no good stops nothing else, and
// no token goes anywhere, Cloudflare's own API included.
func TestCloudflareBadAPIURL(t *testing.T) {
	t.Parallel()
	const badURL = "http://cloudflare.example.com/client/v4"
	e := newEnv(t, bootstrap.WithCloudflare(badURL, cfTiming))
	owner := e.claim(t)
	if e.deps.Cloudflare == nil || e.deps.TunnelClaims() == nil {
		t.Fatal("no Cloudflare usecase")
	}
	r := answer(t, owner.do(t, fromIP("203.0.113.8", post("/api/v1/cloudflare/connect", hcloudflare.ConnectRequest{Token: "cftest-token"}))).
		expect(t, http.StatusBadRequest), nil)
	if !strings.Contains(string(r.Body), "CLOUDFLARE_API_URL is not usable") || strings.Contains(string(r.Body), "example.com") {
		t.Fatalf("connect = %s", r.Body)
	}
	owner.succeed(t, saveVia(owner.serverID(t), "", "Plain"), nil)
}

// TestCloudflareCheckHostnameOfIngress: a hostname another app of the server
// has through the ingress is not usable; the save says the same.
func TestCloudflareCheckHostnameOfIngress(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	registerDomain(t, ce.owner, ce.sid, "*.example.com", model.DomainTLSOff)
	raw, _ := json.Marshal(map[string]any{"ingress": model.Ingress{
		Domains: []model.IngressDomain{{Domain: "blog.example.com", UpstreamPort: 8080}}, Redirects: []model.IngressRedirect{},
	}})
	var saved command.SaveAppResponse
	ce.owner.succeed(t, post("/api/v1/app/save-app", happ.SaveAppRequest{ServerID: ce.sid, App: model.App{Name: "Shop"}, Config: raw}), &saved)
	check := func(app string) (c hcloudflare.HostnameCheck) {
		answer(t, ce.owner.get(t, "/api/v1/cloudflare/check-hostname",
			url.Values{"server_id": {ce.sid}, "app_id": {app}, "hostname": {"blog.example.com"}}).expect(t, http.StatusOK), &c)
		return c
	}
	want := hcloudflare.HostnameCheck{Reason: `blog.example.com is already used by the app "Shop" on this server. Remove it there first.`}
	if c := check(""); c != want {
		t.Errorf("another app = %+v", c)
	}
	if c := check(saved.AppID); !c.Usable {
		t.Errorf("the app itself = %+v", c)
	}
	r := answer(t, ce.owner.do(t, saveVia(ce.sid, "", "Blog", "blog.example.com")).expect(t, http.StatusBadRequest), nil)
	var refused struct{ Message string }
	if err := json.Unmarshal(r.Body, &refused); err != nil {
		t.Fatal(err)
	}
	// The web finds the address in this text (cloudflareRefusal in
	// web/src/components/app-editor-panel.tsx).
	if refused.Message != `domain already in use: blog.example.com is already used by app "Shop" on this server` {
		t.Errorf("save = %q", refused.Message)
	}
}

func TestCloudflareConnectLimited(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	try := fromIP("203.0.113.9", post("/api/v1/cloudflare/connect", hcloudflare.ConnectRequest{Token: "cftest-token-wrong"}))
	for range 40 {
		if r := answer(t, ce.owner.do(t, try), nil); r.Status == http.StatusTooManyRequests {
			return
		} else if r.Status != http.StatusBadRequest {
			t.Fatalf("connect = %d %s", r.Status, r.Body)
		}
	}
	t.Fatal("40 tokens in a row and no 429")
}

func TestCloudflareRefreshLimited(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	status := make([]int, 60) // at once: a refresh may take longer than the limiter's refill
	var wg sync.WaitGroup
	for i := range status {
		wg.Go(func() { status[i] = ce.owner.post(t, "/api/v1/cloudflare/refresh-domains", nil).Status })
	}
	wg.Wait()
	if !slices.Contains(status, http.StatusOK) || !slices.Contains(status, http.StatusTooManyRequests) {
		t.Fatalf("60 refreshes at once = %v, want some 200 and some 429", status)
	}
}

// TestCloudflareWithoutEncryptionKey: a token could not be stored, so none is
// taken. Not parallel: it changes the environment.
func TestCloudflareWithoutEncryptionKey(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "")
	t.Setenv("JWT_SECRET", "")
	ce := newCFEnv(t)
	var asked atomic.Bool
	ce.cf.OnRequest(func(string, string) { asked.Store(true) })
	r := answer(t, ce.owner.get(t, "/api/v1/cloudflare/get-connection", nil).expect(t, http.StatusOK), nil)
	if !strings.Contains(string(r.Body), `"can_connect":false`) {
		t.Fatalf("get-connection = %s", r.Body)
	}
	r = answer(t, ce.owner.do(t, ce.connectCall(ce.cf.Token, "")).expect(t, http.StatusBadRequest), nil)
	if !strings.Contains(string(r.Body), "ENCRYPTION_KEY") || asked.Load() {
		t.Fatalf("connect = %s, Cloudflare asked: %v", r.Body, asked.Load())
	}
	text, isErr := callTool(t, ce.owner.pat(t), "list_cloudflare_domains", map[string]any{})
	if isErr || !strings.Contains(text, "ENCRYPTION_KEY") {
		t.Fatalf("list_cloudflare_domains = %s", text)
	}
}

func TestCloudflareChooseAccount(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	second := ce.cf.AddAccount("Second account")
	ce.cf.AddZoneIn(second, "example.net")
	var res cloudflare.ConnectResult
	answer(t, ce.owner.do(t, ce.connectCall(ce.cf.Token, "")).expect(t, http.StatusOK), &res)
	if len(res.Accounts) != 2 {
		t.Fatalf("accounts = %+v", res)
	}
	if ce.connection(t, ce.owner).Connected {
		t.Fatal("connected before an account was chosen")
	}
	answer(t, ce.owner.do(t, ce.connectCall(ce.cf.Token, "nobody")).expect(t, http.StatusBadRequest), nil)
	res = cloudflare.ConnectResult{}
	answer(t, ce.owner.do(t, ce.connectCall(ce.cf.Token, second)).expect(t, http.StatusOK), &res)
	if v := ce.connection(t, ce.owner); len(res.Accounts) != 0 || v.AccountName != "Second account" || len(v.Zones) != 1 {
		t.Fatalf("result %+v, connection %+v", res, v)
	}
}

func TestCloudflareConflictAndReplace(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	ce.cf.AddRecord("example.com", model.DNSRecord{Type: "A", Name: "blog.example.com", Content: "203.0.113.7"})
	ce.publish(t, "", "Blog", "blog.example.com")
	p := ce.waitStatus(t, "blog.example.com", cloudflare.StatusConflict)
	if len(p.Conflict) != 1 || p.Conflict[0].Type != "A" || p.Conflict[0].Content != "203.0.113.7" {
		t.Fatalf("conflict = %+v", p.Conflict)
	}
	replace := func(recs []model.DNSRecord) *response {
		return answer(t, ce.owner.post(t, "/api/v1/cloudflare/replace-records",
			hcloudflare.ReplaceRecordsRequest{ServerID: ce.sid, Hostname: "blog.example.com", Records: recs}), nil)
	}
	other := slices.Clone(p.Conflict)
	other[0].Content = "203.0.113.8"
	if r := replace(other).expect(t, http.StatusBadRequest); !strings.Contains(string(r.Body), "changed meanwhile") {
		t.Fatalf("other records = %s", r.Body)
	}
	if recs := ce.named("blog.example.com"); len(recs) != 1 || recs[0].Type != "A" {
		t.Fatalf("records before the consent = %+v", recs)
	}
	replace(p.Conflict).expect(t, http.StatusOK)
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)
	ce.wantRecord(t, "blog.example.com")
}

func TestCloudflareUnpublishAndDisconnect(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	app := ce.publish(t, "", "Shop", "shop.example.com", "www.example.org")
	ce.waitStatus(t, "shop.example.com", cloudflare.StatusLive)
	ce.waitStatus(t, "www.example.org", cloudflare.StatusLive)

	nextSecond()
	ce.publish(t, app, "Shop", "shop.example.com")
	ce.waitStatus(t, "www.example.org", "") // no longer listed
	if recs := ce.named("www.example.org"); len(recs) != 0 {
		t.Fatalf("records after unpublishing = %+v", recs)
	}
	ce.wantRecord(t, "shop.example.com")

	r := answer(t, ce.owner.post(t, "/api/v1/cloudflare/disconnect", hcloudflare.DisconnectRequest{}).expect(t, http.StatusOK), nil)
	if !strings.Contains(string(r.Body), `"left":[]`) {
		t.Fatalf("disconnect = %s", r.Body)
	}
	ce.until(t, "disconnected", func() bool { return !ce.connection(t, ce.owner).Connected })
	if tunnels, recs := ce.cf.Tunnels(), ce.named("shop.example.com"); len(tunnels)+len(recs) != 0 {
		t.Fatalf("left at Cloudflare: %+v %+v", tunnels, recs)
	}
	if p := ce.publication(t, "shop.example.com"); p.Status != cloudflare.StatusDisconnected {
		t.Fatalf("after the disconnect = %+v", p)
	}
	// The claim stayed: connecting again publishes it.
	ce.connect(t)
	ce.waitStatus(t, "shop.example.com", cloudflare.StatusLive)
	// Deleting the app takes it down for good.
	ce.owner.succeed(t, post("/api/v1/app/delete-app", happ.DeleteAppRequest{ServerID: ce.sid, AppID: app}), nil)
	ce.until(t, "nothing left at Cloudflare", func() bool { return len(ce.cf.Tunnels())+len(ce.named("shop.example.com")) == 0 })
}

// TestCloudflareRefusedSaveKeepsGrace: an edit without the address that the
// agent refused leaves the address the app's, also when a report older than
// the save that added it arrives afterwards.
func TestCloudflareRefusedSaveKeepsGrace(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	app := ce.publish(t, "", "Blog", "blog.example.com")
	ce.agent.fail(command.TypeAppSave, command.StaleAppText)
	ce.owner.failWith(t, saveVia(ce.sid, app, "Blog", "new.example.com"), command.StaleAppText)
	claimed := func() []string {
		var out []string
		rows, err := ce.deps.Cloudflare.ClaimedBy(ce.dbCtx(t), ce.sid, app)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range rows {
			out = append(out, c.Hostname)
		}
		return out
	}
	both := []string{"blog.example.com", "new.example.com"}
	if got := claimed(); !slices.Equal(got, both) {
		t.Fatalf("after the refused save: %v", got)
	}
	ce.ta.edit(app)
	ce.ta.report(t)
	ce.ta.edit(app, "blog.example.com")
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)
	if got := claimed(); !slices.Equal(got, both) {
		t.Fatalf("after the reports: %v", got)
	}

	// Once a save went through, what it left out goes.
	ce.agent.on(command.TypeAppSave, func(raw json.RawMessage) reply {
		r := ce.ta.save(raw)
		ce.ta.report(t) // the agent reports the commit before it answers
		return r
	})
	nextSecond()
	ce.publish(t, app, "Blog", "new.example.com")
	ce.waitStatus(t, "blog.example.com", "")
	ce.waitStatus(t, "new.example.com", cloudflare.StatusLive)
}

// TestCloudflarePublishAndRelease: a hostname a rollback brought back is
// published by a user, and one whose app vanished from the disk released.
func TestCloudflarePublishAndRelease(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	app := ce.publish(t, "", "Blog")
	ce.ta.edit(app, "blog.example.com")
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusUnclaimed)
	if n := len(ce.cf.Tunnels()); n != 0 {
		t.Fatalf("%d tunnel(s) for a hostname nobody published", n)
	}
	body := hcloudflare.PublishHostnameRequest{ServerID: ce.sid, AppID: app, Hostname: "blog.example.com"}
	answer(t, ce.owner.post(t, "/api/v1/cloudflare/publish-hostname", body).expect(t, http.StatusOK), nil)
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)

	release := hcloudflare.ReleaseHostnameRequest{Hostname: "blog.example.com"}
	r := answer(t, ce.owner.post(t, "/api/v1/cloudflare/release-hostname", release).expect(t, http.StatusBadRequest), nil)
	if !strings.Contains(string(r.Body), "still on its server") {
		t.Fatalf("release while the app is there = %s", r.Body)
	}
	ce.ta.forget(app)
	ce.until(t, "releasable", func() bool { return ce.publication(t, "blog.example.com").Releasable })
	answer(t, ce.owner.post(t, "/api/v1/cloudflare/release-hostname", release).expect(t, http.StatusOK), nil)
	ce.until(t, "released", func() bool {
		return len(ce.connection(t, ce.owner).Publications) == 0 && len(ce.named("blog.example.com")) == 0 && len(ce.cf.Tunnels()) == 0
	})
	answer(t, ce.owner.post(t, "/api/v1/cloudflare/release-hostname", release).expect(t, http.StatusNotFound), nil)
}

func TestCloudflareForbidden(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	app := ce.publish(t, "", "Blog", "blog.example.com")
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)
	stranger, _ := ce.foreignClient(t)

	for _, k := range []call{
		get("/api/v1/cloudflare/check-hostname", url.Values{"server_id": {ce.sid}, "hostname": {"blog.example.com"}}),
		get("/api/v1/cloudflare/get-publications", sq(ce.sid)),
		post("/api/v1/cloudflare/replace-records", hcloudflare.ReplaceRecordsRequest{ServerID: ce.sid, Hostname: "blog.example.com",
			Records: []model.DNSRecord{{ID: "r", Type: "A", Content: "203.0.113.7"}}}),
		post("/api/v1/cloudflare/publish-hostname", hcloudflare.PublishHostnameRequest{ServerID: ce.sid, AppID: app, Hostname: "blog.example.com"}),
		post("/api/v1/cloudflare/retry", hcloudflare.RetryRequest{ServerID: ce.sid}),
		saveVia(ce.sid, app, "Blog", "blog.example.com"),
	} {
		r := stranger.do(t, k)
		if r.Status != http.StatusForbidden || strings.Contains(string(r.Body), "example.com") {
			t.Errorf("%s %s = %d %s, want a plain 403", k.Method, k.Path, r.Status, r.Body)
		}
	}
	// The organization's own routes see only the caller's.
	if v := ce.connection(t, stranger); v.Connected || len(v.Publications) != 0 || len(v.Zones) != 0 {
		t.Errorf("another organization's connection = %+v", v)
	}
	answer(t, stranger.post(t, "/api/v1/cloudflare/release-hostname", hcloudflare.ReleaseHostnameRequest{Hostname: "blog.example.com"}).
		expect(t, http.StatusNotFound), nil)
	answer(t, stranger.post(t, "/api/v1/cloudflare/disconnect", hcloudflare.DisconnectRequest{Force: true}).expect(t, http.StatusOK), nil)
	if p := ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive); p.AppID != app {
		t.Errorf("afterwards = %+v", p)
	}
}

func TestCloudflareTemplateInstance(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	tpl := saveTemplate(t, ce.owner, htpl.SaveTemplateRequest{Name: "shop", Body: shopBody(shopCompose)})
	create := htpl.CreateInstanceRequest{
		ServerID: ce.sid, Key: "tenant-1", TemplateID: tpl.ID, Name: "shop-acme", Values: map[string]string{"NAME": "acme"},
		Secrets: map[string]string{"SECRET_KEY": cryptotest.Ciphertext(t, "s3cret")},
		Hosts:   []model.InstanceHost{{Host: "acme.example.com", Expose: "app:8080", Via: model.ViaCloudflare}}, Wait: true,
	}
	var res htpl.InstanceResult
	ce.owner.post(t, "/api/v1/instance/create-instance", create).expect(t, http.StatusOK).data(t, &res)
	if len(res.Instance.Hosts) != 1 || res.Instance.Hosts[0].Via != model.ViaCloudflare {
		t.Fatalf("hosts = %+v", res.Instance.Hosts)
	}
	if p := ce.waitStatus(t, "acme.example.com", cloudflare.StatusLive); p.AppID != res.Instance.AppID {
		t.Fatalf("live = %+v", p)
	}
	ce.wantRecord(t, "acme.example.com")
	// An upgrade renders the stored hosts again.
	saveTemplate(t, ce.owner, htpl.SaveTemplateRequest{ID: tpl.ID, Name: "shop", Body: shopBody(shopCompose + "# two\n"), BaseRevision: 1})
	ce.owner.post(t, "/api/v1/instance/upgrade-instance", htpl.UpgradeInstanceRequest{ServerID: ce.sid, Key: "tenant-1", Revision: 2, Wait: true}).
		expect(t, http.StatusOK)
	ce.waitStatus(t, "acme.example.com", cloudflare.StatusLive)
}

// TestCloudflareTwoWorkers: two API processes on one database and one bus
// make each thing once.
func TestCloudflareTwoWorkers(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	replica, _ := bootstrap.WireCore(ce.ctx, ce.bus, ce.conn, ce.cfg, testLog, bootstrap.WithCloudflare(ce.cf.URL(), cfTiming))
	bootstrap.StartCloudflare(ce.ctx, replica)
	var mu sync.Mutex
	made := map[string]int{}
	ce.cf.OnRequest(func(method, path string) {
		if method == http.MethodPost {
			mu.Lock()
			defer mu.Unlock()
			made[path[strings.LastIndex(path, "/")+1:]]++
		}
	})
	ce.connect(t)
	hosts := []string{"a.example.com", "b.example.com", "c.example.org"}
	for i, h := range hosts {
		ce.publish(t, "", "App "+strconv.Itoa(i), h)
	}
	for _, h := range hosts {
		ce.waitStatus(t, h, cloudflare.StatusLive)
		ce.wantRecord(t, h)
	}
	mu.Lock()
	defer mu.Unlock()
	if made["cfd_tunnel"] != 1 || made["dns_records"] != len(hosts) {
		t.Fatalf("creates = %v", made)
	}
}

func TestCloudflareServerRemoved(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	ce.publish(t, "", "Blog", "blog.example.com")
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)
	ce.owner.post(t, "/api/v1/server/delete-server", server.DeleteServerRequest{ServerID: ce.sid}).expect(t, http.StatusOK)
	// Its agent says nothing more.
	eventually(t, func() bool {
		return len(ce.cf.Tunnels())+len(ce.named("blog.example.com")) == 0 && len(ce.connection(t, ce.owner).Publications) == 0
	})
	if v := ce.connection(t, ce.owner); !v.Connected || v.State != model.CloudflareConnActive {
		t.Fatalf("connection = %+v", v)
	}
}

func TestCloudflareTokenRevoked(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	app := ce.publish(t, "", "Blog", "blog.example.com")
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)

	ce.cf.Revoke()
	answer(t, ce.owner.post(t, "/api/v1/cloudflare/refresh-domains", nil).expect(t, http.StatusBadRequest), nil)
	if v := ce.connection(t, ce.owner); !v.Connected || v.State != model.CloudflareConnUnauthorized {
		t.Fatalf("connection = %+v", v)
	}
	// What is up stays up; nothing new is taken.
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)
	r := ce.owner.do(t, saveVia(ce.sid, app, "Blog", "blog.example.com", "new.example.com")).expect(t, http.StatusBadRequest)
	if !strings.Contains(string(r.Body), "Replace the token in Settings, Cloudflare.") {
		t.Fatalf("save = %s", r.Body)
	}
	r = answer(t, ce.owner.post(t, "/api/v1/cloudflare/disconnect", hcloudflare.DisconnectRequest{}).expect(t, http.StatusBadRequest), nil)
	if !strings.Contains(string(r.Body), "disconnect anyway") {
		t.Fatalf("disconnect = %s", r.Body)
	}

	answer(t, ce.owner.do(t, ce.connectCall(ce.cf.ReissueToken(), "")).expect(t, http.StatusOK), nil)
	if v := ce.connection(t, ce.owner); v.State != model.CloudflareConnActive {
		t.Fatalf("connected again = %+v", v)
	}
	ce.publish(t, app, "Blog", "blog.example.com", "new.example.com")
	ce.waitStatus(t, "new.example.com", cloudflare.StatusLive)

	ce.cf.Revoke()
	answer(t, ce.owner.post(t, "/api/v1/cloudflare/refresh-domains", nil).expect(t, http.StatusBadRequest), nil)
	var gone hcloudflare.DisconnectResponse
	answer(t, ce.owner.post(t, "/api/v1/cloudflare/disconnect", hcloudflare.DisconnectRequest{Force: true}).expect(t, http.StatusOK), &gone)
	left := strings.Join(gone.Left, "\n")
	for _, h := range []string{"blog.example.com", "new.example.com"} {
		if !strings.Contains(left, h) {
			t.Errorf("left = %q, want %s named", left, h)
		}
	}
	if ce.connection(t, ce.owner).Connected {
		t.Error("still connected")
	}
}

// callTool calls an MCP tool and answers its text.
func callTool(t *testing.T, c *client, name string, args map[string]any) (text string, isErr bool) {
	t.Helper()
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	r := c.do(t, mcpCall(string(msg))).expect(t, http.StatusOK)
	var out struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(r.Body, &out); err != nil || len(out.Result.Content) == 0 {
		t.Fatalf("%s = %s (%v)", name, r.Body, err)
	}
	noCFToken(t, "a tool's answer", r.Body)
	return out.Result.Content[0].Text, out.Result.IsError
}

func TestMCPListCloudflareDomains(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	agent := ce.owner.pat(t)
	type answerT struct {
		Connected bool   `json:"connected"`
		State     string `json:"state"`
		Account   string `json:"account_name"`
		Hint      string `json:"hint"`
		Domains   []struct {
			Name   string `json:"name"`
			Usable bool   `json:"usable"`
		} `json:"domains"`
	}
	list := func(c *client) (v answerT) {
		text, isErr := callTool(t, c, "list_cloudflare_domains", map[string]any{})
		if err := json.Unmarshal([]byte(text), &v); isErr || err != nil || v.Domains == nil {
			t.Fatalf("list_cloudflare_domains = %s (%v)", text, err)
		}
		return v
	}
	if v := list(agent); v.Connected || !strings.Contains(v.Hint, "Settings, Cloudflare") {
		t.Fatalf("not connected = %+v", v)
	}
	ce.connect(t)
	if v := list(agent); !v.Connected || v.State != "active" || v.Account == "" || v.Hint != "" ||
		len(v.Domains) != 2 || v.Domains[0].Name != "example.com" || !v.Domains[0].Usable {
		t.Fatalf("connected = %+v", v)
	}
	ce.cf.Revoke()
	answer(t, ce.owner.post(t, "/api/v1/cloudflare/refresh-domains", nil).expect(t, http.StatusBadRequest), nil)
	if v := list(agent); v.State != "unauthorized" || !strings.Contains(v.Hint, "replaces the API token") {
		t.Fatalf("refused token = %+v", v)
	}
	stranger, _ := ce.foreignClient(t)
	if v := list(stranger.pat(t)); v.Connected || len(v.Domains) != 0 {
		t.Fatalf("another organization sees %+v", v)
	}
}

func TestMCPSaveAppVia(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	agent := ce.owner.pat(t)
	save := func(appID string, domains ...map[string]any) (string, bool) {
		args := map[string]any{"server_id": ce.sid, "name": "Blog",
			"files":   []map[string]any{{"name": "compose.yml", "content": "services:\n  web:\n    image: nginx\n"}},
			"ingress": map[string]any{"domains": domains}}
		if appID != "" {
			args["app_id"] = appID
		}
		return callTool(t, agent, "save_app", args)
	}
	text, isErr := save("", map[string]any{"domain": "blog.example.com", "upstream_port": 8080, "via": "cloudflare"})
	var saved struct {
		AppID string `json:"app_id"`
	}
	if err := json.Unmarshal([]byte(text), &saved); isErr || err != nil || saved.AppID == "" {
		t.Fatalf("save_app = %s (%v)", text, err)
	}
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)

	text, isErr = callTool(t, agent, "get_app", map[string]any{"server_id": ce.sid, "app_id": saved.AppID})
	if isErr || !strings.Contains(text, `"via":"cloudflare"`) && !strings.Contains(text, `"via": "cloudflare"`) {
		t.Fatalf("get_app = %s", text)
	}

	// A client that dropped via would take the site off Cloudflare without a
	// word, whatever else covers the name.
	registerDomain(t, ce.owner, ce.sid, "*.example.com", model.DomainTLSOff)
	n := len(ce.agent.seen(command.TypeAppSave))
	text, isErr = save(saved.AppID, map[string]any{"domain": " Blog.example.com", "upstream_port": 8080})
	if !isErr || !strings.Contains(text, `via: "cloudflare"`) || !strings.Contains(text, "another hostname") {
		t.Fatalf("save_app without via = %s", text)
	}
	if got := len(ce.agent.seen(command.TypeAppSave)); got != n {
		t.Fatalf("the refused save reached the agent")
	}
	// Said before a secret request is looked at, which would use it up.
	text, isErr = callTool(t, agent, "save_app", map[string]any{"server_id": ce.sid, "app_id": saved.AppID, "name": "Blog", "secrets_from": "no-such-request",
		"ingress": map[string]any{"domains": []map[string]any{{"domain": "blog.example.com", "upstream_port": 8080}}}})
	if !isErr || !strings.Contains(text, `via: "cloudflare"`) {
		t.Fatalf("save_app with a secret request = %s", text)
	}
	// A redirect for the name takes the site off as well.
	for _, args := range []map[string]any{
		{"domains": []map[string]any{}, "redirects": []map[string]any{{"domain": "blog.example.com", "to": "https://www.example.org", "code": 301}}},
		{"domains": []map[string]any{{"domain": "www.example.com", "upstream_port": 8080}},
			"redirects": []map[string]any{{"domain": "blog.example.com", "path": "/old", "to": "https://www.example.org", "code": 301}}},
	} {
		text, isErr = callTool(t, agent, "save_app", map[string]any{"server_id": ce.sid, "app_id": saved.AppID, "name": "Blog", "ingress": args})
		if !isErr || !strings.Contains(text, "Nothing was saved") || !strings.Contains(text, `via: "cloudflare"`) {
			t.Fatalf("save_app with a redirect = %s", text)
		}
	}
	// Another hostname through the ingress is fine beside it.
	if text, isErr = save(saved.AppID, map[string]any{"domain": "blog.example.com", "upstream_port": 8080, "via": "cloudflare"},
		map[string]any{"domain": "www.example.com", "upstream_port": 8080}); isErr {
		t.Fatalf("save_app with both = %s", text)
	}
	// In the UI leaving it out is how a user switches back.
	raw := json.RawMessage(`{"ingress":{"domains":[{"domain":"blog.example.com","upstream_port":8080}]}}`)
	nextSecond()
	ce.owner.succeed(t, post("/api/v1/app/save-app", happ.SaveAppRequest{ServerID: ce.sid, App: model.App{ID: saved.AppID, Name: "Blog"}, Config: raw}), nil)
	// Before the agent's next report too, which still names it.
	if text, isErr = save(saved.AppID, map[string]any{"domain": "blog.example.com", "upstream_port": 8080}); isErr {
		t.Fatalf("save_app right after the switch = %s", text)
	}
	ce.waitStatus(t, "blog.example.com", "")
	if text, isErr = save(saved.AppID, map[string]any{"domain": "blog.example.com", "upstream_port": 8080}); isErr {
		t.Fatalf("save_app after the switch = %s", text)
	}
}

// TestMCPSaveAppViaRefused: a save the agent refused keeps its hostname, but
// published nothing, and a client that tries again without via is told so.
func TestMCPSaveAppViaRefused(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	ce.connect(t)
	app := ce.publish(t, "", "Blog")
	ce.agent.on(command.TypeAppSave, func(json.RawMessage) reply { return reply{Err: "no space left"} })
	agent := ce.owner.pat(t)
	save := func(via string) (string, bool) {
		return callTool(t, agent, "save_app", map[string]any{"server_id": ce.sid, "app_id": app, "name": "Blog",
			"ingress": map[string]any{"domains": []map[string]any{{"domain": "blog.example.com", "upstream_port": 8080, "via": via}}}})
	}
	if text, isErr := save("cloudflare"); !isErr || !strings.Contains(text, "no space left") {
		t.Fatalf("refused save = %s", text)
	}
	text, isErr := save("")
	if !isErr || strings.Contains(text, "is published") || !strings.Contains(text, "has not reached its server") ||
		!strings.Contains(text, `via: "cloudflare"`) || !strings.Contains(text, "Nothing was saved") {
		t.Fatalf("retry without via = %s", text)
	}
	ce.agent.on(command.TypeAppSave, ce.ta.save)
	if text, isErr := save("cloudflare"); isErr {
		t.Fatalf("retry with via = %s", text)
	}
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)
}

// allow is a sign-in at Cloudflare in the browser c: the address the callback
// sends it to.
func (ce *cfEnv) allow(t *testing.T, c *client, allow bool) *url.URL {
	t.Helper()
	return ce.callback(t, c, ce.startOAuth(t, c, allow))
}

func (ce *cfEnv) startOAuth(t *testing.T, c *client, allow bool) url.Values {
	t.Helper()
	var start hcloudflare.StartOAuthResponse
	r := answer(t, c.do(t, fromIP("203.0.113.7", call{Method: http.MethodPost, Path: "/api/v1/cloudflare/start-oauth"})).expect(t, http.StatusOK), &start)
	if cookie := r.Header.Get("Set-Cookie"); !strings.HasPrefix(cookie, "wf_cloudflare_flow=") || !strings.Contains(cookie, "HttpOnly") ||
		!strings.Contains(cookie, "SameSite=Lax") || !strings.Contains(cookie, "Path=/auth/cloudflare/callback") {
		t.Errorf("cookie = %s", cookie)
	}
	q, err := ce.cf.Allow(start.URL, allow)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func (ce *cfEnv) callback(t *testing.T, c *client, q url.Values) *url.URL {
	t.Helper()
	r := c.do(t, fromIP("203.0.113.7", get("/auth/cloudflare/callback", q))).expect(t, http.StatusFound)
	noCFToken(t, "the callback's answer", r.Body)
	loc, err := url.Parse(r.Header.Get("Location"))
	if err != nil || loc.IsAbs() || loc.Host != "" || loc.Path != "/settings/cloudflare" {
		t.Fatalf("Location = %v, %v", loc, err)
	}
	if r.Header.Get("Referrer-Policy") != "no-referrer" || r.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v", r.Header)
	}
	return loc
}

func connectOAuthCall(grant, account string) call {
	return fromIP("203.0.113.7", post("/api/v1/cloudflare/connect-oauth", hcloudflare.ConnectOAuthRequest{GrantID: grant, AccountID: account}))
}

// TestCloudflareOAuth: allowing access at Cloudflare connects the account, and
// an app is published with it.
func TestCloudflareOAuth(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	if v := ce.connection(t, ce.owner); v.Connected || !v.CanOAuth || v.Auth != "" {
		t.Fatalf("before = %+v", v)
	}
	grant := ce.allow(t, ce.owner, true).Query().Get("grant")
	answer(t, ce.owner.do(t, connectOAuthCall(grant, "")).expect(t, http.StatusOK), nil)
	if v := ce.connection(t, ce.owner); !v.Connected || v.Auth != cloudflare.AuthOAuth || len(v.Zones) != 2 {
		t.Fatalf("connected = %+v", v)
	}
	ce.owner.succeed(t, saveVia(ce.sid, "", "Blog", "blog.example.com"), nil)
	ce.ta.report(t)
	ce.waitStatus(t, "blog.example.com", cloudflare.StatusLive)
	answer(t, ce.owner.do(t, connectOAuthCall(grant, "")).expect(t, http.StatusBadRequest), nil)
}

// TestCloudflareOAuthCallback: only the browser and the user that started can
// finish, and what goes wrong comes back as a code.
func TestCloudflareOAuthCallback(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	wants := func(what string, loc *url.URL, code string) {
		t.Helper()
		if loc.RawQuery != "cloudflare_error="+code {
			t.Errorf("%s: %s, want %s", what, loc, code)
		}
	}
	wants("denied", ce.allow(t, ce.owner, false), "denied")
	wants("signed out", ce.callback(t, ce.anon(), ce.startOAuth(t, ce.owner, true)), "expired")
	member := ce.owner.member(t)
	ce.startOAuth(t, member, true) // has a flow cookie of its own
	wants("another member", ce.callback(t, member, ce.startOAuth(t, ce.owner, true)), "expired")
	if n := ce.cf.Grants(); n != 0 {
		t.Errorf("%d grants at Cloudflare", n)
	}
	grant := ce.allow(t, ce.owner, true).Query().Get("grant")
	answer(t, member.do(t, connectOAuthCall(grant, "")).expect(t, http.StatusBadRequest), nil)
	if ce.connection(t, ce.owner).Connected {
		t.Error("another member connected with the grant")
	}
}

// TestCloudflareOAuthTwoTabs: of two sign-ins in one browser the later works.
func TestCloudflareOAuthTwoTabs(t *testing.T) {
	t.Parallel()
	ce := newCFEnv(t)
	first, second := ce.startOAuth(t, ce.owner, true), ce.startOAuth(t, ce.owner, true)
	if loc := ce.callback(t, ce.owner, first); loc.RawQuery != "cloudflare_error=expired" {
		t.Errorf("the first: %s", loc)
	}
	if loc := ce.callback(t, ce.owner, second); loc.Query().Get("grant") == "" {
		t.Errorf("the second: %s", loc)
	}
}

// TestCloudflareOAuthOff: without a client only tokens connect.
func TestCloudflareOAuthOff(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	r := answer(t, owner.do(t, call{Method: http.MethodPost, Path: "/api/v1/cloudflare/start-oauth"}).expect(t, http.StatusBadRequest), nil)
	if !strings.Contains(string(r.Body), "Use an API token instead") || r.Header.Get("Set-Cookie") != "" {
		t.Errorf("start = %s", r.Body)
	}
}
