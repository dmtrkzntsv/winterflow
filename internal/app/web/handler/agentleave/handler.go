// Package agentleave serves the public route by which an agent takes its
// server out of the cloud: it signs the request with its certificate key.
package agentleave

import (
	"context"
	"errors"
	"net/http"
	"time"

	"winterflow/internal/app/web/util"
	"winterflow/internal/domain/usecase/agentauth"
	"winterflow/pkg/agentsig"
	"winterflow/pkg/logger"
)

const (
	// maxBody bounds the request body.
	maxBody = 4 << 10
	// maxField bounds server_id and nonce.
	maxField = 128
	// leaveTimeout bounds the database work.
	leaveTimeout = 10 * time.Second
)

// Leaver is the slice of *agentleave.UseCase the route uses.
type Leaver interface {
	Disconnect(ctx context.Context, serverID string, ts int64, nonce, sig string) error
}

type Handler struct {
	uc  Leaver
	log *logger.Logger
}

type Deps struct {
	Logger *logger.Logger
	Leaver Leaver
}

func NewHandler(d *Deps) *Handler { return &Handler{uc: d.Leaver, log: d.Logger} }

// LeaveRequest is the body of POST /api/v1/agent/disconnect; the
// signature over it rides the X-Winterflow-Signature header. Timestamp is
// Unix seconds.
type LeaveRequest struct {
	ServerID  string `json:"server_id"`
	Timestamp int64  `json:"timestamp"`
	Nonce     string `json:"nonce"`
}

// Disconnect handles POST /api/v1/agent/disconnect.
func (h *Handler) Disconnect(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	req, ok := util.DecodeBody[LeaveRequest](w, r)
	if !ok {
		return
	}
	if req.ServerID == "" || req.Nonce == "" || len(req.ServerID) > maxField || len(req.Nonce) > maxField {
		util.Error(w, "server_id and nonce are required (at most 128 bytes each)", nil)
		return
	}
	sig := r.Header.Get(agentsig.Header)
	if sig == "" {
		util.ErrorStatus(w, http.StatusUnauthorized, "missing signature")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), leaveTimeout)
	defer cancel()
	err := h.uc.Disconnect(ctx, req.ServerID, req.Timestamp, req.Nonce, sig)
	switch {
	case err == nil:
		util.Success(w, "ok", nil)
	case errors.Is(err, agentauth.ErrUnauthorized):
		util.ErrorStatus(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, agentauth.ErrStaleRequest):
		util.Error(w, err.Error(), nil)
	default:
		h.log.Error("failed to disconnect the server", "error", err, "server_id", req.ServerID)
		util.ErrorStatus(w, http.StatusInternalServerError, "failed to disconnect the server")
	}
}
