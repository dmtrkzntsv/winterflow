package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// Settings reads and saves a server's agent settings (*appuc.UseCase).
type Settings interface {
	CachedSettings(ctx context.Context, serverID string) (command.Settings, *time.Time, error)
	SaveSettings(ctx context.Context, userID, serverID string, req command.SettingsSaveRequest) (string, error)
}

// GetSettingsResponse is the data of GET /api/v1/server/get-settings.
type GetSettingsResponse struct {
	Settings command.Settings `json:"settings"`
	// UpdatedAt is when the agent last reported its settings; null when it
	// never did (the settings are then the defaults).
	UpdatedAt *time.Time `json:"updated_at"`
}

// UpdateSettingsRequest is the body of POST /api/v1/server/update-settings.
type UpdateSettingsRequest struct {
	ServerID string                `json:"server_id"`
	Exec     *command.ExecSettings `json:"exec"`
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
	util.Success(w, "ok", GetSettingsResponse{Settings: s, UpdatedAt: at})
}

// UpdateSettings saves the server's agent settings; the agent's answer
// (the whole file, with any warning) arrives over SSE.
func (h *Handler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	userID, ok := util.RequireUser(w, r)
	if !ok {
		return
	}
	req, ok := util.DecodeBody[UpdateSettingsRequest](w, r)
	if !ok {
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
	reqID, err := h.settings.SaveSettings(r.Context(), userID, req.ServerID, command.SettingsSaveRequest{Exec: req.Exec})
	if err != nil {
		if errors.Is(err, model.ErrRejected) {
			util.Error(w, err.Error(), nil)
			return
		}
		util.Error(w, "failed to update the settings", nil)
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
