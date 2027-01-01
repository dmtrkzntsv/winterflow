package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	"winterflow/internal/infra/bootstrap"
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
	agent   *fakeAgent
	handler http.Handler
	session string
}

func newConsoleEnv(t *testing.T) *consoleEnv {
	t.Helper()
	t.Setenv("AGENT_DATA_DIR", t.TempDir())
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cfg := config.NewServerConfig("connected")
	if _, _, err := cert.EnsureAgentIdentity(cfg.GetHubCertDir(), ownServer); err != nil {
		t.Fatal(err)
	}
	b := membus.NewBus(testLog)
	agent := newFakeAgent()
	if err := appagent.NewInProcessBridge(b, cfg, appagent.NewLocalRunner(agent), testLog).Start(ctx); err != nil {
		t.Fatal(err)
	}
	deps, err := bootstrap.BootstrapConsole(ctx, b, bootstrap.ConsoleInput{
		Cfg: cfg, ServerID: ownServer, Keys: recoverykeys.New(cfg.GetAgentDataDir()), Log: testLog,
		Vars: func() (sharedvars.Snapshot, error) { return sharedvars.Snapshot{}, nil },
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		eventually(t, func() bool { // closed before its folder goes
			_, err := deps.UserService.CountUsers(context.Background())
			return err != nil
		})
	})
	_, hash := newRecoveryKey(t, deps, "env")
	session, _, err := deps.Console.Sessions.SignIn(ctx, hash, "test")
	if err != nil {
		t.Fatal(err)
	}
	return &consoleEnv{ctx: ctx, cfg: cfg, bus: b, deps: deps, agent: agent, session: session,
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
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":{"keys_left":1}`) {
		t.Errorf("sign-in = %d %s", rec.Code, rec.Body)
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

	var mu sync.Mutex
	results := map[string]model.Notification{}
	ch := e.deps.NotificationManager.AddChannel(e.deps.Console.UserID)
	defer e.deps.NotificationManager.RemoveChannel(e.deps.Console.UserID, ch)
	go func() {
		for raw := range ch {
			var n model.Notification
			if json.Unmarshal([]byte(raw), &n) == nil && n.Ref != "" {
				mu.Lock()
				results[n.Ref] = n
				mu.Unlock()
			}
		}
	}()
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
		var n model.Notification
		eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			var ok bool
			n, ok = results[out.Data.RequestID]
			return ok
		})
		if n.Error != "" {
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
	for _, typ := range []command.Type{command.TypeVarsSync, command.TypeVarsReload, command.TypeTunnelSet} {
		if n := len(e.agent.seen(typ)); n != 0 {
			t.Errorf("%d %s sent from the local side", n, typ)
		}
	}
}
