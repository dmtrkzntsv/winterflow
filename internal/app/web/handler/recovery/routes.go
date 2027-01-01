package recovery

import (
	"net/http"

	"winterflow/internal/app/web/api"
	"winterflow/internal/app/web/middleware/authn"
)

// Path is served by the local UI of a connected server alone.
const Path = "/api/v1/auth/recover"

// Routes is the recovery handler's slice of the route table.
func (h *Handler) Routes(g api.Guards) []api.Route {
	return []api.Route{{
		Method: http.MethodPost, Path: Path, Handler: h.Recover, Auth: api.Public,
		Middleware: []api.Middleware{authn.RequireAppRequest, g.AuthLimit},
		Summary:    "Sign in to a connected server's local UI with a recovery key; sets the wf_session cookie", Tag: "auth",
		Description: "Only the local UI of a server connected to Winterflow cloud serves this, and there the cookie is the only credential; " +
			"anywhere else it is a 404. A key works once, but the server's last one until another exists. " +
			"One 401 answers every key that opens nothing. A 503 says that the keys or the sessions can't be read or written at the moment. " +
			"Must send `X-Winterflow-Request: 1` (403 without).",
		Request: RecoverRequest{}, Response: RecoverResponse{},
		Errors: []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
			http.StatusTooManyRequests, http.StatusServiceUnavailable},
	}}
}
