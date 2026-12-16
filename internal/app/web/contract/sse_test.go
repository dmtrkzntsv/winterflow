package contract_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/app/web/handler/server"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/transport/bus"
)

// resultTimeout bounds awaitResult, awaitEvent and eventually. It only
// elapses on a failure: a result is normally on the stream within
// milliseconds. (Results that never arrived used to be dropped by the
// notification manager's 1-slot stream buffer, not slow CI.)
const resultTimeout = 10 * time.Second

// event is one decoded SSE notification plus its raw JSON.
type event struct {
	model.Notification
	Payload json.RawMessage `json:"payload,omitempty"`
	Raw     []byte          `json:"-"`
}

// stream buffers every event of one SSE connection.
type stream struct {
	mu     sync.Mutex
	cond   *sync.Cond
	events []event
	done   bool
}

// subscribe opens GET /api/v1/sse and returns once the server has
// subscribed the client (the handler flushes headers after AddChannel).
func (c *client) subscribe(t *testing.T) {
	t.Helper()
	if c.stream != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.e.ctx)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.e.srv.URL+"/api/v1/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	validateRequest(t, req)
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	validateResponse(t, req, resp.StatusCode, resp.Header, nil)
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("SSE status = %d", resp.StatusCode)
	}
	s := &stream{}
	s.cond = sync.NewCond(&s.mu)
	c.stream = s
	// Every event the stream carried, of any type (server_status and
	// apps_status included), must match the Notification schema.
	t.Cleanup(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, ev := range s.events {
			if err := checkSchema("Notification", ev.Raw); err != nil {
				t.Errorf("SSE event violates the spec: %v", err)
			}
		}
	})
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			raw := []byte(strings.TrimPrefix(line, "data: "))
			var ev event
			_ = json.Unmarshal(raw, &ev)
			ev.Raw = raw
			s.mu.Lock()
			s.events = append(s.events, ev)
			s.cond.Broadcast()
			s.mu.Unlock()
		}
		s.mu.Lock()
		s.done = true
		s.cond.Broadcast()
		s.mu.Unlock()
	}()
}

// awaitEvent waits for the first event of c's stream that match accepts
// and returns it. On timeout (or a closed stream) it fails, listing every
// event the stream did carry, so a lost notification is told apart from a
// late one.
func awaitEvent(t *testing.T, c *client, what string, match func(event) bool) event {
	t.Helper()
	s := c.stream
	if s == nil {
		t.Fatal("awaiting an event on a client without an SSE stream")
	}
	deadline := time.Now().Add(resultTimeout)
	timer := time.AfterFunc(resultTimeout, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer timer.Stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		for _, ev := range s.events {
			if match(ev) {
				return ev
			}
		}
		if s.done || time.Now().After(deadline) {
			received := make([]string, 0, len(s.events))
			for _, ev := range s.events {
				desc := string(ev.Type)
				if ev.Ref != "" {
					desc += "(" + ev.Ref + ")"
				}
				received = append(received, desc)
			}
			t.Fatalf("no %s within %s (stream closed: %v); received %d event(s): %v",
				what, resultTimeout, s.done, len(received), received)
		}
		s.cond.Wait()
	}
}

// awaitResult waits for the operation_result correlated to requestID,
// validates the event against the Notification schema and, on success, its
// payload against the dispatching route's x-operation-result.
func awaitResult(t *testing.T, c *client, requestID string) event {
	t.Helper()
	ev := awaitEvent(t, c, "operation_result for "+requestID, func(ev event) bool {
		return ev.Type == model.NotificationOperationResult && ev.Ref == requestID
	})
	validateSchema(t, "Notification", ev.Raw)
	if ev.Status == model.NotificationStatusSuccess {
		key := c.e.routeOfRequest(requestID)
		method, path, _ := strings.Cut(key, " ")
		rt, _, ok := routeFor(method, path)
		if !ok {
			t.Fatalf("request %s was not dispatched through client.accepted", requestID)
		}
		validateSchema(t, resultSchema(t, rt), ev.Payload)
	}
	return ev
}

