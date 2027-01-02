package cloudflare

import (
	"net/http"

	"winterflow/internal/app/web/api"
	"winterflow/internal/domain/model"
	uc "winterflow/internal/domain/usecase/cloudflare"
)

// ConnectRequest is the body of POST /api/v1/cloudflare/connect.
type ConnectRequest struct {
	Token     string `json:"token" required:"true" description:"A Cloudflare API token that may edit the account's Cloudflare Tunnels and the DNS of its zones. Stored encrypted; no route answers it."`
	AccountID string `json:"account_id,omitempty" description:"One of the accounts an earlier call answered, when the token sees several."`
}

// StartOAuthResponse is where to send the browser.
type StartOAuthResponse struct {
	URL string `json:"url"`
}

// OAuthCallbackQuery is the query of GET /auth/cloudflare/callback.
type OAuthCallbackQuery struct {
	State string `query:"state" required:"true"`
	Code  string `query:"code"`
	Error string `query:"error"`
}

// ConnectOAuthRequest is the body of POST /api/v1/cloudflare/connect-oauth.
type ConnectOAuthRequest struct {
	GrantID   string `json:"grant_id" required:"true" description:"The grant the callback came back with. It connects once, within 15 minutes, and only for the user who allowed it."`
	AccountID string `json:"account_id,omitempty" description:"One of the accounts an earlier call answered, when several were allowed."`
}

// DisconnectRequest is the body of POST /api/v1/cloudflare/disconnect.
type DisconnectRequest struct {
	Force bool `json:"force,omitempty" description:"Forget the account without removing anything at Cloudflare."`
}

// DisconnectResponse says what a forced disconnect left at Cloudflare.
type DisconnectResponse struct {
	Left []string `json:"left"`
}

// CheckHostnameQuery is the query of GET /api/v1/cloudflare/check-hostname.
type CheckHostnameQuery struct {
	ServerID string `query:"server_id" required:"true"`
	Hostname string `query:"hostname" required:"true"`
	AppID    string `query:"app_id" description:"The app that would use it; absent for a new one."`
}

// HostnameCheck says whether a hostname can be published. Reason, a sentence
// for the user, is empty when it can.
type HostnameCheck struct {
	Usable bool   `json:"usable"`
	Reason string `json:"reason"`
}

// PublicationsQuery is the query of GET /api/v1/cloudflare/get-publications.
type PublicationsQuery struct {
	ServerID string `query:"server_id" required:"true"`
	AppID    string `query:"app_id" description:"Only this app's hostnames."`
}

// ReplaceRecordsRequest is the body of POST /api/v1/cloudflare/replace-records.
type ReplaceRecordsRequest struct {
	ServerID string            `json:"server_id" required:"true"`
	Hostname string            `json:"hostname" required:"true"`
	Records  []model.DNSRecord `json:"records" required:"true" description:"The records in the way exactly as get-publications showed them (conflict)."`
}

// PublishHostnameRequest is the body of POST /api/v1/cloudflare/publish-hostname.
type PublishHostnameRequest struct {
	ServerID string `json:"server_id" required:"true"`
	AppID    string `json:"app_id" required:"true"`
	Hostname string `json:"hostname" required:"true"`
}

// ReleaseHostnameRequest is the body of POST /api/v1/cloudflare/release-hostname.
type ReleaseHostnameRequest struct {
	Hostname string `json:"hostname" required:"true"`
}

// RetryRequest is the body of POST /api/v1/cloudflare/retry.
type RetryRequest struct {
	ServerID string `json:"server_id" required:"true"`
}

