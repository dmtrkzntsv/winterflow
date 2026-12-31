// Package cloudflare serves the organization's Cloudflare account and what is
// published through its tunnels. Every route acts for the caller's
// organization; one that takes a server_id also verifies that the
// organization owns the server. The API token comes in with connect and is
// never answered, logged or part of an error.
//
// The callback of a sign-in at Cloudflare sits outside the auth middleware: it
// is a top-level navigation from another site. The stored state, the flow
// cookie and the session cookie, which must all belong together, protect it.
package cloudflare

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"winterflow/internal/app/web/middleware/authn"
	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/model"
	uc "winterflow/internal/domain/usecase/cloudflare"
	"winterflow/pkg/logger"
)

// Publishing is what the routes call (*uc.UseCase).
type Publishing interface {
	StartOAuth(ctx context.Context, orgID, userID string) (uc.OAuthStart, error)
	FinishOAuth(ctx context.Context, in uc.OAuthReturn) (grantID, code string)
	ConnectOAuth(ctx context.Context, orgID, userID, grantID, accountID string) (uc.ConnectResult, error)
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
	// Auth resolves the session cookie of the callback.
	Auth          authn.Authenticator
	SecureCookies bool
}

type Handler struct {
	uc      Publishing
	users   webutil.OrgResolver
	servers Servers
	log     *logger.Logger
	auth    authn.Authenticator
	secure  bool
}

func NewHandler(d *Deps) *Handler {
	return &Handler{uc: d.Cloudflare, users: d.Users, servers: d.Servers, log: d.Logger, auth: d.Auth, secure: d.SecureCookies}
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

const (
	// flowCookie keeps the secret of the sign-in this browser started.
	flowCookie = "wf_cloudflare_flow"
	// callbackPath is also in the redirect URL bootstrap gives the client.
	callbackPath = "/auth/cloudflare/callback"
	// settingsPath is the page a sign-in comes back to.
	settingsPath = "/settings/cloudflare"
)

func (h *Handler) setFlow(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: flowCookie, Value: value, Path: callbackPath, MaxAge: maxAge,
		HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (h *Handler) StartOAuth(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := webutil.CallerOrg(w, r, h.users, h.log)
	if !ok {
		return
	}
	start, err := h.uc.StartOAuth(r.Context(), orgID, userID)
	if err == nil {
		h.setFlow(w, start.Flow, int(uc.FlowTTL/time.Second))
	}
	w.Header().Set("Cache-Control", "no-store")
	h.answer(w, StartOAuthResponse{URL: start.URL}, err, "start connecting with Cloudflare")
}

// Callback takes the browser back from Cloudflare and sends it on to the
// settings page, with the grant to connect or the code of what went wrong.
func (h *Handler) Callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !required(w, "state", q.Get("state")) {
		return
	}
	in := uc.OAuthReturn{State: q.Get("state"), Code: q.Get("code"), Error: q.Get("error")}
	if c, err := r.Cookie(flowCookie); err == nil {
		in.Flow = c.Value
	}
	if userID, ok := authn.SessionUser(r, h.auth); ok {
		// Without an organization the sign-in is nobody's, and refused.
		if orgID, err := h.users.PrimaryOrganizationID(r.Context(), userID); err != nil {
			h.log.Warn("cloudflare callback: resolve the organization", "error", err)
		} else {
			in.UserID, in.OrgID = userID, orgID
		}
	}
	grant, code := h.uc.FinishOAuth(r.Context(), in)
	back := url.Values{"grant": {grant}}
	if code != "" {
		// The cookie may be that of a later sign-in in another tab: it stays,
		// and ends by itself.
		back = url.Values{"cloudflare_error": {code}}
	} else {
		h.setFlow(w, "", -1)
	}
	// The address holds Cloudflare's code: keep it out of caches and Referer.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, settingsPath+"?"+back.Encode(), http.StatusFound)
}

func (h *Handler) ConnectOAuth(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := webutil.CallerOrg(w, r, h.users, h.log)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[ConnectOAuthRequest](w, r)
	if !ok || !required(w, "grant_id", req.GrantID) {
		return
	}
	res, err := h.uc.ConnectOAuth(r.Context(), orgID, userID, req.GrantID, req.AccountID)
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
