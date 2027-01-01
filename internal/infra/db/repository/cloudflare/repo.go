// Package cloudflare implements port.CloudflareRepository over the
// cloudflare_* tables.
//
// The tunnel row is the mutex of its server's claims. Locks are taken in one
// order everywhere: the servers row, apps rows (both only by callers and
// Claim), tunnel rows by server id, the connection, then hostname rows.
package cloudflare

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
	"winterflow/internal/infra/db/types"
	"winterflow/pkg/logger"
)

// Row and parameter types are SQLite's; pgsql.go converts Postgres's
// identically shaped ones.
type (
	connectionRow                = sqlitegen.CloudflareConnection
	tunnelRow                    = sqlitegen.CloudflareTunnel
	hostnameRow                  = sqlitegen.CloudflareHostname
	acquireLeaseParams           = sqlitegen.AcquireCloudflareLeaseParams
	claimHostnameParams          = sqlitegen.ClaimCloudflareHostnameParams
	clearPortsParams             = sqlitegen.ClearCloudflarePortsParams
	clearRecordParams            = sqlitegen.ClearCloudflareRecordParams
	clearReplaceParams           = sqlitegen.ClearCloudflareReplaceParams
	clearTunnelParams            = sqlitegen.ClearCloudflareTunnelParams
	deleteCleanParams            = sqlitegen.DeleteCleanCloudflareConnectionParams
	deleteHostnameParams         = sqlitegen.DeleteCloudflareHostnameParams
	deleteTunnelParams           = sqlitegen.DeleteCloudflareTunnelParams
	deleteRemovingHostnameParams = sqlitegen.DeleteRemovingCloudflareHostnameParams
	finishPassParams             = sqlitegen.FinishCloudflarePassParams
	forgetHostnamesParams        = sqlitegen.ForgetCloudflareHostnamesParams
	getHostnameParams            = sqlitegen.GetCloudflareHostnameParams
	insertTunnelParams           = sqlitegen.InsertCloudflareTunnelParams
	listDueTunnelsParams         = sqlitegen.ListDueCloudflareTunnelsParams
	lockServerInOrgParams        = sqlitegen.LockServerInOrgParams
	markAppRemovingParams        = sqlitegen.MarkCloudflareAppRemovingParams
	markHostnameRemovingParams   = sqlitegen.MarkCloudflareHostnameRemovingParams
	markServerRemovingParams     = sqlitegen.MarkCloudflareServerRemovingParams
	renewLeaseParams             = sqlitegen.RenewCloudflareLeaseParams
	setClaimedAtParams           = sqlitegen.SetCloudflareClaimedAtParams
	setConfigHashParams          = sqlitegen.SetCloudflareConfigHashParams
	setConnectionStateParams     = sqlitegen.SetCloudflareConnectionStateParams
	setHostnamePortParams        = sqlitegen.SetCloudflareHostnamePortParams
	setHostnameResultParams      = sqlitegen.SetCloudflareHostnameResultParams
	setReplaceParams             = sqlitegen.SetCloudflareReplaceParams
	setTunnelIDsParams           = sqlitegen.SetCloudflareTunnelIDsParams
	setZonesParams               = sqlitegen.SetCloudflareZonesParams
	storeReportParams            = sqlitegen.StoreCloudflareReportParams
	touchReportParams            = sqlitegen.TouchCloudflareReportParams
	upsertConnectionParams       = sqlitegen.UpsertCloudflareConnectionParams
)

type querier interface {
	grantQuerier

	AcquireCloudflareLease(ctx context.Context, db backend.DBTX, p acquireLeaseParams) error
	BumpCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) error
	ClaimCloudflareHostname(ctx context.Context, db backend.DBTX, p claimHostnameParams) (int64, error)
	ClearCloudflarePorts(ctx context.Context, db backend.DBTX, p clearPortsParams) error
	ClearCloudflareRecord(ctx context.Context, db backend.DBTX, p clearRecordParams) error
	ClearCloudflareReplace(ctx context.Context, db backend.DBTX, p clearReplaceParams) (int64, error)
	ClearCloudflareTunnel(ctx context.Context, db backend.DBTX, p clearTunnelParams) (int64, error)
	DeleteCleanCloudflareConnection(ctx context.Context, db backend.DBTX, p deleteCleanParams) (int64, error)
	DeleteCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) error
	DeleteCloudflareHostname(ctx context.Context, db backend.DBTX, p deleteHostnameParams) error
	DeleteCloudflareTunnel(ctx context.Context, db backend.DBTX, p deleteTunnelParams) (int64, error)
	DeleteRemovingCloudflareHostname(ctx context.Context, db backend.DBTX, p deleteRemovingHostnameParams) (int64, error)
	FinishCloudflarePass(ctx context.Context, db backend.DBTX, p finishPassParams) error
	ForgetCloudflareHostnames(ctx context.Context, db backend.DBTX, p forgetHostnamesParams) error
	ForgetCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) error
	GetCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) (connectionRow, error)
	GetCloudflareHostname(ctx context.Context, db backend.DBTX, p getHostnameParams) (hostnameRow, error)
	GetCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) (tunnelRow, error)
	InsertCloudflareTunnel(ctx context.Context, db backend.DBTX, p insertTunnelParams) error
	ListCloudflareHostnames(ctx context.Context, db backend.DBTX, orgID string) ([]hostnameRow, error)
	ListDisconnectingCloudflareOrgs(ctx context.Context, db backend.DBTX) ([]string, error)
	ListDueCloudflareTunnels(ctx context.Context, db backend.DBTX, p listDueTunnelsParams) ([]string, error)
	ListOrgCloudflareTunnelServers(ctx context.Context, db backend.DBTX, orgID string) ([]string, error)
	ListServerCloudflareHostnames(ctx context.Context, db backend.DBTX, serverID string) ([]hostnameRow, error)
	LockCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) (connectionRow, error)
	LockCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) (tunnelRow, error)
	LockOrgCloudflareTunnels(ctx context.Context, db backend.DBTX, orgID string) ([]tunnelRow, error)
	LockServerInOrg(ctx context.Context, db backend.DBTX, p lockServerInOrgParams) (string, error)
	MarkCloudflareAppRemoving(ctx context.Context, db backend.DBTX, p markAppRemovingParams) (int64, error)
	MarkCloudflareHostnameRemoving(ctx context.Context, db backend.DBTX, p markHostnameRemovingParams) (int64, error)
	MarkCloudflareServerRemoving(ctx context.Context, db backend.DBTX, p markServerRemovingParams) (int64, error)
	RenewCloudflareLease(ctx context.Context, db backend.DBTX, p renewLeaseParams) (int64, error)
	SetCloudflareClaimedAt(ctx context.Context, db backend.DBTX, p setClaimedAtParams) error
	SetCloudflareConfigHash(ctx context.Context, db backend.DBTX, p setConfigHashParams) (int64, error)
	SetCloudflareConnectionState(ctx context.Context, db backend.DBTX, p setConnectionStateParams) (int64, error)
	SetCloudflareHostnamePort(ctx context.Context, db backend.DBTX, p setHostnamePortParams) error
	SetCloudflareHostnameResult(ctx context.Context, db backend.DBTX, p setHostnameResultParams) (int64, error)
	SetCloudflareReplace(ctx context.Context, db backend.DBTX, p setReplaceParams) (int64, error)
	SetCloudflareTunnelIDs(ctx context.Context, db backend.DBTX, p setTunnelIDsParams) (int64, error)
	SetCloudflareZones(ctx context.Context, db backend.DBTX, p setZonesParams) (int64, error)
	StoreCloudflareReport(ctx context.Context, db backend.DBTX, p storeReportParams) error
	TouchCloudflareReport(ctx context.Context, db backend.DBTX, p touchReportParams) error
	UpsertCloudflareConnection(ctx context.Context, db backend.DBTX, p upsertConnectionParams) error
}

