package cloudflare

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	appuc "winterflow/internal/domain/usecase/app"
)

// PublicationStatus is how far a hostname got.
type PublicationStatus string

const (
	// StatusPublishing: its port or its DNS record is not there yet.
	StatusPublishing PublicationStatus = "publishing"
	// StatusConnecting: the record is, but the server does not serve it yet.
	StatusConnecting PublicationStatus = "connecting"
	StatusLive       PublicationStatus = "live"
	// StatusConflict: other DNS records are in the way (Conflict).
	StatusConflict PublicationStatus = "conflict"
	// StatusUnclaimed: the app has it, but nobody published it (Publish).
	StatusUnclaimed PublicationStatus = "unclaimed"
	StatusRemoving  PublicationStatus = "removing"
	// StatusDisconnected: published again once an account is connected.
	StatusDisconnected PublicationStatus = "disconnected"
	StatusError        PublicationStatus = "error"
	// StatusOffline: the server's agent has gone silent (offlineAfter).
	StatusOffline PublicationStatus = "offline"
)

// offlineAfter is how old a server's last report may be. It sends one a
// minute.
const offlineAfter = 3 * time.Minute

// errTokenGone is what holds a hostname up once Cloudflare refused the token.
const errTokenGone = "Cloudflare no longer accepts the stored API token. Replace the token in Settings, Cloudflare."

// Publication is one hostname of an app and its state. Error may come with
// any status but live: what holds it up. Releasable: Release would take the
// hostname.
type Publication struct {
	Hostname   string            `json:"hostname"`
	AppID      string            `json:"app_id"`
	ServerID   string            `json:"server_id"`
	Status     PublicationStatus `json:"status"`
	Error      string            `json:"error"`
	Conflict   []model.DNSRecord `json:"conflict"`
	Releasable bool              `json:"releasable"`
}

// ConnectorView is what a server's agent says about its connector.
type ConnectorView struct {
	Container   string `json:"container"`
	Connections int    `json:"connections"`
	Error       string `json:"error"`
}

// PublicationsView is what a server publishes.
type PublicationsView struct {
	Connected bool `json:"connected"`
	// State is the connection's, "" without one.
	State        model.CloudflareConnState `json:"state"`
	Publications []Publication             `json:"publications"`
	Connector    ConnectorView             `json:"connector"`
}

// ConnectionAuth is how an account is connected.
type ConnectionAuth string

const (
	AuthToken ConnectionAuth = "token"
	AuthOAuth ConnectionAuth = "oauth"
)

// ConnectionView is the org's connection, without its token.
type ConnectionView struct {
	Connected   bool                      `json:"connected"`
	State       model.CloudflareConnState `json:"state"`
	Error       string                    `json:"error"`
	AccountName string                    `json:"account_name"`
	Zones       []model.CloudflareZone    `json:"zones"`
	ZonesAt     *time.Time                `json:"zones_at"`
	// Publications are the hostnames claimed on every server.
	Publications []Publication `json:"publications"`
	// CanConnect is false without ENCRYPTION_KEY.
	CanConnect bool `json:"can_connect"`
	// Auth is how the account is connected, "" without a connection.
	Auth ConnectionAuth `json:"auth"`
	// CanOAuth: a person can connect by allowing access at Cloudflare.
	CanOAuth bool `json:"can_oauth"`
}

