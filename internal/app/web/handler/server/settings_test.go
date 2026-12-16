package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/pkg/logger"
)

type recordingDispatcher struct{ all []port.DispatchInput }

func (d *recordingDispatcher) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	d.all = append(d.all, in)
	return "req-1", nil
}

// withSettings wires h's settings routes over a real app usecase whose
// agents report the settings feature, with no mirror (never reported).
func withSettings(h *Handler) *recordingDispatcher {
	d := &recordingDispatcher{}
	h.settings = appuc.NewUseCase(&appuc.Deps{
		CommandDispatcher: d, Features: h.servers,
		Log: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}),
	})
	return d
}

func TestSettingsRoutesForeignServer(t *testing.T) {
	h, userID, _, _ := newEnv(t)
	d := withSettings(h)
	w := httptest.NewRecorder()
	h.GetSettings(w, authedAs(t, httptest.NewRequest("GET", "/api/v1/server/get-settings?server_id=srv-other", nil), userID))
	if w.Code != http.StatusForbidden {
		t.Fatalf("get-settings: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	body := `{"server_id":"srv-other","exec":{"timeout_seconds":300,"output_bytes":1048576,"per_app":5,"per_server":50}}`
	h.UpdateSettings(w, authedAs(t, httptest.NewRequest("POST", "/api/v1/server/update-settings", strings.NewReader(body)), userID))
	if w.Code != http.StatusForbidden {
		t.Fatalf("update-settings: %d %s", w.Code, w.Body)
	}
	if len(d.all) != 0 {
		t.Fatalf("%d dispatches for a foreign server", len(d.all))
	}
}

func TestGetSettingsBeforeAnyReport(t *testing.T) {
	h, userID, serverID, _ := newEnv(t)
	d := withSettings(h)
	w := httptest.NewRecorder()
	h.GetSettings(w, authedAs(t, httptest.NewRequest("GET", "/api/v1/server/get-settings?server_id="+serverID, nil), userID))
	if w.Code != http.StatusOK {
		t.Fatalf("get-settings: %d %s", w.Code, w.Body)
	}
	var body struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var s command.Settings
	if err := json.Unmarshal(body.Data["settings"], &s); err != nil || s.Exec != command.DefaultExecSettings() {
		t.Fatalf("settings = %s, %v", body.Data["settings"], err)
	}
	if at, ok := body.Data["updated_at"]; !ok || string(at) != "null" {
		t.Fatalf("updated_at = %q (present %v), want null", at, ok)
	}
	if len(d.all) != 0 {
		t.Fatal("get-settings asked the agent")
	}
}

func TestUpdateSettings(t *testing.T) {
	h, userID, serverID, _ := newEnv(t)
	d := withSettings(h)
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.UpdateSettings(w, authedAs(t, httptest.NewRequest("POST", "/api/v1/server/update-settings", strings.NewReader(body)), userID))
		return w
	}
	valid := `{"server_id":"` + serverID + `","exec":{"timeout_seconds":300,"output_bytes":1048576,"per_app":5,"per_server":50}}`
	// The agent did not report the settings feature yet.
	if w := post(valid); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "update the server's agent") {
		t.Fatalf("old agent: %d %s", w.Code, w.Body)
	}
	if _, err := h.servers.SaveCapabilities(context.Background(), serverID, nil, map[string]bool{command.FeatureSettings: true}); err != nil {
		t.Fatal(err)
	}
	if w := post(`{"server_id":"` + serverID + `","exec":{"timeout_seconds":300,"output_bytes":1048576,"per_app":0,"per_server":50}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("per_app 0: %d %s", w.Code, w.Body)
	}
	if len(d.all) != 0 {
		t.Fatalf("%d dispatches before a valid request", len(d.all))
	}
	if w := post(valid); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"request_id":"req-1"`) {
		t.Fatalf("valid: %d %s", w.Code, w.Body)
	}
	if len(d.all) != 1 || d.all[0].Type != command.TypeSettingsSave || d.all[0].UserID != userID {
		t.Fatalf("dispatched %+v", d.all)
	}
}