const (
	// claimGrace is how long after its save no report takes a claim away: the
	// save may still be under way, or the report be older than it.
	claimGrace = 15 * time.Minute
	// epochSilence is how long a higher epoch must have been silent before a
	// lower one is taken (the agent lost its file and its clock went back).
	epochSilence = 10 * time.Minute
	// verifyEvery is how often a server's tunnel and records are read back.
	verifyEvery = 24 * time.Hour
	// emptyList is an empty list (of zones, of DNS records) as stored.
	emptyList = "[]"
)

// Repo is the Cloudflare repository.
type Repo struct {
	tx  *backend.TxManager
	q   querier
	log *logger.Logger
	// uuidIDs: ids are compared as uuid outside this package's tables
	// (Postgres), see id.
	uuidIDs bool
	now     func() time.Time
}

var _ port.CloudflareRepository = (*Repo)(nil)

// New builds the repository for driver (backend.SQLite or backend.Postgres).
func New(tx *backend.TxManager, driver string, log *logger.Logger) (*Repo, error) {
	switch driver {
	case backend.SQLite:
		return &Repo{tx: tx, q: sqliteQuerier{}, log: log, now: time.Now}, nil
	case backend.Postgres:
		return &Repo{tx: tx, q: pgsqlQuerier{}, log: log, uuidIDs: true, now: time.Now}, nil
	}
	return nil, fmt.Errorf("cloudflare repository: unknown database driver %q", driver)
}

// SetNow replaces the repository's clock, for tests that have their own.
func (r *Repo) SetNow(now func() time.Time) { r.now = now }

func at(t time.Time) *types.DateTime {
	dt := types.DateTime(t)
	return &dt
}

func timePtr(dt *types.DateTime) *time.Time {
	if dt == nil {
		return nil
	}
	t := dt.Time()
	return &t
}

func affected(n int64, err error) (bool, error) { return n > 0, err }

// notFound maps a missing row to model.ErrNotFound.
func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	return err
}

// id is s as the tables of this package hold an organization, server or app
// id, which they compare as text: the canonical form of a UUID. ok is false
// when s names nothing. Postgres compares the ids of organizations, servers
// and apps as uuid, so another spelling there is the same id, and what is not
// a UUID names nothing; SQLite compares text, so another spelling names
// nothing.
func (r *Repo) id(s string) (id string, ok bool) {
	if !validText(s) {
		return "", false
	}
	u, err := uuid.Parse(s)
	if err != nil || len(s) != 36 {
		return s, !r.uuidIDs
	}
	id = u.String()
	return id, id == s || r.uuidIDs
}

// validText reports whether s can be compared with stored text: Postgres
// refuses a statement with a NUL byte or invalid UTF-8.
func validText(s string) bool {
	return s != "" && !strings.ContainsRune(s, 0) && utf8.ValidString(s)
}

// hostKey is a hostname as the claims hold it; ok is false when no claim can
// have it.
func hostKey(hostname string) (key string, ok bool) {
	return strings.ToLower(hostname), validText(hostname)
}

// cleanText makes any text storable.
func cleanText(s string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
}

// marshal is v as JSON text; NUL bytes come out escaped, a nil list as [].
func marshal[T any](v []T) (string, error) {
	if len(v) == 0 {
		return emptyList, nil
	}
	raw, err := json.Marshal(v)
	return string(raw), err
}

// Connections.

// GetConnection returns the org's connection.
func (r *Repo) GetConnection(ctx context.Context, orgID string) (model.CloudflareConnection, error) {
	orgID, ok := r.id(orgID)
	if !ok {
		return model.CloudflareConnection{}, model.ErrNotFound
	}
	row, err := r.q.GetCloudflareConnection(ctx, r.tx.Querier(ctx), orgID)
	if err != nil {
		return model.CloudflareConnection{}, notFound(err)
	}
	c := model.CloudflareConnection{
		OrgID: row.OrgID, AccountID: row.AccountID, AccountName: row.AccountName, TokenEncrypted: row.TokenEncrypted, GrantID: row.GrantID,
		State: model.CloudflareConnState(row.State), Error: row.Error,
	}
	if row.ZonesAt != nil {
		c.ZonesAt = row.ZonesAt.Time()
	}
	if err := json.Unmarshal([]byte(row.Zones), &c.Zones); err != nil {
		return model.CloudflareConnection{}, fmt.Errorf("cloudflare connection %s: zones: %w", orgID, err)
	}
	return c, nil
}

