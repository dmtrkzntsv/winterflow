package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/transport/bus"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/internal/infra/transport/grpc/hub"
	"winterflow/internal/infra/transport/grpc/proto"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

// cloudStream stands for the stream to the hub. It counts the events by kind;
// down, it refuses them, and with a gate it hangs until that is closed.
type cloudStream struct {
	mu    sync.Mutex
	down  bool
	gate  chan struct{}
	kinds map[bus.EventKind]int
}

func (c *cloudStream) send(kind bus.EventKind, _ []byte) error {
	c.mu.Lock()
	gate := c.gate
	c.mu.Unlock()
	if gate != nil {
		<-gate
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		return errors.New("no active stream")
	}
	if c.kinds == nil {
		c.kinds = map[bus.EventKind]int{}
	}
	c.kinds[kind]++
	return nil
}

func (c *cloudStream) count(kind bus.EventKind) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kinds[kind]
}

func (c *cloudStream) set(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

// dockerWorks has docker answer, with no containers, so the agent can report.
func (e *consoleEnv) dockerWorks() {
	e.t.Helper()
	if err := os.WriteFile(e.calls+".ok", nil, 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// reported answers whether the local API a had an apps.status event. It keeps
// that in memory, so a new one knows nothing of the last one's.
func reported(a *consoleAPI) bool {
	if a == nil {
		return false
	}
	_, ok := a.deps.StatusCache.LatestReport("srv-1", time.Now())
	return ok
}

// sendsState waits until the cloud got the events that the agent's start sends.
func (e *consoleEnv) sendsState() {
	e.t.Helper()
	for _, kind := range []bus.EventKind{bus.EventAppsStatus, bus.EventAgentSettings, bus.EventTunnelState} {
		if kind != bus.EventTunnelState || appagent.TunnelSupported(goruntime.GOARCH) {
			e.waitFor(string(kind), func() bool { return e.cloud.count(kind) > 0 })
		}
	}
	time.Sleep(200 * time.Millisecond) // what the start itself changes
}

// A local UI that starts long after the agent's reports were sent has the whole
// state at once, not with the next interval: the features, without which the API
// refuses settings and app commands, the settings and the status.
func TestConsoleGetsTheState(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	e.dockerWorks()
	e.rt.Run(e.ctx)
	e.sendsState()
	e.start()
	e.waitFor("the local UI", func() bool { return e.current() != nil })
	a := e.current()
	e.waitFor("the features", func() bool {
		ok, err := a.deps.ServerRepository.ServerHasFeature(e.ctx, "srv-1", command.FeatureRecoveryKeys)
		return err == nil && ok
	})
	e.waitFor("the status", func() bool { return reported(a) })
	e.waitFor("the settings", func() bool {
		_, _, ok, err := a.deps.ServerSettingsRepository.Get(e.ctx, "srv-1")
		return err == nil && ok
	})
}

// history is what the cloud gets when it asks for the samples, or why it gets
// none.
func (e *consoleEnv) history() (command.HistoryResponse, string) {
	e.t.Helper()
	resp := e.rt.Dispatcher.Dispatch(e.ctx, &proto.RequestEnvelope{Base: &proto.BaseMessage{AgentId: "srv-1"},
		Type: string(command.TypeHistoryList), Payload: []byte(`{"kind":"metrics"}`)})
	var out command.HistoryResponse
	if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		return out, resp.Base.Detail
	}
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		e.t.Fatal(err)
	}
	return out, ""
}

// answersHistory puts a sample into the open database and has the cloud ask for
// it: the newest two minutes are not answered yet.
func (e *consoleEnv) answersHistory() {
	e.t.Helper()
	if _, err := e.current().deps.MetricRepository.InsertSample(e.ctx, "srv-1", time.Now().Add(-5*time.Minute), metrics.Values{"cpu": 7}, nil); err != nil {
		e.t.Fatal(err)
	}
	if out, refusal := e.history(); refusal != "" || len(out.Rows) == 0 || string(out.Rows[0].Data) != `{"cpu":7}` {
		e.t.Errorf("history = %+v, %q", out, refusal)
	}
}

// The cloud can read the history whenever the database is open, with a local UI
// and without, and never from one that is closed.
func TestCloudReadsTheLocalHistory(t *testing.T) {
	for name, env := range map[string]map[string]string{"with the UI": {"WEB_TLS": "off"}, "port 0": {"WEB_PORT": "0"}} {
		t.Run(name, func(t *testing.T) {
			const none = "This server's history can't be read at the moment."
			e := newConsoleEnv(t, env)
			if _, refusal := e.history(); refusal != none {
				t.Errorf("without a database: %q", refusal)
			}
			e.start()
			e.waitFor("the database", func() bool { return e.current() != nil })
			e.answersHistory()
			for range 2 {
				a := e.current()
				guard.Go(a.ctx, func() { panic("bug") })
				<-a.deps.Console.Closed
				// Between the two, or the next one's, but not the closed one's.
				if out, refusal := e.history(); refusal != none && (refusal != "" || len(out.Rows) == 0) {
					t.Errorf("after the database was closed: %+v, %q", out, refusal)
				}
				e.waitFor("a new database", func() bool { b := e.current(); return b != nil && b != a })
				if out, refusal := e.history(); refusal != "" || len(out.Rows) == 0 {
					t.Errorf("history = %+v, %q", out, refusal)
				}
			}
		})
	}
}

// Each new local API gets the state, whatever events are under way when the one
// before it breaks, and the cloud gets its own all the time.
func TestConsoleMadeAnewBetweenEvents(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	e.dockerWorks()
	e.rt.Run(e.ctx)
	ctx, stop := context.WithCancel(e.ctx)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for ctx.Err() == nil {
			e.rt.Orchestrator.IndexChanged()
			time.Sleep(time.Millisecond)
		}
	}()
	t.Cleanup(func() { stop(); <-sent })
	e.start()
	var last *consoleAPI
	for range 3 {
		e.waitFor("a new local UI with the status", func() bool { a := e.current(); return a != last && reported(a) })
		last = e.current()
		n := e.cloud.count(bus.EventAppsStatus)
		guard.Go(last.ctx, func() { panic("bug") })
		e.waitFor("a report to the cloud", func() bool { return e.cloud.count(bus.EventAppsStatus) > n })
	}
	// And without any event of its own accord.
	stop()
	<-sent
	e.waitFor("the last one, with the status", func() bool { a := e.current(); return a != last && reported(a) })
}