// Connection is the org's connection and everything published on it.
func (u *UseCase) Connection(ctx context.Context, orgID string) (ConnectionView, error) {
	v := ConnectionView{Zones: []model.CloudflareZone{}, Publications: []Publication{}, CanConnect: u.d.Box != nil, CanOAuth: u.canOAuth()}
	conn, err := u.connection(ctx, orgID)
	if err != nil {
		return ConnectionView{}, err
	}
	if conn != nil {
		v.Connected, v.State, v.Error, v.AccountName = true, conn.State, conn.Error, conn.AccountName
		v.Auth = AuthToken
		if conn.GrantID != "" {
			v.Auth = AuthOAuth
		}
		v.Zones = append(v.Zones, conn.Zones...)
		if !conn.ZonesAt.IsZero() {
			v.ZonesAt = &conn.ZonesAt
		}
	}
	claims, err := u.d.Repo.ListHostnames(ctx, orgID)
	if err != nil {
		return ConnectionView{}, err
	}
	tunnels, now := map[string]model.CloudflareTunnel{}, u.now()
	for _, h := range claims {
		t, ok := tunnels[h.ServerID]
		if !ok {
			if t, err = u.tunnel(ctx, h.ServerID); err != nil {
				return ConnectionView{}, err
			}
			tunnels[h.ServerID] = t
		}
		v.Publications = append(v.Publications, publicationOf(conn, h, t, lastReport(t), now))
	}
	return v, u.explainSilence(ctx, v.Publications)
}

// Publications are the server's hostnames (one app's when appID is given),
// with those its agent reports that nobody published.
func (u *UseCase) Publications(ctx context.Context, orgID, serverID, appID string) (PublicationsView, error) {
	serverID, err := u.ownServer(ctx, orgID, serverID)
	if err != nil {
		return PublicationsView{}, err
	}
	conn, err := u.connection(ctx, orgID)
	if err != nil {
		return PublicationsView{}, err
	}
	claims, err := u.d.Repo.ListServerHostnames(ctx, serverID)
	if err != nil {
		return PublicationsView{}, err
	}
	t, err := u.tunnel(ctx, serverID)
	if err != nil {
		return PublicationsView{}, err
	}
	st, now := lastReport(t), u.now()
	v := PublicationsView{Connected: conn != nil, Publications: []Publication{}, Connector: ConnectorView{
		Container: cmp.Or(st.Container, command.TunnelContainerNone), Connections: st.Connections, Error: command.ExternalText(st.Error),
	}}
	if conn != nil {
		v.State = conn.State
	}
	type key struct{ app, hostname string }
	claimed := map[key]bool{}
	for _, h := range claims {
		claimed[key{h.AppID, h.Hostname}] = true
		if appID == "" || h.AppID == appID {
			v.Publications = append(v.Publications, publicationOf(conn, h, t, st, now))
		}
	}
	if err := u.explainSilence(ctx, v.Publications); err != nil {
		return PublicationsView{}, err
	}
	for _, a := range st.Apps {
		if appID != "" && a.AppID != appID {
			continue
		}
		for _, r := range a.Routes {
			k := key{a.AppID, normal(r.Hostname)}
			if claimed[k] || appuc.ValidateCheckDomain(k.hostname) != nil {
				continue
			}
			claimed[k] = true
			v.Publications = append(v.Publications, Publication{
				Hostname: k.hostname, AppID: a.AppID, ServerID: serverID, Status: StatusUnclaimed, Conflict: []model.DNSRecord{},
			})
		}
	}
	slices.SortStableFunc(v.Publications, func(a, b Publication) int {
		return cmp.Or(strings.Compare(a.Hostname, b.Hostname), strings.Compare(a.AppID, b.AppID))
	})
	return v, nil
}

// explainSilence tells an agent that is too old to send reports, after a
// downgrade say, from a server that is offline.
func (u *UseCase) explainSilence(ctx context.Context, pubs []Publication) error {
	reports := map[string]bool{} // by server
	for i, p := range pubs {
		if p.Status != StatusOffline {
			continue
		}
		ok, known := reports[p.ServerID]
		if !known {
			var err error
			if ok, err = u.d.Features.ServerHasFeature(ctx, p.ServerID, command.FeatureTunnel); err != nil {
				return err
			}
			reports[p.ServerID] = ok
		}
		if !ok {
			pubs[i].Status, pubs[i].Error = StatusError, errAgentTooOld.Error()
		}
	}
	return nil
}

