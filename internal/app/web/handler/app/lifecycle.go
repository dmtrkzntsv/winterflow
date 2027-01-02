package server

import (
	"errors"
	"net/http"
	"strconv"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// acceptedRequestID is the standard 202 body for fire-and-forward operations.
type acceptedRequestID struct {
	RequestID string `json:"request_id"`
}

func accepted(w http.ResponseWriter, msg, requestID string) {
	webutil.Accepted(w, msg, acceptedRequestID{RequestID: requestID})
}

// requireValidAppID answers 400 for an app id that is not a single safe path
// element (command.ValidAppID — the same rule the agent enforces). Failing
// here avoids dispatching a command that can only be refused.
func requireValidAppID(w http.ResponseWriter, appID string) bool {
	if !command.ValidAppID(appID) {
		webutil.Error(w, "invalid app_id", nil)
		return false
	}
	return true
}

// ControlAppRequest is the body of POST /api/v1/app/control-app.
type ControlAppRequest struct {
	ServerID string                `json:"server_id"`
	AppID    string                `json:"app_id"`
	Action   command.ControlAction `json:"action"`
}

// ControlApp dispatches a start/stop/restart/update action to the app's agent
// (fire-and-forward). Returns 202 + request_id; the result arrives over SSE.
func (h *Handler) ControlApp(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[ControlAppRequest](w, r)
	if !ok {
		return
	}
	if req.ServerID == "" || req.AppID == "" {
		webutil.Error(w, "server_id and app_id are required", nil)
		return
	}
	if !requireValidAppID(w, req.AppID) {
		return
	}
	switch req.Action {
	case command.ControlStart, command.ControlStop, command.ControlRestart, command.ControlUpdate:
	default:
		webutil.Error(w, "invalid action", nil)
		return
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, req.ServerID) {
		return
	}

	requestID, err := h.usecase.ControlApp(r.Context(), userID, req.ServerID, req.AppID, req.Action)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to control app")
		return
	}
	accepted(w, "control action dispatched", requestID)
}

// DeleteAppRequest is the body of POST /api/v1/app/delete-app.
type DeleteAppRequest struct {
	ServerID      string `json:"server_id"`
	AppID         string `json:"app_id"`
	DeleteVolumes bool   `json:"delete_volumes"`
	DeleteBackups bool   `json:"delete_backups"`
}

// DeleteApp dispatches an app.delete to the agent. Returns 202 + request_id.
func (h *Handler) DeleteApp(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[DeleteAppRequest](w, r)
	if !ok {
		return
	}
	if req.ServerID == "" || req.AppID == "" {
		webutil.Error(w, "server_id and app_id are required", nil)
		return
	}
	if !requireValidAppID(w, req.AppID) {
		return
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, req.ServerID) {
		return
	}

	requestID, err := h.usecase.DeleteApp(r.Context(), userID, req.ServerID, req.AppID, req.DeleteVolumes, req.DeleteBackups)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to delete app")
		return
	}
	accepted(w, "delete dispatched", requestID)
}

// RenameAppRequest is the body of POST /api/v1/app/rename-app.
type RenameAppRequest struct {
	ServerID string `json:"server_id"`
	AppID    string `json:"app_id"`
	Name     string `json:"name"`
	// Base is as in SaveAppRequest.
	Base string `json:"base,omitempty"`
}

// RenameApp dispatches an app.rename to the agent. Returns 202 + request_id.
func (h *Handler) RenameApp(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[RenameAppRequest](w, r)
	if !ok {
		return
	}
	if req.ServerID == "" || req.AppID == "" || req.Name == "" {
		webutil.Error(w, "server_id, app_id and name are required", nil)
		return
	}
	if !requireValidAppID(w, req.AppID) {
		return
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, req.ServerID) {
		return
	}

	requestID, err := h.usecase.RenameApp(r.Context(), userID, req.ServerID, req.AppID, req.Name, req.Base)
	if err != nil {
		if errors.Is(err, model.ErrConflict) {
			webutil.ErrorStatus(w, webutil.StatusFor(err), err.Error())
			return
		}
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to rename app")
		return
	}
	accepted(w, "rename dispatched", requestID)
}

