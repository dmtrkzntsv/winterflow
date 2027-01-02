package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// Settings reads and saves a server's agent settings (*appuc.UseCase).
type Settings interface {
	CachedSettings(ctx context.Context, serverID string) (command.SettingsResponse, *time.Time, error)
	SaveSettings(ctx context.Context, userID, serverID string, req command.SettingsSaveRequest) (string, error)
}

// GetSettingsResponse is the data of GET /api/v1/server/get-settings: the
// agent's last answer as the API stored it.
type GetSettingsResponse struct {
	// Settings holds the sections; one the agent never reported is absent.
	Settings command.Settings `json:"settings"`
	// Problems are what is wrong with the settings or what they run.
	Problems []command.Problem `json:"problems" nullable:"false"`
	// Bases are, per section, the base a save of it sends back.
	Bases map[string]string `json:"bases" nullable:"false"`
	// Ingress is what the ingress runs now; null when never reported.
	Ingress *command.IngressStatus `json:"ingress"`
	// Monitoring is what monitoring runs now; null when never reported.
	Monitoring *command.MonitoringStatus `json:"monitoring"`
	// UpdatedAt is when the agent last reported its settings; null when it
	// never did (the settings are then the exec defaults).
	UpdatedAt *time.Time `json:"updated_at"`
}

// UpdateSettingsRequest is the body of POST /api/v1/server/update-settings:
// server_id beside the sections to save and their bases.
type UpdateSettingsRequest struct {
	ServerID string `json:"server_id"`
	command.SettingsSaveRequest
}

// UnmarshalJSON takes server_id and decodes the rest as the agent does
// (command.SettingsSaveRequest), so both refuse the same bodies.
func (r *UpdateSettingsRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("the body must be an object")
	}
	var out UpdateSettingsRequest
	if v, ok := raw["server_id"]; ok {
		if err := json.Unmarshal(v, &out.ServerID); err != nil {
			return fmt.Errorf("server_id: %w", err)
		}
		delete(raw, "server_id")
	}
	rest, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(rest, &out.SettingsSaveRequest); err != nil {
		return err
	}
	*r = out
	return nil
}

// accepted is the 202 data of a dispatched command.
type accepted struct {
	RequestID string `json:"request_id"`
}

// GetSettings answers the server's settings from the API's mirror, without
// asking the agent.
func (h *Handler) GetSettings(w http.ResponseWriter, r *http.Request) {
	serverID, ok := h.ownedServer(w, r, r.URL.Query().Get("server_id"))
	if !ok {
		return
	}
	if h.settings == nil {
		util.Error(w, "settings unavailable", nil)
		return
	}
	s, at, err := h.settings.CachedSettings(r.Context(), serverID)
	if err != nil {
		h.log.Error("read the server's settings", "error", err, "server_id", serverID)
		util.Error(w, "failed to read the settings", nil)
		return
	}
	out := GetSettingsResponse{Settings: s.Settings, Problems: s.Problems, Bases: s.Bases,
		Ingress: s.Ingress, Monitoring: s.Monitoring, UpdatedAt: at}
	if out.Problems == nil {
		out.Problems = []command.Problem{}
	}
	if out.Bases == nil {
		out.Bases = map[string]string{}
	}
	util.Success(w, "ok", out)
}

// UpdateSettings saves the server's agent settings; the agent's answer
// (the whole file, with problems and any warning) arrives over SSE. A body
// the agent would refuse is a 400 naming why; the body is never logged.
func (h *Handler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	userID, ok := util.RequireUser(w, r)
	if !ok {
		return
	}
	var req UpdateSettingsRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		util.Error(w, "invalid request body: "+err.Error(), nil)
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		util.Error(w, "invalid request body: unexpected data after the object", nil)
		return
	}
	if req.ServerID == "" {
		util.Error(w, "server_id is required", nil)
		return
	}
	if !util.RequireServerAccess(w, r, h.servers, userID, req.ServerID) {
		return
	}
	if h.settings == nil {
		util.Error(w, "settings unavailable", nil)
		return
	}
	reqID, err := h.settings.SaveSettings(r.Context(), userID, req.ServerID, req.SettingsSaveRequest)
	if err != nil {
		if errors.Is(err, model.ErrRejected) {
			util.Error(w, err.Error(), nil)
			return
		}
		util.NotSent(w, err, http.StatusBadRequest, "failed to update the settings")
		return
	}
	util.Accepted(w, "update settings dispatched", accepted{RequestID: reqID})
}

// ownedServer resolves the caller and checks serverID is theirs, writing
// 401/400/403 itself.
func (h *Handler) ownedServer(w http.ResponseWriter, r *http.Request, serverID string) (string, bool) {
	userID, ok := util.RequireUser(w, r)
	if !ok {
		return "", false
	}
	if serverID == "" {
		util.Error(w, "server_id is required", nil)
		return "", false
	}
	if !util.RequireServerAccess(w, r, h.servers, userID, serverID) {
		return "", false
	}
	return serverID, true
}
