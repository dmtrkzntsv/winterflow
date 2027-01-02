package server

import (
	"net/http"

	"winterflow/internal/app/web/api"
	"winterflow/internal/domain/command"
)

// Routes is the server handler's slice of the route table. Any org member
// may register a server; it joins the caller's org.
func (h *Handler) Routes(api.Guards) []api.Route {
	return []api.Route{
		{
			Method: http.MethodGet, Path: "/api/v1/server/get-servers", Handler: h.GetServers, Auth: api.User,
			Summary: "List the caller's servers", Tag: "server",
			Response: GetServersResponse{}, Errors: []int{http.StatusBadRequest},
		},
		{
			Method: http.MethodGet, Path: "/api/v1/server/get-servers-status", Handler: h.GetServersStatus, Auth: api.User,
			Summary: "Live liveness of the caller's servers", Tag: "server",
			Response: GetServersStatusResponse{}, Errors: []int{http.StatusBadRequest},
		},
		{
			Method: http.MethodGet, Path: "/api/v1/server/get-public-key", Handler: h.GetPublicKey, Auth: api.User,
			Summary: "The agent's public key for encrypting secrets", Tag: "server",
			Query: api.ServerQuery{}, Response: PublicKeyResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusForbidden},
		},
		{
			Method: http.MethodGet, Path: "/api/v1/server/get-settings", Handler: h.GetSettings, Auth: api.User,
			Summary: "A server's agent settings from the API's copy (no agent round-trip)", Tag: "server",
			Description: "The agent's last answer as the API stored it: the sections (one the agent never reported is absent), " +
				"`problems`, `bases` (what a save of a section sends back), and what `ingress` and `monitoring` run now " +
				"(null when never reported). `updated_at` is when the agent last reported its settings; null (with the exec " +
				"defaults) when it never did.",
			Query: api.ServerQuery{}, Response: GetSettingsResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusForbidden},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/server/update-settings", Handler: h.UpdateSettings, Auth: api.User,
			Summary: "Save a server's agent settings", Tag: "server",
			Description: "Each section given (`exec`, `backups`, `monitoring`, `ports`, `ingress`) replaces that section as a " +
				"whole, so every key of `backups`, `monitoring`, `ports` and `ingress` is required and not null, and an unknown " +
				"key or section is a 400. `bases` sends back each section's base from get-settings; the agent refuses a section " +
				"changed since. The result is the agent's whole settings with its problems. A value out of range is a 400 and " +
				"changes nothing. A server whose agent does not serve the sections given is a 400; an agent that answers a save " +
				"of the server sections without `rev` ignored them, and the result is a failure.",
			Request: UpdateSettingsRequest{}, Accepted: true, Result: command.SettingsResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusForbidden},
		},
		{
			Method: http.MethodGet, Path: "/api/v1/server/get-recovery-keys", Handler: h.GetRecoveryKeys, Auth: api.User,
			Summary: "List a connected server's recovery keys", Tag: "server",
			Description: "The one-time keys that open the server's local UI when the cloud can't be reached, without their " +
				"hashes, and where that UI is (`console`). A server whose agent does not serve recovery keys is a 400. A 503 " +
				"means the command may not have been sent.",
			Query: api.ServerQuery{}, Accepted: true, Result: command.RecoveryListResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusServiceUnavailable},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/server/create-recovery-key", Handler: h.CreateRecoveryKey, Auth: api.User,
			Summary: "Add a recovery key to a connected server", Tag: "server",
			Description: "The client makes the key and sends only `hash`, its SHA-256 as 64 lower-case hex characters. `id` is " +
				"the client's too (8 to 64 letters, digits and dashes): the same id and hash again makes no second key, the " +
				"same id with another hash is refused. `label` is one line of at most 100 bytes and may be empty. A 400 means " +
				"nothing was sent; after a 503 it may have been, so send the same request again, but " +
				"not later than that: once the key was deleted, or used and forgotten, the same request makes it work again.",
			Request: CreateRecoveryKeyRequest{}, Accepted: true, Result: command.RecoveryCreateResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusServiceUnavailable},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/server/delete-recovery-key", Handler: h.DeleteRecoveryKey, Auth: api.User,
			Summary: "Delete a connected server's recovery key", Tag: "server",
			Description: "Ends the sessions the key opened too. Sent again, the result is a failure saying that there is no " +
				"such key. A 400 means nothing was sent; after a 503 it may have been.",
			Request: DeleteRecoveryKeyRequest{}, Accepted: true, Result: command.RecoveryDeleteResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusServiceUnavailable},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/server/register", Handler: h.Register, Auth: api.User,
			Summary: "Claim a pending server by its pairing code", Tag: "server",
			Request: RegisterServerRequest{}, Response: RegisterServerResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusServiceUnavailable},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/server/delete-server", Handler: h.DeleteServer, Auth: api.User,
			Summary: "Delete a server and its data (containers on the box are left running)", Tag: "server",
			Request: DeleteServerRequest{},
			Errors:  []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict},
		},
	}
}
