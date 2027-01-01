package model

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ViaCloudflare is the via of a hostname published through the server's
// Cloudflare tunnel.
const ViaCloudflare = "cloudflare"

// CloudflareZone is a domain of the connected account.
type CloudflareZone struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// Usable: Cloudflare serves the zone, so a hostname can be published on it.
func (z CloudflareZone) Usable() bool { return z.Status == cloudflareZoneActive }

// cloudflareZoneActive is the status of a zone Cloudflare serves.
const cloudflareZoneActive = "active"

// CloudflareConnState is the state of an organization's connection.
type CloudflareConnState string

const (
	CloudflareConnActive CloudflareConnState = "active"
	// CloudflareConnUnauthorized: Cloudflare refused the token; nothing is
	// done until the user connects again.
	CloudflareConnUnauthorized  CloudflareConnState = "unauthorized"
	CloudflareConnDisconnecting CloudflareConnState = "disconnecting"
)

// CloudflareConnection is an organization's Cloudflare account.
type CloudflareConnection struct {
	OrgID       string
	AccountID   string
	AccountName string
	// TokenEncrypted is the sealed API token; it is never returned or logged.
	TokenEncrypted string
	State          CloudflareConnState
	Zones          []CloudflareZone
	ZonesAt        time.Time
	Error          string
}

// CloudflareTunnel is a server's tunnel and the reconciler's state for it.
type CloudflareTunnel struct {
	ServerID string
	OrgID    string
	// CreateID is stored before the tunnel is created and marks it as ours.
	CreateID string
	TunnelID string
	// Report is the agent's last tunnel.state, ordered by Epoch and Seq.
	Report     json.RawMessage
	Epoch      int64
	Seq        int64
	ReportedAt *time.Time
	ConfigHash string
	// WantRev is raised by every change; DoneRev is the WantRev the last
	// finished pass started from.
	WantRev    int64
	DoneRev    int64
	Attempts   int64
	NextAt     *time.Time
	Error      string
	LeaseOwner string
	// LeaseGen grows at each acquisition; every write of a pass names it.
	LeaseGen   int64
	LeaseUntil *time.Time
	VerifiedAt *time.Time
}

// HostnameState is what was done at Cloudflare for a claimed hostname.
type HostnameState string

const (
	HostnamePending  HostnameState = "pending"
	HostnameActive   HostnameState = "active"
	HostnameConflict HostnameState = "conflict"
	HostnameError    HostnameState = "error"
)

// DNSRecord is a record as Cloudflare shows it.
type DNSRecord struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Name       string `json:"name"`
	Content    string `json:"content"`
	Comment    string `json:"comment"`
	Proxied    bool   `json:"proxied"`
	ModifiedOn string `json:"modified_on"`
}

// Same reports whether o is the record the user saw as r: id, type, content,
// proxied and modification time.
func (r DNSRecord) Same(o DNSRecord) bool {
	return r.ID == o.ID && r.Type == o.Type && r.Content == o.Content &&
		r.Proxied == o.Proxied && r.ModifiedOn == o.ModifiedOn
}

// CloudflareHostname is a claim (a user published Hostname from this app on
// this server) and what was made for it at Cloudflare.
type CloudflareHostname struct {
	OrgID     string
	Hostname  string
	ServerID  string
	AppID     string
	ClaimedAt time.Time
	Port      int // 0: not reported
	Removing  bool
	ZoneID    string
	// CreateID is stored before the record is created and marks it as ours.
	CreateID string
	RecordID string
	State    HostnameState
	// Conflict are the records found in the way; Replace the ones the user
	// agreed to replace.
	Conflict []DNSRecord
	Replace  []DNSRecord
	Error    string
	// UpdatedAt is read only: every write sets it.
	UpdatedAt time.Time
}

// GraceEnded reports whether the app may lose the claim with its server's
// next report: it was saved without the hostname, or rolled back.
func (h CloudflareHostname) GraceEnded() bool { return h.ClaimedAt.Unix() <= 0 }

// ZoneFor is the longest active zone that is hostname or its parent by exactly
// one label: Cloudflare's free certificate covers no deeper name. reason is
// empty when ok, else says why hostname cannot be published. Both names come
// trimmed; case is ignored.
func ZoneFor(zones []CloudflareZone, hostname string) (z CloudflareZone, reason string) {
	host := strings.ToLower(hostname)
	levels := 0
	for _, c := range zones {
		name := strings.ToLower(c.Name)
		if !c.Usable() || len(name) <= len(z.Name) {
			continue
		}
		if host == name {
			z, levels = c, 0
		} else if sub, ok := strings.CutSuffix(host, "."+name); ok {
			z, levels = c, strings.Count(sub, ".")+1
		}
	}
	switch {
	case z.Name == "":
		return z, hostname + " is not on a connected domain. Choose a name on one of the connected domains, " +
			"or add its domain to the Cloudflare account and refresh the list in Settings, Cloudflare."
	case levels > 1:
		count := "two"
		if levels > 2 {
			count = strconv.Itoa(levels)
		}
		return CloudflareZone{}, fmt.Sprintf("%s is %s levels below %s; Cloudflare's certificate covers only one level. Choose a name directly below the domain.",
			hostname, count, strings.ToLower(z.Name))
	}
	return z, ""
}
