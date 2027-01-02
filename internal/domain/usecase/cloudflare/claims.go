package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	appuc "winterflow/internal/domain/usecase/app"
)

// serverOrg is the server's id as stored and its organization;
// model.ErrNotFound without such a server.
func (u *UseCase) serverOrg(ctx context.Context, serverID string) (model.ServerVarsInfo, error) {
	info, err := u.d.Servers.ServerVarsInfo(ctx, serverID)
	if errors.Is(err, model.ErrServerNotFound) {
		return info, model.ErrNotFound
	}
	return info, err
}

// liveServer is serverOrg for a server that something is to be done on;
// model.ErrServerDisconnected when it left the cloud.
func (u *UseCase) liveServer(ctx context.Context, serverID string) (model.ServerVarsInfo, error) {
	info, err := u.serverOrg(ctx, serverID)
	if err == nil && info.Disconnected {
		err = model.ErrServerDisconnected
	}
	return info, err
}

// ownServer is serverOrg for a server that must be orgID's; another
// organization's is as unknown as one that does not exist.
func (u *UseCase) ownServer(ctx context.Context, orgID, serverID string) (string, error) {
	info, err := u.serverOrg(ctx, serverID)
	if err != nil {
		return "", err
	}
	if info.OrgID != orgID {
		return "", model.ErrNotFound
	}
	return info.ServerID, nil
}

// ownLiveServer is ownServer for a server that something is to be done on,
// as liveServer.
func (u *UseCase) ownLiveServer(ctx context.Context, orgID, serverID string) (string, error) {
	id, err := u.ownServer(ctx, orgID, serverID)
	if err == nil {
		_, err = u.liveServer(ctx, id)
	}
	return id, err
}

// normal is a hostname as it is stored.
func normal(hostname string) string { return strings.ToLower(strings.TrimSpace(hostname)) }

// CheckTunnel says whether the app may publish the hostnames: the agent must
// know tunnels, and each hostname the app has not claimed yet needs a working
// connection with its domain and must be free. A claimed one passes, so an
// app stays editable while Cloudflare is not connected.
func (u *UseCase) CheckTunnel(ctx context.Context, serverID, appID string, hostnames []string) error {
	if len(hostnames) == 0 {
		return nil
	}
	info, err := u.liveServer(ctx, serverID)
	if err != nil {
		return err
	}
	return u.check(ctx, info.OrgID, info.ServerID, appID, hostnames)
}

func (u *UseCase) check(ctx context.Context, orgID, serverID, appID string, hostnames []string) error {
	ok, err := u.d.Features.ServerHasFeature(ctx, serverID, command.FeatureTunnel)
	if err != nil {
		return err
	}
	if !ok {
		return errAgentTooOld
	}
	claims, err := u.d.Repo.ListHostnames(ctx, orgID)
	if err != nil {
		return err
	}
	var conn *model.CloudflareConnection
	for _, hostname := range hostnames {
		hostname = normal(hostname)
		if i := slices.IndexFunc(claims, func(h model.CloudflareHostname) bool { return h.Hostname == hostname }); i >= 0 {
			if h := claims[i]; h.ServerID != serverID || h.AppID != appID {
				return u.heldError(ctx, h)
			}
			continue
		}
		if conn == nil {
			if conn, err = u.usable(ctx, orgID); err != nil {
				return err
			}
		}
		if _, reason := model.ZoneFor(conn.Zones, hostname); reason != "" {
			return model.Rejected(reason)
		}
	}
	return nil
}

// usable is the org's connection when something new can be published on it.
func (u *UseCase) usable(ctx context.Context, orgID string) (*model.CloudflareConnection, error) {
	c, err := u.connection(ctx, orgID)
	switch {
	case err != nil:
		return nil, err
	case c == nil:
		return nil, errNotConnected
	case c.State == model.CloudflareConnDisconnecting:
		return nil, model.Rejected("The Cloudflare account is being disconnected. Connect it again to publish on its domains.")
	case c.State != model.CloudflareConnActive:
		return nil, model.Rejected(connectAgain(c))
	}
	return c, nil
}

// heldError says who has the hostname, a claim of the same organization.
func (u *UseCase) heldError(ctx context.Context, h model.CloudflareHostname) error {
	if h.Removing {
		return model.Rejected(h.Hostname + " is still being removed from Cloudflare. Try again in a minute.")
	}
	name, err := u.appName(ctx, h)
	if err != nil {
		return err
	}
	if name == "" && h.GraceEnded() {
		return model.Rejected(h.Hostname + " is still kept for an app that could not be created. Try again in a minute, or release it in Settings, Cloudflare.")
	}
	if name == "" {
		return model.Rejected(h.Hostname + " is taken by an app its server does not show. Release it in Settings, Cloudflare first.")
	}
	t, err := u.tunnel(ctx, h.ServerID)
	if err != nil {
		return err
	}
	if neverServed(h, lastReport(t)) {
		return model.Rejected(fmt.Sprintf("%s is kept for the app %q, whose server has not received it yet. "+
			"Save that app again, or release the address in Settings, Cloudflare.", h.Hostname, name))
	}
	return model.Rejected(fmt.Sprintf("%s is already published by the app %q. Remove it there first.", h.Hostname, name))
}

