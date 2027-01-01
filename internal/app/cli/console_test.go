package cli

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentruntime "winterflow/internal/app/agent/runtime"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// consoleEnv is a connected server's agent with a local UI that tries again
// soon.
type consoleEnv struct {
	serveEnv
	t    *testing.T
	ctx  context.Context
	rt   *agentruntime.Runtime
	ui   *console
	port string
	logs *lockedBuffer
	done <-chan struct{}
}

func newConsoleEnv(t *testing.T, env map[string]string) *consoleEnv {
	t.Helper()
	port := freePort(t)
	all := map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": port, "WEB_LISTEN_ADDR": "127.0.0.1"}
	for name, value := range env {
		all[name] = value
	}
	e := &consoleEnv{serveEnv: newServeEnv(t, all), t: t, port: port, logs: &lockedBuffer{}}
	ctx, cancel := context.WithCancel(context.Background())
	e.ctx = ctx
	log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(e.logs, nil))}
	cfg := config.NewServerConfig("connected")
	e.rt = agentruntime.New(ctx, cfg, func(bus.EventKind, []byte) error { return nil }, log)
	e.ui = newConsole(cfg, e.rt, log)
	e.ui.retry, e.ui.retryMax = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() {
		cancel()
		if e.done == nil {
			return
		}
		select {
		case <-e.done:
		case <-time.After(20 * time.Second):
			t.Error("the local UI did not end")
		}
	})
	return e
}

func (e *consoleEnv) start() { e.done = e.ui.start(e.ctx) }

func (e *consoleEnv) problem(id string) string {
	for _, p := range e.rt.Board.List() {
		if p.ID == id {
			return p.Message
		}
	}
	return ""
}

func (e *consoleEnv) waitFor(what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("%s: not in time. Problems: %+v", what, e.rt.Board.List())
		}
	}
}

// dispatch sends the agent a command as the cloud does.
func (e *consoleEnv) dispatch(typ command.Type, into any) {
	e.t.Helper()
	resp := e.rt.Dispatcher.Dispatch(e.ctx, &proto.RequestEnvelope{
		Base: &proto.BaseMessage{AgentId: "srv-1"}, Type: string(typ), Payload: []byte(`{}`)})
	if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		e.t.Fatalf("%s = %v %s", typ, resp.Base.ResponseCode, resp.Base.Detail)
	}
	if err := json.Unmarshal(resp.Payload, into); err != nil {
		e.t.Fatal(err)
	}
}

func (e *consoleEnv) info() command.ConsoleInfo {
	e.t.Helper()
	var out command.RecoveryListResponse
	e.dispatch(command.TypeRecoveryList, &out)
	return out.Console
}

func TestConsoleFailureKeepsAgent(t *testing.T) {
	for name, tt := range map[string]struct {
		env map[string]string
		// spoil runs before the UI starts and answers what puts it right, nil
		// when nothing here does.
		spoil func(t *testing.T, e *consoleEnv) (repair func())
		want  string
	}{
		"port taken": {nil, func(t *testing.T, e *consoleEnv) func() {
			l, err := net.Listen("tcp", "127.0.0.1:"+e.port)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
			return func() { l.Close() }
		}, "is already taken by another program"},
		"unwritable database folder": {nil, func(t *testing.T, e *consoleEnv) func() {
			if os.Geteuid() == 0 {
				t.Skip("root writes anywhere")
			}
			data := filepath.Join(e.dir, "data")
			if err := os.Chmod(data, 0o500); err != nil {
				t.Fatal(err)
			}
			repair := func() { _ = os.Chmod(data, 0o755) }
			t.Cleanup(repair)
			return repair
		}, "its database can't be used: "},
		"unwritable certificate folder": {nil, func(t *testing.T, e *consoleEnv) func() {
			certs := filepath.Join(e.dir, "certs")
			_ = os.RemoveAll(certs)
			write(t, certs, "a file")
			return func() { _ = os.Remove(certs) }
		}, "its certificate can't be used: "},
		"failed migration": {nil, func(t *testing.T, e *consoleEnv) func() {
			conn, err := sqlite.Open(context.Background(), sqlite.Scheme+e.console())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.Exec(`CREATE TABLE users (x)`); err != nil {
				t.Fatal(err)
			}
			return func() { _ = os.Remove(e.console()) } // as the problem says
		}, "remove console.sqlite from the agent's data folder"},
		"no server id":    {map[string]string{"AGENT_ID": ""}, nil, "this server's id is missing"},
		"no such address": {map[string]string{"WEB_LISTEN_ADDR": "secret.invalid"}, nil, "the address in WEB_LISTEN_ADDR"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newConsoleEnv(t, tt.env)
			var repair func()
			if tt.spoil != nil {
				repair = tt.spoil(t, e)
			}
			e.start()
			e.waitFor("the problem", func() bool { return e.problem("console.running") != "" })
			if got := e.problem("console.running"); !strings.Contains(got, tt.want) || !strings.HasSuffix(got, ".") {
				t.Errorf("problem = %q, want %q", got, tt.want)
			}
			if got := e.info(); got.Enabled || len(got.URLs) != 0 || got.URLs == nil {
				t.Errorf("recovery.list says of a UI that is not running: %+v", got)
			}
			var settings command.SettingsResponse
			e.dispatch(command.TypeSettingsGet, &settings)
			time.Sleep(100 * time.Millisecond) // some more attempts
			if n := strings.Count(e.logs.String(), "The local UI isn't running"); n != 1 {
				t.Errorf("logged %d times, want once:\n%s", n, e.logs)
			}
			if strings.Contains(e.logs.String(), "secret.invalid") {
				t.Error("the log quotes the address")
			}
			select {
			case <-e.done:
				t.Error("the local UI gave up")
			default:
			}
			if repair == nil {
				return
			}
			repair()
			e.waitFor("the local UI, without a restart", func() bool { return e.info().Enabled })
			if got := e.problem("console.running"); got != "" {
				t.Errorf("the problem stayed: %s", got)
			}
		})
	}
}

