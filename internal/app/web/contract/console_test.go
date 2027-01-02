package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/app/web"
	"winterflow/internal/app/web/middleware/authn"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/alertrules"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/transport/bus"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
)

const ownServer, otherServer = "11111111-1111-7111-8111-111111111111", "22222222-2222-7222-8222-222222222222"

// consoleEnv is the local UI of a connected server over a fake agent, with a
// session.
type consoleEnv struct {
	ctx     context.Context
	cfg     *config.ServerConfig
	bus     *membus.Bus
	deps    *bootstrap.Deps
	cloud   *model.CloudState // what the agent says of its connection
	agent   *fakeAgent
	handler http.Handler
	session string
	stop    func()
}

func newConsoleEnv(t *testing.T) *consoleEnv {
	t.Helper()
	t.Setenv("AGENT_DATA_DIR", t.TempDir())
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	t.Setenv("DATABASE_URL", "")
	cfg := config.NewServerConfig("connected")
	if _, _, err := cert.EnsureAgentIdentity(cfg.GetHubCertDir(), ownServer); err != nil {
		t.Fatal(err)
	}
	return startConsoleEnv(t, cfg, newFakeAgent(), ownServer)
}

// startConsoleEnv starts it as server id on the folders of cfg.
func startConsoleEnv(t *testing.T, cfg *config.ServerConfig, agent *fakeAgent, id string) *consoleEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	b := membus.NewBus(testLog)
	if err := appagent.NewInProcessBridge(b, cfg, appagent.NewLocalRunner(agent), testLog).Start(ctx); err != nil {
		t.Fatal(err)
	}
	cloud := &model.CloudState{State: model.CloudConnecting, Since: time.Now()}
	deps, err := bootstrap.BootstrapConsole(ctx, b, bootstrap.ConsoleInput{
		Cfg: cfg, ServerID: id, Keys: recoverykeys.New(cfg.GetAgentDataDir(), recoverykeys.Of(id)), Log: testLog,
		Vars:       func() (sharedvars.Snapshot, error) { return sharedvars.Snapshot{}, nil },
		CloudState: func() model.CloudState { return *cloud },
		AlertRules: consoleAlertRules(cfg),
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	stop := func() {
		cancel()
		<-deps.Console.Closed // before its folder goes
	}
	t.Cleanup(stop)
	_, hash := newRecoveryKey(t, deps, "env")
	session, _, err := deps.Console.Sessions.SignIn(ctx, hash, "test")
	if err != nil {
		t.Fatal(err)
	}
	return &consoleEnv{ctx: ctx, cfg: cfg, bus: b, deps: deps, cloud: cloud, agent: agent, session: session, stop: stop,
		handler: web.NewConsoleServer(ctx, deps).Handler}
}

// newRecoveryKey adds a key to the server.
func newRecoveryKey(t *testing.T, deps *bootstrap.Deps, id string) (key, hash string) {
	t.Helper()
	key, err := recoverykeys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	hash, _ = recoverykeys.Hash(key)
	if err := deps.Console.Keys.Create(recoverykeys.Key{ID: id, Hash: hash}); err != nil {
		t.Fatal(err)
	}
	return key, hash
}

// TestConsoleRecover is the contract of the one route that the suite's other
// servers don't have.
func TestConsoleRecover(t *testing.T) {
	e := newConsoleEnv(t)
	if rec := e.do(probes["POST /api/v1/auth/recover"].malformed); rec.Code != http.StatusBadRequest {
		t.Errorf("a malformed body = %d %s", rec.Code, rec.Body)
	}
	key, _ := newRecoveryKey(t, e.deps, "typed")
	body, _ := json.Marshal(map[string]string{"key": key})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/recover", bytes.NewReader(body))
	req.Header.Set(authn.CSRFHeader, "1")
	rec := httptest.NewRecorder()
	record(e.handler).ServeHTTP(rec, req) // for the coverage guard
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":{"keys_left":0}`) {
		t.Errorf("sign-in = %d %s", rec.Code, rec.Body)
	}
}

func consoleAlertRules(cfg *config.ServerConfig) *alertrules.Store {
	return alertrules.New(filepath.Join(cfg.GetAgentDataDir(), "alerts"))
}

