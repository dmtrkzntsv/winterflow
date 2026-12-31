package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
)

func TestTimingDefaults(t *testing.T) {
	if got := (Timing{}).withDefaults(); got != defaultTiming {
		t.Errorf("defaults = %+v", got)
	}
	if got := (Timing{Lease: time.Second}).withDefaults(); got.Lease != time.Second || got.Renew != defaultTiming.Renew {
		t.Errorf("one set = %+v", got)
	}
}

func TestConnectNamesMissingPermissions(t *testing.T) {
	for perm, want := range map[string]string{
		cftest.PermZoneRead: permZoneRead, cftest.PermTunnelEdit: permTunnelEdit, cftest.PermDNSEdit: permDNSEdit,
	} {
		t.Run(perm, func(t *testing.T) {
			e := newEnv(t)
			e.cf.AddZone("example.com")
			e.cf.Permit(perm, false)
			_, err := e.uc.Connect(e.ctx(), org1, e.cf.Token, "")
			if !errors.Is(err, ErrTokenPermissions) {
				t.Fatalf("err = %v", err)
			}
			refusedWith(t, err, want)
			for _, other := range []string{permZoneRead, permTunnelEdit, permDNSEdit} {
				if other != want && strings.Contains(err.Error(), other) {
					t.Errorf("%q names %q too", err, other)
				}
			}
			if v, err := e.uc.Connection(e.ctx(), org1); err != nil || v.Connected {
				t.Errorf("connected: %v", err)
			}
		})
	}
	e := newEnv(t)
	e.cf.AddZone("example.com")
	e.cf.Permit(cftest.PermTunnelEdit, false)
	e.cf.Permit(cftest.PermDNSEdit, false)
	_, err := e.uc.Connect(e.ctx(), org1, e.cf.Token, "")
	refusedWith(t, err, permTunnelEdit, permDNSEdit)
}

