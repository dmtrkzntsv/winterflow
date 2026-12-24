package tools

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	webmcp "winterflow/internal/app/web/mcp"
	"winterflow/internal/domain/model"
	cfuc "winterflow/internal/domain/usecase/cloudflare"
	"winterflow/internal/infra/bootstrap"
)

// Cloudflare is what the tools need of publishing through Cloudflare
// (*cfuc.UseCase).
type Cloudflare interface {
	Connection(ctx context.Context, orgID string) (cfuc.ConnectionView, error)
	ClaimedBy(ctx context.Context, serverID, appID string) ([]cfuc.AppClaim, error)
}

// cloudflarePublishing is d's Cloudflare usecase, or a nil interface (never a
// typed nil).
func cloudflarePublishing(d *bootstrap.Deps) Cloudflare {
	if d.Cloudflare == nil {
		return nil
	}
	return d.Cloudflare
}

func (t *tools) cloudflare(s *sdk.Server) {
	add(s, "list_cloudflare_domains", "The domains of the organization's connected Cloudflare account. A hostname on a usable "+
		"one, or one label below it, can be published with via: \"cloudflare\" in save_app's ingress, without an open port or a "+
		"registered domain on the server. Only the user can connect an account, in Settings, Cloudflare.",
		readOnly, t.listCloudflareDomains)
}

type cloudflareDomain struct {
	Name string `json:"name"`
	// Usable: Cloudflare serves the domain, so hostnames can go on it.
	Usable bool `json:"usable"`
}

type cloudflareDomains struct {
	Connected   bool                      `json:"connected"`
	State       model.CloudflareConnState `json:"state"`
	Error       string                    `json:"error,omitempty"`
	AccountName string                    `json:"account_name,omitempty"`
	Domains     []cloudflareDomain        `json:"domains"`
	Hint        string                    `json:"hint,omitempty"`
}

func (t *tools) listCloudflareDomains(ctx context.Context, _ noInput) *sdk.CallToolResult {
	userID, fail := t.caller(ctx)
	if fail != nil {
		return fail
	}
	if t.Cloudflare == nil {
		return webmcp.ErrorText("publishing through Cloudflare is not available")
	}
	orgID, err := t.Users.PrimaryOrganizationID(ctx, userID)
	if err != nil {
		return t.fail(err, "resolve the organization")
	}
	conn, err := t.Cloudflare.Connection(ctx, orgID)
	if err != nil {
		return t.fail(err, "read the Cloudflare connection")
	}
	out := cloudflareDomains{Connected: conn.Connected, State: conn.State, Error: conn.Error, AccountName: conn.AccountName,
		Domains: []cloudflareDomain{}}
	for _, z := range conn.Zones {
		out.Domains = append(out.Domains, cloudflareDomain{Name: z.Name, Usable: z.Usable()})
	}
	switch {
	case !conn.Connected && !conn.CanConnect:
		out.Hint = "No Cloudflare account is connected, and none can be until ENCRYPTION_KEY is set on the Winterflow server."
	case !conn.Connected:
		out.Hint = "No Cloudflare account is connected. The user can connect one in Settings, Cloudflare."
	case conn.State == model.CloudflareConnUnauthorized:
		out.Hint = "Nothing new can be published until the user replaces the API token in Settings, Cloudflare."
	case conn.State != model.CloudflareConnActive:
		out.Hint = "Nothing new can be published until the user connects the Cloudflare account again in Settings, Cloudflare."
	}
	return webmcp.JSONResult(out)
}
