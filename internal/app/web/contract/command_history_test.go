package contract_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	happ "winterflow/internal/app/web/handler/app"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/crypto/cryptotest"
)

const otherApp = "00000000-0000-0000-0000-000000000002"

// publishRun puts an exec.run event of serverID on the events queue.
func (e *env) publishRun(t *testing.T, serverID string, r command.Run, seq int64) {
	t.Helper()
	payload, err := json.Marshal(command.ExecRunEvent{Run: r, Rev: command.RunsRev{Epoch: "fake-agent", Seq: seq}})
	if err != nil {
		t.Fatal(err)
	}
	e.publishEvent(t, bus.EventMessage{ServerID: serverID, Kind: bus.EventExecRun, Payload: payload})
}

// endedFakeRun is a run that exited, as an exec.run event carries it.
func endedFakeRun(appID, runID string) command.Run {
	r := fakeRun(appID, runID, "", "ui:owner@example.test", command.RunExited)
	end, code := r.StartedAt.Add(4*time.Second), 0
	r.Service, r.Argv, r.EndedAt, r.ExitCode = "web", []string{"psql", "-U", "app"}, &end, &code
	r.StartedByUser = "owner@example.test"
	r.Variables = []command.RunVariable{{Name: "MODE", Value: "fast"}, {Name: "PASS", Secret: true}}
	return r
}

func TestCommandHistoryRoutes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)
	dbtest.SeedApp(t, e.conn, anApp, sid, "shop")
	foreign := e.foreignServer(t)
	dbtest.SeedApp(t, e.conn, otherApp, foreign, "theirs")

	e.publishRun(t, sid, endedFakeRun(anApp, aRun), 2)
	e.publishRun(t, foreign, endedFakeRun(otherApp, aRun), 2)
	read := func(q url.Values) happ.RunHistoryResponse {
		var out happ.RunHistoryResponse
		owner.get(t, "/api/v1/app/exec/get-history", q).expect(t, http.StatusOK).data(t, &out)
		return out
	}
	eventually(t, func() bool { return len(read(sq(sid)).Runs) == 1 })
	var stored int
	eventually(t, func() bool {
		if err := e.conn.SQL.QueryRowContext(e.dbCtx(t), `SELECT COUNT(*) FROM command_runs`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		return stored == 2
	})

	t.Run("a server's ended runs, newest first", func(t *testing.T) {
		got := read(aq(sid))
		if len(got.Runs) != 1 || got.NextCursor != "" {
			t.Fatalf("history = %+v", got)
		}
		r := got.Runs[0]
		if r.ServerID != sid || r.AppID != anApp || r.RunID != aRun || r.Status != command.RunExited || r.ExitCode == nil ||
			r.StartedByUser != "owner@example.test" || len(r.Variables) != 2 || r.Variables[1].Value != "" {
			t.Fatalf("run = %+v", r)
		}
		if live := read(url.Values{"server_id": {sid}, "live": {"true"}}); len(live.Runs) != 0 {
			t.Fatalf("live = %+v", live)
		}
	})
	t.Run("another organization's server is refused", func(t *testing.T) {
		owner.get(t, "/api/v1/app/exec/get-history", sq(foreign)).expect(t, http.StatusForbidden)
	})
	t.Run("another organization's runs are absent", func(t *testing.T) {
		all := read(nil)
		if len(all.Runs) != 1 || all.Runs[0].ServerID != sid {
			t.Fatalf("all servers = %+v", all)
		}
		if got := read(url.Values{"app_id": {otherApp}}); len(got.Runs) != 0 {
			t.Fatalf("another org's app = %+v", got)
		}
	})
	t.Run("a bad cursor or limit is a 400", func(t *testing.T) {
		owner.do(t, call{Method: http.MethodGet, Path: "/api/v1/app/exec/get-history", Query: url.Values{"cursor": {"nope"}}, Invalid: true}).
			expect(t, http.StatusBadRequest)
		owner.do(t, call{Method: http.MethodGet, Path: "/api/v1/app/exec/get-history", Query: url.Values{"limit": {"500"}}, Invalid: true}).
			expect(t, http.StatusBadRequest)
	})
}

func TestRunWithVariables(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)
	e.seedFeatures(t, sid)
	ct := cryptotest.Ciphertext(t, "hunter2")
	body := map[string]any{"server_id": sid, "app_id": anApp, "run_id": aRun, "service": "web", "argv": []string{"tool", "{PASS}"},
		"env": []map[string]any{{"name": "MODE", "value": "fast"}, {"name": "PASS", "value": ct, "secret": true}}}

	t.Run("env on an agent without exec_env is a 400", func(t *testing.T) {
		r := owner.post(t, "/api/v1/app/exec/run", body).expect(t, http.StatusBadRequest)
		if !strings.Contains(string(r.Body), "update the server's agent") {
			t.Fatalf("body = %s", r.Body)
		}
		if n := len(e.agent.seen(command.TypeAppExec)); n != 0 {
			t.Fatalf("%d app.exec reached the agent", n)
		}
	})
	t.Run("a secret sent in the clear is a 400 that does not quote it", func(t *testing.T) {
		clear := map[string]any{"server_id": sid, "app_id": anApp, "run_id": aRun, "service": "web", "argv": []string{"env"},
			"env": []map[string]any{{"name": "PASS", "value": "clear-marker-9c1e", "secret": true}}}
		r := owner.post(t, "/api/v1/app/exec/run", clear).expect(t, http.StatusBadRequest)
		if strings.Contains(string(r.Body), "clear-marker-9c1e") {
			t.Fatalf("body = %s", r.Body)
		}
	})
	if _, err := e.deps.ServerRepository.SaveCapabilities(e.dbCtx(t), sid, nil, map[string]bool{
		command.FeatureExec: true, command.FeatureSettings: true, command.FeatureExecEnv: true,
	}); err != nil {
		t.Fatal(err)
	}
	t.Run("env reaches the agent with the caller's email", func(t *testing.T) {
		var run command.Run
		owner.succeed(t, post("/api/v1/app/exec/run", body), &run)
		got := e.agent.seen(command.TypeAppExec)
		in := decode[command.ExecRequest](got[len(got)-1].Payload)
		if len(in.Env) != 2 || in.Env[1].Value != ct || !in.Env[1].Secret || in.StartedByUser != "owner@example.test" ||
			in.StartedBy != "ui:owner@example.test" {
			t.Fatalf("the agent got %+v", in)
		}
	})
}