// GetApp dispatches an app.get to the agent (config + revisions). Returns
// 202 + request_id; the result arrives over SSE. Query: server_id, app_id,
// optional revision.
func (h *Handler) GetApp(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	serverID := r.URL.Query().Get("server_id")
	appID := r.URL.Query().Get("app_id")
	if serverID == "" || appID == "" {
		webutil.Error(w, "server_id and app_id are required", nil)
		return
	}
	if !requireValidAppID(w, appID) {
		return
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, serverID) {
		return
	}

	requestID, err := h.usecase.GetApp(r.Context(), userID, serverID, appID)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to get app")
		return
	}
	accepted(w, "app fetch dispatched", requestID)
}

// GetRevisions dispatches an app.revisions to the agent (its git history).
// Returns 202 + request_id; the list arrives over SSE. Query: server_id, app_id.
func (h *Handler) GetRevisions(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	serverID := r.URL.Query().Get("server_id")
	appID := r.URL.Query().Get("app_id")
	if serverID == "" || appID == "" {
		webutil.Error(w, "server_id and app_id are required", nil)
		return
	}
	if !requireValidAppID(w, appID) {
		return
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, serverID) {
		return
	}

	requestID, err := h.usecase.GetRevisions(r.Context(), userID, serverID, appID)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to get revisions")
		return
	}
	accepted(w, "revisions fetch dispatched", requestID)
}

// RollbackAppRequest is the body of POST /api/v1/app/rollback-app.
type RollbackAppRequest struct {
	ServerID string `json:"server_id"`
	AppID    string `json:"app_id"`
	Hash     string `json:"hash"`
}

// RollbackApp dispatches an app.rollback: the agent restores the given commit
// as a new revision and redeploys. Returns 202 + request_id.
func (h *Handler) RollbackApp(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[RollbackAppRequest](w, r)
	if !ok {
		return
	}
	if req.ServerID == "" || req.AppID == "" || req.Hash == "" {
		webutil.Error(w, "server_id, app_id and hash are required", nil)
		return
	}
	if !requireValidAppID(w, req.AppID) {
		return
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, req.ServerID) {
		return
	}

	requestID, err := h.usecase.RollbackApp(r.Context(), userID, req.ServerID, req.AppID, req.Hash)
	if errors.Is(err, model.ErrConflict) {
		webutil.ErrorStatus(w, webutil.StatusFor(err), err.Error())
		return
	}
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to roll back app")
		return
	}
	accepted(w, "rollback dispatched", requestID)
}

// GetImageTags dispatches an image.tags to the agent (registry v2 listing
// with the agent's docker credentials). Returns 202 + request_id; the tag
// list arrives over SSE. Query: server_id, image.
func (h *Handler) GetImageTags(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	serverID := r.URL.Query().Get("server_id")
	image := r.URL.Query().Get("image")
	if serverID == "" || image == "" {
		webutil.Error(w, "server_id and image are required", nil)
		return
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, serverID) {
		return
	}

	requestID, err := h.usecase.GetImageTags(r.Context(), userID, serverID, image)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to get image tags")
		return
	}
	accepted(w, "image tags fetch dispatched", requestID)
}

// GetLogs dispatches an app.logs to the agent. Returns 202 + request_id; the
// log entries arrive over SSE. Query: server_id, app_id, optional since, tail.
func (h *Handler) GetLogs(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	serverID := r.URL.Query().Get("server_id")
	appID := r.URL.Query().Get("app_id")
	if serverID == "" || appID == "" {
		webutil.Error(w, "server_id and app_id are required", nil)
		return
	}
	if !requireValidAppID(w, appID) {
		return
	}
	var since int64
	if s := r.URL.Query().Get("since"); s != "" {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			since = v
		}
	}
	var tail int32 = 200
	if t := r.URL.Query().Get("tail"); t != "" {
		if v, err := strconv.ParseInt(t, 10, 32); err == nil {
			tail = int32(v)
		}
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, serverID) {
		return
	}

	requestID, err := h.usecase.GetLogs(r.Context(), userID, serverID, appID, since, tail)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to get logs")
		return
	}
	accepted(w, "logs fetch dispatched", requestID)
}