func TestConnectRefusals(t *testing.T) {
	e := newEnv(t)
	connect := func(token string) error {
		_, err := e.uc.Connect(e.ctx(), org1, token, "")
		return err
	}
	if err := connect(e.cf.Token); !errors.Is(err, ErrTokenPermissions) { // no zone at all
		t.Errorf("no zones: %v", err)
	}
	e.cf.AddZone("example.com")
	for _, token := range []string{"", "  ", "two words", "a\nb", "ключ", strings.Repeat("x", maxAPIToken+1)} {
		if err := connect(token); !errors.Is(err, errNoToken) {
			t.Errorf("token %.10q: %v", token, err)
		}
	}
	err := connect("another-token")
	refusedWith(t, err, "does not accept")
	if strings.Contains(err.Error(), "another-token") {
		t.Error("the refusal quotes the token")
	}
	e.cf.RateLimit(1, 90*time.Second)
	refusedWith(t, connect(e.cf.Token), "limiting", "2 minutes")
	e.cf.Fail("dns_records", 1, http.StatusInternalServerError)
	refusedWith(t, connect(e.cf.Token), "The request to Cloudflare failed")
	ctx, cancel := context.WithCancel(e.ctx())
	cancel()
	if _, err := e.uc.Connect(ctx, org1, e.cf.Token, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if err := connect(" " + e.cf.Token + "\n"); err != nil {
		t.Errorf("a pasted token with spaces around it: %v", err)
	}
}

func TestConnectSeveralAccounts(t *testing.T) {
	e := newEnv(t)
	e.cf.AddZone("example.com")
	other := e.cf.AddAccount("A second account")
	e.cf.AddZoneIn(other, "example.org")

	res, err := e.uc.Connect(e.ctx(), org1, e.cf.Token, "")
	want := []Account{{other, "A second account"}, {e.cf.AccountID, "Example Account"}}
	if err != nil || !reflect.DeepEqual(res.Accounts, want) {
		t.Fatalf("Connect = %+v, %v", res, err)
	}
	if v, _ := e.uc.Connection(e.ctx(), org1); v.Connected {
		t.Fatal("connected before the choice")
	}
	if _, err := e.uc.Connect(e.ctx(), org1, e.cf.Token, "unknown"); !errors.Is(err, ErrChooseAccount) {
		t.Fatalf("unknown account: %v", err)
	}
	if res, err = e.uc.Connect(e.ctx(), org1, e.cf.Token, other); err != nil || res.Accounts != nil {
		t.Fatalf("Connect = %+v, %v", res, err)
	}
	if c := e.conn(); c.AccountID != other || c.AccountName != "A second account" || len(c.Zones) != 1 || c.Zones[0].Name != "example.org" || !c.ZonesAt.Equal(t0) {
		t.Fatalf("connection = %+v", c)
	}
	if got := e.out.takeEvents(); !reflect.DeepEqual(got, []string{org1 + " "}) {
		t.Errorf("events = %q", got)
	}
}

func TestConnectNeedsEncryptionKey(t *testing.T) {
	e := newEnv(t)
	e.cf.AddZone("example.com")
	e.deps.Box = nil
	uc := New(e.deps)
	_, err := uc.Connect(e.ctx(), org1, e.cf.Token, "")
	refusedWith(t, err, "ENCRYPTION_KEY")
	if v, err := uc.Connection(e.ctx(), org1); err != nil || v.CanConnect {
		t.Errorf("view = %+v, %v", v, err)
	}
}

// claimed claims blog for appA and stores a record made for it.
func (e *env) claimed(zoneID string) {
	e.t.Helper()
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	e.made(srv1, "t1", model.CloudflareHostname{Hostname: blog, ZoneID: zoneID, CreateID: "c1", RecordID: "r1", State: model.HostnameActive})
}

func TestConnectRefusesTokenThatStrands(t *testing.T) {
	e := newEnv(t)
	e.claimed(e.connect())
	before := e.conn()

	e.cf.RemoveZone("example.com")
	token := e.cf.ReissueToken()
	_, err := e.uc.Connect(e.ctx(), org1, token, "")
	if !errors.Is(err, ErrStrands) {
		t.Fatalf("err = %v", err)
	}
	refusedWith(t, err, "example.com")
	if got := e.conn(); !reflect.DeepEqual(got, before) {
		t.Fatalf("connection = %+v", got)
	}

	other := e.cf.AddAccount("Other")
	e.cf.AddZoneIn(other, "example.net")
	if _, err = e.uc.Connect(e.ctx(), org1, token, other); !errors.Is(err, ErrStrands) {
		t.Fatalf("another account: %v", err)
	}
	if got := e.conn(); !reflect.DeepEqual(got, before) {
		t.Fatalf("connection = %+v", got)
	}
}

// The stored domains no longer name the one the record is in.
func TestStrandedRecordOfAnUnknownDomain(t *testing.T) {
	e := newEnv(t)
	e.claimed(e.connect())
	c := e.conn()
	zones := slices.DeleteFunc(slices.Clone(c.Zones), func(z model.CloudflareZone) bool { return z.Name == "example.com" })
	if ok, err := e.repo.SetZones(e.ctx(), org1, c.TokenEncrypted, zones, e.clock()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	e.cf.RemoveZone("example.com")
	_, err := e.uc.Connect(e.ctx(), org1, e.cf.ReissueToken(), "")
	if !errors.Is(err, ErrStrands) {
		t.Fatalf("err = %v", err)
	}
	refusedWith(t, err, "the domain of "+blog)
}

// A domain further up does not stand in for the one the record is in.
func TestStrandedRecordOfACloserDomain(t *testing.T) {
	const deep = "a.sub.example.com"
	r := newRig(t)
	r.cf.AddZone("sub.example.com")
	r.connect()
	r.save(srv1, appA, to(deep, 20001))
	r.settle()
	r.wantStatus(srv1, deep, StatusLive)
	if h := r.claims(org1)[deep]; h.RecordID == "" {
		t.Fatalf("claim %+v", h)
	}
	c := r.conn()
	zones := slices.DeleteFunc(slices.Clone(c.Zones), func(z model.CloudflareZone) bool { return z.Name == "sub.example.com" })
	if ok, err := r.repo.SetZones(r.ctx(), org1, c.TokenEncrypted, zones, r.clock()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	r.cf.RemoveZone("sub.example.com")
	_, err := r.uc.Connect(r.ctx(), org1, r.cf.ReissueToken(), "")
	if !errors.Is(err, ErrStrands) {
		t.Fatalf("err = %v", err)
	}
	refusedWith(t, err, "the domain of "+deep)
}

// A domain that was removed and added again has another id, and no pass moves
// its records while the token is refused: the new token has to be taken.
func TestConnectAfterDomainWasAddedAgain(t *testing.T) {
	for _, known := range []bool{true, false} { // the old id among the stored domains
		t.Run(strconv.FormatBool(known), func(t *testing.T) {
			r := published(t)
			r.cf.RemoveZone("example.com")
			zone := r.cf.AddZone("example.com")
			token := r.cf.ReissueToken()
			c := r.conn()
			if !known {
				zones := slices.DeleteFunc(slices.Clone(c.Zones), func(z model.CloudflareZone) bool { return z.Name == "example.com" })
				if ok, err := r.repo.SetZones(r.ctx(), org1, c.TokenEncrypted, zones, r.clock()); err != nil || !ok {
					t.Fatal(ok, err)
				}
			}
			if _, err := r.repo.SetConnectionState(r.ctx(), org1, c.TokenEncrypted, model.CloudflareConnUnauthorized, "refused"); err != nil {
				t.Fatal(err)
			}
			if _, err := r.uc.Connect(r.ctx(), org1, token, ""); err != nil {
				t.Fatal(err)
			}
			r.settle()
			r.wantLive(srv1, blog, 20001)
			if h := r.claims(org1)[blog]; h.ZoneID != zone {
				t.Errorf("claim %+v", h)
			}
		})
	}
}

func TestReconnectReplacesToken(t *testing.T) {
	e := newEnv(t)
	e.claimed(e.connect())
	before := e.conn()
	e.cf.RemoveZone("example.org") // nothing of ours is there
	if _, err := e.repo.SetConnectionState(e.ctx(), org1, before.TokenEncrypted, model.CloudflareConnUnauthorized, "refused"); err != nil {
		t.Fatal(err)
	}
	e.woken()
	if _, err := e.uc.Connect(e.ctx(), org1, e.cf.ReissueToken(), ""); err != nil {
		t.Fatal(err)
	}
	c := e.conn()
	if token, err := e.uc.openToken(c); err != nil || token != e.cf.Token || c.State != model.CloudflareConnActive || c.Error != "" {
		t.Fatalf("connection = %+v, %v", c, err)
	}
	if !e.due(srv1) || !e.woken() {
		t.Error("the worker has nothing to do")
	}
}

func TestConnectionViewHasNoToken(t *testing.T) {
	e := newEnv(t)
	e.claimed(e.connect())
	v, err := e.uc.Connection(e.ctx(), org1)
	e.must(err)
	if !v.Connected || v.State != model.CloudflareConnActive || v.AccountName != "Example Account" || len(v.Zones) != 2 || v.ZonesAt == nil ||
		!v.CanConnect || len(v.Publications) != 1 || v.Publications[0].Status != StatusPublishing || !v.Publications[0].Releasable {
		t.Errorf("view = %+v", v)
	}
	text := asJSON(t, v)
	for _, secret := range []string{e.cf.Token, e.conn().TokenEncrypted} {
		if strings.Contains(text, secret) {
			t.Errorf("%s holds the token", text)
		}
	}
	empty, err := e.uc.Connection(e.ctx(), org2)
	e.must(err)
	if got, want := asJSON(t, empty), `{"connected":false,"state":"","error":"","account_name":"","zones":[],"zones_at":null,"publications":[],"can_connect":true,"auth":"","can_oauth":true}`; got != want {
		t.Errorf("no connection = %s", got)
	}
}

func TestRefreshZones(t *testing.T) {
	e := newEnv(t)
	refusedWith(t, e.uc.RefreshZones(e.ctx(), org1), "No Cloudflare account")
	e.connect()
	e.cf.AddZone("example.net")
	e.pass(time.Hour)
	e.must(e.uc.RefreshZones(e.ctx(), org1))
	if c := e.conn(); len(c.Zones) != 3 || !c.ZonesAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("connection = %+v", c)
	}
	// A token that no longer sees any domain says nothing about them.
	e.cf.Permit(cftest.PermZoneRead, false)
	if err := e.uc.RefreshZones(e.ctx(), org1); !errors.Is(err, ErrTokenPermissions) || len(e.conn().Zones) != 3 {
		t.Fatalf("forbidden: %v", err)
	}
	e.cf.RevokeAs(http.StatusForbidden, 9109)
	refusedWith(t, e.uc.RefreshZones(e.ctx(), org1), "no longer accepts the stored API token")
	if c := e.conn(); c.State != model.CloudflareConnUnauthorized || c.Error == "" || len(c.Zones) != 3 {
		t.Fatalf("connection = %+v", c)
	}
}

// While Cloudflare is being asked, the user does something else.
func TestRefreshZonesChangesNothingAfter(t *testing.T) {
	during := func(e *env, do func()) error {
		var once sync.Once
		e.cf.OnRequest(func(string, string) { once.Do(do) })
		return e.uc.RefreshZones(e.ctx(), org1)
	}
	t.Run("a disconnect", func(t *testing.T) {
		e := newEnv(t)
		e.connect()
		err := during(e, func() {
			if _, err := e.uc.Disconnect(context.Background(), org1, false); err != nil {
				t.Error(err)
			}
		})
		refusedWith(t, err, "changed meanwhile")
		if _, err := e.repo.GetConnection(e.ctx(), org1); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("the connection is back: %v", err)
		}
	})
	t.Run("a disconnect under way", func(t *testing.T) {
		e := newEnv(t)
		e.claimed(e.connect())
		e.must(during(e, func() {
			if _, err := e.uc.Disconnect(context.Background(), org1, false); err != nil {
				t.Error(err)
			}
		}))
		if c := e.conn(); c.State != model.CloudflareConnDisconnecting {
			t.Fatalf("connection = %+v", c)
		}
	})
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("a new token, refused %v", refused), func(t *testing.T) {
			e := newEnv(t)
			e.connect()
			next := e.conn()
			next.TokenEncrypted, next.Zones = "new", next.Zones[:1]
			err := during(e, func() {
				if err := e.repo.SaveConnection(context.Background(), next); err != nil {
					t.Error(err)
				}
				if refused {
					e.cf.Revoke()
				}
			})
			refusedWith(t, err)
			if c := e.conn(); !reflect.DeepEqual(c, next) {
				t.Fatalf("connection = %+v, want %+v", c, next)
			}
		})
	}
}

