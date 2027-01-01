// Package cloudflare serves the organization's Cloudflare account and what is
// published through its tunnels. Every route acts for the caller's
// organization; one that takes a server_id also verifies that the
// organization owns the server. The API token comes in with connect and is
// never answered, logged or part of an error.
package cloudflare

import (
	"context"
	"net/http"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/model"
	uc "winterflow/internal/domain/usecase/cloudflare"
	"winterflow/pkg/logger"
)

// Publishing is what the routes call (*uc.UseCase).
type Publishing interface {
	Connect(ctx context.Context, orgID, token, accountID string) (uc.ConnectResult, error)
	RefreshZones(ctx context.Context, orgID string) error
	Disconnect(ctx context.Context, orgID string, force bool) (left []string, err error)
	Connection(ctx context.Context, orgID string) (uc.ConnectionView, error)
	Publications(ctx context.Context, orgID, serverID, appID string) (uc.PublicationsView, error)
	CheckHostname(ctx context.Context, orgID, serverID, appID, hostname string) (ok bool, reason string, err error)
	Publish(ctx context.Context, orgID, serverID, appID, hostname string) error
	Release(ctx context.Context, orgID, hostname string) error
	Replace(ctx context.Context, orgID, serverID, hostname string, shown []model.DNSRecord) error
	Retry(ctx context.Context, orgID, serverID string) error
}

var _ Publishing = (*uc.UseCase)(nil)

// Servers authorizes the server-addressed routes (port.ServerRepository).
type Servers interface {
	webutil.ServerAccess
	ServerInOrg(ctx context.Context, serverID, orgID string) (bool, error)
}

// Deps wires the handler; with zero Deps (route documentation) it is never
// called.
type Deps struct {
	Logger     *logger.Logger
	Users      webutil.OrgResolver
	Servers    Servers
	Cloudflare Publishing
}

type Handler struct {
	uc      Publishing
	users   webutil.OrgResolver
	servers Servers
	log     *logger.Logger
}

func NewHandler(d *Deps) *Handler {
	return &Handler{uc: d.Cloudflare, users: d.Users, servers: d.Servers, log: d.Logger}
}

// callerOrg is the caller's organization, writing 401/400 itself.
func (h *Handler) callerOrg(w http.ResponseWriter, r *http.Request) (string, bool) {
	_, orgID, ok := webutil.CallerOrg(w, r, h.users, h.log)
	return orgID, ok
}

// serverOrg is callerOrg plus the server, which must be that organization's
// (403): owning it through another organization is not enough.
func (h *Handler) serverOrg(w http.ResponseWriter, r *http.Request, serverID string) (string, bool) {
	userID, orgID, ok := webutil.CallerOrg(w, r, h.users, h.log)
	if !ok || !webutil.RequireOwnedServer(w, r, h.servers, userID, serverID) {
		return "", false
	}
	if in, err := h.servers.ServerInOrg(r.Context(), serverID, orgID); err != nil || !in {
		webutil.Forbidden(w)
		return "", false
	}
	return orgID, true
}

// required answers 400 when value is empty.
func required(w http.ResponseWriter, name, value string) bool {
	if value == "" {
		webutil.Error(w, name+" is required", nil)
		return false
	}
	return true
}

// done answers a change: data null, or the error (unknown 404, a fixable
// request 400 with its message, anything else a logged generic 400).
func (h *Handler) done(w http.ResponseWriter, err error, what string) {
	h.answer(w, nil, err, what)
}

func (h *Handler) answer(w http.ResponseWriter, data any, err error, what string) {
	if err != nil {
		webutil.Fail(w, h.log, "cloudflare", err, what)
		return
	}
	webutil.Success(w, "", data)
}

func (h *Handler) GetConnection(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrg(w, r)
	if !ok {
		return
	}
	v, err := h.uc.Connection(r.Context(), orgID)
	h.answer(w, v, err, "read the Cloudflare connection")
}

func (h *Handler) Connect(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrg(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[ConnectRequest](w, r)
	if !ok || !required(w, "token", req.Token) {
		return
	}
	res, err := h.uc.Connect(r.Context(), orgID, req.Token, req.AccountID)
	h.answer(w, res, err, "connect the Cloudflare account")
}

func (h *Handler) RefreshDomains(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrg(w, r)
	if !ok {
		return
	}
	h.done(w, h.uc.RefreshZones(r.Context(), orgID), "read the Cloudflare domains")
}

func (h *Handler) Disconnect(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrg(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[DisconnectRequest](w, r)
	if !ok {
		return
	}
	left, err := h.uc.Disconnect(r.Context(), orgID, req.Force)
	if left == nil {
		left = []string{}
	}
	h.answer(w, DisconnectResponse{Left: left}, err, "disconnect the Cloudflare account")
}

func (h *Handler) CheckHostname(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	serverID, hostname := q.Get("server_id"), q.Get("hostname")
	orgID, ok := h.serverOrg(w, r, serverID)
	if !ok || !required(w, "hostname", hostname) {
		return
	}
	usable, reason, err := h.uc.CheckHostname(r.Context(), orgID, serverID, q.Get("app_id"), hostname)
	h.answer(w, HostnameCheck{Usable: usable, Reason: reason}, err, "check the hostname")
}

func (h *Handler) GetPublications(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	serverID := q.Get("server_id")
	orgID, ok := h.serverOrg(w, r, serverID)
	if !ok {
		return
	}
	v, err := h.uc.Publications(r.Context(), orgID, serverID, q.Get("app_id"))
	h.answer(w, v, err, "read the published hostnames")
}

func (h *Handler) ReplaceRecords(w http.ResponseWriter, r *http.Request) {
	req, ok := webutil.DecodeBody[ReplaceRecordsRequest](w, r)
	if !ok {
		return
	}
	orgID, ok := h.serverOrg(w, r, req.ServerID)
	if !ok || !required(w, "hostname", req.Hostname) {
		return
	}
	h.done(w, h.uc.Replace(r.Context(), orgID, req.ServerID, req.Hostname, req.Records), "replace the DNS records")
}

func (h *Handler) PublishHostname(w http.ResponseWriter, r *http.Request) {
	req, ok := webutil.DecodeBody[PublishHostnameRequest](w, r)
	if !ok {
		return
	}
	orgID, ok := h.serverOrg(w, r, req.ServerID)
	if !ok || !required(w, "app_id", req.AppID) || !required(w, "hostname", req.Hostname) {
		return
	}
	h.done(w, h.uc.Publish(r.Context(), orgID, req.ServerID, req.AppID, req.Hostname), "publish the hostname")
}

func (h *Handler) ReleaseHostname(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrg(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[ReleaseHostnameRequest](w, r)
	if !ok || !required(w, "hostname", req.Hostname) {
		return
	}
	h.done(w, h.uc.Release(r.Context(), orgID, req.Hostname), "release the hostname")
}

func (h *Handler) Retry(w http.ResponseWriter, r *http.Request) {
	req, ok := webutil.DecodeBody[RetryRequest](w, r)
	if !ok {
		return
	}
	orgID, ok := h.serverOrg(w, r, req.ServerID)
	if !ok {
		return
	}
	h.done(w, h.uc.Retry(r.Context(), orgID, req.ServerID), "look at the server's tunnel")
}