// Without the id the server was enrolled under there is no local UI. The one
// the agent once made for itself is not it, and none is made.
func TestNoServerID(t *testing.T) {
	for name, old := range map[string]string{"old agent-id": "made-up", "none": ""} {
		t.Run(name, func(t *testing.T) {
			e := newConsoleEnv(t, map[string]string{"AGENT_ID": ""})
			file := filepath.Join(e.dir, "data", "agent-id")
			if old != "" {
				write(t, file, old)
			}
			e.start()
			e.waitFor("the problem", func() bool { return e.problem("console.running") != "" })
			if got, err := os.ReadFile(file); string(got) != old || old == "" && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("agent-id = %q, %v; want %q", got, err, old)
			}
			if _, err := os.Stat(e.console()); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a database was made: %v", err)
			}
		})
	}
}

// recovery.list says where the UI is and which certificate it shows.
func TestConsoleInfo(t *testing.T) {
	e := newConsoleEnv(t, nil)
	if got := e.info(); got.Enabled {
		t.Errorf("on before the start: %+v", got)
	}
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	got := e.info()
	if len(got.URLs) != 1 || got.URLs[0] != "https://127.0.0.1:"+e.port {
		t.Errorf("addresses = %v", got.URLs)
	}
	conn, err := tls.Dial("tcp", "127.0.0.1:"+e.port, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sum := sha256.Sum256(conn.ConnectionState().PeerCertificates[0].Raw)
	if want := hex.EncodeToString(sum[:]); got.Fingerprint != want {
		t.Errorf("fingerprint %s, want the served %s", got.Fingerprint, want)
	}
}

// A listener that breaks is opened again, in front of the same API.
func TestConsoleListensAgain(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	opened := make(chan net.Listener, 10)
	e.ui.listen = func(network, addr string) (net.Listener, error) {
		l, err := net.Listen(network, addr)
		if err == nil {
			opened <- l
		}
		return l, err
	}
	e.start()
	first := <-opened
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	first.Close()
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("it does not listen again")
	}
	e.waitFor("the local UI, again", func() bool {
		resp, err := http.Get("http://127.0.0.1:" + e.port + "/_/health")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK && e.problem("console.running") == ""
	})
	if n := strings.Count(e.logs.String(), "Database connection established"); n != 1 {
		t.Errorf("the database was opened %d times, want once", n)
	}
}

// A bug while the local UI starts is not the agent's end, and it is tried again.
func TestConsolePanic(t *testing.T) {
	e := newConsoleEnv(t, nil)
	var fixed atomic.Bool
	e.ui.listen = func(network, addr string) (net.Listener, error) {
		if !fixed.Load() {
			panic("bug")
		}
		return net.Listen(network, addr)
	}
	e.start()
	e.waitFor("the problem", func() bool { return strings.Contains(e.problem("console.running"), "an error in Winterflow") })
	fixed.Store(true)
	e.waitFor("the local UI", func() bool { return e.info().Enabled && e.problem("console.running") == "" })
}

// panicking is an agent in which a command from the local UI panics, until it
// is fixed.
type panicking struct {
	fixed atomic.Bool
	calls atomic.Int32
}

func (p *panicking) Dispatch(context.Context, *proto.RequestEnvelope) *proto.ResponseEnvelope {
	p.calls.Add(1)
	if !p.fixed.Load() {
		panic("bug in a command")
	}
	return &proto.ResponseEnvelope{Base: &proto.BaseResponse{}}
}

