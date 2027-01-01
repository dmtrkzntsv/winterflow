package cloudflare

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"winterflow/internal/domain/model"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/pkg/util"
)

// Connecting with OAuth. A person allows access at Cloudflare, comes back with
// a grant (its tokens stay here, sealed), and connects the organization with
// it. The access token ends after a while and is renewed with the refresh
// token, which we take to work once: a renewal whose answer is lost ends the
// grant, so only one is under way at a time over all processes, and its answer
// is stored whatever becomes of who asked for it.

// OAuth is Cloudflare's authorization server (*cloudflare.OAuth).
type OAuth interface {
	AuthorizeURL(state, challenge string) string
	Exchange(ctx context.Context, code, verifier string) (cf.Tokens, error)
	Refresh(ctx context.Context, refresh string) (cf.Tokens, error)
	Revoke(ctx context.Context, token string) error
}

var _ OAuth = (*cf.OAuth)(nil)

const (
	// FlowTTL is how long a person may take at Cloudflare.
	FlowTTL = 10 * time.Minute
	// grantTTL is how long a grant waits to be connected, and how long one is
	// left alone after its connection went: a pass may still use it.
	grantTTL = 15 * time.Minute
	// tokenMargin is what an access token must have left when a pass starts
	// with it.
	tokenMargin = 10 * time.Minute
	// renewLease bounds a renewal by one process, renewWait how long another
	// waits for it, looking every renewLook. Refreshing takes at most
	// refreshBound, storing the answer storeBound.
	renewLease   = time.Minute
	renewWait    = 20 * time.Second
	renewLook    = 250 * time.Millisecond
	refreshBound = 15 * time.Second
	storeBound   = 10 * time.Second
	// revokeFor is how long a grant that can't be revoked is kept.
	revokeFor = 24 * time.Hour
)

// The codes a failed sign-in at Cloudflare comes back to the page with.
const (
	OAuthDenied    = "denied"
	OAuthExpired   = "expired"
	OAuthFailed    = "failed"
	OAuthNoRefresh = "no_refresh"
)

var (
	errNoOAuth = model.Rejected("Connecting with Cloudflare is not set up here. Use an API token instead.")
	// errOtherAccount is ErrChooseAccount for a grant.
	errOtherAccount = &refusal{ErrChooseAccount, "Winterflow was not allowed to see that Cloudflare account. Choose one of the accounts it sees, or connect again."}
	// errGrantGone: too late, used already, or somebody else's.
	errGrantGone = model.Rejected("This access from Cloudflare can't be used any more. Connect with Cloudflare again.")
	// errAccessEnded is a refused grant: what errStoredRefused is for a token.
	errAccessEnded = &refusal{errors.Join(errTokenRefused, cf.ErrUnauthorized),
		"Cloudflare no longer accepts Winterflow's access to the account. It may have been removed there or have expired."}
	errClientGone = model.Rejected("Winterflow's access to Cloudflare can't be renewed, since connecting with Cloudflare is no longer set up here. " +
		"Set CLOUDFLARE_OAUTH_CLIENT_ID and CLOUDFLARE_OAUTH_CLIENT_SECRET again, or connect with an API token.")
	// errAccessLost is errTokenLost for a grant.
	errAccessLost = model.Rejected("Winterflow's stored access to Cloudflare can't be read, since ENCRYPTION_KEY is missing or was changed. Set the old key again and restart Winterflow. " +
		"If you no longer have it, make sure a new key is set, then connect again in Settings, Cloudflare.")
	errAccessNotClean = model.Rejected("Cloudflare no longer accepts Winterflow's access to the account, so what Winterflow made there can't be removed. " +
		"Connect again first, or disconnect anyway and remove it by hand.")
	errAccessNotRead = model.Rejected("Winterflow's stored access to Cloudflare can't be read, since ENCRYPTION_KEY is missing or was changed, so what Winterflow made at Cloudflare can't be removed. " +
		"Set the old key again and restart Winterflow; or set a new one, restart and connect again; or disconnect anyway and remove it by hand.")
	// errRenewing: another process is still at it.
	errRenewing = errors.New("the access is still being renewed")
)

// OAuthStart is where to send the browser, and the secret it keeps until it
// comes back.
type OAuthStart struct{ URL, Flow string }

// OAuthReturn is what the browser came back with. UserID and OrgID are who is
// signed in on it.
type OAuthReturn struct{ State, Code, Error, Flow, UserID, OrgID string }

// canOAuth: people can connect with Cloudflare here.
func (u *UseCase) canOAuth() bool { return u.d.OAuth != nil && u.d.Box != nil }

func randomToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:]) // never fails
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// StartOAuth begins a sign-in at Cloudflare for the user's organization.
func (u *UseCase) StartOAuth(ctx context.Context, orgID, userID string) (OAuthStart, error) {
	if u.d.Box == nil {
		return OAuthStart{}, errNoKey
	}
	if u.d.OAuth == nil {
		return OAuthStart{}, errNoOAuth
	}
	state, flow, verifier := randomToken(), randomToken(), randomToken()
	if err := u.d.Grants.SaveFlow(ctx, model.CloudflareOAuthFlow{
		StateHash: hashOf(state), FlowHash: hashOf(flow), OrgID: orgID, UserID: userID, Verifier: verifier, ExpiresAt: u.now().Add(FlowTTL),
	}); err != nil {
		return OAuthStart{}, err
	}
	challenge := sha256.Sum256([]byte(verifier))
	return OAuthStart{URL: u.d.OAuth.AuthorizeURL(state, base64.RawURLEncoding.EncodeToString(challenge[:])), Flow: flow}, nil
}

// FinishOAuth takes the browser back from Cloudflare. It answers the grant to
// connect with, or the code of what went wrong. Only the browser and the
// person that started may finish, for the same organization: else somebody's
// account could end up in another's.
func (u *UseCase) FinishOAuth(ctx context.Context, in OAuthReturn) (grantID, code string) {
	if !u.canOAuth() {
		return "", OAuthFailed
	}
	f, err := u.d.Grants.TakeFlow(ctx, hashOf(in.State))
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return "", OAuthExpired
		}
		u.d.Log.Error("cloudflare: read a sign-in", "error", err)
		return "", OAuthFailed
	}
	mine := subtle.ConstantTimeCompare([]byte(hashOf(in.Flow)), []byte(f.FlowHash)) == 1 && in.UserID == f.UserID && in.OrgID == f.OrgID
	switch {
	case !mine || !u.now().Before(f.ExpiresAt):
		return "", OAuthExpired
	case in.Error == "access_denied":
		return "", OAuthDenied
	case in.Error != "" || in.Code == "":
		u.d.Log.Warn("cloudflare: a sign-in failed", "org_id", f.OrgID)
		return "", OAuthFailed
	}
	// From here on Cloudflare has a grant: a closed browser must not lose it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshBound+storeBound)
	defer cancel()
	t, err := u.d.OAuth.Exchange(ctx, in.Code, f.Verifier)
	if err != nil {
		u.d.Log.Warn("cloudflare: exchange a code", "error", err, "org_id", f.OrgID)
		return "", OAuthFailed
	}
	if t.Refresh == "" {
		u.d.Log.Error("cloudflare: the answer has no refresh token; the OAuth client needs the refresh token grant", "org_id", f.OrgID)
		u.dropTokens(ctx, t)
		return "", OAuthNoRefresh
	}
	now := u.now()
	g := model.CloudflareGrant{ID: randomToken(), OrgID: f.OrgID, UserID: f.UserID, ExpiresAt: now.Add(t.Life), CreatedAt: now}
	if g.AccessEncrypted, g.RefreshEncrypted, err = u.sealTokens(t); err == nil {
		err = u.d.Grants.AddGrant(ctx, g)
	}
	if err != nil {
		u.d.Log.Error("cloudflare: store the access", "error", err, "org_id", f.OrgID)
		u.dropTokens(ctx, t)
		return "", OAuthFailed
	}
	return g.ID, ""
}

func (u *UseCase) sealTokens(t cf.Tokens) (access, refresh string, err error) {
	if access, err = u.d.Box.Seal(t.Access); err != nil {
		return "", "", err
	}
	refresh, err = u.d.Box.Seal(t.Refresh)
	return access, refresh, err
}

// dropTokens revokes tokens that are stored nowhere, if it can: also when the
// caller's time is up, which may be why they are not stored.
func (u *UseCase) dropTokens(ctx context.Context, t cf.Tokens) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshBound)
	defer cancel()
	token := t.Refresh
	if token == "" {
		token = t.Access
	}
	if err := u.d.OAuth.Revoke(ctx, token); err != nil {
		u.d.Log.Warn("cloudflare: revoke an access that is not kept", "error", err)
	}
}