// publicationOf is the claim as the pages show it. conn is nil without a
// connection; st is t's report.
func publicationOf(conn *model.CloudflareConnection, h model.CloudflareHostname, t model.CloudflareTunnel, st command.TunnelState, now time.Time) Publication {
	p := Publication{
		Hostname: h.Hostname, AppID: h.AppID, ServerID: h.ServerID, Conflict: []model.DNSRecord{},
		Releasable: !h.Removing && releasable(h, st),
	}
	p.Status, p.Error = statusOf(conn, h, t, st, now)
	if p.Status == StatusConflict {
		p.Conflict = append(p.Conflict, h.Conflict...)
	}
	return p
}

// statusOf is a claim's status and what holds it up. A site that is up stays
// live with a refused token; whatever still needs Cloudflare says what to do.
// offline replaces only what the server itself has to do.
func statusOf(conn *model.CloudflareConnection, h model.CloudflareHostname, t model.CloudflareTunnel, st command.TunnelState, now time.Time) (PublicationStatus, string) {
	refused := conn != nil && conn.State == model.CloudflareConnUnauthorized
	// why is what holds the claim up, the first text that is not empty.
	why := func(texts ...string) string {
		if refused {
			return connectAgain(conn)
		}
		return cmp.Or(texts...)
	}
	silent := offline(t, now)
	switch {
	case h.Removing:
		if !madeRecord(h) {
			return StatusRemoving, cmp.Or(h.Error, t.Error) // needs nothing of Cloudflare
		}
		return StatusRemoving, why(h.Error, t.Error)
	case conn == nil:
		return StatusDisconnected, ""
	case h.State == model.HostnameConflict && len(h.Replace) > 0 && conn.State == model.CloudflareConnActive:
		// The user agreed; the pass uses the consent up or ends it.
		return StatusPublishing, cmp.Or(h.Error, t.Error)
	case h.State == model.HostnameConflict:
		return StatusConflict, why(h.Error)
	case h.State == model.HostnameError:
		return StatusError, why(h.Error, t.Error)
	case !silent && live(h, t, st):
		return StatusLive, ""
	case conn.State == model.CloudflareConnDisconnecting:
		return StatusDisconnected, ""
	}
	connector := connectorError(t, st)
	recorded := h.State == model.HostnameActive
	switch {
	case refused && !recorded:
		return StatusError, connectAgain(conn)
	case silent:
		return StatusOffline, ""
	case refused && (h.Port == 0 || !runs(t, st)):
		return StatusError, connectAgain(conn)
	case h.Port == 0 || !recorded:
		return StatusPublishing, cmp.Or(h.Error, t.Error, connector)
	}
	return StatusConnecting, why(connector, t.Error)
}

// offline: the server's agent, which reports every minute, has gone silent.
// One that never reported is waited for.
func offline(t model.CloudflareTunnel, now time.Time) bool {
	return t.ReportedAt != nil && now.Sub(*t.ReportedAt) > offlineAfter
}

// runs: the agent has the server's tunnel and its token, so the connector
// comes up without Cloudflare's API.
func runs(t model.CloudflareTunnel, st command.TunnelState) bool {
	return t.TunnelID != "" && st.TunnelID == t.TunnelID &&
		(st.Container == command.TunnelContainerRunning || st.Container == command.TunnelContainerStarting)
}

// live: the record leads to the server's tunnel, which the agent runs,
// connected and with the hostname in the configuration it applied.
func live(h model.CloudflareHostname, t model.CloudflareTunnel, st command.TunnelState) bool {
	return h.State == model.HostnameActive && h.Port != 0 && t.TunnelID != "" && st.TunnelID == t.TunnelID &&
		st.Container != command.TunnelContainerUnmanaged && st.Connections > 0 &&
		slices.ContainsFunc(st.Serving, func(s string) bool { return normal(s) == h.Hostname })
}

// connectorError is what is wrong with the connector of the server's tunnel.
func connectorError(t model.CloudflareTunnel, st command.TunnelState) string {
	if t.TunnelID == "" || st.TunnelID != t.TunnelID {
		return ""
	}
	if st.Error == "" && st.Container == command.TunnelContainerFailed {
		return "The Cloudflare Tunnel connector does not run on the server."
	}
	return command.ExternalText(st.Error)
}