func TestRefreshZonesAcceptsTokenAgain(t *testing.T) {
	e := newEnv(t)
	e.connect()
	if _, err := e.repo.SetConnectionState(e.ctx(), org1, e.conn().TokenEncrypted, model.CloudflareConnUnauthorized, "x"); err != nil {
		t.Fatal(err)
	}
	e.must(e.uc.RefreshZones(e.ctx(), org1))
	if c := e.conn(); c.State != model.CloudflareConnActive || c.Error != "" {
		t.Fatalf("connection = %+v", c)
	}
}

func TestRefreshZonesNoZoneLeft(t *testing.T) {
	e := newEnv(t)
	e.connect()
	other := e.cf.AddAccount("Other")
	e.cf.AddZoneIn(other, "example.net")
	e.cf.RemoveZone("example.com")
	e.cf.RemoveZone("example.org")
	err := e.uc.RefreshZones(e.ctx(), org1)
	refusedWith(t, err, "no longer sees a domain", "Example Account", "Give the token access")
	if strings.Contains(err.Error(), "Choose") || len(e.conn().Zones) != 2 {
		t.Fatalf("%v; zones %+v", err, e.conn().Zones)
	}
}

// noBump is a database that fails right after the connection was stored.
type noBump struct{ port.CloudflareRepository }