// SaveConnection stores c whole; an existing one keeps its created_at.
func (r *Repo) SaveConnection(ctx context.Context, c model.CloudflareConnection) error {
	orgID, ok := r.id(c.OrgID)
	if !ok {
		return model.ErrNotFound
	}
	zones, err := marshal(c.Zones)
	if err != nil {
		return err
	}
	now := types.DateTime(r.now())
	p := upsertConnectionParams{
		OrgID: orgID, AccountID: cleanText(c.AccountID), AccountName: cleanText(c.AccountName), TokenEncrypted: c.TokenEncrypted,
		State: string(c.State), Zones: zones, Error: cleanText(c.Error), GrantID: c.GrantID, CreatedAt: now, UpdatedAt: now,
	}
	if !c.ZonesAt.IsZero() {
		p.ZonesAt = at(c.ZonesAt)
	}
	return r.q.UpsertCloudflareConnection(ctx, r.tx.Querier(ctx), p)
}

// SetConnectionState changes the state and the error of a connection that
// still has the token tokenEncrypted.
func (r *Repo) SetConnectionState(ctx context.Context, orgID, tokenEncrypted string, state model.CloudflareConnState, errText string) (bool, error) {
	orgID, ok := r.id(orgID)
	if !ok || !validText(tokenEncrypted) {
		return false, nil
	}
	return affected(r.q.SetCloudflareConnectionState(ctx, r.tx.Querier(ctx), setConnectionStateParams{
		State: string(state), Error: cleanText(errText), UpdatedAt: types.DateTime(r.now()), OrgID: orgID, TokenEncrypted: tokenEncrypted,
	}))
}

// SetZones stores the zones of a connection that still has the token
// tokenEncrypted.
func (r *Repo) SetZones(ctx context.Context, orgID, tokenEncrypted string, zones []model.CloudflareZone, zonesAt time.Time) (bool, error) {
	orgID, ok := r.id(orgID)
	if !ok || !validText(tokenEncrypted) {
		return false, nil
	}
	list, err := marshal(zones)
	if err != nil {
		return false, err
	}
	return affected(r.q.SetCloudflareZones(ctx, r.tx.Querier(ctx), setZonesParams{
		Zones: list, ZonesAt: at(zonesAt), UpdatedAt: types.DateTime(r.now()), OrgID: orgID, TokenEncrypted: tokenEncrypted,
	}))
}

// DeleteConnectionIfClean deletes a disconnecting connection with nothing
// left at Cloudflare and no pass under way. The org's tunnel rows are locked
// first, so no pass starts or stores an id between the check and the delete;
// one on a row made meanwhile finds the connection gone (see mayCreate). With
// the connection gone, a worker whose lease ran out is fenced off: it must
// not go on once another account is connected.
func (r *Repo) DeleteConnectionIfClean(ctx context.Context, orgID string) (deleted bool, err error) {
	orgID, ok := r.id(orgID)
	if !ok {
		return false, nil
	}
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		tunnels, err := r.q.LockOrgCloudflareTunnels(ctx, q, orgID)
		if err != nil {
			return err
		}
		deleted, err = affected(r.q.DeleteCleanCloudflareConnection(ctx, q, deleteCleanParams{OrgID: orgID, Now: at(r.now())}))
		if err != nil || !deleted {
			return err
		}
		for _, t := range tunnels {
			if t.LeaseUntil == nil {
				continue
			}
			if err := r.q.ForgetCloudflareTunnel(ctx, q, t.ServerID); err != nil {
				return err
			}
		}
		return nil
	})
	return deleted, err
}

// DisconnectingOrgs lists the orgs whose connection is disconnecting.
func (r *Repo) DisconnectingOrgs(ctx context.Context) ([]string, error) {
	return r.q.ListDisconnectingCloudflareOrgs(ctx, r.tx.Querier(ctx))
}

// errNewTunnel: an org got a tunnel row after its rows were locked.
var errNewTunnel = errors.New("cloudflare: a new tunnel row")

// ForceDisconnect forgets the org's tunnels, records and connection in one
// transaction. Raising lease_gen under the tunnel rows' locks fences off a
// pass that is under way.
//
// A server's first claim may add a row after the others were locked, and its
// pass store a create id there until the connection is deleted. Locking that
// row then could deadlock with the pass, which waits for the connection (see
// mayCreate), so it starts over with every row locked. One more round needs one
// more server published for the first time at that very moment.
func (r *Repo) ForceDisconnect(ctx context.Context, orgID string) (left []string, err error) {
	orgID, ok := r.id(orgID)
	if !ok {
		return nil, nil
	}
	for {
		left, err = r.forceDisconnect(ctx, orgID)
		if !errors.Is(err, errNewTunnel) {
			return left, err
		}
	}
}

func (r *Repo) forceDisconnect(ctx context.Context, orgID string) (left []string, err error) {
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		left = nil
		q := r.tx.Querier(ctx)
		tunnels, err := r.q.LockOrgCloudflareTunnels(ctx, q, orgID)
		if err != nil {
			return err
		}
		if err := r.q.DeleteCloudflareConnection(ctx, q, orgID); err != nil {
			return err
		}
		// From here on nobody stores a new create id for the org.
		servers, err := r.q.ListOrgCloudflareTunnelServers(ctx, q, orgID)
		if err != nil {
			return err
		}
		for _, id := range servers {
			if !slices.ContainsFunc(tunnels, func(t tunnelRow) bool { return t.ServerID == id }) {
				return errNewTunnel
			}
		}
		for _, t := range tunnels {
			switch {
			case t.CreateID != "":
				left = append(left, "tunnel winterflow-"+t.CreateID)
			case t.TunnelID != "":
				left = append(left, "tunnel "+t.TunnelID)
			}
			if err := r.q.ForgetCloudflareTunnel(ctx, q, t.ServerID); err != nil {
				return err
			}
		}
		hosts, err := r.q.ListCloudflareHostnames(ctx, q, orgID)
		if err != nil {
			return err
		}
		for _, h := range hosts {
			if h.RecordID != "" || h.CreateID != "" {
				left = append(left, "DNS record "+h.Hostname)
			}
		}
		return r.q.ForgetCloudflareHostnames(ctx, q, forgetHostnamesParams{UpdatedAt: types.DateTime(r.now()), OrgID: orgID})
	})
	return left, err
}