// A panic on a goroutine of the running UI ends the UI as a whole, and it starts
// again with everything new. The agent goes on.
func TestConsoleRestartsAfterPanic(t *testing.T) {
	for name, typ := range map[string]command.Type{
		"on the bridge's goroutine": command.TypeAppsList,
		"on one of its own":         command.TypeProcessList,
	} {
		t.Run(name, func(t *testing.T) {
			e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
			e.ui.retry, e.ui.retryMax = 300*time.Millisecond, 300*time.Millisecond
			agent := &panicking{}
			e.ui.agent = agent
			api := func() *consoleAPI {
				e.ui.mu.Lock()
				defer e.ui.mu.Unlock()
				return e.ui.api
			}
			send := func(a *consoleAPI) {
				if _, err := a.deps.CommandDispatcher.Dispatch(e.ctx, port.DispatchInput{AgentID: "srv-1", Type: typ}); err != nil {
					t.Fatal(err)
				}
			}
			e.start()
			e.waitFor("the local UI", func() bool { return e.info().Enabled })
			first := api()
			session, err := first.deps.Authn.IssueSession(e.ctx, first.deps.Console.UserID, "test")
			if err != nil {
				t.Fatal(err)
			}
			send(first)
			e.waitFor("the problem", func() bool { return strings.Contains(e.problem("console.running"), "an error in Winterflow") })
			if e.info().Enabled {
				t.Error("recovery.list says that it runs")
			}
			if first.ctx.Err() == nil {
				t.Error("its goroutines go on")
			}
			if log := e.logs.String(); !strings.Contains(log, "bug in a command") || !strings.Contains(log, "panicking") {
				t.Errorf("the log lacks the panic or its stack:\n%s", log)
			}
			agent.fixed.Store(true)
			e.waitFor("the local UI, again", func() bool { return e.info().Enabled && e.problem("console.running") == "" })
			second := api()
			if second == first {
				t.Fatal("the old one goes on")
			}
			if _, err := second.deps.Authn.Authenticate(e.ctx, session); err != nil {
				t.Errorf("the session is gone: %v", err)
			}
			n := agent.calls.Load()
			send(second)
			e.waitFor("a command", func() bool { return agent.calls.Load() == n+1 })
			resp, err := http.Get("http://127.0.0.1:" + e.port + "/_/health")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		})
	}
}

// The listener the UI serves on has the connection limit.
func TestConsoleLimitsConnections(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	closed := 0
	for range 200 {
		conn, err := net.Dial("tcp", "127.0.0.1:"+e.port)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		if _, err := conn.Read(make([]byte, 1)); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			closed++
		}
	}
	if closed != 8 {
		t.Errorf("%d of 200 connections were closed, want 8", closed)
	}
}

func TestWaitForConsole(t *testing.T) {
	var logs lockedBuffer
	log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	waitForConsole(make(chan struct{}), 10*time.Millisecond, log)
	if !strings.Contains(logs.String(), "The local UI did not end in time.") {
		t.Errorf("log = %q", logs.String())
	}
	before := logs.String()
	ended := make(chan struct{})
	close(ended)
	waitForConsole(ended, time.Minute, log)
	if logs.String() != before {
		t.Error("it complains about one that ended")
	}
}

// What is wrong with the web variables is on the settings page, not only in the
// log.
func TestConsoleReportsWebEnv(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_PORT": "0", "API_PORT": "8081", "WEB_TLS": "maybe"})
	e.start()
	for id, want := range map[string]string{
		"env.WEB_PORT": "WEB_PORT and API_PORT are both set and differ, so WEB_PORT is used.",
		"env.WEB_TLS":  "WEB_TLS is neither on nor off, so on is used.",
	} {
		if got := e.problem(id); got != want {
			t.Errorf("%s = %q, want %q", id, got, want)
		}
	}
	t.Setenv("WEB_PORT", "misplaced-secret")
	e.ui.reportEnv()
	if got := e.problem("console.port"); got != "WEB_PORT is not a port from 0 to 65535, so 7443 is used." {
		t.Errorf("console.port = %q", got)
	}
}

// Variables that can't be read are an error, not an empty list.
func TestConsoleUnreadableVariables(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	write(t, filepath.Join(e.dir, "data", "vars", "snapshot.json"), "{not json")
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	e.ui.mu.Lock()
	deps := e.ui.api.deps
	e.ui.mu.Unlock()
	session, err := deps.Authn.IssueSession(e.ctx, deps.Console.UserID, "test")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+e.port+"/api/v1/org/list-shared-variables", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", "wf_session="+session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 400 || resp.StatusCode == http.StatusUnauthorized || !strings.Contains(string(body), "failed to read the shared variables") {
		t.Errorf("answer = %d %s", resp.StatusCode, body)
	}
}
