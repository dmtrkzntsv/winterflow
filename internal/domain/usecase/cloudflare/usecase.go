// Package cloudflare publishes apps through Cloudflare tunnels: it connects an
// organization's account, claims hostnames when an app is saved, takes the
// agents' reports and answers what is published. What it wants made at
// Cloudflare is left to the worker, one server at a time.
//
// Nothing on an event or command-result goroutine calls Cloudflare, and no
// token is ever in a view, an error or the log.
package cloudflare

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	appuc "winterflow/internal/domain/usecase/app"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/pkg/logger"
	"winterflow/pkg/secretbox"
)

// Timing is the worker's bounds. A zero field takes its default
// (defaultTiming); tests shorten them.
type Timing struct {
	// Lease is how long a pass holds a server, Renew how often it renews
	// that, MinLeft what must be left before each write to Cloudflare.
	Lease, Renew, MinLeft time.Duration
	// Tick is how often the idle worker looks for work.
	Tick time.Duration
	// RetryMin is the first wait after a failure; it doubles up to RetryMax.
	RetryMin, RetryMax time.Duration
	// Verify is how often everything is read back.
	Verify time.Duration
	// LookAgain is the wait before the second look for something whose
	// creation was never answered.
	LookAgain time.Duration
}

var defaultTiming = Timing{
	Lease: 2 * time.Minute, Renew: 30 * time.Second, MinLeft: time.Minute, Tick: time.Minute,
	RetryMin: 30 * time.Second, RetryMax: 30 * time.Minute, Verify: 24 * time.Hour, LookAgain: 30 * time.Second,
}

// withDefaults is t with each zero field set to its default.
func (t Timing) withDefaults() Timing {
	for _, f := range []struct {
		v   *time.Duration
		def time.Duration
	}{
		{&t.Lease, defaultTiming.Lease}, {&t.Renew, defaultTiming.Renew}, {&t.MinLeft, defaultTiming.MinLeft},
		{&t.Tick, defaultTiming.Tick}, {&t.RetryMin, defaultTiming.RetryMin}, {&t.RetryMax, defaultTiming.RetryMax},
		{&t.Verify, defaultTiming.Verify}, {&t.LookAgain, defaultTiming.LookAgain},
	} {
		if *f.v == 0 {
			*f.v = f.def
		}
	}
	return t
}

// API is the Cloudflare client (*cloudflare.Client).
type API interface {
	Zones(ctx context.Context, token string) ([]cf.Zone, error)
	FindTunnel(ctx context.Context, token, account, name string) (string, error)
	TunnelsReadable(ctx context.Context, token, account string) error
	CreateTunnel(ctx context.Context, token, account, name string) (string, error)
	TunnelToken(ctx context.Context, token, account, id string) (string, error)
	PutConfig(ctx context.Context, token, account, id string, rules []cf.Rule) error
	GetConfig(ctx context.Context, token, account, id string) ([]cf.Rule, error)
	DeleteTunnel(ctx context.Context, token, account, id string) error
	Records(ctx context.Context, token, zone, name string) ([]model.DNSRecord, error)
	CreateRecord(ctx context.Context, token, zone string, r model.DNSRecord) (model.DNSRecord, error)
	ReplaceRecords(ctx context.Context, token, zone string, deleteIDs []string, r model.DNSRecord) (model.DNSRecord, error)
	DeleteRecord(ctx context.Context, token, zone, id string) error
}

var _ API = (*cf.Client)(nil)

// Servers knows the servers' organizations and public keys (the
// shared-variable repository satisfies it).
type Servers interface {
	ServerVarsInfo(ctx context.Context, serverID string) (model.ServerVarsInfo, error)
	OrgServerKeys(ctx context.Context, orgID string) ([]model.ServerKey, error)
}

// Apps names apps (port.AppRepository satisfies it).
type Apps interface {
	GetApp(ctx context.Context, appID string) (model.App, error)
}

// AppDomains knows the hostnames of every server's apps
// (port.AppDomainRepository satisfies it).
type AppDomains interface {
	FindClaims(ctx context.Context, serverID string, domains []string, excludeAppID string) ([]model.DomainClaim, error)
}

// Members lists an org's user ids, the audience of the notifications.
type Members interface {
	GetOrgUserIDs(ctx context.Context, orgID string) ([]string, error)
}