// Claims.

// errHeld rolls a claim back: another app or server has the hostname.
var errHeld = errors.New("held")

// Claim inserts or renews a claim.
func (r *Repo) Claim(ctx context.Context, h model.CloudflareHostname, now time.Time) (holder *model.CloudflareHostname, err error) {
	var orgOK, serverOK, appOK, hostOK bool
	h.Hostname, hostOK = hostKey(h.Hostname)
	h.OrgID, orgOK = r.id(h.OrgID)
	h.ServerID, serverOK = r.id(h.ServerID)
	h.AppID, appOK = r.id(h.AppID)
	if !hostOK || !appOK {
		return nil, model.Rejected("invalid hostname or app id")
	}
	if !orgOK || !serverOK {
		return nil, model.ErrNotFound
	}
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		if _, err := r.createTunnel(ctx, h.OrgID, h.ServerID); err != nil {
			return err
		}
		q := r.tx.Querier(ctx)
		n, err := r.q.ClaimCloudflareHostname(ctx, q, claimHostnameParams{
			OrgID: h.OrgID, Hostname: h.Hostname, ServerID: h.ServerID, AppID: h.AppID,
			ClaimedAt: types.DateTime(now), UpdatedAt: types.DateTime(r.now()),
		})
		if err != nil {
			return err
		}
		if n > 0 {
			return r.q.BumpCloudflareTunnel(ctx, q, h.ServerID)
		}
		row, err := r.q.GetCloudflareHostname(ctx, q, getHostnameParams{OrgID: h.OrgID, Hostname: h.Hostname})
		if err != nil {
			return err
		}
		held, err := hydrateHostname(row)
		if err != nil {
			return err
		}
		holder = &held
		return errHeld
	})
	if errors.Is(err, errHeld) {
		return holder, nil
	}
	return nil, err
}

// createTunnel makes sure the org's server has a tunnel row and locks it;
// ctx must carry the caller's transaction. The server is locked first, so one
// that is being deleted never gets a row nobody would clean up;
// model.ErrNotFound when the org has no such server.
func (r *Repo) createTunnel(ctx context.Context, orgID, serverID string) (tunnelRow, error) {
	q := r.tx.Querier(ctx)
	if _, err := r.q.LockServerInOrg(ctx, q, lockServerInOrgParams{ServerID: serverID, OrgID: orgID}); err != nil {
		return tunnelRow{}, notFound(err)
	}
	// Twice: a row that was there may be deleted before it is locked.
	for range 2 {
		if err := r.q.InsertCloudflareTunnel(ctx, q, insertTunnelParams{ServerID: serverID, OrgID: orgID}); err != nil {
			return tunnelRow{}, err
		}
		row, err := r.q.LockCloudflareTunnel(ctx, q, serverID)
		if !errors.Is(err, sql.ErrNoRows) {
			return row, err
		}
	}
	return tunnelRow{}, fmt.Errorf("cloudflare: the tunnel row of server %s keeps going away", serverID)
}

// ListHostnames lists the org's claims by hostname.
func (r *Repo) ListHostnames(ctx context.Context, orgID string) ([]model.CloudflareHostname, error) {
	orgID, ok := r.id(orgID)
	if !ok {
		return nil, nil
	}
	return hydrateHostnames(r.q.ListCloudflareHostnames(ctx, r.tx.Querier(ctx), orgID))
}

// ListServerHostnames lists the server's claims by hostname.
func (r *Repo) ListServerHostnames(ctx context.Context, serverID string) ([]model.CloudflareHostname, error) {
	serverID, ok := r.id(serverID)
	if !ok {
		return nil, nil
	}
	return hydrateHostnames(r.q.ListServerCloudflareHostnames(ctx, r.tx.Querier(ctx), serverID))
}

// change runs write on the org's claim with its server's tunnel row locked,
// and raises want_rev when it changed the claim.
func (r *Repo) change(ctx context.Context, orgID, hostname string, write func(ctx context.Context, orgID, hostname, serverID string) (int64, error)) (changed bool, err error) {
	orgID, ok := r.id(orgID)
	hostname, hostOK := hostKey(hostname)
	if !ok || !hostOK {
		return false, nil
	}
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		// Read without a lock, to know which tunnel row to lock first: write
		// names the server, so a claim that moved meanwhile stays as it is.
		row, err := r.q.GetCloudflareHostname(ctx, q, getHostnameParams{OrgID: orgID, Hostname: hostname})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := r.q.LockCloudflareTunnel(ctx, q, row.ServerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if changed, err = affected(write(ctx, orgID, hostname, row.ServerID)); err != nil || !changed {
			return err
		}
		return r.q.BumpCloudflareTunnel(ctx, q, row.ServerID)
	})
	return changed, err
}

// MarkRemoving marks the org's claim as being removed.
func (r *Repo) MarkRemoving(ctx context.Context, orgID, hostname string) (bool, error) {
	return r.change(ctx, orgID, hostname, func(ctx context.Context, orgID, hostname, serverID string) (int64, error) {
		return r.q.MarkCloudflareHostnameRemoving(ctx, r.tx.Querier(ctx), markHostnameRemovingParams{
			UpdatedAt: types.DateTime(r.now()), OrgID: orgID, Hostname: hostname, ServerID: serverID,
		})
	})
}

// SetReplace stores the user's consent to replace recs.
func (r *Repo) SetReplace(ctx context.Context, orgID, hostname string, recs []model.DNSRecord) (bool, error) {
	records, err := marshal(recs)
	if err != nil {
		return false, err
	}
	return r.change(ctx, orgID, hostname, func(ctx context.Context, orgID, hostname, serverID string) (int64, error) {
		return r.q.SetCloudflareReplace(ctx, r.tx.Querier(ctx), setReplaceParams{
			Records: records, UpdatedAt: types.DateTime(r.now()), OrgID: orgID, Hostname: hostname, ServerID: serverID,
		})
	})
}

