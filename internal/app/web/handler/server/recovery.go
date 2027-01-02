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

// Identities lists a user's linked provider accounts, oldest first
// (*oauthlogin.Service).
type Identities interface {
	Identities(ctx context.Context, userID string) ([]model.Identity, error)
}

// CreateRecoveryKeyRequest is the body of POST
// /api/v1/server/create-recovery-key. It has no maker: the API sets it.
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
		madeBy, err := h.keyMaker(r.Context(), userID)
		if err != nil {
			return "", err
		}
		return h.recovery.CreateRecoveryKey(r.Context(), userID, serverID, command.RecoveryCreateRequest{
			ID: req.ID, Label: req.Label, Hash: req.Hash, MadeBy: madeBy, MadeByID: userID, SessionKey: sessionKey(r),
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
// for what send sent. A 400 or a 409 means nothing was sent; any other failure
// is a 503, since the command may have gone out before it.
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
		if !errors.Is(err, model.ErrServerDisconnected) { // that one is an answer, no failure
			h.log.Error(what, "error", err, "server_id", serverID)
		}
		util.NotSent(w, err, http.StatusServiceUnavailable, "failed to "+what)
		return
	}
	util.Accepted(w, what+" dispatched", accepted{RequestID: reqID})
}

// sessionKey is the recovery key that a session of a connected server's local UI
// was opened with, as the session names it: "" anywhere else, where a session
// has no name.
func sessionKey(r *http.Request) string {
	if p, ok := util.Principal(r); ok && p.Kind == model.TokenSession {
		return p.Name
	}
	return ""
}

// keyMaker names the user who makes a key: the account's email; without a
// password it has none, and then a linked identity's. Cloudflare does not say
// whether an address is verified, so its comes last. The id is for a user with
// no address at all.
func (h *Handler) keyMaker(ctx context.Context, userID string) (string, error) {
	creds, err := h.users.GetCredentials(ctx, userID)
	if err != nil && !errors.Is(err, model.ErrorUserNotFound) {
		return "", err
	}
	if creds.Email != "" {
		return creds.Email, nil
	}
	if h.identities == nil {
		return userID, nil
	}
	linked, err := h.identities.Identities(ctx, userID)
	if err != nil {
		return "", err
	}
	name := userID
	for _, id := range linked {
		switch {
		case id.Email == "":
		case id.Provider != model.ProviderCloudflare:
			return id.Email, nil
		case name == userID:
			name = id.Email
		}
	}
	return name, nil
}
