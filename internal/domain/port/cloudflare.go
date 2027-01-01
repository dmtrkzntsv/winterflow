package port

import (
	"context"
	"errors"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// ErrLeaseLost: another worker took the server over, or a forced disconnect
// ended the pass. Nothing was written.
var ErrLeaseLost = errors.New("cloudflare: the lease is lost")

// ErrNotConnected: the organization has no Cloudflare connection any more, it
// is being disconnected, or it is not the one the pass works with (see
// Lease.ConnToken), so nothing new may be made for it. Nothing was
// written; the lease is still held.
var ErrNotConnected = errors.New("cloudflare: not connected")

// Lease is one acquisition of a server's tunnel row. Gen grows at each
// acquisition, so a worker that was taken over never writes again.
//
// Owner must be unique per acquisition (a random id, never a process name):
// a row that was deleted and made again counts Gen from the start.
//
// ConnToken is the TokenEncrypted of the connection the pass works with. The
// pass sets it; a new create id is stored for that connection only, and for
// none while it is "".
type Lease struct {
	ServerID  string
	Owner     string
	Gen       int64
	ConnToken string
}

// CloudflareRepository persists the organizations' Cloudflare connections,
// the servers' tunnels and the hostname claims. Every method with a Lease
// answers ErrLeaseLost, and writes nothing, once the lease is no longer held.
//
// want_rev is raised by every change the worker has to act on; a raise also
// ends a retry's wait (next_at, attempts), one that arrives during a pass
// included (see Finish).
type CloudflareRepository interface {
	// GetConnection returns the org's connection; model.ErrNotFound without one.
	GetConnection(ctx context.Context, orgID string) (model.CloudflareConnection, error)
	// SaveConnection stores c whole, replacing the org's connection. Only
	// Connect calls it: whoever changes a connection they read earlier would
	// bring back a deleted or replaced one (see SetConnectionState, SetZones).
	SaveConnection(ctx context.Context, c model.CloudflareConnection) error
	// SetConnectionState changes state and error while the org's connection
	// still has the token the caller worked with; applied is false, and nothing
	// changes, when it was replaced meanwhile or there is no connection. A
	// disconnecting connection stays so when state is unauthorized; the error
	// is stored, and applied is true.
	SetConnectionState(ctx context.Context, orgID, tokenEncrypted string, state model.CloudflareConnState, errText string) (applied bool, err error)
	// SetZones stores the zones read at at while the connection still has the
	// token they were read with; applied as above. That token works, so an
	// unauthorized connection is active again; a disconnecting one stays so.
	SetZones(ctx context.Context, orgID, tokenEncrypted string, zones []model.CloudflareZone, at time.Time) (applied bool, err error)
	// DeleteConnectionIfClean deletes the org's connection while it is
	// disconnecting and no tunnel id, record id or unresolved create id is
	// left; false otherwise (a reconnect meanwhile keeps the new connection).
	// While a pass holds a server of the org it answers false too, since the
	// pass may be about to make something: call it again after Finish. A
	// worker whose lease ran out is fenced off.
	DeleteConnectionIfClean(ctx context.Context, orgID string) (bool, error)
	// DisconnectingOrgs lists the orgs whose connection is disconnecting. A
	// process that dies before DeleteConnectionIfClean may leave one that no
	// server has work for: call that for each at start and now and then.
	DisconnectingOrgs(ctx context.Context) ([]string, error)

	// Claim publishes h.Hostname from h.AppID on h.ServerID (its other fields
	// are ignored). A claim of the same server and app is renewed: removing
	// is cleared (then the port waits for a fresh report and an old consent
	// to replace records is dropped) and claimed_at becomes now. holder is
	// the claim in the way when another app or server has the hostname;
	// nothing changes then. model.ErrNotFound when the org has no such server.
	// Claim several hostnames in a transaction each, or sorted in one outer
	// transaction: two that claim the same ones in another order deadlock.
	Claim(ctx context.Context, h model.CloudflareHostname, now time.Time) (holder *model.CloudflareHostname, err error)
	// ListHostnames lists the org's claims, ListServerHostnames a server's,
	// by hostname.
	ListHostnames(ctx context.Context, orgID string) ([]model.CloudflareHostname, error)
	ListServerHostnames(ctx context.Context, serverID string) ([]model.CloudflareHostname, error)
	// MarkRemoving marks the org's claim; false when there is none or it was
	// marked already.
	MarkRemoving(ctx context.Context, orgID, hostname string) (bool, error)
	// EndGrace ends the grace (see ApplyReport) of the app's claims on the
	// server that are not in keep, so the first report without a hostname the
	// user took out removes it. Call it once a save went through, with the
	// save's tunnel hostnames, and before a rollback, with none. A claim made
	// at or after before (in whole seconds, as claimed_at is stored) is left
	// alone: a later save's, when this answer is late. The zero time spares none.
	EndGrace(ctx context.Context, serverID, appID string, keep []string, before time.Time) error
	// ApplyReport stores an agent's report and updates the server's claims. A
	// claim younger than 15 minutes is in its grace: a report without it may
	// be older than its save, so it neither marks nor deletes the claim.
	// An app the report does not name is never evidence of a removal. A
	// report that is not newer changes nothing. changed says that the worker
	// or the pages have something new to read.
	ApplyReport(ctx context.Context, orgID, serverID string, st command.TunnelState, now time.Time) (changed bool, err error)
	// SetReplace stores the records the user agreed to replace and clears the
	// claim's error; false when the org has no such claim or it is being
	// removed.
	SetReplace(ctx context.Context, orgID, hostname string, recs []model.DNSRecord) (bool, error)
	// ClearReplace drops the consent only while it is still consumed.
	ClearReplace(ctx context.Context, l Lease, hostname string, consumed []model.DNSRecord) (bool, error)

	// ForceDisconnect forgets everything made at Cloudflare and deletes the
	// connection. The claims stay and wait for a fresh report. left names the
	// tunnels and records that may still exist there.
	ForceDisconnect(ctx context.Context, orgID string) (left []string, err error)
	// Bump makes a server's tunnel due now, BumpOrg all of an org's.
	Bump(ctx context.Context, serverID string) error
	BumpOrg(ctx context.Context, orgID string) error

	// GetTunnel returns a server's tunnel row; model.ErrNotFound without one.
	GetTunnel(ctx context.Context, serverID string) (model.CloudflareTunnel, error)
	// ListDue lists the servers with work at now that nobody holds: a change
	// not handled yet, or a last read-back (Finish's verified) a day old. A
	// row that was never verified is not due for that reason, so the pass
	// that creates a tunnel finishes as verified.
	ListDue(ctx context.Context, now time.Time) ([]string, error)
	// Acquire takes the lease unless somebody holds it at now. owner must be
	// unique per acquisition (see Lease). takeover: the
	// pass before did not finish, so Cloudflare is to be read first.
	Acquire(ctx context.Context, serverID, owner string, now, until time.Time) (l Lease, takeover, ok bool, err error)
	Renew(ctx context.Context, l Lease, until time.Time) error
	// Finish ends the pass and frees the lease. next and attempts are not
	// kept when want_rev was raised since Acquire: the server is due at once.
	Finish(ctx context.Context, l Lease, doneRev int64, next *time.Time, attempts int64, errText string, verified bool) error
	// SetTunnelIDs stores the tunnel's create id and id. A create id that is
	// not the stored one answers ErrNotConnected, and changes nothing, without
	// a connection, while it is disconnecting or when its token is not
	// l.ConnToken: write it down before the call
	// to Cloudflare, and do not make that call then.
	SetTunnelIDs(ctx context.Context, l Lease, createID, tunnelID string) error
	SetConfigHash(ctx context.Context, l Lease, hash string) error
	// SetHostname stores h's zone, create id, record id, state, conflict and
	// error, never what the claim says. model.ErrNotFound when the server has
	// no such claim any more: do not create anything for it. A new create id
	// is refused with ErrNotConnected as in SetTunnelIDs.
	SetHostname(ctx context.Context, l Lease, h model.CloudflareHostname) error
	// ClearRecord forgets the claim's record while it is still recordID (""
	// with a create id whose record was never found).
	ClearRecord(ctx context.Context, l Lease, hostname, recordID string) error
	// ClearTunnel forgets the tunnel while it is still tunnelID ("" as in
	// ClearRecord), with its config hash and its claims' ports.
	ClearTunnel(ctx context.Context, l Lease, tunnelID string) error
	// DeleteHostname deletes a claim that is still being removed, DeleteTunnel
	// the row of a server without claims, both only while want_rev is wantRev.
	DeleteHostname(ctx context.Context, l Lease, hostname string, wantRev int64) (bool, error)
	DeleteTunnel(ctx context.Context, l Lease, wantRev int64) (bool, error)
}

// CloudflareGrants persists the sign-ins under way at Cloudflare and what
// they gave (*repository/cloudflare.Repo).
type CloudflareGrants interface {
	SaveFlow(ctx context.Context, f model.CloudflareOAuthFlow) error
	// TakeFlow answers the flow and deletes it; model.ErrNotFound when there
	// is none (any more). It may have expired.
	TakeFlow(ctx context.Context, stateHash string) (model.CloudflareOAuthFlow, error)
	DeleteExpiredFlows(ctx context.Context, now time.Time) error

	// AddGrant stores a new grant that no connection has.
	AddGrant(ctx context.Context, g model.CloudflareGrant) error
	// GetGrant answers model.ErrNotFound without one.
	GetGrant(ctx context.Context, id string) (model.CloudflareGrant, error)
	// ConnectGrant stores c, as SaveConnection does, with the grant c.GrantID.
	// linked is false, and nothing changes, unless the grant is userID's and
	// of c's organization, was made after since, and was never linked.
	ConnectGrant(ctx context.Context, c model.CloudflareConnection, userID string, now, since time.Time) (linked bool, err error)

	// LeaseGrant lets owner renew the grant's tokens until until. It is
	// refused while somebody else may, when gen is not the grant's any more
	// and when the grant is being revoked.
	LeaseGrant(ctx context.Context, id string, gen int64, owner string, now, until time.Time) (bool, error)
	// ReleaseGrant ends owner's lease after a renewal that failed.
	ReleaseGrant(ctx context.Context, id, owner string) error
	// RenewGrant stores the new tokens of the grant while its generation is
	// still gen, and raises it. It asks for no lease: a late answer holds the
	// only refresh token that works.
	RenewGrant(ctx context.Context, id string, gen int64, accessEncrypted, refreshEncrypted string, expiresAt time.Time) (bool, error)

	// EndGrants marks for revoking the grants made until before and never
	// linked, and those linked until before that no connection has; none that
	// is being renewed.
	EndGrants(ctx context.Context, now, before time.Time) error
	// RevokingGrants are some of the marked ones, the oldest first.
	RevokingGrants(ctx context.Context) ([]model.CloudflareGrant, error)
	// DeleteGrant deletes the grant while its generation is still gen.
	DeleteGrant(ctx context.Context, id string, gen int64) (bool, error)
}

// TunnelClaims is what saving an app needs of the Cloudflare tunnel
// (*usecase/cloudflare.UseCase). It uses the database only: a save never waits
// for Cloudflare. Hostnames come lower-cased.
type TunnelClaims interface {
	// CheckTunnel says whether the app may publish the hostnames through the
	// server's tunnel (model.Rejected when not). It changes nothing.
	CheckTunnel(ctx context.Context, serverID, appID string, hostnames []string) error
	// ClaimTunnel claims them for the app, before its save is sent. When one
	// is refused nothing changes. The app's other claims keep their grace.
	ClaimTunnel(ctx context.Context, serverID, appID string, hostnames []string) error
	// EndGraceTunnel is CloudflareRepository.EndGrace: for a save that went
	// through, a create that was refused and a rollback.
	EndGraceTunnel(ctx context.Context, serverID, appID string, keep []string, before time.Time) error
}