// RemoveForApp marks the claims of a deleted app, in the caller's transaction
// when ctx carries one.
func (r *Repo) RemoveForApp(ctx context.Context, serverID, appID string) error {
	serverID, serverOK := r.id(serverID)
	appID, appOK := r.id(appID)
	if !serverOK || !appOK {
		return nil
	}
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		if _, err := r.q.LockCloudflareTunnel(ctx, q, serverID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil // no claims without a tunnel row
			}
			return err
		}
		n, err := r.q.MarkCloudflareAppRemoving(ctx, q, markAppRemovingParams{
			UpdatedAt: types.DateTime(r.now()), ServerID: serverID, AppID: appID,
		})
		if err != nil || n == 0 {
			return err
		}
		return r.q.BumpCloudflareTunnel(ctx, q, serverID)
	})
}

// RemoveForServer marks every claim of a deleted server and wakes the worker,
// which also has a tunnel without claims to delete.
func (r *Repo) RemoveForServer(ctx context.Context, serverID string) error {
	serverID, ok := r.id(serverID)
	if !ok {
		return nil
	}
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		if err := r.q.BumpCloudflareTunnel(ctx, q, serverID); err != nil { // locks the row
			return err
		}
		_, err := r.q.MarkCloudflareServerRemoving(ctx, q, markServerRemovingParams{
			UpdatedAt: types.DateTime(r.now()), ServerID: serverID,
		})
		return err
	})
}

// EndGrace dates the claims of the app that are not in keep and were made
// before before (any time when it is zero) far back. The
// tunnel row is locked first: a report is applied wholly before or after it.
func (r *Repo) EndGrace(ctx context.Context, serverID, appID string, keep []string, before time.Time) error {
	serverID, serverOK := r.id(serverID)
	appID, appOK := r.id(appID)
	if !serverOK || !appOK {
		return nil
	}
	kept := make(map[string]bool, len(keep))
	for _, hostname := range keep {
		kept[strings.ToLower(hostname)] = true
	}
	limit := before.Truncate(time.Second) // as claimed_at is stored
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		if _, err := r.q.LockCloudflareTunnel(ctx, q, serverID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil // no claims without a tunnel row
			}
			return err
		}
		rows, err := r.q.ListServerCloudflareHostnames(ctx, q, serverID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.AppID != appID || kept[row.Hostname] {
				continue
			}
			if !before.IsZero() && !row.ClaimedAt.Time().Before(limit) {
				continue // a later save's
			}
			if err := r.q.SetCloudflareClaimedAt(ctx, q, setClaimedAtParams{
				ClaimedAt: types.DateTime(time.Unix(0, 0).UTC()), UpdatedAt: types.DateTime(r.now()), OrgID: row.OrgID, Hostname: row.Hostname,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Reports.

// ApplyReport stores a newer report and updates the server's claims. The
// agent's hostnames and app ids are matched in Go and never bound to a
// statement.
func (r *Repo) ApplyReport(ctx context.Context, orgID, serverID string, st command.TunnelState, now time.Time) (changed bool, err error) {
	orgID, orgOK := r.id(orgID)
	serverID, serverOK := r.id(serverID)
	if !orgOK || !serverOK {
		return false, nil
	}
	st.Apps = slices.Clone(st.Apps)
	for i, a := range st.Apps {
		if id, ok := r.id(a.AppID); ok {
			st.Apps[i].AppID = id // else it matches no claim
		}
	}
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		changed = false
		q := r.tx.Querier(ctx)
		row, err := r.q.LockCloudflareTunnel(ctx, q, serverID)
		if errors.Is(err, sql.ErrNoRows) {
			if !publishes(st) {
				return nil
			}
			row, err = r.createTunnel(ctx, orgID, serverID)
			if errors.Is(err, model.ErrNotFound) {
				return nil // the server was deleted
			}
		}
		if err != nil {
			return err
		}
		if row.OrgID != orgID || !newer(row, st, now) {
			return nil
		}
		text, cur, err := canonical(st)
		if err != nil {
			return err
		}
		if changed = text != row.Report; changed {
			err = r.q.StoreCloudflareReport(ctx, q, storeReportParams{
				Report: text, Epoch: st.Epoch, Seq: st.Seq, ReportedAt: at(now), ServerID: serverID,
			})
		} else {
			err = r.q.TouchCloudflareReport(ctx, q, touchReportParams{
				Epoch: st.Epoch, Seq: st.Seq, ReportedAt: at(now), ServerID: serverID,
			})
		}
		if err != nil {
			return err
		}
		var prev command.TunnelState
		if row.Report != "" {
			// Our own text; one that does not read counts as no report.
			_ = json.Unmarshal([]byte(row.Report), &prev)
		}
		claims, err := r.applyClaims(ctx, serverID, prev, cur, now)
		if err != nil {
			return err
		}
		if claims || needsPass(row, st.Epoch, prev, cur) {
			changed = true
			return r.q.BumpCloudflareTunnel(ctx, q, serverID)
		}
		return nil
	})
	return changed, err
}

// publishes reports whether a report says anything the API has to remember.
func publishes(st command.TunnelState) bool {
	return len(st.Held) > 0 || slices.ContainsFunc(st.Apps, func(a command.TunnelApp) bool { return len(a.Routes) > 0 })
}

// newer reports whether st follows the stored report. A lower epoch does once
// the higher one has been silent for epochSilence.
func newer(row tunnelRow, st command.TunnelState, now time.Time) bool {
	if row.ReportedAt == nil {
		return true
	}
	if st.Epoch < row.Epoch {
		return now.Sub(row.ReportedAt.Time()) >= epochSilence
	}
	return command.TunnelAck{Epoch: row.Epoch, Seq: row.Seq}.Before(command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq})
}

// canonical is what a report says, in one order and without its epoch and seq
// (columns of their own), so two reports that say the same have one text.
func canonical(st command.TunnelState) (string, command.TunnelState, error) {
	st.Epoch, st.Seq = 0, 0
	st.Held = slices.Sorted(slices.Values(st.Held))
	st.Serving = slices.Sorted(slices.Values(st.Serving))
	apps := make([]command.TunnelApp, 0, len(st.Apps))
	for _, a := range st.Apps {
		a.Routes = slices.Clone(a.Routes)
		slices.SortStableFunc(a.Routes, func(x, y command.TunnelRoute) int { return strings.Compare(x.Hostname, y.Hostname) })
		apps = append(apps, a)
	}
	slices.SortStableFunc(apps, func(x, y command.TunnelApp) int { return strings.Compare(x.AppID, y.AppID) })
	st.Apps = apps
	raw, err := json.Marshal(st)
	return string(raw), st, err
}