// appName is the name of the claim's app, "" for one that is not on its
// server: the id came with a save, so it may be another organization's app.
func (u *UseCase) appName(ctx context.Context, h model.CloudflareHostname) (string, error) {
	app, err := u.d.Apps.GetApp(ctx, h.AppID)
	if errors.Is(err, model.ErrAppNotFound) || (err == nil && app.ServerID != h.ServerID) {
		return "", nil
	}
	return app.Name, err
}

// errHeld rolls back the claims made beside one that is held.
var errHeld = errors.New("held")

// ClaimTunnel claims the hostnames for the app, or none of them when one is
// held. The app's other claims keep their grace: the save may yet be refused.
func (u *UseCase) ClaimTunnel(ctx context.Context, serverID, appID string, hostnames []string) error {
	if len(hostnames) == 0 {
		return nil
	}
	info, err := u.liveServer(ctx, serverID)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(hostnames))
	for _, hostname := range hostnames {
		names = append(names, normal(hostname))
	}
	// In one order everywhere, so two saves never wait for each other.
	slices.Sort(names)
	names = slices.Compact(names)

	var holder *model.CloudflareHostname
	now := u.now()
	err = u.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		for _, name := range names {
			h, err := u.d.Repo.Claim(ctx, model.CloudflareHostname{OrgID: info.OrgID, Hostname: name, ServerID: info.ServerID, AppID: appID}, now)
			if err != nil {
				return err
			}
			if h != nil {
				holder = h
				return errHeld
			}
		}
		return nil
	})
	if errors.Is(err, errHeld) {
		return u.heldError(ctx, *holder)
	}
	if err != nil {
		return err
	}
	u.changedServer(ctx, info.OrgID, info.ServerID)
	return nil
}

// changedServer wakes the worker and tells the org's pages.
func (u *UseCase) changedServer(ctx context.Context, orgID, serverID string) {
	u.wakeWorker()
	u.notify(ctx, orgID, serverID)
}

// EndGraceTunnel ends the grace of the app's claims not in keep. It asks
// nothing else: every save that went through and every rollback comes through
// here, and where no tunnel was ever used this is one look at a key.
func (u *UseCase) EndGraceTunnel(ctx context.Context, serverID, appID string, keep []string, before time.Time) error {
	return u.d.Repo.EndGrace(ctx, serverID, appID, keep, before)
}

// CheckHostname says whether the app ("" for a new one) could publish the
// hostname, or why not.
func (u *UseCase) CheckHostname(ctx context.Context, orgID, serverID, appID, hostname string) (ok bool, reason string, err error) {
	serverID, err = u.ownLiveServer(ctx, orgID, serverID)
	if err != nil {
		return false, "", err
	}
	hostname = normal(hostname)
	if appuc.ValidateCheckDomain(hostname) != nil {
		return false, "Enter a name like blog.example.com.", nil
	}
	err = u.check(ctx, orgID, serverID, appID, []string{hostname})
	if err == nil {
		err = u.notInUse(ctx, serverID, appID, hostname)
	}
	if errors.Is(err, model.ErrRejected) {
		return false, err.Error(), nil
	}
	return err == nil, "", err
}

// notInUse refuses a hostname another app of the server has, through its
// ingress too: a hostname is unique per server, and the save refuses it.
func (u *UseCase) notInUse(ctx context.Context, serverID, appID, hostname string) error {
	used, err := u.d.Domains.FindClaims(ctx, serverID, []string{hostname}, appID)
	if err != nil || len(used) == 0 {
		return err
	}
	name, err := u.appName(ctx, model.CloudflareHostname{ServerID: serverID, AppID: used[0].AppID})
	if err != nil {
		return err
	}
	if name == "" {
		return model.Rejected(hostname + " is already used by another app on this server.")
	}
	return model.Rejected(fmt.Sprintf("%s is already used by the app %q on this server. Remove it there first.", hostname, name))
}

// Publish claims a hostname the server's last report names for the app but
// nobody claimed, as after a rollback that brought it back.
func (u *UseCase) Publish(ctx context.Context, orgID, serverID, appID, hostname string) error {
	serverID, err := u.ownLiveServer(ctx, orgID, serverID)
	if err != nil {
		return err
	}
	t, err := u.tunnel(ctx, serverID)
	if err != nil {
		return err
	}
	hostname = normal(hostname)
	if appuc.ValidateCheckDomain(hostname) != nil || !routed(lastReport(t), appID, hostname) {
		return model.Rejected("The app does not have that Cloudflare address on its server. Add it in the app's settings.")
	}
	if err := u.check(ctx, orgID, serverID, appID, []string{hostname}); err != nil {
		return err
	}
	return u.ClaimTunnel(ctx, serverID, appID, []string{hostname})
}

// AppClaim is a hostname an app publishes through Cloudflare. Served is false
// while the save that added it has not reached the server.
type AppClaim struct {
	Hostname string
	Served   bool
}

