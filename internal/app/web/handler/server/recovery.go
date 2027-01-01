package server

import (
	"context"
	"errors"
	"net/http"

	"winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// RecoveryKeys sends a server's agent the recovery key commands
// (*appuc.UseCase).
type RecoveryKeys interface {
	ListRecoveryKeys(ctx context.Context, userID, serverID string) (string, error)
	CreateRecoveryKey(ctx context.Context, userID, serverID string, req command.RecoveryCreateRequest) (string, error)
	DeleteRecoveryKey(ctx context.Context, userID, serverID, id string) (string, error)
}

// CreateRecoveryKeyRequest is the body of POST
// /api/v1/server/create-recovery-key. It has no made_by: the API sets it.
type CreateRecoveryKeyRequest struct {
	ServerID string `json:"server_id"`
	// ID is the client's, so a request sent again makes no second key.
	ID    string `json:"id"`
	Label string `json:"label"`
	Hash  string `json:"hash"` // never logged, never in an answer
}

// DeleteRecoveryKeyRequest is the body of POST
// /api/v1/server/delete-recovery-key.
type DeleteRecoveryKeyRequest struct {
	ServerID string `json:"server_id"`
	ID       string `json:"id"`
}

// GetRecoveryKeys asks the agent for its recovery keys.
func (h *Handler) GetRecoveryKeys(w http.ResponseWriter, r *http.Request) {
	h.dispatchRecovery(w, r, r.URL.Query().Get("server_id"), "list the recovery keys",
		func(userID, serverID string) (string, error) {
			return h.recovery.ListRecoveryKeys(r.Context(), userID, serverID)
		})
}

// CreateRecoveryKey has the agent store the hash of a key the browser made.
func (h *Handler) CreateRecoveryKey(w http.ResponseWriter, r *http.Request) {
	req, ok := util.DecodeBody[CreateRecoveryKeyRequest](w, r)
	if !ok {
		return
	}
	h.dispatchRecovery(w, r, req.ServerID, "create the recovery key", func(userID, serverID string) (string, error) {
		madeBy, err := h.emailOrID(r.Context(), userID)
		if err != nil {
			return "", err
		}
		return h.recovery.CreateRecoveryKey(r.Context(), userID, serverID, command.RecoveryCreateRequest{
			ID: req.ID, Label: req.Label, Hash: req.Hash, MadeBy: madeBy,
		})
	})
}

// DeleteRecoveryKey has the agent forget a key.
func (h *Handler) DeleteRecoveryKey(w http.ResponseWriter, r *http.Request) {
	req, ok := util.DecodeBody[DeleteRecoveryKeyRequest](w, r)
	if !ok {
		return
	}
	h.dispatchRecovery(w, r, req.ServerID, "delete the recovery key", func(userID, serverID string) (string, error) {
		return h.recovery.DeleteRecoveryKey(r.Context(), userID, serverID, req.ID)
	})
}

// dispatchRecovery checks the caller's access to the server and answers 202
// for what send sent. A 400 means nothing was sent; any other failure is a
// 503, since the command may have gone out before it.
func (h *Handler) dispatchRecovery(w http.ResponseWriter, r *http.Request, serverID, what string, send func(userID, serverID string) (string, error)) {
	serverID, ok := h.ownedServer(w, r, serverID)
	if !ok {
		return
	}
	userID, ok := util.RequireUser(w, r)
	if !ok {
		return
	}
	if h.recovery == nil {
		util.Error(w, "recovery keys unavailable", nil)
		return
	}
	reqID, err := send(userID, serverID)
	if errors.Is(err, model.ErrRejected) {
		util.Error(w, err.Error(), nil)
		return
	}
	if err != nil {
		h.log.Error(what, "error", err, "server_id", serverID)
		util.ErrorStatus(w, http.StatusServiceUnavailable, "failed to "+what)
		return
	}
	util.Accepted(w, what+" dispatched", accepted{RequestID: reqID})
}

// emailOrID names the user: by email, or by id for an account without a
// password, which has no email of its own.
func (h *Handler) emailOrID(ctx context.Context, userID string) (string, error) {
	creds, err := h.users.GetCredentials(ctx, userID)
	if err != nil && !errors.Is(err, model.ErrorUserNotFound) {
		return "", err
	}
	if creds.Email == "" {
		return userID, nil
	}
	return creds.Email, nil
}
