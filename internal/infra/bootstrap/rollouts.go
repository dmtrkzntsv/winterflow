package bootstrap

import (
	"context"
	"winterflow/internal/domain/usecase/oauthlogin"

	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/status"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/internal/domain/usecase/cloudflare"
	"winterflow/internal/domain/usecase/rollouts"
	"winterflow/internal/domain/usecase/templates"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

// StartRollouts starts the rollout worker: one per API process (standalone
// included); an idle one costs one indexed query a minute. Call it only once
// commands can flow (standalone: after the in-process bridge subscribed; API:
// after the response subscriber WireCore starts), because the first pass may
// resume an expired-lease rollout and dispatch immediately.
func StartRollouts(ctx context.Context, d *Deps) {
	guard.Go(ctx, func() { d.Rollouts.Run(ctx) })
}

// CoreOption adjusts WireCore.
type CoreOption func(*coreOptions)

type coreOptions struct {
	rolloutTiming rollouts.Timing
	hubRegistry   port.HubRegistry
	// cloudflareURL replaces CLOUDFLARE_API_URL (WithCloudflare).
	cloudflareURL string
	// cloudflareOAuth replaces the CLOUDFLARE_OAUTH_* variables
	// (WithCloudflareOAuth).
	cloudflareOAuth  *cf.OAuth
	cloudflareTiming cloudflare.Timing
	// signInSet replaces the configured sign-in providers
	// (WithSignInProviders).
	signInSet       bool
	signInOrigin    string
	signInProviders []oauthlogin.Provider
	// authServerSet replaces the authorization server's issuer
	// (WithAuthServerIssuer).
	authServerSet    bool
	authServerIssuer string
	// withoutCloudOwned is WithoutCloudOwned.
	withoutCloudOwned bool
	// onNewAccount runs every creation of an account (owner.making).
	onNewAccount func(ctx context.Context, create func() error) error
}

// WithoutCloudOwned leaves out what belongs to Winterflow cloud on a server
// connected to it: accounts and sign-in providers, the OAuth server, alerts
// and the Inbox, shared-variable sync, rollouts, template instances and
// Cloudflare. Those Deps are nil, and StartRollouts, StartCatalog and
// StartCloudflare must not be called with them.
func WithoutCloudOwned() CoreOption {
	return func(o *coreOptions) { o.withoutCloudOwned = true }
}

// WithHubRegistry wires the distributed API's hubs: commands are routed to
// the request queue of each server's hub, and Deps.HubPicker assigns hubs
// from reg. Without it (standalone) every command goes to the plain request
// queue the in-process bridge drains.
func WithHubRegistry(reg port.HubRegistry) CoreOption {
	return func(o *coreOptions) { o.hubRegistry = reg }
}

// WithRolloutTiming sets the rollout worker's bounds (zero fields keep
// their defaults): the contract suite's fake agent reports every 50 ms, so
// a step's two healthy reports need not be 20 s apart.
func WithRolloutTiming(t rollouts.Timing) CoreOption {
	return func(o *coreOptions) { o.rolloutTiming = t }
}

// newInstances builds the templates usecase the instance routes and the
// rollout queue's template_upgrade steps share.
func newInstances(r repos, d port.CommandDispatcher, lists port.ServerLists, tunnels port.TunnelClaims, cache *status.Cache, log *logger.Logger) *templates.UseCase {
	apps := appuc.NewUseCase(&appuc.Deps{
		CommandDispatcher:       d,
		AppRepository:           r.app,
		AppDomainRepository:     r.appDomain,
		ServerDomainRepository:  r.serverDomain,
		ServerStorageRepository: r.serverStorage,
		Servers:                 r.server,
		Cloud:                   r.server,
		Features:                r.server,
		Tunnels:                 tunnels,
		Lists:                   lists,
		Log:                     log,
	})
	return templates.New(templates.Deps{Repo: r.template, Apps: apps, Shared: r.sharedVar, Status: cache, Log: log})
}

// newRollouts builds the rollout queue. Its template_upgrade steps render
// and dispatch through instances; its vars_reload steps dispatch
// vars.reload. The caller starts its worker (Run).
func newRollouts(r repos, instances *templates.UseCase, d port.CommandDispatcher, cache *status.Cache, nm port.NotificationManager, t rollouts.Timing, log *logger.Logger) *rollouts.UseCase {
	return rollouts.New(rollouts.Deps{
		Repo: r.rollout, Templates: r.template, Instances: instances, Dispatcher: d, Status: cache,
		Apps: r.app, Servers: r.server, Members: r.server, Notifications: nm, Log: log, Timing: t,
	})
}
