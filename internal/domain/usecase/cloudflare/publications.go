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
)

// Publication is one hostname of an app and its state. Error may come with
// any status but live: what holds it up. Releasable: the server's last report
// does not name the app, so Release would take the hostname.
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
	Connected    bool          `json:"connected"`
	Publications []Publication `json:"publications"`
	Connector    ConnectorView `json:"connector"`
}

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
}

// Connection is the org's connection and everything published on it.
func (u *UseCase) Connection(ctx context.Context, orgID string) (ConnectionView, error) {
	v := ConnectionView{Zones: []model.CloudflareZone{}, Publications: []Publication{}, CanConnect: u.d.Box != nil}
	conn, err := u.connection(ctx, orgID)
	if err != nil {
		return ConnectionView{}, err
	}
	if conn != nil {
		v.Connected, v.State, v.Error, v.AccountName = true, conn.State, conn.Error, conn.AccountName
		v.Zones = append(v.Zones, conn.Zones...)
		if !conn.ZonesAt.IsZero() {
			v.ZonesAt = &conn.ZonesAt
		}
	}
	claims, err := u.d.Repo.ListHostnames(ctx, orgID)
	if err != nil {
		return ConnectionView{}, err
	}
	tunnels := map[string]model.CloudflareTunnel{}
	for _, h := range claims {
		t, ok := tunnels[h.ServerID]
		if !ok {
			if t, err = u.tunnel(ctx, h.ServerID); err != nil {
				return ConnectionView{}, err
			}
			tunnels[h.ServerID] = t
		}
		v.Publications = append(v.Publications, publicationOf(conn, h, t, lastReport(t)))
	}
	return v, nil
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
	st := lastReport(t)
	v := PublicationsView{Connected: conn != nil, Publications: []Publication{}, Connector: ConnectorView{
		Container: cmp.Or(st.Container, command.TunnelContainerNone), Connections: st.Connections, Error: command.ExternalText(st.Error),
	}}
	type key struct{ app, hostname string }
	claimed := map[key]bool{}
	for _, h := range claims {
		claimed[key{h.AppID, h.Hostname}] = true
		if appID == "" || h.AppID == appID {
			v.Publications = append(v.Publications, publicationOf(conn, h, t, st))
		}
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

// publicationOf is the claim as the pages show it. conn is nil without a
// connection; st is t's report.
func publicationOf(conn *model.CloudflareConnection, h model.CloudflareHostname, t model.CloudflareTunnel, st command.TunnelState) Publication {
	_, reported := reportedApp(st, h.AppID)
	p := Publication{
		Hostname: h.Hostname, AppID: h.AppID, ServerID: h.ServerID, Conflict: []model.DNSRecord{},
		Releasable: !reported && !h.Removing,
	}
	p.Status, p.Error = statusOf(conn, h, t, st)
	if p.Status == StatusConflict {
		p.Conflict = append(p.Conflict, h.Conflict...)
	}
	return p
}

// statusOf is a claim's status and what holds it up. A refused token does not
// change it: a site that is up stays up.
func statusOf(conn *model.CloudflareConnection, h model.CloudflareHostname, t model.CloudflareTunnel, st command.TunnelState) (PublicationStatus, string) {
	connector := connectorError(t, st)
	switch {
	case h.Removing:
		return StatusRemoving, cmp.Or(h.Error, t.Error)
	case conn == nil:
		return StatusDisconnected, ""
	case h.State == model.HostnameConflict:
		return StatusConflict, h.Error
	case h.State == model.HostnameError:
		return StatusError, cmp.Or(h.Error, t.Error)
	case h.Port == 0 || h.State != model.HostnameActive:
		if conn.State == model.CloudflareConnDisconnecting {
			return StatusDisconnected, ""
		}
		return StatusPublishing, cmp.Or(h.Error, t.Error, connector)
	case live(h, t, st):
		return StatusLive, ""
	}
	return StatusConnecting, cmp.Or(connector, t.Error)
}

// live: the agent runs the server's tunnel, connected and with the hostname in
// the configuration it applied.
func live(h model.CloudflareHostname, t model.CloudflareTunnel, st command.TunnelState) bool {
	return t.TunnelID != "" && st.TunnelID == t.TunnelID && st.Container != command.TunnelContainerUnmanaged && st.Connections > 0 &&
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