// needsPass reports whether a report asks for something besides its claims:
// the agent no longer runs the server's tunnel, or holds ports that wait for an
// acknowledgement: other ones than it said before, or the same ones since a
// restart (a new epoch), which loses an acknowledgement.
func needsPass(row tunnelRow, epoch int64, prev, cur command.TunnelState) bool {
	if len(cur.Held) > 0 && (epoch != row.Epoch || !slices.Equal(cur.Held, prev.Held)) {
		return true
	}
	return row.TunnelID != "" && cur.TunnelID != row.TunnelID && cur.TunnelID != prev.TunnelID
}

// applyClaims updates the claims of a server whose tunnel row the caller
// locked. A claim being removed stays so, whatever is reported: only a save
// takes it back. A hostname its app has again since prev, the report before,
// is a change even with the port it had: it was not routed meanwhile.
func (r *Repo) applyClaims(ctx context.Context, serverID string, prev, st command.TunnelState, now time.Time) (changed bool, err error) {
	q := r.tx.Querier(ctx)
	rows, err := r.q.ListServerCloudflareHostnames(ctx, q, serverID)
	if err != nil {
		return false, err
	}
	routes, before := routesOf(st), routesOf(prev)
	for _, row := range rows {
		if row.Removing {
			continue
		}
		app, inReport := routes[row.AppID]
		p, reported := app[row.Hostname]
		neverReported := row.Port == nil
		switch {
		case reported:
			if p < 1 || p > 65535 {
				continue
			}
			if row.Port != nil && *row.Port == int64(p) {
				was, known := before[row.AppID]
				_, named := was[row.Hostname]
				changed = changed || (known && !named)
				continue
			}
			port := int64(p)
			err = r.q.SetCloudflareHostnamePort(ctx, q, setHostnamePortParams{
				Port: &port, UpdatedAt: types.DateTime(r.now()), OrgID: row.OrgID, Hostname: row.Hostname,
			})
		case now.Sub(row.ClaimedAt.Time()) < claimGrace:
			continue
		case neverReported && row.CreateID == "" && row.RecordID == "":
			// Its save failed, and nothing was made for it.
			err = r.q.DeleteCloudflareHostname(ctx, q, deleteHostnameParams{OrgID: row.OrgID, Hostname: row.Hostname})
		case inReport:
			_, err = r.q.MarkCloudflareHostnameRemoving(ctx, q, markHostnameRemovingParams{
				UpdatedAt: types.DateTime(r.now()), OrgID: row.OrgID, Hostname: row.Hostname, ServerID: serverID,
			})
		default:
			continue // its app is not in the report: that says nothing
		}
		if err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// routesOf maps the report's app ids to their hostnames' ports.
func routesOf(st command.TunnelState) map[string]map[string]int {
	routes := make(map[string]map[string]int, len(st.Apps))
	for _, a := range st.Apps {
		if routes[a.AppID] == nil {
			routes[a.AppID] = make(map[string]int, len(a.Routes))
		}
		for _, route := range a.Routes {
			routes[a.AppID][strings.ToLower(route.Hostname)] = route.Port
		}
	}
	return routes
}

// Tunnels and leases.

// Bump makes the server's tunnel due now.
func (r *Repo) Bump(ctx context.Context, serverID string) error {
	serverID, ok := r.id(serverID)
	if !ok {
		return nil
	}
	return r.q.BumpCloudflareTunnel(ctx, r.tx.Querier(ctx), serverID)
}

// BumpOrg makes all of the org's tunnels due now.
func (r *Repo) BumpOrg(ctx context.Context, orgID string) error {
	orgID, ok := r.id(orgID)
	if !ok {
		return nil
	}
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		rows, err := r.q.LockOrgCloudflareTunnels(ctx, q, orgID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := r.q.BumpCloudflareTunnel(ctx, q, row.ServerID); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetTunnel returns the server's tunnel row.
func (r *Repo) GetTunnel(ctx context.Context, serverID string) (model.CloudflareTunnel, error) {
	serverID, ok := r.id(serverID)
	if !ok {
		return model.CloudflareTunnel{}, model.ErrNotFound
	}
	row, err := r.q.GetCloudflareTunnel(ctx, r.tx.Querier(ctx), serverID)
	if err != nil {
		return model.CloudflareTunnel{}, notFound(err)
	}
	return hydrateTunnel(row)
}

// ListDue lists the servers with work nobody holds.
func (r *Repo) ListDue(ctx context.Context, now time.Time) ([]string, error) {
	return r.q.ListDueCloudflareTunnels(ctx, r.tx.Querier(ctx), listDueTunnelsParams{
		VerifiedBefore: at(now.Add(-verifyEvery)), NextBefore: at(now), LeaseBefore: at(now),
	})
}

// Acquire takes the lease unless it is held at now. The row is locked, so of
// two workers one waits and then finds it held.
func (r *Repo) Acquire(ctx context.Context, serverID, owner string, now, until time.Time) (l port.Lease, takeover, ok bool, err error) {
	serverID, valid := r.id(serverID)
	if !valid || !validText(owner) {
		return port.Lease{}, false, false, nil
	}
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		q := r.tx.Querier(ctx)
		row, err := r.q.LockCloudflareTunnel(ctx, q, serverID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.LeaseUntil != nil && row.LeaseUntil.Time().After(now) {
			return nil
		}
		if err := r.q.AcquireCloudflareLease(ctx, q, acquireLeaseParams{
			LeaseOwner: owner, LeaseUntil: at(until), NextAt: at(now), ServerID: serverID,
		}); err != nil {
			return err
		}
		l, takeover, ok = port.Lease{ServerID: serverID, Owner: owner, Gen: row.LeaseGen + 1}, row.LeaseOwner != "", true
		return nil
	})
	if err != nil {
		return port.Lease{}, false, false, err
	}
	return l, takeover, ok, nil
}

// withLease runs fn in a transaction that holds the server's tunnel row, with
// the lease checked on it: until it ends nobody takes the server over.
func (r *Repo) withLease(ctx context.Context, l port.Lease, fn func(ctx context.Context, row tunnelRow) error) error {
	l, ok := r.leased(l)
	if !ok {
		return port.ErrLeaseLost
	}
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		row, err := r.q.LockCloudflareTunnel(ctx, r.tx.Querier(ctx), l.ServerID)
		if errors.Is(err, sql.ErrNoRows) {
			return port.ErrLeaseLost
		}
		if err != nil {
			return err
		}
		if row.LeaseOwner != l.Owner || row.LeaseGen != l.Gen {
			return port.ErrLeaseLost
		}
		return fn(ctx, row)
	})
}

// mayCreate refuses, with port.ErrNotConnected, to store a new create id for
// an org without a connection, with one that is being disconnected or with one
// of another token than the pass's. ctx must carry the caller's transaction:
// the connection stays as it is until the id is stored, so a disconnect sees
// one or the other.
func (r *Repo) mayCreate(ctx context.Context, l port.Lease, orgID, stored, createID string) error {
	if createID == "" || createID == stored {
		return nil
	}
	c, err := r.q.LockCloudflareConnection(ctx, r.tx.Querier(ctx), orgID)
	if errors.Is(err, sql.ErrNoRows) {
		return port.ErrNotConnected
	}
	if err != nil {
		return err
	}
	if c.State == string(model.CloudflareConnDisconnecting) || l.ConnToken == "" || c.TokenEncrypted != l.ConnToken {
		return port.ErrNotConnected
	}
	return nil
}

// held maps the outcome of a write conditional on the lease.
func held(n int64, err error) error {
	if err == nil && n == 0 {
		return port.ErrLeaseLost
	}
	return err
}

// leased is l with its server's id as stored; ok is false when it cannot name
// a lease at all (a free row's owner is "").
func (r *Repo) leased(l port.Lease) (_ port.Lease, ok bool) {
	l.ServerID, ok = r.id(l.ServerID)
	return l, ok && validText(l.Owner)
}

// Renew moves the lease's end to until.
func (r *Repo) Renew(ctx context.Context, l port.Lease, until time.Time) error {
	l, ok := r.leased(l)
	if !ok {
		return port.ErrLeaseLost
	}
	return held(r.q.RenewCloudflareLease(ctx, r.tx.Querier(ctx), renewLeaseParams{
		LeaseUntil: at(until), ServerID: l.ServerID, LeaseOwner: l.Owner, LeaseGen: l.Gen,
	}))
}

// Finish ends the pass. Acquire set next_at; a raise of want_rev since then
// has cleared it, and is not made to wait for this pass's retry.
func (r *Repo) Finish(ctx context.Context, l port.Lease, doneRev int64, next *time.Time, attempts int64, errText string, verified bool) error {
	return r.withLease(ctx, l, func(ctx context.Context, row tunnelRow) error {
		p := finishPassParams{
			DoneRev: doneRev, Attempts: attempts, Error: cleanText(errText), VerifiedAt: row.VerifiedAt, ServerID: row.ServerID,
		}
		if next != nil {
			p.NextAt = at(*next)
		}
		if row.NextAt == nil {
			p.NextAt, p.Attempts = nil, 0
		}
		if verified {
			p.VerifiedAt = at(r.now())
		}
		return r.q.FinishCloudflarePass(ctx, r.tx.Querier(ctx), p)
	})
}

// SetTunnelIDs stores the tunnel's create id and id.
func (r *Repo) SetTunnelIDs(ctx context.Context, l port.Lease, createID, tunnelID string) error {
	return r.withLease(ctx, l, func(ctx context.Context, row tunnelRow) error {
		if err := r.mayCreate(ctx, l, row.OrgID, row.CreateID, createID); err != nil {
			return err
		}
		return held(r.q.SetCloudflareTunnelIDs(ctx, r.tx.Querier(ctx), setTunnelIDsParams{
			CreateID: createID, TunnelID: cleanText(tunnelID), ServerID: row.ServerID, LeaseOwner: row.LeaseOwner, LeaseGen: row.LeaseGen,
		}))
	})
}

// SetConfigHash stores the hash of the configuration Cloudflare has.
func (r *Repo) SetConfigHash(ctx context.Context, l port.Lease, hash string) error {
	l, ok := r.leased(l)
	if !ok {
		return port.ErrLeaseLost
	}
	return held(r.q.SetCloudflareConfigHash(ctx, r.tx.Querier(ctx), setConfigHashParams{
		ConfigHash: hash, ServerID: l.ServerID, LeaseOwner: l.Owner, LeaseGen: l.Gen,
	}))
}

// SetHostname stores what was done for a claim of the lease's server.
func (r *Repo) SetHostname(ctx context.Context, l port.Lease, h model.CloudflareHostname) error {
	conflict, err := marshal(h.Conflict)
	if err != nil {
		return err
	}
	return r.withLease(ctx, l, func(ctx context.Context, row tunnelRow) error {
		hostname, ok := hostKey(h.Hostname)
		if !ok {
			return model.ErrNotFound
		}
		stored, err := r.q.GetCloudflareHostname(ctx, r.tx.Querier(ctx), getHostnameParams{OrgID: row.OrgID, Hostname: hostname})
		if err != nil {
			return notFound(err)
		}
		if err := r.mayCreate(ctx, l, row.OrgID, stored.CreateID, h.CreateID); err != nil {
			return err
		}
		n, err := r.q.SetCloudflareHostnameResult(ctx, r.tx.Querier(ctx), setHostnameResultParams{
			ZoneID: cleanText(h.ZoneID), CreateID: h.CreateID, RecordID: cleanText(h.RecordID), State: string(h.State),
			Conflict: conflict, Error: cleanText(h.Error), UpdatedAt: types.DateTime(r.now()),
			OrgID: row.OrgID, Hostname: hostname, ServerID: row.ServerID,
		})
		if err == nil && n == 0 {
			return model.ErrNotFound
		}
		return err
	})
}

// ClearReplace drops a consent that is still the one consumed.
func (r *Repo) ClearReplace(ctx context.Context, l port.Lease, hostname string, consumed []model.DNSRecord) (cleared bool, err error) {
	records, err := marshal(consumed)
	if err != nil {
		return false, err
	}
	err = r.withLease(ctx, l, func(ctx context.Context, row tunnelRow) error {
		hostname, ok := hostKey(hostname)
		if !ok || records == emptyList {
			return nil
		}
		cleared, err = affected(r.q.ClearCloudflareReplace(ctx, r.tx.Querier(ctx), clearReplaceParams{
			UpdatedAt: types.DateTime(r.now()), OrgID: row.OrgID, Hostname: hostname, ServerID: row.ServerID, Consumed: records,
		}))
		return err
	})
	return cleared, err
}

// ClearRecord forgets a claim's record.
func (r *Repo) ClearRecord(ctx context.Context, l port.Lease, hostname, recordID string) error {
	return r.withLease(ctx, l, func(ctx context.Context, row tunnelRow) error {
		hostname, ok := hostKey(hostname)
		if !ok {
			return nil
		}
		return r.q.ClearCloudflareRecord(ctx, r.tx.Querier(ctx), clearRecordParams{
			UpdatedAt: types.DateTime(r.now()), OrgID: row.OrgID, Hostname: hostname, ServerID: row.ServerID, RecordID: cleanText(recordID),
		})
	})
}

// ClearTunnel forgets the server's tunnel and its claims' ports.
func (r *Repo) ClearTunnel(ctx context.Context, l port.Lease, tunnelID string) error {
	return r.withLease(ctx, l, func(ctx context.Context, row tunnelRow) error {
		q := r.tx.Querier(ctx)
		n, err := r.q.ClearCloudflareTunnel(ctx, q, clearTunnelParams{ServerID: row.ServerID, TunnelID: cleanText(tunnelID)})
		if err != nil || n == 0 {
			return err
		}
		return r.q.ClearCloudflarePorts(ctx, q, clearPortsParams{UpdatedAt: types.DateTime(r.now()), ServerID: row.ServerID})
	})
}

// DeleteHostname deletes a claim that is still being removed.
func (r *Repo) DeleteHostname(ctx context.Context, l port.Lease, hostname string, wantRev int64) (deleted bool, err error) {
	err = r.withLease(ctx, l, func(ctx context.Context, row tunnelRow) error {
		hostname, ok := hostKey(hostname)
		if !ok || row.WantRev != wantRev {
			return nil
		}
		deleted, err = affected(r.q.DeleteRemovingCloudflareHostname(ctx, r.tx.Querier(ctx), deleteRemovingHostnameParams{
			OrgID: row.OrgID, Hostname: hostname, ServerID: row.ServerID,
		}))
		return err
	})
	return deleted, err
}

// DeleteTunnel deletes the row, and the lease with it, of a server without
// claims.
func (r *Repo) DeleteTunnel(ctx context.Context, l port.Lease, wantRev int64) (deleted bool, err error) {
	err = r.withLease(ctx, l, func(ctx context.Context, row tunnelRow) error {
		deleted, err = affected(r.q.DeleteCloudflareTunnel(ctx, r.tx.Querier(ctx), deleteTunnelParams{
			ServerID: row.ServerID, WantRev: wantRev,
		}))
		return err
	})
	return deleted, err
}

// hydrateTunnel maps a row; the report gets back the epoch and seq of the
// newest event that said the same.
func hydrateTunnel(row tunnelRow) (model.CloudflareTunnel, error) {
	t := model.CloudflareTunnel{
		ServerID: row.ServerID, OrgID: row.OrgID, CreateID: row.CreateID, TunnelID: row.TunnelID,
		Epoch: row.Epoch, Seq: row.Seq, ReportedAt: timePtr(row.ReportedAt), ConfigHash: row.ConfigHash,
		WantRev: row.WantRev, DoneRev: row.DoneRev, Attempts: row.Attempts, NextAt: timePtr(row.NextAt), Error: row.Error,
		LeaseOwner: row.LeaseOwner, LeaseGen: row.LeaseGen, LeaseUntil: timePtr(row.LeaseUntil), VerifiedAt: timePtr(row.VerifiedAt),
	}
	if row.Report == "" {
		return t, nil
	}
	var st command.TunnelState
	if err := json.Unmarshal([]byte(row.Report), &st); err != nil {
		return model.CloudflareTunnel{}, fmt.Errorf("cloudflare tunnel %s: report: %w", row.ServerID, err)
	}
	st.Epoch, st.Seq = row.Epoch, row.Seq
	raw, err := json.Marshal(st)
	t.Report = raw
	return t, err
}

func hydrateHostnames(rows []hostnameRow, err error) ([]model.CloudflareHostname, error) {
	if err != nil {
		return nil, err
	}
	out := make([]model.CloudflareHostname, 0, len(rows))
	for _, row := range rows {
		h, err := hydrateHostname(row)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, nil
}

func hydrateHostname(row hostnameRow) (model.CloudflareHostname, error) {
	h := model.CloudflareHostname{
		OrgID: row.OrgID, Hostname: row.Hostname, ServerID: row.ServerID, AppID: row.AppID, ClaimedAt: row.ClaimedAt.Time(),
		Removing: row.Removing, ZoneID: row.ZoneID, CreateID: row.CreateID, RecordID: row.RecordID,
		State: model.HostnameState(row.State), Error: row.Error, UpdatedAt: row.UpdatedAt.Time(),
	}
	if row.Port != nil {
		h.Port = int(*row.Port)
	}
	var err error
	if h.Conflict, err = records(row.Conflict); err != nil {
		return h, fmt.Errorf("cloudflare hostname %s: conflict: %w", row.Hostname, err)
	}
	if h.Replace, err = records(row.Replace); err != nil {
		return h, fmt.Errorf("cloudflare hostname %s: replace: %w", row.Hostname, err)
	}
	return h, nil
}

// records reads a stored list, nil when it is empty.
func records(text string) ([]model.DNSRecord, error) {
	if text == emptyList {
		return nil, nil
	}
	var out []model.DNSRecord
	return out, json.Unmarshal([]byte(text), &out)
}