func (noBump) BumpOrg(context.Context, string) error { return errors.New("the database is gone") }

func TestConnectedThoughNobodyWasWoken(t *testing.T) {
	e := newEnv(t)
	e.cf.AddZone("example.com")
	e.deps.Repo = noBump{e.repo}
	uc := New(e.deps)
	if _, err := uc.Connect(e.ctx(), org1, e.cf.Token, ""); err != nil {
		t.Fatalf("Connect = %v", err)
	}
	if e.conn().State != model.CloudflareConnActive || len(uc.wake) != 1 || len(e.out.takeEvents()) != 1 {
		t.Error("not connected, or nobody was told")
	}
}

// A pass holds the token, with nothing stored yet.
func TestDisconnectUnderAPass(t *testing.T) {
	e := newEnv(t)
	e.connect()
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	l, _, ok, err := e.repo.Acquire(e.ctx(), srv1, "w", t0, t0.Add(time.Minute))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	l.ConnToken = e.conn().TokenEncrypted
	disconnect := func() {
		t.Helper()
		if left, err := e.uc.Disconnect(e.ctx(), org1, false); err != nil || left != nil {
			t.Fatalf("Disconnect = %v, %v", left, err)
		}
	}
	disconnect()
	if c := e.conn(); c.State != model.CloudflareConnDisconnecting {
		t.Fatalf("connection = %+v", c)
	}
	if err := e.repo.SetTunnelIDs(e.ctx(), l, "c1", ""); !errors.Is(err, port.ErrNotConnected) {
		t.Fatalf("the pass may go on: %v", err)
	}
	// Another account has to wait.
	other := e.cf.AddAccount("Other")
	e.cf.AddZoneIn(other, "example.net")
	if _, err := e.uc.Connect(e.ctx(), org1, e.cf.Token, other); !errors.Is(err, ErrStrands) {
		t.Fatalf("another account: %v", err)
	}
	// The worker crashed: its lease runs out.
	e.pass(time.Minute)
	if !e.due(srv1) {
		t.Fatal("no later pass")
	}
	disconnect()
	if _, err := e.repo.GetConnection(e.ctx(), org1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("still there: %v", err)
	}
}