// The cloud's stream is down, or takes nothing: the local UI has the state all
// the same.
func TestConsoleWithoutTheCloud(t *testing.T) {
	for name, hangs := range map[string]bool{"no stream": false, "a stream that hangs": true} {
		t.Run(name, func(t *testing.T) {
			e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
			e.dockerWorks()
			gate := make(chan struct{})
			t.Cleanup(func() { close(gate) })
			e.cloud.set(func() {
				e.cloud.down = true
				if hangs {
					e.cloud.gate = gate
				}
			})
			e.rt.Run(e.ctx)
			e.start()
			e.waitFor("the status", func() bool { return reported(e.current()) })
		})
	}
}

// WEB_PORT=0: the cloud gets the events as with a local UI, and the recording
// beside it gets them too.
func TestNoConsoleLeavesTheCloudItsEvents(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_PORT": "0"})
	e.dockerWorks()
	e.start()
	e.rt.Run(e.ctx)
	e.sendsState()
	e.waitFor("the status in the history's API", func() bool { return reported(e.current()) })
	if e.info().Enabled {
		t.Error("the local UI says that it is on")
	}
}

// brokenBus panics when something is published.
type brokenBus struct{ bus.Bus }

func (brokenBus) Publish(context.Context, string, any) error { panic("bug in the bus") }

// A panic while an event is handed to the local UI is the UI's, not the agent's:
// the UI starts anew and the events go on.
func TestConsolePanicInAnEvent(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	e.dockerWorks()
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	e.rt.Run(e.ctx)
	first := e.current()
	e.waitFor("the status", func() bool { return reported(first) })
	e.ui.mu.Lock()
	first.bus = brokenBus{first.bus}
	e.ui.mu.Unlock()
	e.rt.Orchestrator.IndexChanged()
	e.waitFor("a new local UI with the status", func() bool { a := e.current(); return a != first && reported(a) })
}

// results are the answers on the bus of the local API a.
func (e *consoleEnv) results(a *consoleAPI) <-chan bus.Message {
	e.t.Helper()
	msgs, _, err := a.bus.Subscribe(a.ctx, e.ui.cfg.GetBusResponseQueue())
	if err != nil {
		e.t.Fatal(err)
	}
	return msgs
}

