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
			Description: "`updated_at` is when the agent last reported its settings; null (with the defaults) when it never did.",
			Query:       api.ServerQuery{}, Response: GetSettingsResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusForbidden},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/server/update-settings", Handler: h.UpdateSettings, Auth: api.User,
			Summary: "Save a server's agent settings", Tag: "server",
			Description: "`exec` replaces the app command limits as a whole. The result is the agent's whole settings file. " +
				"A value out of range fails the save and changes nothing (only the agent's own read of a hand-edited file " +
				"clamps values, with a `warning`). A server whose agent does not serve settings is a 400.",
			Request: UpdateSettingsRequest{}, Accepted: true, Result: command.SettingsResponse{},
			Errors: []int{http.StatusBadRequest, http.StatusForbidden},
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
