package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/grpc/proto"
)

func TestDispatchExecAndSettingsRegistered(t *testing.T) {
	d := newTestDispatcher(t)
	for _, typ := range []command.Type{
		command.TypeAppExec, command.TypeExecGet, command.TypeExecStop, command.TypeExecList,
		command.TypeSettingsGet, command.TypeSettingsSave,
	} {
		if d.handlers[typ] == nil {
			t.Errorf("%s is not registered", typ)
		}
	}
}

// Without a run registry (no unix socket) the exec commands answer why;
// settings work regardless.
func TestDispatchExecUnavailableAndSettings(t *testing.T) {
	d := newTestDispatcher(t)
	resp := d.Dispatch(context.Background(), envelope(string(command.TypeExecList), []byte(`{"app_id":"app-1"}`)))
	if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || !strings.Contains(resp.Base.Detail, "unix socket") {
		t.Fatalf("exec.list without a registry: %+v", resp.Base)
	}

	resp = d.Dispatch(context.Background(), envelope(string(command.TypeSettingsSave),
		[]byte(`{"exec":{"timeout_seconds":60,"output_bytes":65536,"per_app":2,"per_server":10}}`)))
	if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		t.Fatalf("settings.save: %+v", resp.Base)
	}
	resp = d.Dispatch(context.Background(), envelope(string(command.TypeSettingsGet), []byte(`{}`)))
	if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		t.Fatalf("settings.get: %+v", resp.Base)
	}
	var got command.SettingsResponse
	if err := json.Unmarshal(resp.Payload, &got); err != nil {
		t.Fatal(err)
	}
	if got.Settings.Exec.TimeoutSeconds != 60 || got.Settings.Exec.PerApp != 2 || got.Warning != "" {
		t.Fatalf("settings.get = %+v", got)
	}
}

// Every build reports exec and settings: exec means the agent knows the
// commands, whatever its Docker endpoint.
func TestFeaturesReportExecAndSettings(t *testing.T) {
	for _, ingress := range []bool{true, false} {
		f := Features(ingress)
		if !f[command.FeatureExec] || !f[command.FeatureSettings] || f["ingress"] != ingress || !f["can_install"] {
			t.Errorf("Features(%v) = %v", ingress, f)
		}
	}
}

// exec.history: registered; without a registry an empty first page, and a
// cursor refused.
func TestDispatchExecHistory(t *testing.T) {
	d := newTestDispatcher(t)
	resp := d.Dispatch(context.Background(), envelope(string(command.TypeExecHistory), []byte(`{}`)))
	if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		t.Fatalf("exec.history: %+v", resp.Base)
	}
	var got command.ExecHistoryResponse
	if err := json.Unmarshal(resp.Payload, &got); err != nil {
		t.Fatal(err)
	}
	if got.Runs == nil || len(got.Runs) != 0 || got.Rev != (command.RunsRev{}) {
		t.Fatalf("exec.history = %+v", got)
	}
	resp = d.Dispatch(context.Background(), envelope(string(command.TypeExecHistory), []byte(`{"cursor":"abc"}`)))
	if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		t.Fatalf("exec.history with a cursor: %+v", resp.Base)
	}
}

func TestFeaturesReportExecEnv(t *testing.T) {
	if !Features(false)[command.FeatureExecEnv] {
		t.Fatal("exec_env not reported")
	}
}