func TestDisconnect(t *testing.T) {
	e := newEnv(t)
	if left, err := e.uc.Disconnect(e.ctx(), org1, false); err != nil || left != nil {
		t.Fatalf("not connected: %v, %v", left, err)
	}
	// Nothing was made: no pass is needed.
	e.connect()
	if _, err := e.uc.Disconnect(e.ctx(), org1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.repo.GetConnection(e.ctx(), org1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("still there: %v", err)
	}

	if _, err := e.uc.Connect(e.ctx(), org1, e.cf.Token, ""); err != nil {
		t.Fatal(err)
	}
	e.claimed(e.conn().Zones[0].ID)
	e.woken()
	if left, err := e.uc.Disconnect(e.ctx(), org1, false); err != nil || left != nil {
		t.Fatalf("Disconnect = %v, %v", left, err)
	}
	if e.conn().State != model.CloudflareConnDisconnecting || !e.due(srv1) || !e.woken() {
		t.Fatal("the worker has nothing to do")
	}
	refusedWith(t, e.uc.CheckTunnel(e.ctx(), srv1, appA, []string{shop}), "being disconnected")
	// Connecting again takes it back.
	if _, err := e.uc.Connect(e.ctx(), org1, e.cf.Token, ""); err != nil || e.conn().State != model.CloudflareConnActive {
		t.Fatalf("connect again: %v", err)
	}
}

func TestDisconnectWithRefusedToken(t *testing.T) {
	refuse := func(e *env) {
		if _, err := e.repo.SetConnectionState(e.ctx(), org1, e.conn().TokenEncrypted, model.CloudflareConnUnauthorized, "refused"); err != nil {
			t.Fatal(err)
		}
	}
	e := newEnv(t)
	e.connect()
	refuse(e)
	if _, err := e.uc.Disconnect(e.ctx(), org1, false); err != nil {
		t.Fatalf("nothing was made: %v", err)
	}

	e = newEnv(t)
	e.claimed(e.connect())
	refuse(e)
	_, err := e.uc.Disconnect(e.ctx(), org1, false)
	refusedWith(t, err, "disconnect anyway")
	if c := e.conn(); c.State != model.CloudflareConnUnauthorized || c.Error != "refused" {
		t.Fatalf("connection = %+v", c)
	}
	e.woken()
	left, err := e.uc.Disconnect(e.ctx(), org1, true)
	if err != nil || len(left) != 2 {
		t.Fatalf("forced = %q, %v", left, err)
	}
	if h := e.claims(org1)[blog]; h.RecordID != "" || h.Removing || !e.woken() {
		t.Fatalf("claim = %+v", h)
	}

	// A tunnel without claims counts too, and so does a lost ENCRYPTION_KEY.
	e = newEnv(t)
	e.connect()
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
	e.made(srv1, "t1")
	e.deps.Box = nil
	_, err = New(e.deps).Disconnect(e.ctx(), org1, false)
	refusedWith(t, err, "disconnect anyway", "ENCRYPTION_KEY")
	if err := New(e.deps).RefreshZones(e.ctx(), org1); !errors.Is(err, errTokenLost) {
		t.Errorf("refresh = %v", err)
	}
	if strings.Contains(err.Error(), "no longer accepts") {
		t.Errorf("Cloudflare is blamed: %v", err)
	}
	if left, err := New(e.deps).Disconnect(e.ctx(), org1, true); err != nil || len(left) != 1 {
		t.Errorf("forced = %q, %v", left, err)
	}
}

// Whoever forces a disconnect saw a broken connection. One that works was
// repaired meanwhile, and forgetting it would leave live sites to nobody.
func TestForcedDisconnectOfAWorkingConnection(t *testing.T) {
	r := published(t)
	before := r.conn()
	left, err := r.uc.Disconnect(r.ctx(), org1, true)
	if !errors.Is(err, errChanged) || left != nil {
		t.Fatalf("forced = %q, %v", left, err)
	}
	if got := r.conn(); !reflect.DeepEqual(got, before) {
		t.Errorf("connection = %+v", got)
	}
	r.settle()
	r.wantLive(srv1, blog, 20001)
	r.connState(model.CloudflareConnDisconnecting)
	if left, err := r.uc.Disconnect(r.ctx(), org1, true); err != nil || len(left) != 2 {
		t.Errorf("while disconnecting = %q, %v", left, err)
	}
}

func TestRateLimitIsSaidInWords(t *testing.T) {
	for wait, want := range map[time.Duration]string{
		time.Second:      "1 second",
		45 * time.Second: "45 seconds",
		time.Minute:      "1 minute",
		61 * time.Second: "2 minutes",
		10 * time.Minute: "10 minutes",
		time.Hour:        "60 minutes",
	} {
		err := callError(context.Background(), cf.RateLimited{RetryAfter: wait})
		if got := "Cloudflare is limiting requests. Try again in " + want + "."; err.Error() != got {
			t.Errorf("%v: %q, want %q", wait, err, got)
		}
	}
}
