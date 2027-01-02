// Package recovery serves signing in with a recovery key, the only way into the
// local UI of a server connected to Winterflow cloud.
package recovery

import (
	"context"
	"errors"
	"net/http"

	hauth "winterflow/internal/app/web/handler/auth"
	"winterflow/internal/app/web/middleware/authn"
	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// maxBody bounds the request: it is the one body that anybody can have decoded.
const maxBody = 4 << 10

// wrongKey answers every key that opens nothing, whatever the reason.
const wrongKey = "This recovery key does not work. Check it, or use another one: each works once."

// connectedAgain answers them while the process still has the server's earlier
// connection: a key made since may be right and opens nothing yet.
const connectedAgain = "This server was connected to Winterflow cloud again. Restart the Winterflow service on it, then sign in with a recovery key made since."

// unavailable says nothing of the key.
const unavailable = "You can't be signed in at the moment. Try again in a moment."

// keySpent comes before the command that makes another key.
const keySpent = "The sign-in failed after the recovery key was used up. Sign in with another one, or make a new one on the server: "

// Sessions signs in with a key (bootstrap.KeySessions). The error is
// recoverykeys.ErrNoKey only when there is no such key.
type Sessions interface {
	SignIn(ctx context.Context, hash, userAgent string) (raw string, left int, err error)
}

type Deps struct {
	Logger   *logger.Logger
	Cfg      *config.ServerConfig
	Sessions Sessions
	// Reconnected reports that the server was connected to the cloud again and
	// not restarted since.
	Reconnected func() bool
	// Command makes a key on the server, as it can be typed there.
	Command string
}

type Handler struct {
	log         *logger.Logger
	cfg         *config.ServerConfig
	sessions    Sessions
	reconnected func() bool
	command     string
}

func NewHandler(d *Deps) *Handler {
	return &Handler{log: d.Logger, cfg: d.Cfg, sessions: d.Sessions, reconnected: d.Reconnected, command: d.Command}
}

// refuse answers a key that opens nothing.
func (h *Handler) refuse(w http.ResponseWriter) {
	msg := wrongKey
	if h.reconnected() {
		msg = connectedAgain
	}
	webutil.ErrorStatus(w, http.StatusUnauthorized, msg)
}

// RecoverRequest is the body of POST /api/v1/auth/recover.
type RecoverRequest struct {
	// Key as typed: case, spaces and dashes don't count.
	Key string `json:"key"`
}

// RecoverResponse is the data of POST /api/v1/auth/recover.
type RecoverResponse struct {
	// KeysLeft is how many keys still open the server, the one just used
	// included when it is the last.
	KeysLeft int `json:"keys_left"`
}

// Recover signs the browser in. Neither the key nor its hash may reach a log or
// an error from here.
func (h *Handler) Recover(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	req, ok := webutil.DecodeBody[RecoverRequest](w, r)
	if !ok {
		return
	}
	hash, ok := recoverykeys.Hash(req.Key)
	if !ok {
		h.refuse(w)
		return
	}
	raw, left, err := h.sessions.SignIn(r.Context(), hash, hauth.UserAgent(r))
	switch {
	case errors.Is(err, recoverykeys.ErrNoKey):
		h.refuse(w)
		return
	case err != nil:
		h.log.Error("a sign-in with a recovery key failed", "error", err)
		msg := unavailable
		if errors.Is(err, bootstrap.ErrKeySpent) {
			msg = keySpent + h.command
		}
		webutil.ErrorStatus(w, http.StatusServiceUnavailable, msg)
		return
	}
	authn.SetSessionCookie(w, raw, authn.SecureCookies(h.cfg, r))
	webutil.Success(w, "signed in", RecoverResponse{KeysLeft: left})
}