// succeed dispatches k, awaits its result and requires success; the result
// payload is decoded into v when non-nil.
func (c *client) succeed(t *testing.T, k call, v any) {
	t.Helper()
	ev := awaitResult(t, c, c.accepted(t, k))
	if ev.Status != model.NotificationStatusSuccess {
		t.Fatalf("%s %s: result status %d error %q", k.Method, k.Path, ev.Status, ev.Error)
	}
	if v != nil {
		if err := json.Unmarshal(ev.Payload, v); err != nil {
			t.Fatalf("result payload: %v", err)
		}
	}
}

// failWith dispatches k and requires an error result carrying msg.
func (c *client) failWith(t *testing.T, k call, msg string) {
	t.Helper()
	ev := awaitResult(t, c, c.accepted(t, k))
	if ev.Status != model.NotificationStatusError || ev.Error != msg || len(ev.Payload) != 0 {
		t.Fatalf("%s %s: want error %q, got status %d error %q payload %s", k.Method, k.Path, msg, ev.Status, ev.Error, ev.Payload)
	}
}

// TestServerSettingsEventReachesTheOrganization: once the copy of a
// server's settings holds the rev its agent announced, every member of the
// server's organization hears of it, and nobody else.
func TestServerSettingsEventReachesTheOrganization(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)
	e.seedServerSettings(t, sid)
	member := owner.member(t)
	foreign := e.foreignServer(t)
	e.seedServerSettings(t, foreign)
	mallory := e.newClient()
	mallory.login(t, "mallory@other.test", "password")
	mallory.subscribe(t)

	// The agent answers with answer and announces its rev.
	answer := func(a command.SettingsResponse) {
		e.agent.on(command.TypeSettingsGet, func(json.RawMessage) reply { return reply{Payload: a} })
	}
	announce := func(serverID string, a command.SettingsResponse) {
		t.Helper()
		payload, err := json.Marshal(command.AgentSettingsEvent{Rev: a.Rev, Metrics: true, DiskScan: true})
		if err != nil {
			t.Fatal(err)
		}
		e.publishEvent(t, bus.EventMessage{ServerID: serverID, Kind: bus.EventAgentSettings, Payload: payload})
	}
	about := func(serverID string) func(event) bool {
		return func(ev event) bool {
			var p model.ServerSettingsPayload
			return ev.Type == model.NotificationServerSettings && json.Unmarshal(ev.Payload, &p) == nil && p.ServerID == serverID
		}
	}
	count := func(c *client, match func(event) bool) int {
		c.stream.mu.Lock()
		defer c.stream.mu.Unlock()
		n := 0
		for _, ev := range c.stream.events {
			if match(ev) {
				n++
			}
		}
		return n
	}

	// Each stream reads in order: once a stream carried a later event, an
	// earlier one sent to it is there too.
	first := command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}}.WithRev()
	answer(first)
	announce(sid, first)
	awaitEvent(t, owner, "server_settings of the owner's server", about(sid))
	awaitEvent(t, member, "server_settings of the member's server", about(sid))
	announce(foreign, first)
	awaitEvent(t, mallory, "server_settings of her server", about(foreign))
	if count(mallory, about(sid)) != 0 {
		t.Error("another organization heard of the owner's server")
	}
	second := command.SettingsResponse{Settings: command.Settings{Exec: command.ExecSettings{
		TimeoutSeconds: 60, OutputBytes: 1 << 20, PerApp: 5, PerServer: 50}}}.WithRev()
	answer(second)
	announce(sid, second)
	eventually(t, func() bool { return count(owner, about(sid)) == 2 })
	if count(owner, about(foreign)) != 0 {
		t.Error("the owner heard of another organization's server")
	}
	var got server.GetSettingsResponse
	owner.get(t, "/api/v1/server/get-settings", sq(sid)).expect(t, http.StatusOK).data(t, &got)
	if got.UpdatedAt == nil {
		t.Fatal("the copy was not stored")
	}
}
