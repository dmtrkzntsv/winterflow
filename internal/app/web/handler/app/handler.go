package server

import (
	"context"
	"net/http"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/status"
	useapp "winterflow/internal/domain/usecase/app"
	"winterflow/pkg/logger"
)

type Handler struct {
	usecase useapp.UseCase
	status  *status.Cache
	servers webutil.ServerAccess
	users   CredentialReader
	localUI bool
	log     *logger.Logger
}

// CredentialReader reads a user's email for the run records they start
// (port.UserService satisfies it).
type CredentialReader interface {
	GetCredentials(ctx context.Context, userID string) (model.Credentials, error)
}

type Deps struct {
	Logger              *logger.Logger
	CommandDispatcher   port.CommandDispatcher
	AppRepository       port.AppRepository
	AppDomainRepository port.AppDomainRepository
	// ServerDomainRepository indexes each server's domain registrations.
	ServerDomainRepository port.ServerDomainRepository
	// ServerStorageRepository indexes each server's storages.
	ServerStorageRepository port.ServerStorageRepository
	StatusCache             *status.Cache
	// Servers authorizes server-addressed operations: every handler that takes
	// a server_id verifies the caller's org owns it before acting.
	Servers webutil.ServerAccess
	// Cloud is useapp.Deps.Cloud.
	Cloud useapp.ServerCloud
	// Instances knows the apps template instances manage (nil: none do).
	Instances port.InstanceLinks
	// Features answers the agents' reported features: the app command
	// routes need exec (nil: refused).
	Features port.ServerFeatures
	// Users names the caller in the runs they start (nil: by user id).
	Users CredentialReader
	// LocalUI: this is a connected server's own UI, whose users are whoever
	// has a recovery key.
	LocalUI bool
	// CommandRuns is the API's command history (nil: the history route
	// fails).
	CommandRuns port.CommandRunRepository
	// Lists follows the agents' lists (nil: answers and changes are stored
	// as they are).
	Lists port.ServerLists
	// Tunnels claims the hostnames published through Cloudflare (nil: a
	// save with one is refused).
	Tunnels port.TunnelClaims
	// Background is useapp.Deps.Background.
	Background context.Context
}

func NewHandler(d *Deps) *Handler {
	uc := useapp.NewUseCase(&useapp.Deps{
		CommandDispatcher:       d.CommandDispatcher,
		AppRepository:           d.AppRepository,
		AppDomainRepository:     d.AppDomainRepository,
		ServerDomainRepository:  d.ServerDomainRepository,
		ServerStorageRepository: d.ServerStorageRepository,
		Servers:                 d.Servers,
		Cloud:                   d.Cloud,
		Instances:               d.Instances,
		Features:                d.Features,
		CommandRuns:             d.CommandRuns,
		Lists:                   d.Lists,
		Tunnels:                 d.Tunnels,
		Background:              d.Background,
		Log:                     d.Logger,
	})
	return &Handler{usecase: *uc, status: d.StatusCache, servers: d.Servers, users: d.Users, localUI: d.LocalUI, log: d.Logger}
}

// authorize resolves the caller and enforces that serverID belongs to one of
// their organizations, writing 401/403 itself. The bool reports success.
func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, serverID string) (string, bool) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return "", false
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, serverID) {
		return "", false
	}
	return userID, true
}
