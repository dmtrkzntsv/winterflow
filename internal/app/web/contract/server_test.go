package contract_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/app/web/handler/server"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/service/status"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

func TestServerRoutes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t) // the login auto-claimed the embedded server

	t.Run("liveness follows the events queue", func(t *testing.T) {
		var st server.GetServersStatusResponse
		owner.get(t, "/api/v1/server/get-servers-status", nil).expect(t, http.StatusOK).data(t, &st)
		if len(st.Servers) != 1 || st.Servers[0].Liveness != status.LivenessUnknown {
			t.Fatalf("before heartbeat: %+v", st)
		}
		e.publishEvent(t, bus.EventMessage{ServerID: sid, Kind: bus.EventServerOnline})
		eventually(t, func() bool {
			owner.get(t, "/api/v1/server/get-servers-status", nil).expect(t, http.StatusOK).data(t, &st)
			return st.Servers[0].Liveness == status.LivenessOnline
		})
	})

	t.Run("public key comes from the capability", func(t *testing.T) {
		q := url.Values{"server_id": {sid}}
		owner.get(t, "/api/v1/server/get-public-key", q).expect(t, http.StatusBadRequest)
		if _, err := e.deps.ServerRepository.SaveCapabilities(e.dbCtx(t), sid, map[string]string{"public_key": "BASE64POINT"}, nil); err != nil {
			t.Fatal(err)
		}
		var pk server.PublicKeyResponse
		owner.get(t, "/api/v1/server/get-public-key", q).expect(t, http.StatusOK).data(t, &pk)
		if pk.PublicKey != "BASE64POINT" {
			t.Fatalf("public key = %+v", pk)
		}
	})

	t.Run("register claims a pending server by code", func(t *testing.T) {
		code := e.seedPendingServer(t)
		owner.post(t, "/api/v1/server/register", server.RegisterServerRequest{Code: "ZZZZZZ"}).expect(t, http.StatusBadRequest)
		var reg server.RegisterServerResponse
		owner.post(t, "/api/v1/server/register", server.RegisterServerRequest{Code: code}).expect(t, http.StatusOK).data(t, &reg)
		var list server.GetServersResponse
		owner.get(t, "/api/v1/server/get-servers", nil).expect(t, http.StatusOK).data(t, &list)
		if len(list.Servers) != 2 {
			t.Fatalf("servers after register = %+v", list)
		}
		// Timestamps round-trip as UTC on both databases (Postgres reads
		// naive strings in the session zone).
		for _, s := range list.Servers {
			if skew := time.Since(s.CreatedAt); skew < -time.Minute || skew > time.Minute {
				t.Fatalf("created_at %s is %s away from now", s.CreatedAt, skew)
			}
		}
	})
	// No roles: a member claims a server into the shared org, and the
	// owner sees it.
	t.Run("a member registers a server", func(t *testing.T) {
		m := owner.member(t)
		var reg server.RegisterServerResponse
		m.post(t, "/api/v1/server/register", server.RegisterServerRequest{Code: e.seedPendingServer(t)}).
			expect(t, http.StatusOK).data(t, &reg)
		var list server.GetServersResponse
		owner.get(t, "/api/v1/server/get-servers", nil).expect(t, http.StatusOK).data(t, &list)
		found := false
		for _, s := range list.Servers {
			found = found || s.ID == reg.Server.ID
		}
		if !found {
			t.Fatalf("owner's servers %+v lack the member's %s", list.Servers, reg.Server.ID)
		}
	})

	t.Run("delete removes the server and refuses a foreign one", func(t *testing.T) {
		foreign := e.foreignServer(t)
		owner.post(t, "/api/v1/server/delete-server", server.DeleteServerRequest{ServerID: foreign}).expect(t, http.StatusForbidden)
		owner.post(t, "/api/v1/server/delete-server", server.DeleteServerRequest{ServerID: "00000000-0000-0000-0000-0000000000ff"}).expect(t, http.StatusForbidden)

		victim := owner.registerServer(t)
		e.publishEvent(t, bus.EventMessage{ServerID: victim, Kind: bus.EventServerOnline})
		owner.post(t, "/api/v1/server/delete-server", server.DeleteServerRequest{ServerID: victim}).expect(t, http.StatusOK)
		var list server.GetServersResponse
		owner.get(t, "/api/v1/server/get-servers", nil).expect(t, http.StatusOK).data(t, &list)
		for _, s := range list.Servers {
			if s.ID == victim {
				t.Fatalf("deleted server still listed: %+v", list.Servers)
			}
		}
		owner.get(t, "/api/v1/server/get-public-key", url.Values{"server_id": {victim}}).expect(t, http.StatusForbidden)
		// A second delete finds nothing owned.
		owner.post(t, "/api/v1/server/delete-server", server.DeleteServerRequest{ServerID: victim}).expect(t, http.StatusForbidden)
	})
}

