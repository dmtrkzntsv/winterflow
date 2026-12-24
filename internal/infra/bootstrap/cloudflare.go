package bootstrap

import (
	"context"
	"errors"

	"winterflow/internal/domain/port"
	"winterflow/internal/domain/usecase/cloudflare"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/db"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
	"winterflow/pkg/secretbox"
)

// cloudflareTokenPurpose separates the API tokens' key from the other uses of
// ENCRYPTION_KEY. Changing it makes every stored token unreadable.
const cloudflareTokenPurpose = "cloudflare api token"

// errCloudflareURL answers every call while CLOUDFLARE_API_URL is no good.
var errCloudflareURL = errors.New("the address in CLOUDFLARE_API_URL is not usable")

// StartCloudflare starts the worker that makes and removes tunnels and DNS
// records: one per API process, any number of them share the work through a
// lease per server. Like StartRollouts, call it only once commands can flow:
// its first pass may send an agent its tunnel at once.
func StartCloudflare(ctx context.Context, d *Deps) {
	go d.Cloudflare.Run(ctx)
}

// WithCloudflare points publishing at the Cloudflare API at url (a fake one)
// with the worker's bounds t; zero fields keep their defaults.
func WithCloudflare(url string, t cloudflare.Timing) CoreOption {
	return func(o *coreOptions) { o.cloudflareURL, o.cloudflareTiming = url, t }
}

// newCloudflare builds the usecase the routes, the app saves, the events sink
// and the worker share. Without ENCRYPTION_KEY no account can be connected.
// With an unusable CLOUDFLARE_API_URL every call to Cloudflare is refused:
// the rest of Winterflow runs, and no token goes to another address.
func newCloudflare(r repos, conn *db.DB, d port.CommandDispatcher, nm port.NotificationManager, o coreOptions, cfg *config.ServerConfig, log *logger.Logger) *cloudflare.UseCase {
	url := o.cloudflareURL
	if url == "" {
		url = cfg.GetCloudflareAPIURL()
	}
	client, err := cf.New(url)
	if err != nil {
		log.Error("CLOUDFLARE_API_URL is not usable; nothing can be published through Cloudflare until it is corrected", "error", err)
		client = cf.Refusing(errCloudflareURL)
	}
	box, err := secretbox.NewFor(cfg.GetEncryptionKey().Value, cloudflareTokenPurpose)
	if err != nil {
		log.Warn("Cloudflare accounts cannot be connected: no cipher for the API token from ENCRYPTION_KEY", "error", err)
		box = nil
	}
	return cloudflare.New(cloudflare.Deps{
		Repo: r.cloudflare, Tx: conn.Tx, API: client, Box: box, Servers: r.sharedVar, Features: r.server, Apps: r.app, Domains: r.appDomain,
		Dispatcher: d, Notifications: nm, Members: r.server, Log: log, Timing: o.cloudflareTiming,
	})
}

// TunnelClaims is Cloudflare for the app usecases, or a nil interface (never
// a typed nil) without it. Every app usecase that saves apps needs it: one
// without refuses each hostname published through a tunnel.
func (d *Deps) TunnelClaims() port.TunnelClaims {
	if d.Cloudflare == nil {
		return nil
	}
	return d.Cloudflare
}