// TestConsoleCloudState is the contract of the other one.
func TestConsoleCloudState(t *testing.T) {
	e := newConsoleEnv(t)
	since := time.Date(2027, 1, 2, 3, 4, 5, 0, time.FixedZone("", 3600))
	for want, state := range map[string]model.CloudState{
		`"data":{"state":"connected","since":"2027-01-02T02:04:05Z","reason":"","alert_rules_sent":false}`:         {State: model.CloudConnected, Since: since},
		`"data":{"state":"refused","since":"2027-01-02T02:04:05Z","reason":"It was so.","alert_rules_sent":false}`: {State: model.CloudRefused, Since: since, Reason: "It was so."},
	} {
		*e.cloud = state
		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/get-cloud-state", nil)
		rec := httptest.NewRecorder()
		e.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("without a session = %d %s", rec.Code, rec.Body)
		}
		req.AddCookie(&http.Cookie{Name: authn.CookieName, Value: e.session})
		rec = httptest.NewRecorder()
		record(e.handler).ServeHTTP(rec, req) // for the coverage guard
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("= %d %s, want %s", rec.Code, rec.Body, want)
		}
	}
	if _, err := consoleAlertRules(e.deps.Cfg).Apply(command.AlertsSyncRequest{Revision: 1, ServerID: e.deps.Console.ServerID}); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(call{Method: http.MethodGet, Path: "/api/v1/console/get-cloud-state"}); !strings.Contains(rec.Body.String(), `"alert_rules_sent":true`) {
		t.Errorf("after an empty list was sent: %s", rec.Body)
	}
}

func (e *consoleEnv) do(k call) *httptest.ResponseRecorder {
	var body []byte
	if text, ok := k.Body.(string); ok {
		body = []byte(text)
	} else if k.Body != nil {
		body, _ = json.Marshal(k.Body)
	}
	req := httptest.NewRequest(k.Method, k.Path+"?"+k.Query.Encode(), bytes.NewReader(body))
	req.AddCookie(&http.Cookie{Name: authn.CookieName, Value: e.session})
	req.Header.Set(authn.CSRFHeader, "1")
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *consoleEnv) publish(t *testing.T, kind bus.EventKind, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.bus.Publish(e.ctx, e.cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: ownServer, Kind: kind, Payload: raw}); err != nil {
		t.Fatal(err)
	}
}

// answers listens from now on, and answers what waits for the result of a
// command, by its request id.
func (e *consoleEnv) answers(t *testing.T) func(requestID string) event {
	t.Helper()
	var mu sync.Mutex
	results := map[string]event{}
	ch := e.deps.NotificationManager.AddChannel(e.deps.Console.UserID)
	t.Cleanup(func() { e.deps.NotificationManager.RemoveChannel(e.deps.Console.UserID, ch) })
	go func() {
		for raw := range ch {
			var n event
			if json.Unmarshal([]byte(raw), &n) == nil && n.Ref != "" {
				mu.Lock()
				results[n.Ref] = n
				mu.Unlock()
			}
		}
	}()
	return func(requestID string) (n event) {
		t.Helper()
		eventually(t, func() (ok bool) {
			mu.Lock()
			defer mu.Unlock()
			n, ok = results[requestID]
			return ok
		})
		return n
	}
}

// TestConsoleForeignServer: the local UI of a connected server answers 403 for
// any other server on every route it has, before anything reaches the agent.
func TestConsoleForeignServer(t *testing.T) {
	e := newConsoleEnv(t)
	do, agent := e.do, e.agent
	const own, foreign = ownServer, otherServer
	off := func(rec *httptest.ResponseRecorder) bool {
		return rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), "managed in Winterflow cloud")
	}
	refused := 0
	for key, p := range probes {
		if p.valid == nil {
			continue
		}
		rec := do(p.valid(foreign))
		if off(rec) {
			continue
		}
		if refused++; rec.Code != http.StatusForbidden {
			t.Errorf("%s for another server = %d %s, want 403", key, rec.Code, rec.Body)
		}
	}
	if refused < 40 {
		t.Errorf("only %d routes are on", refused)
	}
	if n := agent.count(); n != 0 {
		t.Errorf("%d commands reached the agent for another server", n)
	}
	for key, p := range probes { // it is the server that was refused
		if p.valid == nil {
			continue
		}
		if rec := do(p.valid(own)); rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
			t.Errorf("%s for this server = %d %s", key, rec.Code, rec.Body)
		}
	}
}