// logBuffer is a log that several goroutines write.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRecoveryKeyRoutes(t *testing.T) {
	t.Parallel()
	var logged logBuffer
	e := newEnvLogging(t, &logger.Logger{Logger: slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	owner := e.claim(t)
	sid := owner.serverID(t)
	const create, remove = "/api/v1/server/create-recovery-key", "/api/v1/server/delete-recovery-key"
	body := func(change map[string]any) map[string]any {
		out := map[string]any{"server_id": sid, "id": aRun, "label": " my laptop ", "hash": aHash, "made_by": "somebody@example.test", "made_by_id": "u-other", "session_key": "x"}
		for k, v := range change {
			out[k] = v
		}
		return out
	}
	reached := func() int {
		return len(e.agent.seen(command.TypeRecoveryList)) + len(e.agent.seen(command.TypeRecoveryCreate)) + len(e.agent.seen(command.TypeRecoveryDelete))
	}

	calls := []call{get("/api/v1/server/get-recovery-keys", sq(sid)), post(create, body(nil)), post(remove, map[string]any{"server_id": sid, "id": aRun})}
	for _, k := range calls {
		if r := owner.do(t, k).expect(t, http.StatusBadRequest); !strings.Contains(string(r.Body), appuc.ErrAgentTooOld.Error()) {
			t.Errorf("%s without the feature: %s", k.Path, r.Body)
		}
	}
	if _, err := e.deps.ServerRepository.SaveCapabilities(e.dbCtx(t), sid, nil, map[string]bool{command.FeatureRecoveryKeys: true}); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]map[string]any{
		"no hash":         {"hash": ""},
		"upper case hash": {"hash": strings.ToUpper(aHash)},
		"short hash":      {"hash": aHash[1:]},
		"long label":      {"label": strings.Repeat("x", 101)},
		"two lines":       {"label": "a\nb"},
		"id with a path":  {"id": "../../etc/x"},
	} {
		if r := owner.post(t, create, body(change)).expect(t, http.StatusBadRequest); strings.Contains(string(r.Body), "5ec7e7") {
			t.Errorf("%s: the answer quotes the hash: %s", name, r.Body)
		}
	}
	owner.post(t, remove, map[string]any{"server_id": sid, "id": "x"}).expect(t, http.StatusBadRequest)
	if n := reached(); n != 0 {
		t.Fatalf("%d refused commands reached the agent", n)
	}

	var made command.RecoveryCreateResponse
	owner.succeed(t, post(create, body(nil)), &made)
	got := decode[command.RecoveryCreateRequest](e.agent.seen(command.TypeRecoveryCreate)[0].Payload)
	if want := (command.RecoveryCreateRequest{ID: aRun, Label: "my laptop", Hash: aHash, MadeBy: owner.email, MadeByID: owner.userID}); made.ID != aRun || got != want {
		t.Errorf("the agent got %+v, want %+v; answer %+v", got, want, made)
	}
	member := owner.member(t)
	member.succeed(t, post(create, body(nil)), nil)
	if got := decode[command.RecoveryCreateRequest](e.agent.seen(command.TypeRecoveryCreate)[1].Payload); got.MadeBy != member.email || got.MadeByID != member.userID {
		t.Errorf("made by %q, %q, want the member", got.MadeBy, got.MadeByID)
	}
	var list command.RecoveryListResponse
	owner.succeed(t, get("/api/v1/server/get-recovery-keys", sq(sid)), &list)
	if len(list.Keys) != 1 || !list.Keys[0].StillOpens {
		t.Errorf("list = %+v", list)
	}
	var gone command.RecoveryDeleteResponse
	owner.succeed(t, post(remove, map[string]any{"server_id": sid, "id": aRun}), &gone)
	if gone.ID != aRun {
		t.Errorf("deleted %+v", gone)
	}
	e.agent.fail(command.TypeRecoveryCreate, "This recovery key was already added.")
	owner.failWith(t, post(create, body(nil)), "This recovery key was already added.")

	// Only the command to the agent carries the hash.
	for _, c := range []*client{owner, member} {
		c.stream.mu.Lock()
		for _, ev := range c.stream.events {
			if strings.Contains(string(ev.Raw), "5ec7e7") {
				t.Errorf("an event carries the hash: %s", ev.Raw)
			}
		}
		c.stream.mu.Unlock()
	}
	if text := logged.String(); !strings.Contains(text, create) || strings.Contains(strings.ToLower(text), "5ec7e7") {
		t.Errorf("the log lacks the request or has the hash:\n%s", text)
	}
	var n int
	if err := e.conn.SQL.QueryRowContext(e.dbCtx(t), `SELECT COUNT(*) FROM command_results WHERE kind LIKE 'recovery.%'
		OR result LIKE '%5ec7e7%' OR error LIKE '%5ec7e7%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d stored command results (%v)", n, err)
	}
	e.agent.mu.Lock()
	defer e.agent.mu.Unlock()
	for _, c := range e.agent.calls {
		if c.Type != command.TypeRecoveryCreate && bytes.Contains(c.Payload, json.RawMessage("5ec7e7")) {
			t.Errorf("%s carries the hash", c.Type)
		}
	}
}
