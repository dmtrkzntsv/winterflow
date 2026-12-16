package contract_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"winterflow/internal/app/web/handler/server"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/bus"
)

// seedFeatures records that serverID's agent serves app commands and
// settings, as its capabilities report would (a later report replaces it).
func (e *env) seedFeatures(t *testing.T, serverID string) {
	t.Helper()
	if _, err := e.deps.ServerRepository.SaveCapabilities(e.dbCtx(t), serverID, nil,
		map[string]bool{command.FeatureExec: true, command.FeatureSettings: true}); err != nil {
		t.Fatal(err)
	}
}

func TestAppCommandRoutes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)

	t.Run("an agent without the feature is told to update", func(t *testing.T) {
		r := owner.post(t, "/api/v1/app/exec/run", map[string]any{"server_id": sid, "app_id": anApp, "run_id": aRun, "command": "migrate"}).
			expect(t, http.StatusBadRequest)
		if !strings.Contains(string(r.Body), "update the server's agent") {
			t.Fatalf("body = %s", r.Body)
		}
		if n := len(e.agent.seen(command.TypeAppExec)); n != 0 {
			t.Fatalf("%d app.exec reached the agent", n)
		}
	})
	e.seedFeatures(t, sid)

	t.Run("run starts a run named after the caller", func(t *testing.T) {
		var run command.Run
		owner.succeed(t, post("/api/v1/app/exec/run", map[string]any{"server_id": sid, "app_id": anApp, "run_id": aRun,
			"command": "migrate", "params": map[string]string{"step": "1"}, "started_by": "mcp:forged"}), &run)
		if run.RunID != aRun || run.Status != command.RunRunning || run.StartedBy != "ui:owner@example.test" {
			t.Fatalf("run = %+v", run)
		}
		got := e.agent.seen(command.TypeAppExec)
		in := decode[command.ExecRequest](got[len(got)-1].Payload)
		if in.StartedBy != "ui:owner@example.test" || in.Command != "migrate" || in.Params["step"] != "1" {
			t.Fatalf("the agent got %+v", in)
		}
	})
	t.Run("get-run reads output from an offset", func(t *testing.T) {
		var got command.ExecGetResponse
		owner.succeed(t, post("/api/v1/app/exec/get-run", map[string]any{"server_id": sid, "app_id": anApp, "run_id": aRun, "offset": 4}), &got)
		if got.Output != "migrated\n" || got.NextOffset != 13 || got.Run.RunID != aRun {
			t.Fatalf("get-run = %+v", got)
		}
	})
	t.Run("stop-run answers the stopped record", func(t *testing.T) {
		var run command.Run
		owner.succeed(t, post("/api/v1/app/exec/stop-run", map[string]any{"server_id": sid, "app_id": anApp, "run_id": aRun}), &run)
		if run.Status != command.RunStopped || run.EndedAt == nil {
			t.Fatalf("stop-run = %+v", run)
		}
	})
	t.Run("get-runs lists the app's runs and limits", func(t *testing.T) {
		var list command.ExecListResponse
		owner.succeed(t, get("/api/v1/app/exec/get-runs", aq(sid)), &list)
		if len(list.Runs) != 1 || list.Limits != command.DefaultExecSettings() || list.RunningApp != 1 {
			t.Fatalf("get-runs = %+v", list)
		}
	})
	t.Run("an invalid run id is refused before the agent", func(t *testing.T) {
		n := len(e.agent.seen(command.TypeExecStop))
		owner.post(t, "/api/v1/app/exec/stop-run", map[string]any{"server_id": sid, "app_id": anApp, "run_id": "../x"}).
			expect(t, http.StatusBadRequest)
		if len(e.agent.seen(command.TypeExecStop)) != n {
			t.Fatal("an invalid stop reached the agent")
		}
	})
}

func TestServerSettingsRoutes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)

	read := func() (server.GetSettingsResponse, map[string]json.RawMessage) {
		var out server.GetSettingsResponse
		var raw map[string]json.RawMessage
		r := owner.get(t, "/api/v1/server/get-settings", sq(sid)).expect(t, http.StatusOK)
		r.data(t, &out)
		r.data(t, &raw)
		return out, raw
	}
	t.Run("before any report: the defaults, updated_at null", func(t *testing.T) {
		n := e.agent.count()
		got, raw := read()
		if got.Settings.Exec != command.DefaultExecSettings() || string(raw["updated_at"]) != "null" {
			t.Fatalf("settings = %+v, updated_at %s", got, raw["updated_at"])
		}
		if e.agent.count() != n {
			t.Fatal("get-settings asked the agent")
		}
	})
	t.Run("an agent coming online reports its features and fills the copy", func(t *testing.T) {
		e.publishEvent(t, bus.EventMessage{ServerID: sid, Kind: bus.EventCapabilities,
			Payload: []byte(`{"capabilities":{},"features":{"exec":true,"settings":true}}`)})
		eventually(t, func() bool {
			got, _ := read()
			return got.UpdatedAt != nil
		})
		if len(e.agent.seen(command.TypeSettingsGet)) == 0 {
			t.Fatal("the copy was filled without settings.get")
		}
	})
	t.Run("update-settings saves on the agent and the copy follows", func(t *testing.T) {
		limits := map[string]any{"timeout_seconds": 600, "output_bytes": 2 << 20, "per_app": 3, "per_server": 20}
		var res command.SettingsResponse
		owner.succeed(t, post("/api/v1/server/update-settings", map[string]any{"server_id": sid, "exec": limits}), &res)
		want := command.ExecSettings{TimeoutSeconds: 600, OutputBytes: 2 << 20, PerApp: 3, PerServer: 20}
		if res.Settings.Exec != want {
			t.Fatalf("result = %+v", res)
		}
		got, _ := read()
		if got.Settings.Exec != want || got.UpdatedAt == nil {
			t.Fatalf("copy = %+v", got)
		}
	})
	t.Run("the agent's warning reaches the caller", func(t *testing.T) {
		clamped := command.Settings{Exec: command.ExecSettings{TimeoutSeconds: 900, OutputBytes: 1 << 20, PerApp: 4, PerServer: 50}}
		e.agent.on(command.TypeSettingsSave, func(json.RawMessage) reply {
			return reply{Payload: command.SettingsResponse{Settings: clamped, Warning: "per_server clamped to 50"}}
		})
		var res command.SettingsResponse
		owner.succeed(t, post("/api/v1/server/update-settings", map[string]any{"server_id": sid, "exec": execLimits}), &res)
		if res.Warning != "per_server clamped to 50" || res.Settings != clamped {
			t.Fatalf("result = %+v", res)
		}
		if got, _ := read(); got.Settings != clamped {
			t.Fatalf("copy = %+v, want the agent's answer", got)
		}
	})
	t.Run("invalid limits are a 400", func(t *testing.T) {
		owner.post(t, "/api/v1/server/update-settings", map[string]any{"server_id": sid,
			"exec": map[string]any{"timeout_seconds": 300, "output_bytes": 1 << 20, "per_app": 0, "per_server": 50}}).
			expect(t, http.StatusBadRequest)
	})
}