// TestConsoleCommandsSucceed: every event and every command's answer is
// handled although the cloud's parts are not there. They are handled on
// goroutines of their own, where a panic would end the agent too.
func TestConsoleCommandsSucceed(t *testing.T) {
	e := newConsoleEnv(t)
	apps := command.ListAppsResponse{Apps: []model.App{{ID: anApp, Name: "shop"}}}
	e.agent.on(command.TypeAppsList, func(json.RawMessage) reply { return reply{Payload: apps} })

	answer := e.answers(t)
	// run sends the probe of a route and waits for the agent's answer.
	commands := 0
	run := func(key string) {
		t.Helper()
		rec := e.do(probes[key].valid(ownServer))
		if rec.Code >= 400 {
			if !strings.Contains(rec.Body.String(), "managed in Winterflow cloud") {
				t.Errorf("%s = %d %s", key, rec.Code, rec.Body)
			}
			return
		}
		if rec.Code != http.StatusAccepted {
			return
		}
		var out struct {
			Data struct {
				RequestID string `json:"request_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Data.RequestID == "" {
			t.Fatalf("%s: no request id in %s", key, rec.Body)
		}
		commands++
		if n := answer(out.Data.RequestID); n.Error != "" {
			t.Errorf("%s failed: %s", key, n.Error)
		}
	}

	e.publish(t, bus.EventCapabilities, map[string]any{
		"capabilities": map[string]string{"public_key": "KEY"},
		"features": map[string]bool{command.FeatureExec: true, command.FeatureExecEnv: true, command.FeatureSettings: true,
			command.FeatureSettingsServer: true, command.FeatureRecoveryKeys: true, command.FeatureTunnel: true},
	})
	eventually(t, func() bool {
		ok, err := e.deps.ServerRepository.ServerHasFeature(e.ctx, ownServer, command.FeatureRecoveryKeys)
		return err == nil && ok
	})
	run("POST /api/v1/app/refresh-apps")
	eventually(t, func() bool {
		return strings.Contains(e.do(probes["GET /api/v1/app/get-apps"].valid(ownServer)).Body.String(), anApp)
	})

	rev, cpu := int64(3), 12.5
	e.publish(t, bus.EventServerOnline, nil)
	e.publish(t, bus.EventServerMetrics, metrics.Sample{TS: time.Now().Unix(), Server: metrics.ServerSample{CPU: &cpu},
		Apps: []metrics.AppSample{{AppID: anApp, CPU: &cpu}}})
	e.publish(t, bus.EventAgentSettings, command.AgentSettingsEvent{Rev: "0123456789abcdef", Metrics: true, DiskScan: true})
	e.publish(t, bus.EventTunnelState, command.TunnelState{Epoch: 1, Seq: 1})
	e.publish(t, bus.EventVarsReloaded, map[string]any{})
	e.publish(t, bus.EventAppsStatus, command.GetAppsStatusResponse{VarsRevision: &rev,
		Apps: []command.AppStatus{{AppID: anApp, StatusCode: command.ContainerStatusProblematic, Containers: []command.ContainerStatus{}}}})
	e.publish(t, bus.EventExecRun, command.ExecRunEvent{Run: endedFakeRun(anApp, aRun), Rev: command.RunsRev{Epoch: "fake-agent", Seq: 1}})
	// The last event's run is listed, so the ones before it were handled.
	eventually(t, func() bool {
		return strings.Contains(e.do(call{Method: http.MethodGet, Path: "/api/v1/app/exec/get-history"}).Body.String(), aRun)
	})

	// What removes something goes last, in an order that stays the same.
	var keys, last []string
	for key, p := range probes {
		switch {
		case p.valid == nil || key == "POST /api/v1/app/refresh-apps":
		case strings.Contains(key, "delete"):
			last = append(last, key)
		default:
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	slices.Sort(last)
	for _, key := range append(keys, last...) {
		run(key)
	}
	if commands < 30 {
		t.Errorf("only %d commands were answered", commands)
	}
	for _, typ := range []command.Type{command.TypeVarsSync, command.TypeVarsReload, command.TypeTunnelSet, command.TypeAlertsSync} {
		if n := len(e.agent.seen(typ)); n != 0 {
			t.Errorf("%d %s sent from the local side", n, typ)
		}
	}
}

// TestConsoleAfterAnotherEnrollment: connected to the cloud again, maybe by
// somebody else, a server shows its apps under the new id. Nothing that opened
// it before opens anything, not even in the process that still runs.
func TestConsoleAfterAnotherEnrollment(t *testing.T) {
	for name, removed := range map[string]bool{"by a new owner, without the database": true, "with its history": false} {
		t.Run(name, func(t *testing.T) { testAnotherEnrollment(t, removed) })
	}
}

func testAnotherEnrollment(t *testing.T, removed bool) {
	e := newConsoleEnv(t)
	apps := command.ListAppsResponse{Apps: []model.App{{ID: anApp, Name: "shop"}, {ID: "app-two", Name: "blog"}}}
	e.agent.on(command.TypeAppsList, func(json.RawMessage) reply { return reply{Payload: apps} })
	key, _ := newRecoveryKey(t, e.deps, "old")
	listed := func(ctx context.Context, h http.Handler, session, serverID string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/app/get-apps?"+sq(serverID).Encode(), nil).WithContext(ctx)
		req.AddCookie(&http.Cookie{Name: authn.CookieName, Value: session})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	show := func(h http.Handler, session, serverID string) {
		t.Helper()
		refresh := httptest.NewRequest(http.MethodPost, "/api/v1/app/refresh-apps?"+sq(serverID).Encode(), nil)
		refresh.AddCookie(&http.Cookie{Name: authn.CookieName, Value: session})
		refresh.Header.Set(authn.CSRFHeader, "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, refresh)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("refresh-apps = %d %s", rec.Code, rec.Body)
		}
		eventually(t, func() bool {
			_, body := listed(t.Context(), h, session, serverID)
			return strings.Contains(body, anApp) && strings.Contains(body, "app-two")
		})
	}
	show(e.handler, e.session, ownServer)

	// What enrolling does, while the old process runs.
	data := e.cfg.GetAgentDataDir()
	if err := recoverykeys.New(data, recoverykeys.Of(ownServer)).Clear(); err != nil {
		t.Fatal(err)
	}
	opensNothing := func(h http.Handler, when string) {
		t.Helper()
		if code, body := listed(t.Context(), h, e.session, ownServer); code != http.StatusUnauthorized {
			t.Errorf("%s: the old cookie = %d %s", when, code, body)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/recover", strings.NewReader(`{"key":"`+key+`"}`))
		req.Header.Set(authn.CSRFHeader, "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: the old key = %d %s", when, rec.Code, rec.Body)
		}
	}
	opensNothing(e.handler, "before the restart")
	// The old process is still asked for keys, and signed in to with one.
	late, _ := newRecoveryKey(t, e.deps, "late")
	_, hash := newRecoveryKey(t, e.deps, "late-used")
	lateSession, _, err := e.deps.Console.Sessions.SignIn(t.Context(), hash, "test")
	if err != nil {
		t.Fatal(err)
	}
	e.stop()
	if removed { // --new-owner does that once the service is stopped
		if err := localdb.Remove(e.cfg.DatabasePath()); err != nil {
			t.Fatal(err)
		}
	}

	next := startConsoleEnv(t, e.cfg, e.agent, otherServer)
	opensNothing(next.handler, "after the restart")
	e.session, key = lateSession, late
	opensNothing(next.handler, "after the restart, made meanwhile")
	show(next.handler, next.session, otherServer)
	if code, _ := listed(t.Context(), next.handler, next.session, ownServer); code != http.StatusForbidden {
		t.Errorf("the old server id = %d, want 403", code)
	}
}
