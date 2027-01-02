package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentruntime "winterflow/internal/app/agent/runtime"
	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/config"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

// consoleEnv is a connected server's agent with a local UI that tries again
// soon.
type consoleEnv struct {
	serveEnv
	t     *testing.T
	ctx   context.Context
	rt    *agentruntime.Runtime
	ui    *console
	port  string
	logs  *lockedBuffer
	done  <-chan struct{}
	cloud *cloudStream
}

func newConsoleEnv(t *testing.T, env map[string]string) *consoleEnv {
	t.Helper()
	port := freePort(t)
	all := map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": port, "WEB_LISTEN_ADDR": "127.0.0.1"}
	for name, value := range env {
		all[name] = value
	}
	e := &consoleEnv{serveEnv: newServeEnv(t, all), t: t, port: port, logs: &lockedBuffer{}, cloud: &cloudStream{}}
	ctx, cancel := context.WithCancel(context.Background())
	e.ctx = ctx
	log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(e.logs, nil))}
	cfg := config.NewServerConfig("connected")
	e.rt, e.ui = newConnected(ctx, cfg, e.cloud.send, log)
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
			if err := os.Chmod(e.dir, 0o500); err != nil {
				t.Fatal(err)
			}
			repair := func() { _ = os.Chmod(e.dir, 0o755) }
			t.Cleanup(repair)
			return repair
		}, "its database can't be used: "},
		"unwritable certificate folder": {nil, func(t *testing.T, e *consoleEnv) func() {
			certs := filepath.Join(e.dir, "certs")
			// The agent, which runs already, may make the folder again for its
			// mark of the apps folder; not once the file is there.
			e.waitFor("a file in place of the folder", func() bool {
				_ = os.RemoveAll(certs)
				return os.WriteFile(certs, []byte("a file"), 0o600) == nil
			})
			return func() { _ = os.Remove(certs) }
		}, "its certificate can't be used: "},
		"failed migration": {nil, func(t *testing.T, e *consoleEnv) func() {
			conn, err := sqlite.Open(context.Background(), sqlite.Scheme+e.database())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.Exec(`CREATE TABLE users (x)`); err != nil {
				t.Fatal(err)
			}
			return func() { _ = localdb.Remove(e.database()) }
		}, "its database can't be used: "},
		"no server id":    {map[string]string{"AGENT_ID": ""}, nil, "Check that the disk with its data is mounted. If it is, connect the server to Winterflow cloud again"},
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
			// The problem goes just after the UI says that it runs.
			e.waitFor("the local UI, without a restart", func() bool { return e.info().Enabled && e.problem("console.running") == "" })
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
			if _, err := os.Stat(e.database()); !errors.Is(err, fs.ErrNotExist) {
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

// panicking is an agent in which one type of command panics, until it is fixed.
// The local API sends others of its own accord, for the settings say.
type panicking struct {
	typ   command.Type
	fixed atomic.Bool
	calls atomic.Int32
}

func (p *panicking) Dispatch(_ context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	if command.Type(req.Type) != p.typ {
		return &proto.ResponseEnvelope{Base: &proto.BaseResponse{}}
	}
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
			agent := &panicking{typ: typ}
			e.ui.agent = agent
			send := func(a *consoleAPI) {
				if _, err := a.deps.CommandDispatcher.Dispatch(e.ctx, port.DispatchInput{AgentID: "srv-1", Type: typ}); err != nil {
					t.Fatal(err)
				}
			}
			e.start()
			e.waitFor("the local UI", func() bool { return e.info().Enabled })
			first := e.current()
			session, err := keySession(e.ctx, first.deps)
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
			second := e.current()
			if second == first {
				t.Fatal("the old one goes on")
			}
			if _, err := second.deps.Console.Sessions.Authenticate(e.ctx, session); err != nil {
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

// current is the API that runs, nil for none.
func (e *consoleEnv) current() *consoleAPI {
	e.ui.mu.Lock()
	defer e.ui.mu.Unlock()
	return e.ui.api
}

// keptOpen is a connection to the local UI that made a request and is open
// still. It answers a wait for its end.
func (e *consoleEnv) keptOpen() (ended func()) {
	e.t.Helper()
	conn, err := net.Dial("tcp", "127.0.0.1:"+e.port)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { conn.Close() })
	_, _ = io.WriteString(conn, "GET /_/health HTTP/1.1\r\nHost: x\r\n\r\n")
	r := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.Close {
		e.t.Fatalf("answer = %v, %v", resp, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return func() {
		e.t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second)) // less than an idle one has
		if _, err := r.ReadByte(); errors.Is(err, os.ErrDeadlineExceeded) {
			e.t.Error("a connection to the API that ended is still open")
		}
	}
}

// After a panic nothing is left that answers from the closed database, wherever
// it was.
func TestConsolePanicClosesConnections(t *testing.T) {
	t.Run("in a command", func(t *testing.T) {
		e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
		e.ui.agent = &panicking{typ: command.TypeAppsList}
		e.start()
		e.waitFor("the local UI", func() bool { return e.info().Enabled })
		ended := e.keptOpen()
		if _, err := e.current().deps.CommandDispatcher.Dispatch(e.ctx, port.DispatchInput{AgentID: "srv-1", Type: command.TypeAppsList}); err != nil {
			t.Fatal(err)
		}
		ended()
	})
	t.Run("while it listens again", func(t *testing.T) {
		e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
		opened := make(chan net.Listener, 1)
		var calls atomic.Int32
		e.ui.listen = func(network, addr string) (net.Listener, error) {
			if calls.Add(1) > 1 {
				panic("bug")
			}
			l, err := net.Listen(network, addr)
			opened <- l
			return l, err
		}
		e.start()
		e.waitFor("the local UI", func() bool { return e.info().Enabled })
		ended := e.keptOpen()
		(<-opened).Close()
		ended()
	})
}

// slowAgent has a command that takes until it is let go.
type slowAgent struct {
	began chan context.Context
	letGo chan struct{}
	done  chan struct{}
	later atomic.Int32
}

func (s *slowAgent) Dispatch(ctx context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	if command.Type(req.Type) == command.TypeAppDelete {
		s.began <- ctx
		<-s.letGo
		defer close(s.done)
	} else if command.Type(req.Type) != command.TypeSettingsGet { // the API's own
		s.later.Add(1)
	}
	return &proto.ResponseEnvelope{RequestId: req.RequestId, Base: &proto.BaseResponse{}}
}

// A command that runs when the local UI breaks goes on to its end, under the
// agent's context, and its late answer disturbs neither the old API nor the new.
func TestConsolePanicLeavesCommandsAlone(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	agent := &slowAgent{began: make(chan context.Context, 1), letGo: make(chan struct{}), done: make(chan struct{})}
	e.ui.agent = agent
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	first := e.current()
	send := func(a *consoleAPI, typ command.Type, answer func(port.CommandResult)) {
		t.Helper()
		if _, err := a.deps.CommandDispatcher.Dispatch(e.ctx, port.DispatchInput{AgentID: "srv-1", Type: typ, OnResult: answer}); err != nil {
			t.Fatal(err)
		}
	}
	send(first, command.TypeAppDelete, func(port.CommandResult) { t.Error("the API that ended got an answer") })
	ctx := <-agent.began
	guard.Go(first.ctx, func() { panic("bug elsewhere") })
	e.waitFor("a new local UI", func() bool { a := e.current(); return a != nil && a != first && e.info().Enabled })
	if first.ctx.Err() == nil || ctx.Err() != nil {
		t.Errorf("the API's context: %v, the command's: %v; want only the first ended", first.ctx.Err(), ctx.Err())
	}
	// The new one does not wait for the old one's command.
	answered := make(chan struct{})
	n := agent.later.Load()
	send(e.current(), command.TypeVolumeList, func(port.CommandResult) { close(answered) })
	select {
	case <-answered:
	case <-time.After(30 * time.Second):
		t.Fatal("the new API's commands wait")
	}
	if agent.later.Load() == n {
		t.Error("the agent did not get the new API's command")
	}
	second := e.current()
	close(agent.letGo)
	<-agent.done
	time.Sleep(50 * time.Millisecond) // its answer is sent
	if e.current() != second || strings.Count(e.logs.String(), "the local UI panicked") != 1 {
		t.Errorf("the late answer did harm:\n%s", e.logs.String())
	}
}

// What was still waiting when the local UI ended is not started, and the agent's
// own end reaches what runs.
func TestOnAgent(t *testing.T) {
	agentCtx, stopAgent := context.WithCancel(context.Background())
	uiCtx, stopUI := context.WithCancel(agentCtx)
	agent := &slowAgent{began: make(chan context.Context, 1), letGo: make(chan struct{}), done: make(chan struct{})}
	close(agent.letGo)
	on := onAgent{ctx: agentCtx, agent: agent}
	on.Dispatch(uiCtx, &proto.RequestEnvelope{Type: string(command.TypeAppDelete)})
	ctx := <-agent.began
	stopUI()
	if ctx.Err() != nil {
		t.Error("the command ends with the UI")
	}
	resp := on.Dispatch(uiCtx, &proto.RequestEnvelope{RequestId: "r-1", Type: string(command.TypeVolumeList)})
	if agent.later.Load() != 0 || resp.RequestId != "r-1" || resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SERVER_ERROR {
		t.Errorf("started %d after the UI's end, answer %v", agent.later.Load(), resp)
	}
	stopAgent()
	if ctx.Err() == nil {
		t.Error("the command does not end with the agent")
	}
}

// Only a panic needs two good hours before the next failure counts as the first.
func TestSteady(t *testing.T) {
	other := errors.New("the port is taken")
	for _, tt := range []struct {
		ran  time.Duration
		err  error
		want bool
	}{
		{30 * time.Second, other, false}, {2 * time.Minute, other, true},
		{2 * time.Minute, errConsoleBug, false}, {119 * time.Minute, errConsoleBug, false}, {3 * time.Hour, errConsoleBug, true},
	} {
		if got := steady(tt.ran, tt.err); got != tt.want {
			t.Errorf("%s, then %v: %v, want %v", tt.ran, tt.err, got, tt.want)
		}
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

// keySession signs in with a new recovery key.
func keySession(ctx context.Context, deps *bootstrap.Deps) (string, error) {
	hash := strings.Repeat("0", 64)
	if err := deps.Console.Keys.Create(recoverykeys.Key{ID: "test", Hash: hash}); err != nil {
		return "", err
	}
	raw, _, err := deps.Console.Sessions.SignIn(ctx, hash, "test")
	return raw, err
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
	session, err := keySession(e.ctx, deps)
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

// The rules the cloud sent are those of the local UI, or it would raise no alert.
func TestConsoleHasTheCloudsAlertRules(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	rule := command.AlertRuleCopy{ID: "00000000-0000-7000-8000-000000000051", TargetKind: alert.TargetServer, Metric: alert.MetricCPU,
		Threshold: 90, DurationMinutes: 5, Enabled: true, CreatedAt: time.Now()}
	if _, err := e.rt.AlertRules.Apply(command.AlertsSyncRequest{Revision: 1, ServerID: "srv-1", Rules: []command.AlertRuleCopy{rule}}); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.waitFor("the local UI", func() bool { return e.current() != nil })
	rules := e.current().deps.AlertRepository
	org, err := rules.ServerOrgID(e.ctx, "srv-1")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rules.ListRules(e.ctx, org); err != nil || len(got) != 1 || got[0].ID != rule.ID {
		t.Errorf("rules %+v, %v, want the cloud's", got, err)
	}
}

// After its database was closed and opened again, the local UI raises and ends
// alerts in the open one.
func TestConsoleAlertsAfterARetry(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_PORT": "0"})
	rule := command.AlertRuleCopy{ID: "00000000-0000-7000-8000-000000000051", TargetKind: alert.TargetServer, Metric: alert.MetricCPU,
		Threshold: 90, DurationMinutes: 1, Enabled: true, CreatedAt: time.Now()}
	if _, err := e.rt.AlertRules.Apply(command.AlertsSyncRequest{Revision: 1, ServerID: "srv-1", Rules: []command.AlertRuleCopy{rule}}); err != nil {
		t.Fatal(err)
	}
	e.start()
	start := time.Now().Add(2 * time.Minute) // after the samples of this machine, which the agent reports too
	for i, cpu := range []int{97, 1, 97} {
		e.waitFor("the database", func() bool { return e.current() != nil })
		a := e.current()
		payload := fmt.Sprintf(`{"ts":%d,"server":{"cpu":%d}}`, start.Add(time.Duration(i)*time.Minute).Unix(), cpu)
		if err := e.ui.event(bus.EventServerMetrics, []byte(payload)); err != nil {
			t.Fatal(err)
		}
		org, err := a.deps.AlertRepository.ServerOrgID(e.ctx, "srv-1")
		if err != nil {
			t.Fatal(err)
		}
		e.waitFor(fmt.Sprintf("the alert at %d%%", cpu), func() bool {
			active, err := a.deps.AlertRepository.ListActive(e.ctx, org)
			firing := slices.ContainsFunc(active, func(a alert.Active) bool { return a.RuleID == rule.ID }) // not a settings problem
			return err == nil && firing == (cpu > 90)
		})
		guard.Go(a.ctx, func() { panic("bug") })
		<-a.deps.Console.Closed
		e.waitFor("a new database", func() bool { b := e.current(); return b != nil && b != a })
	}
}

// sample has the agent report one minute, and answers whether the database has
// one.
func (e *consoleEnv) sample() bool {
	e.t.Helper()
	a := e.current()
	if a == nil {
		return false
	}
	payload := fmt.Sprintf(`{"ts":%d,"server":{"cpu":1,"mem_used":1,"mem_total":2}}`, time.Now().Unix())
	if err := e.ui.event(bus.EventServerMetrics, []byte(payload)); err != nil {
		e.t.Fatal(err)
	}
	var n int
	if err := a.deps.Database.Conn.SQL.QueryRow(`SELECT count(*) FROM metric_samples`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n > 0
}

// The history is recorded whatever keeps people from the local UI, and that
// trouble is tried again without opening the database anew.
func TestRecordsWithoutTheUI(t *testing.T) {
	t.Run("TestBusyPortStillRecords", func(t *testing.T) {
		e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
		l, err := net.Listen("tcp", "127.0.0.1:"+e.port)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		e.recordsUntil("is already taken", func() { l.Close() })
	})
	t.Run("TestBrokenCertificateStillRecords", func(t *testing.T) {
		e := newConsoleEnv(t, nil)
		certs := filepath.Join(e.dir, "certs")
		e.waitFor("a file in place of the folder", func() bool {
			_ = os.RemoveAll(certs)
			return os.WriteFile(certs, []byte("a file"), 0o600) == nil
		})
		e.recordsUntil("its certificate can't be used", func() { _ = os.Remove(certs) })
	})
	t.Run("port 0", func(t *testing.T) {
		e := newConsoleEnv(t, map[string]string{"WEB_PORT": "0"})
		before := listeners(t)
		e.start()
		e.waitFor("a sample in the database", e.sample)
		if got := listeners(t); got != before || e.info().Enabled || e.problem("console.running") != "" {
			t.Errorf("%d listening sockets, were %d; %+v; %q", got, before, e.info(), e.problem("console.running"))
		}
	})
}

func (e *consoleEnv) recordsUntil(problem string, repair func()) {
	e.t.Helper()
	e.start()
	e.waitFor("the problem", func() bool { return strings.Contains(e.problem("console.running"), problem) })
	e.waitFor("a sample in the database", e.sample)
	e.answersHistory()
	a := e.current()
	repair()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	if e.current() != a {
		e.t.Error("the database was opened again")
	}
	if out, refusal := e.history(); refusal != "" || len(out.Rows) == 0 {
		e.t.Errorf("history = %+v, %q", out, refusal)
	}
}

// What breaks while the port is taken is noticed and made anew all the same.
func TestPanicWithoutTheUI(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_PORT": "0"})
	e.start()
	e.waitFor("the database", func() bool { return e.current() != nil })
	first := e.current()
	guard.Go(first.ctx, func() { panic("bug") })
	e.waitFor("a new one", func() bool { a := e.current(); return a != nil && a != first && e.sample() })
}

// Whoever asked and ended since gets nothing that it would leave behind.
func TestCopyRequestWithdrawn(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	data := filepath.Join(e.dir, "data")
	request := filepath.Join(data, serverstate.CopyRequestFile)
	for name, open := range map[string]func() (*bootstrap.Database, string){
		"a copy":  e.ui.database,
		"no copy": func() (*bootstrap.Database, string) { return nil, "It is not open." },
	} {
		write(t, request, "")
		answerCopyRequest(e.ctx, data, func() (*bootstrap.Database, string) {
			if err := os.Remove(request); err != nil {
				t.Error(err)
			}
			return open()
		}, time.Time{}, e.ui.log)
		for _, left := range []string{request, filepath.Join(data, serverstate.CopyAnswerFile), e.database() + serverstate.RehearsalSuffix} {
			if _, err := os.Lstat(left); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s: %s is there: %v", name, left, err)
			}
		}
	}
}

// Another program gets a copy of the open database, or why there is none.
func TestCopyOnRequest(t *testing.T) {
	old := copyLook
	copyLook = 5 * time.Millisecond
	t.Cleanup(func() { copyLook = old })
	e := newConsoleEnv(t, map[string]string{"WEB_TLS": "off"})
	// No database can be made while there is a folder in its place.
	if err := os.Mkdir(e.database(), 0o700); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(e.dir, "data")
	done := make(chan struct{})
	ctx, stop := context.WithCancel(e.ctx)
	t.Cleanup(func() { stop(); <-done })
	go func() {
		defer close(done)
		answerCopyRequests(ctx, copyLook, data, e.ui.database, e.ui.log)
	}()
	request, answer, copied := filepath.Join(data, serverstate.CopyRequestFile), filepath.Join(data, serverstate.CopyAnswerFile), e.database()+serverstate.RehearsalSuffix
	ask := func() {
		t.Helper()
		write(t, request, "")
		e.waitFor("the answer", func() bool { _, err := os.Lstat(request); return errors.Is(err, fs.ErrNotExist) })
	}
	e.start()
	e.waitFor("the problem", func() bool { return e.problem("console.running") != "" })
	ask()
	raw, err := os.ReadFile(answer)
	if err != nil || strings.TrimSpace(string(raw)) != e.problem("console.running") {
		t.Errorf("answer %q, %v; want the problem", raw, err)
	}
	if _, err := os.Lstat(copied); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("there is a copy: %v", err)
	}
	if err := os.Remove(e.database()); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	ask()
	if _, err := os.Lstat(answer); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the earlier answer is still there: %v", err)
	}
	if recorded(t, copied, "servers") != 1 {
		t.Error("the copy lacks the server")
	}
}