// ClaimedBy are the hostnames the app publishes through Cloudflare. One it was
// just saved without is not among them, though the last report still has it.
func (u *UseCase) ClaimedBy(ctx context.Context, serverID, appID string) ([]AppClaim, error) {
	info, err := u.serverOrg(ctx, serverID)
	if err != nil {
		return nil, err
	}
	claims, err := u.d.Repo.ListServerHostnames(ctx, info.ServerID)
	if err != nil {
		return nil, err
	}
	t, err := u.tunnel(ctx, info.ServerID)
	if err != nil {
		return nil, err
	}
	st := lastReport(t)
	var out []AppClaim
	for _, h := range claims {
		if h.Removing || !strings.EqualFold(h.AppID, appID) || givenUp(h, t) {
			continue
		}
		out = append(out, AppClaim{Hostname: h.Hostname, Served: !neverServed(h, st)})
	}
	return out, nil
}

// givenUp: the claim's grace ended and no report came since. A later report
// settles it: a claim that outlives one is still the app's, as after a
// rollback, which ends the grace of every claim.
func givenUp(h model.CloudflareHostname, t model.CloudflareTunnel) bool {
	return h.GraceEnded() && (t.ReportedAt == nil || !t.ReportedAt.After(h.UpdatedAt))
}

// releasable: the claim's app is not in its server's last report, or the
// claim never got further than Winterflow.
func releasable(h model.CloudflareHostname, st command.TunnelState) bool {
	_, reported := reportedApp(st, h.AppID)
	return !reported || neverServed(h, st)
}

// neverServed: the claim's save never reached its server, as far as is known:
// it has no port, nothing was made for it and the last report does not have it.
func neverServed(h model.CloudflareHostname, st command.TunnelState) bool {
	return h.Port == 0 && !madeRecord(h) && !routed(st, h.AppID, h.Hostname)
}

// routed: the report has the hostname in the app.
func routed(st command.TunnelState, appID, hostname string) bool {
	app, _ := reportedApp(st, appID)
	return slices.ContainsFunc(app.Routes, func(r command.TunnelRoute) bool { return normal(r.Hostname) == hostname })
}

// Release gives up a hostname whose app is gone from its server without
// having been deleted through Winterflow, or whose save failed.
func (u *UseCase) Release(ctx context.Context, orgID, hostname string) error {
	h, err := u.claim(ctx, orgID, hostname)
	if err != nil {
		return err
	}
	t, err := u.tunnel(ctx, h.ServerID)
	if err != nil {
		return err
	}
	if !releasable(h, lastReport(t)) {
		return model.Rejected("The app that publishes " + h.Hostname + " is still on its server. Remove the address in the app's settings.")
	}
	marked, err := u.d.Repo.MarkRemoving(ctx, orgID, h.Hostname)
	if err != nil || !marked {
		return err
	}
	u.changedServer(ctx, orgID, h.ServerID)
	return nil
}

// claim is the org's claim of the hostname, or model.ErrNotFound.
func (u *UseCase) claim(ctx context.Context, orgID, hostname string) (model.CloudflareHostname, error) {
	hostname = normal(hostname)
	claims, err := u.d.Repo.ListHostnames(ctx, orgID)
	if err != nil {
		return model.CloudflareHostname{}, err
	}
	for _, h := range claims {
		if h.Hostname == hostname {
			return h, nil
		}
	}
	return model.CloudflareHostname{}, model.ErrNotFound
}

// Replace agrees to replace the DNS records in the way of the hostname, which
// must be the ones the user was shown. The worker compares them with
// Cloudflare's once more.
func (u *UseCase) Replace(ctx context.Context, orgID, serverID, hostname string, shown []model.DNSRecord) error {
	serverID, err := u.ownLiveServer(ctx, orgID, serverID)
	if err != nil {
		return err
	}
	h, err := u.claim(ctx, orgID, hostname)
	if err != nil {
		return err
	}
	if h.ServerID != serverID {
		return model.ErrNotFound
	}
	errStale := model.Rejected("The DNS records of " + h.Hostname + " changed meanwhile. Look at them again.")
	if h.State != model.HostnameConflict || len(shown) == 0 || len(shown) != len(h.Conflict) {
		return errStale
	}
	for _, r := range h.Conflict {
		if !slices.ContainsFunc(shown, r.Same) {
			return errStale
		}
	}
	// The stored ones: what a client sent is only compared.
	ok, err := u.d.Repo.SetReplace(ctx, orgID, h.Hostname, h.Conflict)
	if err != nil {
		return err
	}
	if !ok {
		return errStale
	}
	u.changedServer(ctx, orgID, serverID)
	return nil
}

// Retry has the server's tunnel looked at now.
func (u *UseCase) Retry(ctx context.Context, orgID, serverID string) error {
	serverID, err := u.ownLiveServer(ctx, orgID, serverID)
	if err != nil {
		return err
	}
	if err := u.d.Repo.Bump(ctx, serverID); err != nil {
		return err
	}
	u.wakeWorker()
	return nil
}
