package agentleave

import (
	"net/http"

	"winterflow/internal/app/web/api"
)

// DisconnectPath is the agent disconnect route.
const DisconnectPath = "/api/v1/agent/disconnect"

// Routes is the agent disconnect handler's slice of the route table. The
// route is unauthenticated (the agent's signature is its credential) and
// throttled per client IP by the enrollment polling limiter. It shares the
// "enroll" tag, so standalone drops it with the enrollment routes; the server
// also mounts it only where Deps.AgentLeave is wired.
func (h *Handler) Routes(g api.Guards) []api.Route {
	return []api.Route{{
		Method: http.MethodPost, Path: DisconnectPath, Handler: h.Disconnect, Auth: api.Public,
		Middleware: []api.Middleware{g.EnrollLimit},
		Summary:    "Take the agent's server out of the cloud", Tag: "enroll",
		Description: "Signed by the agent: header `X-Winterflow-Signature` carries base64 of the ASN.1 " +
			"ECDSA signature, by the key of the server's unexpired certificate, over SHA-256 of " +
			"`\"winterflow-agent-disconnect-v1\\n\" + server_id + \"\\n\" + timestamp + \"\\n\" + nonce`. The timestamp (Unix seconds) must be " +
			"within 5 minutes of the API's clock. The server's certificate is revoked and the server takes " +
			"no command any more (409); its history stays until it is removed. What it published through " +
			"Cloudflare is taken down. A repeat answers 200 too. An unknown server and a wrong signature " +
			"answer the same 401.",
		Request: LeaveRequest{},
		Errors:  []int{http.StatusBadRequest, http.StatusUnauthorized},
	}}
}