// Routes is the Cloudflare handler's slice of the route table. connect takes
// a credential and calls Cloudflare with it, so it sits behind g.AuthLimit;
// refresh-domains calls Cloudflare each time: g.UserLimit.
func (h *Handler) Routes(g api.Guards) []api.Route {
	bad := []int{http.StatusBadRequest}
	onServer := []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound}
	// 409: the server was disconnected from the cloud.
	conflict := []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict}
	return []api.Route{
		{
			Method: http.MethodGet, Path: "/api/v1/cloudflare/get-connection", Handler: h.GetConnection, Auth: api.User,
			Summary: "The organization's Cloudflare account, its domains and every published hostname", Tag: "cloudflare",
			Description: "Read from the database. Never holds the API token. `can_connect` is false without `ENCRYPTION_KEY`; " +
				"`can_oauth` is true where start-oauth works. `auth` is how the account is connected, empty without one.",
			Response: uc.ConnectionView{}, Errors: bad,
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/connect", Handler: h.Connect, Auth: api.User,
			Middleware: []api.Middleware{g.AuthLimit},
			Summary:    "Connect a Cloudflare account with an API token", Tag: "cloudflare",
			Description: "Checks the token at Cloudflare first. When it sees several accounts nothing is stored: `accounts` " +
				"lists them, and the call is repeated with `account_id`. Otherwise the answer is empty and the account is connected.",
			Request: ConnectRequest{}, Response: uc.ConnectResult{}, Errors: []int{http.StatusBadRequest, http.StatusTooManyRequests},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/start-oauth", Handler: h.StartOAuth, Auth: api.User,
			Middleware: []api.Middleware{g.AuthLimit},
			Summary:    "Start connecting a Cloudflare account by allowing access there", Tag: "cloudflare",
			Description: "Answers the address at Cloudflare to send the browser to and sets the `wf_cloudflare_flow` cookie the " +
				"callback checks. Refused where the operator set up no OAuth client.",
			Response: StartOAuthResponse{}, Errors: []int{http.StatusBadRequest, http.StatusTooManyRequests},
		},
		{
			Method: http.MethodGet, Path: callbackPath, Handler: h.Callback, Auth: api.Public,
			Middleware: []api.Middleware{g.AuthLimit}, Redirect: http.StatusFound,
			Summary: "Cloudflare's answer: redirects to the settings page", Tag: "cloudflare",
			Description: "Needs the session of the user who started. Redirects to `/settings/cloudflare?grant=<id>` (see connect-oauth), or " +
				"with `?cloudflare_error=` `denied`, `expired`, `failed` or `no_refresh`.",
			Query: OAuthCallbackQuery{}, Errors: []int{http.StatusBadRequest, http.StatusTooManyRequests},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/connect-oauth", Handler: h.ConnectOAuth, Auth: api.User,
			Middleware: []api.Middleware{g.AuthLimit},
			Summary:    "Connect the Cloudflare account a person allowed access to", Tag: "cloudflare",
			Description: "The checks and the answers of connect.",
			Request:     ConnectOAuthRequest{}, Response: uc.ConnectResult{}, Errors: []int{http.StatusBadRequest, http.StatusTooManyRequests},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/refresh-domains", Handler: h.RefreshDomains, Auth: api.User,
			Middleware: []api.Middleware{g.UserLimit},
			Summary:    "Read the account's domains from Cloudflare again", Tag: "cloudflare",
			Errors: []int{http.StatusBadRequest, http.StatusTooManyRequests},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/disconnect", Handler: h.Disconnect, Auth: api.User,
			Summary: "Disconnect the Cloudflare account", Tag: "cloudflare",
			Description: "The tunnels and DNS records Winterflow made are removed first, in the background; the connection reads " +
				"`disconnecting` meanwhile. With `force` the account is forgotten at once and `left` names what stays at Cloudflare. " +
				"The apps keep their hostnames, which are published again once an account is connected.",
			Request: DisconnectRequest{}, Response: DisconnectResponse{}, Errors: bad,
		},
		{
			Method: http.MethodGet, Path: "/api/v1/cloudflare/check-hostname", Handler: h.CheckHostname, Auth: api.User,
			Summary: "Whether an app could publish a hostname through Cloudflare, or why not", Tag: "cloudflare",
			Description: "Asks the database only, not Cloudflare: a DNS record in the way shows up after the save.",
			Query:       CheckHostnameQuery{}, Response: HostnameCheck{}, Errors: conflict,
		},
		{
			Method: http.MethodGet, Path: "/api/v1/cloudflare/get-publications", Handler: h.GetPublications, Auth: api.User,
			Summary: "The hostnames a server publishes through Cloudflare, with their state", Tag: "cloudflare",
			Query: PublicationsQuery{}, Response: uc.PublicationsView{}, Errors: onServer,
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/replace-records", Handler: h.ReplaceRecords, Auth: api.User,
			Summary: "Replace the DNS records in the way of a hostname", Tag: "cloudflare",
			Description: "Refused (400) when the records are no longer the ones sent.",
			Request:     ReplaceRecordsRequest{}, Errors: conflict,
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/publish-hostname", Handler: h.PublishHostname, Auth: api.User,
			Summary: "Publish a hostname the app has on its server but nobody claimed (status unclaimed)", Tag: "cloudflare",
			Request: PublishHostnameRequest{}, Errors: conflict,
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/release-hostname", Handler: h.ReleaseHostname, Auth: api.User,
			Summary: "Give up a hostname whose app is gone from its server (releasable)", Tag: "cloudflare",
			Request: ReleaseHostnameRequest{}, Errors: []int{http.StatusBadRequest, http.StatusNotFound},
		},
		{
			Method: http.MethodPost, Path: "/api/v1/cloudflare/retry", Handler: h.Retry, Auth: api.User,
			Summary: "Look at a server's tunnel and DNS records now", Tag: "cloudflare",
			Request: RetryRequest{}, Errors: conflict,
		},
	}
}