// Publisher delivers one SSE notification to a user.
type Publisher interface {
	Publish(userID string, n model.Notification)
}

// TxRunner runs fn in one transaction (backend.TxManager).
type TxRunner interface {
	WithTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// Deps wires the usecase. With zero Deps (route documentation) it is never
// called.
type Deps struct {
	Repo   port.CloudflareRepository
	Grants port.CloudflareGrants
	// Tx makes the claims of one save all or nothing.
	Tx  TxRunner
	API API
	// OAuth is nil where people connect with an API token only.
	OAuth OAuth
	// Box seals the API tokens and the grants' tokens; nil without ENCRYPTION_KEY, and nothing can
	// be connected then.
	Box           *secretbox.Box
	Servers       Servers
	Features      port.ServerFeatures
	Apps          Apps
	Domains       AppDomains
	Dispatcher    port.CommandDispatcher
	Notifications Publisher
	Members       Members
	Log           *logger.Logger
	// Now is time.Now when nil.
	Now func() time.Time
	// Timing is the worker's bounds (zero: the defaults).
	Timing Timing
}

// UseCase connects accounts and claims hostnames. Build one per API process
// and share it: what it wakes is its own worker.
type UseCase struct {
	d    Deps
	now  func() time.Time
	t    Timing
	wake chan struct{}

	mu sync.Mutex
	// sending are the servers a tunnel.set of OnState is under way for.
	sending map[string]bool
	// nudges are the servers whose agent lost the tunnel's token.
	nudges map[string]nudge
}

var _ port.TunnelClaims = (*UseCase)(nil)

// New builds the usecase.
func New(d Deps) *UseCase {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &UseCase{d: d, now: d.Now, t: d.Timing.withDefaults(), wake: make(chan struct{}, 1),
		sending: map[string]bool{}, nudges: map[string]nudge{}}
}

// wakeWorker makes the worker look for work now. It never blocks.
func (u *UseCase) wakeWorker() {
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

// refusal is a kind of refusal with a text of its own.
type refusal struct {
	kind error
	msg  string
}

func (e *refusal) Error() string { return e.msg }
func (e *refusal) Unwrap() error { return e.kind }

var (
	// ErrTokenPermissions: the token lacks a permission; the text names it.
	ErrTokenPermissions = model.Rejected("The Cloudflare API token is missing a permission.")
	// ErrChooseAccount: the account named is none the token sees.
	ErrChooseAccount = model.Rejected("The Cloudflare API token does not see that account. Choose one of the accounts it sees.")
	// ErrStrands: the new token could not remove what the old one made; the
	// text names it.
	ErrStrands = model.Rejected("With this token Winterflow could no longer remove what it made at Cloudflare.")

	errAgentTooOld = &refusal{appuc.ErrAgentTooOld, "The server's agent is too old to publish through Cloudflare. Update the agent, then try again."}

	errNoKey        = model.Rejected("Connecting Cloudflare needs an encryption key: set ENCRYPTION_KEY and restart Winterflow.")
	errNoToken      = model.Rejected("Enter the Cloudflare API token as Cloudflare showed it.")
	errTokenRefused = model.Rejected("Cloudflare does not accept this API token. Check that it was copied whole and has not expired.")
	// errStoredRefused is errTokenRefused for the token of the connection.
	errStoredRefused = &refusal{errTokenRefused, "Cloudflare no longer accepts the stored API token. It may have expired or been revoked."}
	errTokenLost     = model.Rejected("The stored Cloudflare API token can't be read, since ENCRYPTION_KEY is missing or was changed. Set the old key again and restart Winterflow. If you no longer have it, make sure a new key is set, then replace the token in Settings, Cloudflare.")
	errNotConnected  = model.Rejected("No Cloudflare account is connected. Connect one in Settings, Cloudflare.")
	errChanged       = model.Rejected("The Cloudflare connection was changed meanwhile. Reload the page and try again.")

	// Why a plain disconnect is refused. The settings page offers a forced one
	// by the words "disconnect anyway" (cannotCleanUp in
	// web/src/lib/cloudflare.ts): keep them in both.
	errCannotClean = model.Rejected("Cloudflare no longer accepts the stored API token, so what Winterflow made there can't be removed. " +
		"Replace the token first, or disconnect anyway and remove it by hand.")
	errCannotRead = model.Rejected("The stored Cloudflare API token can't be read, since ENCRYPTION_KEY is missing or was changed, so what Winterflow made at Cloudflare can't be removed. " +
		"Set the old key again and restart Winterflow; or set a new one, restart and replace the token; or disconnect anyway and remove it by hand.")
)

// The permissions a token needs, as Cloudflare's token page names them.
const (
	permZoneRead   = "Zone: Zone, Read"
	permTunnelEdit = "Account: Cloudflare Tunnel, Edit"
	permDNSEdit    = "Zone: DNS, Edit"
)

// maxAPIToken bounds a token; Cloudflare's have 40 to 60 characters.
const maxAPIToken = 1024

// Account is a Cloudflare account a token sees.
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ConnectResult is what a connect needs next: Accounts to choose from when
// the token sees several and none was named (nothing was stored). Without
// them the account is connected.
type ConnectResult struct {
	Accounts []Account `json:"accounts,omitempty"`
}

// Connect checks the token at Cloudflare and stores it sealed as the org's
// connection, replacing the one there unless what that one made could then
// no longer be removed (ErrStrands: the old token stays). It also takes back
// a disconnect that is still under way.
func (u *UseCase) Connect(ctx context.Context, orgID, token, accountID string) (ConnectResult, error) {
	if u.d.Box == nil {
		return ConnectResult{}, errNoKey
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > maxAPIToken || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return ConnectResult{}, errNoToken
	}
	return u.connect(ctx, orgID, token, accountID, false, func(c model.CloudflareConnection) (err error) {
		if c.TokenEncrypted, err = u.d.Box.Seal(token); err != nil {
			return err
		}
		return u.d.Repo.SaveConnection(ctx, c)
	})
}

// connect checks what the token, a grant's when oauth, sees and may do, and
// has the connection saved.
func (u *UseCase) connect(ctx context.Context, orgID, token, accountID string, oauth bool, save func(model.CloudflareConnection) error) (ConnectResult, error) {
	zones, err := u.listZones(ctx, token, oauth)
	if err != nil {
		return ConnectResult{}, err
	}
	accounts := accountsOf(zones)
	if accountID == "" && len(accounts) > 1 {
		return ConnectResult{Accounts: accounts}, nil
	}
	i := 0
	if accountID != "" {
		if i = slices.IndexFunc(accounts, func(a Account) bool { return a.ID == accountID }); i < 0 {
			if oauth {
				return ConnectResult{}, errOtherAccount
			}
			return ConnectResult{}, ErrChooseAccount
		}
	}
	account := accounts[i]
	mine := zonesOf(zones, account.ID)
	if err := u.probe(ctx, token, account.ID, mine[0], oauth); err != nil {
		return ConnectResult{}, err
	}
	if err := u.checkStrands(ctx, orgID, account, mine, oauth); err != nil {
		return ConnectResult{}, err
	}
	if err := save(model.CloudflareConnection{
		OrgID: orgID, AccountID: account.ID, AccountName: account.Name,
		State: model.CloudflareConnActive, Zones: mine, ZonesAt: u.now(),
	}); err != nil {
		return ConnectResult{}, err
	}
	if err := u.changedOrg(ctx, orgID); err != nil {
		// The account is connected: asking for the token again would not help.
		u.d.Log.Error("cloudflare: have the tunnels looked at after connecting", "error", err, "org_id", orgID)
	}
	return ConnectResult{}, nil
}

// changedOrg has every tunnel of the org looked at again and tells its pages.
func (u *UseCase) changedOrg(ctx context.Context, orgID string) error {
	err := u.d.Repo.BumpOrg(ctx, orgID)
	u.wakeWorker()
	u.notify(ctx, orgID, "")
	return err
}

// listZones lists what the token sees, at least one zone. A 403 is also
// cf.ErrForbidden: from a stored access it may mean that it ended.
func (u *UseCase) listZones(ctx context.Context, token string, oauth bool) ([]cf.Zone, error) {
	zones, err := u.d.API.Zones(ctx, token)
	switch {
	case errors.Is(err, cf.ErrForbidden):
		m := missing(oauth, permZoneRead)
		return nil, &refusal{errors.Join(m, cf.ErrForbidden), m.Error()}
	case err != nil:
		return nil, askError(ctx, err, oauth)
	case len(zones) == 0 && oauth:
		return nil, &refusal{ErrTokenPermissions, "The Cloudflare account has no domain, or Winterflow was not allowed to see it. Add a domain at Cloudflare, or connect again and choose the account that has it."}
	case len(zones) == 0:
		// Which of the two it is, Cloudflare does not say.
		return nil, &refusal{ErrTokenPermissions, "The Cloudflare API token sees no domain. Give it the permission " + permZoneRead +
			" for the domains to publish on, and check that the account has one."}
	}
	return zones, nil
}

// probe reads what the token needs to change: whether it may change it shows
// only at the first publish.
func (u *UseCase) probe(ctx context.Context, token, accountID string, zone model.CloudflareZone, oauth bool) error {
	tunnels := u.d.API.TunnelsReadable(ctx, token, accountID)
	_, records := u.d.API.Records(ctx, token, zone.ID, zone.Name)
	var perms []string
	var failed error
	for _, p := range []struct {
		err  error
		perm string
	}{{tunnels, permTunnelEdit}, {records, permDNSEdit}} {
		switch {
		case errors.Is(p.err, cf.ErrForbidden):
			perms = append(perms, p.perm)
		case p.err != nil && failed == nil:
			failed = p.err
		}
	}
	if len(perms) > 0 {
		return missing(oauth, perms...)
	}
	if failed != nil {
		return askError(ctx, failed, oauth)
	}
	return nil
}

// askError is callError for a call with the token of a grant when oauth.
func askError(ctx context.Context, err error, oauth bool) error {
	if oauth && ctx.Err() == nil && errors.Is(err, cf.ErrUnauthorized) {
		return errAccessEnded
	}
	return callError(ctx, err)
}

// callError is a failed call's error as the user who made it reads it; see
// reads for a call of the worker.
func callError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var limited cf.RateLimited
	var gone abandoned
	switch {
	case errors.Is(err, model.ErrRejected), errors.As(err, &gone):
		return err // says it itself, or is the database's
	case errors.Is(err, cf.ErrUnauthorized):
		return errTokenRefused
	case errors.As(err, &limited):
		return model.Rejected("Cloudflare is limiting requests. Try again in " + inWords(limited.RetryAfter) + ".")
	}
	return model.Rejected(failure(err))
}

// failure is one sentence about a call that failed for no reason the user can
// do something about.
func failure(err error) string {
	var uncertain cf.Uncertain
	var unreachable cf.Unreachable
	switch {
	case errors.As(err, &uncertain):
		return command.ExternalSentence("Cloudflare didn't confirm the change", uncertain.Err.Error())
	case errors.As(err, &unreachable):
		return command.ExternalSentence("Cloudflare could not be reached", unreachable.Text)
	}
	return command.ExternalSentence("The request to Cloudflare failed", err.Error())
}

// inWords is a wait as the user reads it: seconds below a minute, else whole
// minutes, rounded up.
func inWords(d time.Duration) string {
	n, unit := max(int(math.Ceil(d.Seconds())), 1), "second"
	if n >= 60 {
		n, unit = (n+59)/60, "minute"
	}
	if n != 1 {
		unit += "s"
	}
	return strconv.Itoa(n) + " " + unit
}

func accountsOf(zones []cf.Zone) []Account {
	var out []Account
	for _, z := range zones {
		if !slices.ContainsFunc(out, func(a Account) bool { return a.ID == z.AccountID }) {
			out = append(out, Account{ID: z.AccountID, Name: z.AccountName})
		}
	}
	slices.SortFunc(out, func(a, b Account) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// zonesOf are the account's zones by name.
func zonesOf(zones []cf.Zone, accountID string) []model.CloudflareZone {
	var out []model.CloudflareZone
	for _, z := range zones {
		if z.AccountID == accountID {
			out = append(out, model.CloudflareZone{ID: z.ID, Name: z.Name, Status: z.Status})
		}
	}
	slices.SortFunc(out, func(a, b model.CloudflareZone) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// checkStrands refuses to replace the org's connection with another account,
// or with a token that does not see every domain Winterflow has records in. A
// domain that was removed and added again has another id: the pass moves the
// records.
func (u *UseCase) checkStrands(ctx context.Context, orgID string, account Account, zones []model.CloudflareZone, oauth bool) error {
	old, err := u.d.Repo.GetConnection(ctx, orgID)
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if old.AccountID != account.ID && oauth {
		return &refusal{ErrStrands, "You chose another Cloudflare account (" + account.Name + ") than the connected one (" + old.AccountName +
			"). Disconnect that one first, so what Winterflow made there is removed, or connect again and choose it."}
	}
	if old.AccountID != account.ID {
		return &refusal{ErrStrands, "The token belongs to another Cloudflare account than the connected one (" + old.AccountName +
			"). Disconnect that one first, so what Winterflow made there is removed."}
	}
	claims, err := u.d.Repo.ListHostnames(ctx, orgID)
	if err != nil {
		return err
	}
	var lost []string
	for _, h := range claims {
		if !madeRecord(h) || h.ZoneID == "" || hasZone(zones, h.ZoneID) {
			continue
		}
		name, seen := "the domain of "+h.Hostname, false
		if i := slices.IndexFunc(old.Zones, func(z model.CloudflareZone) bool { return z.ID == h.ZoneID }); i >= 0 {
			name = old.Zones[i].Name
			seen = slices.ContainsFunc(zones, func(z model.CloudflareZone) bool { return strings.EqualFold(z.Name, name) })
		} else {
			// Its name is not known any more.
			_, reason := model.ZoneFor(zones, h.Hostname)
			seen = reason == ""
		}
		if seen {
			continue
		}
		if !slices.Contains(lost, name) {
			lost = append(lost, name)
		}
	}
	if len(lost) > 0 && oauth {
		return &refusal{ErrStrands, "With this access Winterflow does not see " + strings.Join(lost, ", ") +
			", where it has DNS records it could then no longer remove. Connect again and allow access to every domain in use."}
	}
	if len(lost) > 0 {
		return &refusal{ErrStrands, "The token does not see " + strings.Join(lost, ", ") +
			", where Winterflow has DNS records it could then no longer remove. Give the token access to every domain in use."}
	}
	return nil
}

func hasZone(zones []model.CloudflareZone, id string) bool {
	return slices.ContainsFunc(zones, func(z model.CloudflareZone) bool { return z.ID == id })
}

// madeRecord: a DNS record was, or may have been, made for the claim.
func madeRecord(h model.CloudflareHostname) bool { return h.RecordID != "" || h.CreateID != "" }

// connection returns the org's connection, nil without one.
func (u *UseCase) connection(ctx context.Context, orgID string) (*model.CloudflareConnection, error) {
	c, err := u.d.Repo.GetConnection(ctx, orgID)
	if errors.Is(err, model.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// openToken is the connection's API token, or the id of its grant: whether it
// can be read never depends on Cloudflare. Calls are made with bearer.
func (u *UseCase) openToken(c model.CloudflareConnection) (string, error) {
	lost := errTokenLost
	if c.GrantID != "" {
		lost = errAccessLost
	}
	if u.d.Box == nil {
		return "", lost
	}
	token, err := u.d.Box.Open(c.TokenEncrypted)
	if err != nil {
		return "", lost
	}
	return token, nil
}

// RefreshZones reads the account's domains again. It also shows that the
// token works: a connection that was refused is active again.
func (u *UseCase) RefreshZones(ctx context.Context, orgID string) error {
	c, err := u.connection(ctx, orgID)
	if err != nil {
		return err
	}
	if c == nil {
		return errNotConnected
	}
	oauth := c.GrantID != ""
	// As in a pass, a 403 counts as refused for an access.
	refused := func(err error) bool {
		return errors.Is(err, errTokenRefused) || oauth && errors.Is(err, cf.ErrForbidden)
	}
	var zones []cf.Zone
	token, gen, err := u.bearer(ctx, *c, 0)
	if err == nil {
		zones, err = u.listZones(ctx, token, oauth)
		if oauth && refused(err) {
			// Maybe only the access token ended.
			if token, _, err = u.bearer(ctx, *c, gen); err == nil {
				zones, err = u.listZones(ctx, token, oauth)
			}
		}
	}
	if err != nil {
		err = callError(ctx, err)
	}
	if refused(err) {
		err = refusedText(c)
		if applied, serr := u.d.Repo.SetConnectionState(ctx, orgID, c.TokenEncrypted, model.CloudflareConnUnauthorized, err.Error()); serr != nil {
			return serr
		} else if applied {
			u.notify(ctx, orgID, "")
		}
	}
	if err != nil {
		return err
	}
	mine := zonesOf(zones, c.AccountID)
	if len(mine) == 0 {
		return lostSight(c)
	}
	applied, err := u.d.Repo.SetZones(ctx, orgID, c.TokenEncrypted, mine, u.now())
	if err != nil {
		return err
	}
	if !applied {
		return errChanged
	}
	// A hostname that waited for its domain can go on.
	return u.changedOrg(ctx, orgID)
}

// Disconnect has everything Winterflow made at Cloudflare removed, then the
// connection. With force it only forgets it all, for a token that no longer
// works; left names what may still exist there. One that works is refused: it
// was repaired since the user saw it. The claims stay either way.
func (u *UseCase) Disconnect(ctx context.Context, orgID string, force bool) (left []string, err error) {
	c, err := u.connection(ctx, orgID)
	if err != nil || c == nil {
		return nil, err
	}
	_, unreadable := u.openToken(*c)
	if force {
		if c.State == model.CloudflareConnActive && unreadable == nil {
			return nil, errChanged
		}
		left, err = u.d.Repo.ForceDisconnect(ctx, orgID)
		if err != nil {
			return nil, err
		}
		u.wakeWorker()
		u.notify(ctx, orgID, "")
		return left, nil
	}
	if unreadable != nil || c.State == model.CloudflareConnUnauthorized {
		made, err := u.madeAnything(ctx, orgID)
		if err != nil {
			return nil, err
		}
		switch oauth := c.GrantID != ""; {
		case !made:
		case unreadable != nil && oauth:
			return nil, errAccessNotRead
		case unreadable != nil:
			return nil, errCannotRead
		case oauth:
			return nil, errAccessNotClean
		default:
			return nil, errCannotClean
		}
	}
	applied, err := u.d.Repo.SetConnectionState(ctx, orgID, c.TokenEncrypted, model.CloudflareConnDisconnecting, "")
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, errChanged
	}
	// Where nothing was made no server has work, so no pass would do this. A
	// pass under way keeps the connection; it, or the one after it, deletes it.
	if _, err := u.d.Repo.DeleteConnectionIfClean(ctx, orgID); err != nil {
		return nil, err
	}
	return nil, u.changedOrg(ctx, orgID)
}

// madeAnything reports whether something of the org's servers or claims was,
// or may have been, made at Cloudflare.
func (u *UseCase) madeAnything(ctx context.Context, orgID string) (bool, error) {
	claims, err := u.d.Repo.ListHostnames(ctx, orgID)
	if err != nil {
		return false, err
	}
	servers, err := u.d.Servers.OrgServerKeys(ctx, orgID)
	if err != nil {
		return false, err
	}
	ids := map[string]bool{}
	for _, s := range servers {
		ids[s.ServerID] = true
	}
	for _, h := range claims {
		if madeRecord(h) {
			return true, nil
		}
		ids[h.ServerID] = true
	}
	for id := range ids {
		t, err := u.tunnel(ctx, id)
		if err != nil {
			return false, err
		}
		if t.TunnelID != "" || t.CreateID != "" {
			return true, nil
		}
	}
	return false, nil
}

// tunnel is the server's tunnel row, an empty one when there is none.
func (u *UseCase) tunnel(ctx context.Context, serverID string) (model.CloudflareTunnel, error) {
	t, err := u.d.Repo.GetTunnel(ctx, serverID)
	if errors.Is(err, model.ErrNotFound) {
		return model.CloudflareTunnel{ServerID: serverID}, nil
	}
	return t, err
}

// notify tells the org's members to read again. serverID is "" for a change of
// the connection.
func (u *UseCase) notify(ctx context.Context, orgID, serverID string) {
	if u.d.Members == nil || u.d.Notifications == nil {
		return
	}
	users, err := u.d.Members.GetOrgUserIDs(ctx, orgID)
	if err != nil {
		u.d.Log.Warn("cloudflare: tell the organization", "error", err, "org_id", orgID)
		return
	}
	n := model.Notification{Type: model.NotificationCloudflare, Payload: model.CloudflarePayload{ServerID: serverID}, Timestamp: u.now()}
	for _, id := range users {
		u.d.Notifications.Publish(id, n)
	}
}