// ConnectOAuth connects the organization with a grant the user came back
// with, as Connect does with a token. A grant connects once.
func (u *UseCase) ConnectOAuth(ctx context.Context, orgID, userID, grantID, accountID string) (ConnectResult, error) {
	if u.d.Box == nil {
		return ConnectResult{}, errNoKey
	}
	g, err := u.d.Grants.GetGrant(ctx, grantID)
	if errors.Is(err, model.ErrNotFound) {
		return ConnectResult{}, errGrantGone
	}
	if err != nil {
		return ConnectResult{}, err
	}
	since := u.now().Add(-grantTTL)
	if g.OrgID != orgID || g.UserID != userID || g.LinkedAt != nil || g.RevokingAt != nil || !g.CreatedAt.After(since) {
		return ConnectResult{}, errGrantGone
	}
	token, _, err := u.grantToken(ctx, g.ID, 0)
	if err != nil {
		return ConnectResult{}, callError(ctx, err)
	}
	return u.connect(ctx, orgID, token, accountID, true, func(c model.CloudflareConnection) error {
		c.GrantID = g.ID
		sealed, err := u.d.Box.Seal(g.ID)
		if err != nil {
			return err
		}
		c.TokenEncrypted = sealed
		linked, err := u.d.Grants.ConnectGrant(ctx, c, userID, u.now(), since)
		if err == nil && !linked {
			return errGrantGone
		}
		return err
	})
}

// bearer is the token calls for the connection are made with and its
// generation, 0 for an API token. refused is the generation Cloudflare just
// refused, 0 for none: another one is answered then, renewed if need be. The
// error is errAccessEnded when Cloudflare ended the grant.
func (u *UseCase) bearer(ctx context.Context, c model.CloudflareConnection, refused int64) (token string, gen int64, err error) {
	if token, err = u.openToken(c); err != nil || c.GrantID == "" {
		return token, 0, err
	}
	return u.grantToken(ctx, c.GrantID, refused)
}

// grantToken is bearer for a grant.
func (u *UseCase) grantToken(ctx context.Context, id string, refused int64) (token string, gen int64, err error) {
	wait, cancel := context.WithTimeout(ctx, renewWait)
	defer cancel()
	var first int64
	for {
		g, err := u.d.Grants.GetGrant(ctx, id)
		if errors.Is(err, model.ErrNotFound) || (err == nil && g.RevokingAt != nil) {
			return "", 0, errAccessEnded
		}
		if err != nil {
			return "", 0, stored(err)
		}
		if first == 0 {
			first = g.Gen
		}
		// One that was renewed while we waited is taken however short it lives.
		if left := g.ExpiresAt.Sub(u.now()); g.Gen != refused && (left >= tokenMargin || (g.Gen != first && left > 0)) {
			if token, err = u.d.Box.Open(g.AccessEncrypted); err != nil {
				return "", 0, errAccessLost
			}
			return token, g.Gen, nil
		}
		if u.d.OAuth == nil {
			return "", 0, errClientGone
		}
		owner, now := util.GenerateID(), u.now()
		held, err := u.d.Grants.LeaseGrant(ctx, id, g.Gen, owner, now, now.Add(renewLease))
		if err != nil {
			return "", 0, stored(err)
		}
		if held {
			token, gen, again, err := u.renewGrant(ctx, g, owner)
			if again {
				continue
			}
			return token, gen, err
		}
		select {
		case <-ctx.Done():
			return "", 0, ctx.Err()
		case <-wait.Done():
			return "", 0, errRenewing
		case <-time.After(renewLook):
		}
	}
}

// renewGrant gets the grant's next tokens and stores them, with the lease in
// hand. It does not stop with ctx: Cloudflare may have used up the refresh
// token. again: somebody else stored newer ones.
func (u *UseCase) renewGrant(ctx context.Context, g model.CloudflareGrant, owner string) (token string, gen int64, again bool, err error) {
	ctx = context.WithoutCancel(ctx)
	release := func() {
		ctx, cancel := context.WithTimeout(ctx, storeBound)
		defer cancel()
		if err := u.d.Grants.ReleaseGrant(ctx, g.ID, owner); err != nil {
			u.d.Log.Warn("cloudflare: end a renewal", "error", err, "org_id", g.OrgID)
		}
	}
	refresh, err := u.d.Box.Open(g.RefreshEncrypted)
	if err != nil {
		release()
		return "", 0, false, errAccessLost
	}
	asking, cancel := context.WithTimeout(ctx, refreshBound)
	t, err := u.d.OAuth.Refresh(asking, refresh)
	cancel()
	if err != nil {
		release()
		if !errors.Is(err, cf.ErrInvalidGrant) {
			return "", 0, false, err
		}
		// A late answer to somebody else may have come first.
		now, rerr := u.d.Grants.GetGrant(ctx, g.ID)
		if rerr != nil && !errors.Is(rerr, model.ErrNotFound) {
			return "", 0, false, stored(rerr)
		}
		return "", 0, rerr == nil && now.Gen != g.Gen, errAccessEnded
	}
	if t.Refresh == "" {
		t.Refresh = refresh
	}
	kept, err := u.keepTokens(ctx, g, t)
	if err != nil {
		u.d.Log.Error("cloudflare: store the renewed access; the account may have to be connected again", "error", err, "org_id", g.OrgID)
		release()
		return "", 0, false, stored(err)
	}
	if !kept {
		// Either somebody else renewed it, or the grant was ended and deleted:
		// then nobody else would revoke these.
		if _, err := u.d.Grants.GetGrant(ctx, g.ID); errors.Is(err, model.ErrNotFound) {
			u.dropTokens(ctx, t)
		}
		return "", 0, true, nil
	}
	return t.Access, g.Gen + 1, false, nil
}

