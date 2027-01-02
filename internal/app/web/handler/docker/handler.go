// Package docker exposes HTTP handlers for Docker resources (registries,
// networks and volumes) and the host's process list. All operations are
// agent-bound: handlers validate, dispatch, and return 202 {request_id};
// results arrive over SSE.
package docker

import (
	"context"
	"net/http"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/pkg/logger"
)

type Handler struct {
	dispatcher port.CommandDispatcher
	servers    webutil.ServerAccess
	log        *logger.Logger
}

type Deps struct {
	Logger            *logger.Logger
	CommandDispatcher port.CommandDispatcher
	// Servers authorizes server-addressed operations: the caller's org must
	// own the target server.
	Servers webutil.ServerAccess
}

func NewHandler(d *Deps) *Handler {
	return &Handler{dispatcher: d.CommandDispatcher, servers: d.Servers, log: d.Logger}
}

// dispatch publishes a typed command to the server's agent on behalf of the
// user and returns the correlation id (fire-and-forward).
func (h *Handler) dispatch(ctx context.Context, userID, serverID string, typ command.Type, payload any) (string, error) {
	return h.dispatcher.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    typ,
		Payload: payload,
	})
}

func accepted(w http.ResponseWriter, msg, requestID string) {
	webutil.Accepted(w, msg, struct {
		RequestID string `json:"request_id"`
	}{RequestID: requestID})
}

// caller resolves the user id and the server_id query param and enforces that
// the caller's org owns the server, writing the error response itself on any
// failure.
func (h *Handler) caller(w http.ResponseWriter, r *http.Request) (userID, serverID string, ok bool) {
	userID, ok = webutil.RequireUser(w, r)
	if !ok {
		return "", "", false
	}
	serverID = r.URL.Query().Get("server_id")
	if serverID == "" {
		webutil.Error(w, "server_id is required", nil)
		return "", "", false
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, serverID) {
		return "", "", false
	}
	return userID, serverID, true
}

// --- registries ---

func (h *Handler) ListRegistries(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeRegistryList, command.ListRegistriesRequest{})
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to list registries")
		return
	}
	accepted(w, "list registries dispatched", reqID)
}

func (h *Handler) CreateRegistry(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[command.CreateRegistryRequest](w, r)
	if !ok {
		return
	}
	if req.Address == "" || req.Username == "" {
		webutil.Error(w, "address and username are required", nil)
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeRegistryCreate, req)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to add registry")
		return
	}
	accepted(w, "add registry dispatched", reqID)
}

func (h *Handler) DeleteRegistry(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[command.DeleteRegistryRequest](w, r)
	if !ok {
		return
	}
	if req.Address == "" {
		webutil.Error(w, "address is required", nil)
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeRegistryDelete, req)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to remove registry")
		return
	}
	accepted(w, "remove registry dispatched", reqID)
}

// --- networks ---

func (h *Handler) ListNetworks(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeNetworkList, command.ListNetworksRequest{})
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to list networks")
		return
	}
	accepted(w, "list networks dispatched", reqID)
}

func (h *Handler) CreateNetwork(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[command.CreateNetworkRequest](w, r)
	if !ok {
		return
	}
	if req.Name == "" {
		webutil.Error(w, "network name is required", nil)
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeNetworkCreate, req)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to create network")
		return
	}
	accepted(w, "create network dispatched", reqID)
}

// --- agent self-update ---

func (h *Handler) UpdateAgent(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[command.UpdateAgentRequest](w, r)
	if !ok {
		return
	}
	if req.Version == "" {
		webutil.Error(w, "version is required", nil)
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeAgentUpdate, req)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to update agent")
		return
	}
	accepted(w, "agent update dispatched", reqID)
}

// --- processes ---

// GetProcesses dispatches a process.list: 202 + request_id; the processes
// arrive over SSE as the command's result. Monitoring's Processes tab polls
// it only while it is open.
func (h *Handler) GetProcesses(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeProcessList, command.ProcessListRequest{})
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to list processes")
		return
	}
	accepted(w, "process list dispatched", reqID)
}

func (h *Handler) DeleteNetwork(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[command.DeleteNetworkRequest](w, r)
	if !ok {
		return
	}
	if req.Name == "" {
		webutil.Error(w, "network name is required", nil)
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeNetworkDelete, req)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to remove network")
		return
	}
	accepted(w, "remove network dispatched", reqID)
}

// --- volumes ---

func (h *Handler) ListVolumes(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeVolumeList, command.ListVolumesRequest{})
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to list volumes")
		return
	}
	accepted(w, "list volumes dispatched", reqID)
}

func (h *Handler) CreateVolume(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[command.CreateVolumeRequest](w, r)
	if !ok {
		return
	}
	if err := command.ValidateVolumeName(req.Name); err != nil {
		webutil.Error(w, err.Error(), nil)
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeVolumeCreate, req)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to create volume")
		return
	}
	accepted(w, "create volume dispatched", reqID)
}

func (h *Handler) DeleteVolume(w http.ResponseWriter, r *http.Request) {
	userID, serverID, ok := h.caller(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[command.DeleteVolumeRequest](w, r)
	if !ok {
		return
	}
	if err := command.ValidateVolumeName(req.Name); err != nil {
		webutil.Error(w, err.Error(), nil)
		return
	}
	reqID, err := h.dispatch(r.Context(), userID, serverID, command.TypeVolumeDelete, req)
	if err != nil {
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to delete volume")
		return
	}
	accepted(w, "delete volume dispatched", reqID)
}