// ask sends the agent a command as the local API does, and answers the result.
func (e *consoleEnv) ask(a *consoleAPI, typ command.Type, payload any) port.CommandResult {
	e.t.Helper()
	got := make(chan port.CommandResult, 1)
	if _, err := a.deps.CommandDispatcher.Dispatch(e.ctx, port.DispatchInput{AgentID: "srv-1", Type: typ, Payload: payload,
		OnResult: func(r port.CommandResult) { got <- r }}); err != nil {
		e.t.Fatal(err)
	}
	select {
	case r := <-got:
		return r
	case <-time.After(15 * time.Second):
		e.t.Fatalf("%s: no answer", typ)
		return port.CommandResult{}
	}
}

// Each side hears the answers to its own commands alone: the cloud over the
// agent's stream to a hub, the local UI on its own bus.
func TestReplyGoesToAsker(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off", "HUB_PORT": freePort(t), "HUB_PUBLIC_ADDR": "hub.example.com:50051"})
	h := newTestHub(t)
	if err := h.StartBusBridge(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.serve()
	cloudAnswers := h.subscribe(h.cfg.GetBusResponseQueue())
	agent := grpcagent.NewAgent(e.ui.log, e.ui.cfg, "srv-1")
	agent.SetDispatcher(e.rt.Dispatcher)
	ended := make(chan struct{})
	ctx, stop := context.WithCancel(e.ctx)
	go func() { defer close(ended); _ = agent.Run(ctx) }()
	t.Cleanup(func() { stop(); <-ended })

	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	e.waitFor("the stream", agent.IsStreamActive)
	a := e.current()
	localAnswers := e.results(a)

	ask := func(id string) {
		t.Helper()
		if err := h.bus.Publish(h.ctx, h.cfg.HubRequestQueue(h.cfg.GetHubID()), bus.CommandMessage{
			AgentID: "srv-1", RequestID: id, Type: string(command.TypeSettingsGet), Payload: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	// until answers what came up to the answer to id, that one included.
	until := func(answers <-chan bus.Message, id string) (got string) {
		t.Helper()
		for timeout := time.After(15 * time.Second); !strings.Contains(got, id); {
			select {
			case m := <-answers:
				got += m.Payload + "\n"
			case <-timeout:
				t.Fatalf("no answer to %s in %q", id, got)
			}
		}
		return got
	}
	ask("asked-by-the-cloud-1")
	cloud := until(cloudAnswers, "asked-by-the-cloud-1")
	if !strings.Contains(cloud, "retention_days") {
		t.Errorf("the cloud's answer: %s", cloud)
	}
	// Were the cloud's answer on the local bus, it would be there before this
	// one, and this one at the hub before the cloud's next.
	id, err := a.deps.CommandDispatcher.Dispatch(e.ctx, port.DispatchInput{AgentID: "srv-1", Type: command.TypeSettingsGet, Payload: command.SettingsGetRequest{}})
	if err != nil {
		t.Fatal(err)
	}
	if local := until(localAnswers, id); strings.Contains(local, "asked-by-the-cloud") {
		t.Errorf("the local UI got the cloud's answer: %s", local)
	}
	ask("asked-by-the-cloud-2")
	if cloud := until(cloudAnswers, "asked-by-the-cloud-2"); strings.Contains(cloud, id) {
		t.Errorf("the cloud got the local UI's answer: %s", cloud)
	}
}

// What the cloud alone may send is refused with a sentence, although the local
// API sent it, and changes nothing.
func TestConsoleCommandsAreRefused(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	for _, typ := range []command.Type{command.TypeVarsSync, command.TypeVarsReload, command.TypeTunnelSet, command.TypeAgentUpdate} {
		r := e.ask(e.current(), typ, map[string]any{"revision": 7})
		if r.Success || r.Error != "This is managed in Winterflow cloud." {
			t.Errorf("%s = %+v", typ, r)
		}
	}
	if _, err := os.Stat(filepath.Join(e.dir, "data", "vars", "snapshot.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the variables were stored: %v", err)
	}
}

// originAgent notes the context of each command but settings.get, which the
// local API sends of its own accord.
type originAgent struct{ got chan context.Context }

func (o originAgent) Dispatch(ctx context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	if command.Type(req.Type) != command.TypeSettingsGet {
		o.got <- ctx
	}
	return &proto.ResponseEnvelope{RequestId: req.RequestId, Type: req.Type, Base: &proto.BaseResponse{}}
}

// The mark is on the context that a command runs with, the agent's own, which
// outlives the UI. On the bridge's goroutine and off it.
func TestConsoleCommandsAreMarked(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	agent := originAgent{got: make(chan context.Context, 1)}
	e.ui.agent = agent
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	a := e.current()
	for _, typ := range []command.Type{command.TypeAppControl, command.TypeBackupRun} {
		if _, err := a.deps.CommandDispatcher.Dispatch(e.ctx, port.DispatchInput{AgentID: "srv-1", Type: typ}); err != nil {
			t.Fatal(err)
		}
		select {
		case ctx := <-agent.got:
			if !command.IsLocalOrigin(ctx) {
				t.Errorf("%s is not marked", typ)
			}
			if _, guarded := ctx.Deadline(); guarded || ctx.Done() != e.ctx.Done() {
				t.Errorf("%s does not run on the agent's context", typ)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("%s did not reach the agent", typ)
		}
	}
}

// allowHub lets every agent in.
type allowHub struct{}

func (allowHub) Authorize(context.Context, string, string) (bus.AgentVerdict, string, error) {
	return bus.VerdictAllowed, "", nil
}

// testHub is a real hub on the port the environment names, with a certificate
// for srv-1, and the bus between it and the cloud's API.
type testHub struct {
	*hub.Hub
	t   *testing.T
	ctx context.Context
	cfg *config.ServerConfig
	bus bus.Bus
}

func newTestHub(t *testing.T) *testHub {
	t.Helper()
	return newTestHubWith(t, allowHub{})
}

func newTestHubWith(t *testing.T, auth hub.Authorizer) *testHub {
	t.Helper()
	cfg := config.NewServerConfig("distributed")
	if _, err := cert.EnsureHubPKI(cfg.GetHubCertDir(), []string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := cert.IssueAgentCert(cfg.GetHubCertDir(), cfg.GetHubCertDir(), "srv-1"); err != nil {
		t.Fatal(err)
	}
	log := &logger.Logger{Logger: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b := membus.NewBus(log)
	h := &testHub{Hub: hub.NewHub(log, cfg, b, auth), t: t, ctx: ctx, cfg: cfg, bus: b}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
	})
	return h
}

func (h *testHub) subscribe(channel string) <-chan bus.Message {
	h.t.Helper()
	msgs, _, err := h.bus.Subscribe(h.ctx, channel)
	if err != nil {
		h.t.Fatal(err)
	}
	return msgs
}

func (h *testHub) serve() {
	h.t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:"+h.cfg.GetHubPort())
	if err != nil {
		h.t.Fatal(err)
	}
	go func() { _ = h.Serve(l) }()
}

// What the agent sent while it had no stream to a hub, it sends again as soon as
// there is one, not with the next interval of up to a minute.
func TestNewStreamGetsTheState(t *testing.T) {
	e := newServeEnv(t, map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": freePort(t),
		"WEB_LISTEN_ADDR": "127.0.0.1", "WEB_TLS": "off", "HUB_PORT": freePort(t), "HUB_PUBLIC_ADDR": "hub.example.com:50051"})
	write(t, e.calls+".ok", "")
	hb := newTestHub(t)
	events := hb.subscribe(hb.cfg.GetBusEventsQueue())
	var once sync.Once
	got := map[bus.EventKind]bool{}
	e.serveUntil(t, Agent, nil, func() bool {
		if !e.reports() {
			return false
		}
		once.Do(func() { // the first state has gone nowhere
			time.Sleep(200 * time.Millisecond)
			hb.serve()
		})
		for {
			select {
			case m := <-events:
				var ev bus.EventMessage
				if err := json.Unmarshal([]byte(m.Payload), &ev); err != nil {
					t.Fatal(err)
				}
				got[ev.Kind] = true
			default:
				return got[bus.EventAppsStatus] && got[bus.EventAgentSettings] &&
					(got[bus.EventTunnelState] || !appagent.TunnelSupported(goruntime.GOARCH))
			}
		}
	})
}