// keepTokens stores the grant's next tokens. It tries for a while: they exist
// nowhere else.
func (u *UseCase) keepTokens(ctx context.Context, g model.CloudflareGrant, t cf.Tokens) (bool, error) {
	access, refresh, err := u.sealTokens(t)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, storeBound)
	defer cancel()
	expires := u.now().Add(t.Life)
	for {
		kept, err := u.d.Grants.RenewGrant(ctx, g.ID, g.Gen, access, refresh, expires)
		if err == nil {
			return kept, nil
		}
		select {
		case <-ctx.Done():
			return false, err
		case <-time.After(renewLook):
		}
	}
}

// endGrants revokes the grants nobody needs any more and forgets the sign-ins
// nobody came back from.
func (u *UseCase) endGrants(ctx context.Context) {
	warn := func(what string, err error) {
		if err != nil && ctx.Err() == nil {
			u.d.Log.Warn("cloudflare: "+what, "error", err)
		}
	}
	now := u.now()
	warn("forget old sign-ins", u.d.Grants.DeleteExpiredFlows(ctx, now))
	warn("look for unused access", u.d.Grants.EndGrants(ctx, now, now.Add(-grantTTL)))
	grants, err := u.d.Grants.RevokingGrants(ctx)
	warn("list unused access", err)
	for _, g := range grants {
		if ctx.Err() != nil {
			return
		}
		if err := u.revokeGrant(ctx, g); err != nil {
			if now.Sub(*g.RevokingAt) < revokeFor {
				warn("revoke unused access", err)
				continue
			}
			u.d.Log.Error("cloudflare: unused access could not be revoked for a day; remove it at Cloudflare", "error", err, "org_id", g.OrgID)
		}
		// False: a late renewal stored other tokens, which come next.
		_, err := u.d.Grants.DeleteGrant(ctx, g.ID, g.Gen)
		warn("delete unused access", err)
	}
}

func (u *UseCase) revokeGrant(ctx context.Context, g model.CloudflareGrant) error {
	if u.d.OAuth == nil {
		return errClientGone
	}
	if u.d.Box == nil {
		return errAccessLost
	}
	refresh, err := u.d.Box.Open(g.RefreshEncrypted)
	if err != nil {
		return errAccessLost
	}
	return u.d.OAuth.Revoke(ctx, refresh)
}

// The texts that depend on how the account is connected.

// refusedText says that the connection's access is refused.
func refusedText(c *model.CloudflareConnection) error {
	if c.GrantID != "" {
		return errAccessEnded
	}
	return errStoredRefused
}

// errAccessGone is errTokenGone for a grant.
const errAccessGone = "Cloudflare no longer accepts Winterflow's access to the account. Connect again in Settings, Cloudflare."

// connectAgain says what to do about it.
func connectAgain(c *model.CloudflareConnection) string {
	if c.GrantID != "" {
		return errAccessGone
	}
	return errTokenGone
}

// missing says which permissions the token, or the access a person allowed,
// lacks.
func missing(oauth bool, perms ...string) error {
	them := "it"
	if len(perms) > 1 {
		them = "them"
	}
	list := strings.Join(perms, "; ")
	if oauth {
		return &refusal{ErrTokenPermissions, "Winterflow's access to Cloudflare is missing: " + list +
			". Connect with Cloudflare again and allow " + them + "."}
	}
	return &refusal{ErrTokenPermissions, "The Cloudflare API token is missing: " + list +
		". Add " + them + " to the token at Cloudflare and try again."}
}

// lostSight: the access sees no domain of the connected account any more.
func lostSight(c *model.CloudflareConnection) error {
	if c.GrantID != "" {
		return &refusal{ErrTokenPermissions, "Winterflow's access to Cloudflare no longer sees a domain in the connected account (" + c.AccountName +
			"). Check the account's domains at Cloudflare, or connect again and allow access to the account."}
	}
	return &refusal{ErrTokenPermissions, "The Cloudflare API token no longer sees a domain in the connected account (" + c.AccountName +
		"). Give the token access to the account's domains at Cloudflare, or replace the token."}
}
