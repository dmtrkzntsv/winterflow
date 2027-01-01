package cloudflare

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/internal/infra/db/dbtest"
)

func TestCheckTunnel(t *testing.T) {
	e := newEnv(t)
	check := func(hostnames ...string) error { return e.uc.CheckTunnel(e.ctx(), srv1, appA, hostnames) }
	e.must(check())
	refusedWith(t, check(blog), "No Cloudflare account")

	zoneID := e.connect()
	e.must(check(blog, "example.org", "BLOG.example.com"))
	refusedWith(t, check("a.b.example.com"), "two levels")
	refusedWith(t, check(blog, "blog.example.net"), "blog.example.net is not on a connected domain. ")
	if len(e.claims(org1)) != 0 {
		t.Fatal("a check claimed something")
	}

	e.claimed(zoneID)
	err := e.uc.CheckTunnel(e.ctx(), srv3, appB, []string{blog})
	refusedWith(t, err, blog, `"Blog"`)
	refusedWith(t, e.uc.CheckTunnel(e.ctx(), srv1, appB, []string{blog}), `"Blog"`)

	// Without a connection an app keeps what it has, and gets nothing new.
	e.connState(model.CloudflareConnUnauthorized)
	if _, err := e.uc.Disconnect(e.ctx(), org1, true); err != nil {
		t.Fatal(err)
	}
	e.must(check(blog))
	refusedWith(t, check(blog, shop), "No Cloudflare account")

	e.features.off = true
	for _, hostname := range []string{blog, shop} {
		err := check(hostname)
		if !errors.Is(err, appuc.ErrAgentTooOld) {
			t.Errorf("an old agent, %s: %v", hostname, err)
		}
		refusedWith(t, err, "The server's agent is too old to publish through Cloudflare. Update the agent, then try again.")
	}
	e.features.off = false

	if ok, err := e.repo.MarkRemoving(e.ctx(), org1, blog); err != nil || !ok {
		t.Fatal(ok, err)
	}
	refusedWith(t, e.uc.CheckTunnel(e.ctx(), srv3, appB, []string{blog}), "still being removed")

	if err := e.uc.CheckTunnel(e.ctx(), "00000000-0000-7000-8000-00000000ffff", appA, []string{blog}); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("unknown server: %v", err)
	}
}

func TestCheckTunnelRefusedToken(t *testing.T) {
	e := newEnv(t)
	e.connect()
	if _, err := e.repo.SetConnectionState(e.ctx(), org1, e.conn().TokenEncrypted, model.CloudflareConnUnauthorized, "x"); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, e.uc.CheckTunnel(e.ctx(), srv1, appA, []string{blog}), "no longer accepts")
}

func TestHeldByAppThatIsGone(t *testing.T) {
	e := newEnv(t)
	gone := "00000000-0000-7000-8000-00000000eeee"
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, gone, []string{blog}))
	refusedWith(t, e.uc.CheckTunnel(e.ctx(), srv1, appA, []string{blog}), "Release it")
}

// A create its server refused gives the address up with the next report, so
// the next try, which is another app, gets it.
func TestFailedCreateGivesTheAddressUp(t *testing.T) {
	e := newEnv(t)
	e.connect()
	gone := "00000000-0000-7000-8000-00000000eeee"
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, gone, []string{blog}))
	e.must(e.uc.EndGraceTunnel(e.ctx(), srv1, gone, nil, time.Time{}))
	refusedWith(t, e.uc.CheckTunnel(e.ctx(), srv1, appA, []string{blog}), "could not be created", "in a minute")
	e.uc.OnState(e.ctx(), srv1, report(1))
	e.must(e.uc.CheckTunnel(e.ctx(), srv1, appA, []string{blog}))

	// One that was saved and only failed to start is in the report.
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	e.must(e.uc.EndGraceTunnel(e.ctx(), srv1, appA, nil, time.Time{}))
	e.uc.OnState(e.ctx(), srv1, report(2, publishes(appA, to(blog, 20001))))
	if h := e.claims(org1)[blog]; h.AppID != appA || h.Port != 20001 || h.Removing {
		t.Fatalf("claim = %+v", h)
	}
}

// A save may carry any app id, so a claim can name another organization's app.
func TestHeldNeverNamesAnotherOrgsApp(t *testing.T) {
	e := newEnv(t)
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appC, []string{blog}))
	for _, err := range []error{
		e.uc.CheckTunnel(e.ctx(), srv1, appA, []string{blog}),
		e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}),
	} {
		refusedWith(t, err, "does not show", "Release it")
		if strings.Contains(err.Error(), "Secret") {
			t.Errorf("%q names another organization's app", err)
		}
	}
}

func TestClaimNormalizesHostname(t *testing.T) {
	e := newEnv(t)
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{"Blog.Example.COM ", blog}))
	got := e.claims(org1)
	if h, ok := got[blog]; len(got) != 1 || !ok || h.AppID != appA || h.ServerID != srv1 || !h.ClaimedAt.Equal(t0) {
		t.Fatalf("claims = %+v", got)
	}
	if !e.due(srv1) || !e.woken() || !reflect.DeepEqual(e.out.takeEvents(), []string{org1 + " " + srv1}) {
		t.Error("nobody was told")
	}
}

// An app's configuration keeps the spelling its user typed.
func TestSpellingOfAHostnameDoesNotMatter(t *testing.T) {
	e := newEnv(t)
	const typed = "Blog.Example.COM"
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{typed}))
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(typed, 20001))))
	if h := e.claims(org1)[blog]; h.Port != 20001 {
		t.Fatalf("claim = %+v", h)
	}
	e.must(e.uc.EndGraceTunnel(e.ctx(), srv1, appA, []string{typed}, time.Time{}))
	e.uc.OnState(e.ctx(), srv1, report(2, publishes(appA)))
	if h := e.claims(org1)[blog]; h.Removing {
		t.Fatal("a kept hostname lost its grace")
	}
}

func TestClaimAllOrNone(t *testing.T) {
	e := newEnv(t)
	e.must(e.uc.ClaimTunnel(e.ctx(), srv3, appB, []string{shop}))
	e.woken()
	err := e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{"zoo.example.com", shop, blog})
	refusedWith(t, err, shop, `"Shop"`)
	if got := e.claims(org1); len(got) != 1 || got[shop].AppID != appB || e.woken() {
		t.Fatalf("claims = %+v", got)
	}
}

func TestEndGraceTunnel(t *testing.T) {
	e := newEnv(t)
	e.must(e.uc.EndGraceTunnel(e.ctx(), srv1, appA, nil, time.Time{})) // nothing was ever published
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog, shop}))
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001), to(shop, 20002))))
	e.must(e.uc.EndGraceTunnel(e.ctx(), srv1, appA, []string{blog}, time.Time{}))
	e.uc.OnState(e.ctx(), srv1, report(2, publishes(appA)))
	if got := e.claims(org1); got[blog].Removing || !got[shop].Removing {
		t.Fatalf("claims = %+v", got)
	}
}

func TestCheckHostname(t *testing.T) {
	e := newEnv(t)
	e.connect()
	e.must(e.uc.ClaimTunnel(e.ctx(), srv3, appB, []string{shop}))
	for hostname, want := range map[string]string{
		"Blog.example.com": "", "example.com": "", "*.example.com": "Enter a name", "a b": "Enter a name", "": "Enter a name",
		"blog.example.net": "not on a connected domain", shop: `"Shop"`,
	} {
		ok, reason, err := e.uc.CheckHostname(e.ctx(), org1, srv1, "", hostname)
		if err != nil || ok != (want == "") || !strings.Contains(reason, want) || (ok && reason != "") {
			t.Errorf("%q = %v, %q, %v", hostname, ok, reason, err)
		}
	}
	e.features.off = true
	if ok, reason, err := e.uc.CheckHostname(e.ctx(), org1, srv1, "", blog); ok || !strings.Contains(reason, "Update the agent") || err != nil {
		t.Errorf("old agent = %v, %q, %v", ok, reason, err)
	}
}

// TestCheckHostnameUsedByAnApp: a hostname another app of the server has
// through its ingress, which the save would refuse.
func TestCheckHostnameUsedByAnApp(t *testing.T) {
	e := newEnv(t)
	e.connect()
	dbtest.SeedApp(t, e.d, dbtest.ID(24), srv1, "Wiki")
	has := func(hostname, serverID, appID string) {
		dbtest.Exec(t, e.d, `INSERT INTO app_domains (domain, app_id, server_id, kind, ssl, upstream_port, target, code, via, updated_at)
			VALUES (?, ?, ?, 'route', ?, 8080, '', 0, '', '2026-12-23 10:00:00')`, hostname, appID, serverID, false)
	}
	has(blog, srv1, appA)
	has(shop, srv3, appB)                // another server's: a hostname is unique per server
	has("other.example.com", srv1, appC) // a row that names another organization's app
	for _, c := range []struct{ app, hostname, want string }{
		{"", "Blog.example.com", `blog.example.com is already used by the app "Blog" on this server. Remove it there first.`},
		{dbtest.ID(24), blog, `blog.example.com is already used by the app "Blog" on this server. Remove it there first.`},
		{appA, blog, ""},
		{"", shop, ""},
		{"", "other.example.com", "other.example.com is already used by another app on this server."},
	} {
		ok, reason, err := e.uc.CheckHostname(e.ctx(), org1, srv1, c.app, c.hostname)
		if err != nil || ok != (c.want == "") || reason != c.want {
			t.Errorf("%q for %q = %v, %q, %v; want %q", c.hostname, c.app, ok, reason, err, c.want)
		}
	}
}

func TestRollbackHostnameIsUnclaimed(t *testing.T) {
	e := newEnv(t)
	e.connect()
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001), to("Not A Name", 1))))
	v, err := e.uc.Publications(e.ctx(), org1, srv1, appA)
	e.must(err)
	want := []Publication{{Hostname: blog, AppID: appA, ServerID: srv1, Status: StatusUnclaimed, Conflict: []model.DNSRecord{}}}
	if !v.Connected || !reflect.DeepEqual(v.Publications, want) || len(e.claims(org1)) != 0 {
		t.Fatalf("publications = %+v", v)
	}

	refusedWith(t, e.uc.Publish(e.ctx(), org1, srv1, appA, shop), "does not have")
	refusedWith(t, e.uc.Publish(e.ctx(), org1, srv1, appA, "Not A Name"), "does not have")
	refusedWith(t, e.uc.Publish(e.ctx(), org1, srv1, appB, blog), "does not have")
	e.must(e.uc.Publish(e.ctx(), org1, srv1, appA, "BLOG.example.com"))
	e.uc.OnState(e.ctx(), srv1, report(2, publishes(appA, to(blog, 20001))))
	if h := e.claims(org1)[blog]; h.AppID != appA || h.Port != 20001 {
		t.Fatalf("claim = %+v", h)
	}
	v, err = e.uc.Publications(e.ctx(), org1, srv1, "")
	e.must(err)
	if len(v.Publications) != 1 || v.Publications[0].Status != StatusPublishing {
		t.Fatalf("publications = %+v", v)
	}

	// The same checks as a save.
	e.uc.OnState(e.ctx(), srv3, report(1, publishes(appB, to(blog, 20001), to("a.b.example.com", 20001))))
	refusedWith(t, e.uc.Publish(e.ctx(), org1, srv3, appB, blog), `"Blog"`)
	refusedWith(t, e.uc.Publish(e.ctx(), org1, srv3, appB, "a.b.example.com"), "two levels")
}

func TestReleaseRefusedWhileReported(t *testing.T) {
	e := newEnv(t)
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
	refusedWith(t, e.uc.Release(e.ctx(), org1, blog), "still on its server")
	if e.claims(org1)[blog].Removing {
		t.Fatal("released")
	}
	e.uc.OnState(e.ctx(), srv1, report(2)) // the app is gone from the disk
	if e.claims(org1)[blog].Removing {
		t.Fatal("a missing app was taken as a removal")
	}
	e.woken()
	e.must(e.uc.Release(e.ctx(), org1, "BLOG.example.com"))
	if !e.claims(org1)[blog].Removing || !e.woken() {
		t.Fatal("not released")
	}
	e.must(e.uc.Release(e.ctx(), org1, blog)) // again
	if err := e.uc.Release(e.ctx(), org1, shop); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("no claim: %v", err)
	}
}

// A save that never reached its server holds the hostname without anything
// having been published.
func TestReleaseOfFailedSave(t *testing.T) {
	e := newEnv(t)
	e.connect()
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog, shop}))
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(shop, 0)))) // the app is there, without blog
	err := e.uc.CheckTunnel(e.ctx(), srv3, appB, []string{blog})
	refusedWith(t, err, `"Blog"`, "has not received", "Save that app again", "release")
	refusedWith(t, e.uc.CheckTunnel(e.ctx(), srv3, appB, []string{shop}), "already published")

	v, err := e.uc.Publications(e.ctx(), org1, srv1, "")
	e.must(err)
	if len(v.Publications) != 2 || !v.Publications[0].Releasable || v.Publications[1].Releasable {
		t.Fatalf("publications = %+v", v.Publications)
	}
	refusedWith(t, e.uc.Release(e.ctx(), org1, shop), "still on its server") // reported
	e.must(e.uc.Release(e.ctx(), org1, blog))
	if !e.claims(org1)[blog].Removing {
		t.Fatal("not released")
	}

	// Once something was made for it, or it had a port, the app has it.
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	e.made(srv1, "", model.CloudflareHostname{Hostname: blog, CreateID: "c1", State: model.HostnamePending})
	refusedWith(t, e.uc.Release(e.ctx(), org1, blog), "still on its server")
	e.made(srv1, "", model.CloudflareHostname{Hostname: blog, State: model.HostnamePending})
	e.uc.OnState(e.ctx(), srv1, report(2, publishes(appA, to(blog, 20001))))
	e.uc.OnState(e.ctx(), srv1, report(3, publishes(appA))) // in its grace: the port stays
	refusedWith(t, e.uc.Release(e.ctx(), org1, blog), "still on its server")
}

// Claiming ends no grace, whether it is refused or not: the save may still be
// refused, and then its app keeps every address. EndGraceTunnel, after the
// save, does.
func TestClaimEndsNoGrace(t *testing.T) {
	e := newEnv(t)
	e.must(e.uc.ClaimTunnel(e.ctx(), srv3, appB, []string{shop}))
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
	refusedWith(t, e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{shop}), `"Shop"`) // blog left out
	e.uc.OnState(e.ctx(), srv1, report(2, publishes(appA)))
	if e.claims(org1)[blog].Removing {
		t.Fatal("the refused claim ended the grace")
	}
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{"new.example.com"}))
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, nil))
	e.uc.OnState(e.ctx(), srv1, report(3, publishes(appA, to("new.example.com", 20002))))
	if e.claims(org1)[blog].Removing {
		t.Fatal("the claim ended the grace")
	}
	// The save went through: the next report without blog removes it.
	e.must(e.uc.EndGraceTunnel(e.ctx(), srv1, appA, []string{"new.example.com"}, time.Time{}))
	e.uc.OnState(e.ctx(), srv1, report(4, publishes(appA, to("new.example.com", 20002))))
	if c := e.claims(org1); !c[blog].Removing || c["new.example.com"].Removing {
		t.Fatalf("after the save: %+v", c)
	}
}

// Publish adds one hostname: it says nothing about the app's others.
func TestPublishKeepsOthersGrace(t *testing.T) {
	e := newEnv(t)
	e.connect()
	e.uc.OnState(e.ctx(), srv1, report(1, publishes(appA, to(blog, 20001))))
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{shop}))
	e.must(e.uc.Publish(e.ctx(), org1, srv1, appA, blog))
	e.made(srv1, "", model.CloudflareHostname{Hostname: shop, CreateID: "c1", State: model.HostnamePending})
	e.uc.OnState(e.ctx(), srv1, report(2, publishes(appA, to(blog, 20001))))
	if e.claims(org1)[shop].Removing {
		t.Fatal("publishing one hostname ended the grace of another")
	}
}

func TestReplace(t *testing.T) {
	e := newEnv(t)
	zoneID := e.connect()
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	a := model.DNSRecord{ID: "r1", Type: "A", Name: blog, Content: "203.0.113.7", Comment: "mine", ModifiedOn: "2026-01-01T00:00:00Z"}
	txt := model.DNSRecord{ID: "r2", Type: "TXT", Name: blog, Content: "made up", ModifiedOn: "2026-01-01T00:00:01Z"}
	replace := func(shown ...model.DNSRecord) error { return e.uc.Replace(e.ctx(), org1, srv1, blog, shown) }
	refusedWith(t, replace(a), "changed meanwhile") // no conflict

	e.made(srv1, "t1", model.CloudflareHostname{Hostname: blog, ZoneID: zoneID, State: model.HostnameConflict, Conflict: []model.DNSRecord{a, txt}})
	edited := a
	edited.Type, edited.Content = "CNAME", "old.example.org"
	for _, shown := range [][]model.DNSRecord{nil, {a}, {a, a}, {edited, txt}, {a, txt, a}} {
		refusedWith(t, replace(shown...), "changed meanwhile")
	}
	if h := e.claims(org1)[blog]; h.Replace != nil {
		t.Fatalf("consent = %+v", h.Replace)
	}
	shown := a
	shown.Comment = "sent by a client"
	e.woken()
	e.must(replace(txt, shown))
	if h := e.claims(org1)[blog]; !reflect.DeepEqual(h.Replace, []model.DNSRecord{a, txt}) || !e.due(srv1) || !e.woken() {
		t.Fatalf("claim = %+v", h)
	}
	if err := e.uc.Replace(e.ctx(), org1, srv3, blog, []model.DNSRecord{a, txt}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("another server: %v", err)
	}
}

func TestRetry(t *testing.T) {
	e := newEnv(t)
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	e.made(srv1, "")
	e.woken()
	if e.due(srv1) {
		t.Fatal("due already")
	}
	e.must(e.uc.Retry(e.ctx(), org1, srv1))
	if !e.due(srv1) || !e.woken() {
		t.Fatal("not due")
	}
}

// What belongs to another organization is not found, and never named.
func TestOtherOrgIsNotFound(t *testing.T) {
	e := newEnv(t)
	e.connect()
	e.must(e.uc.ClaimTunnel(e.ctx(), srv2, appC, []string{blog}))
	e.uc.OnState(e.ctx(), srv2, report(1, publishes(appC, to(blog, 20001))))

	_, _, checkErr := e.uc.CheckHostname(e.ctx(), org1, srv2, appC, blog)
	_, pubErr := e.uc.Publications(e.ctx(), org1, srv2, "")
	for name, err := range map[string]error{
		"CheckHostname": checkErr,
		"Publications":  pubErr,
		"Publish":       e.uc.Publish(e.ctx(), org1, srv2, appC, blog),
		"Release":       e.uc.Release(e.ctx(), org1, blog),
		"Replace":       e.uc.Replace(e.ctx(), org1, srv2, blog, []model.DNSRecord{{ID: "r"}}),
		"Retry":         e.uc.Retry(e.ctx(), org1, srv2),
	} {
		if !errors.Is(err, model.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The hostname is free here: the other organization's claim is no obstacle.
	if ok, reason, err := e.uc.CheckHostname(e.ctx(), org1, srv1, appA, blog); !ok || err != nil {
		t.Errorf("CheckHostname = %v, %q, %v", ok, reason, err)
	}
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	v, err := e.uc.Connection(e.ctx(), org1)
	e.must(err)
	if text := asJSON(t, v); strings.Contains(text, appC) || strings.Contains(text, srv2) || strings.Contains(text, "Secret") {
		t.Errorf("view = %s", text)
	}
	// Neither can its disconnect touch the other's.
	if _, err := e.uc.Disconnect(e.ctx(), org2, true); err != nil || e.conn().State != model.CloudflareConnActive {
		t.Errorf("disconnect: %v", err)
	}
}

// ClaimedBy tells what a save must not take off Cloudflare unasked: not a
// hostname a save has just given up, but one a rollback left published.
func TestClaimedBy(t *testing.T) {
	e := newEnv(t)
	want := func(when string, want ...AppClaim) {
		t.Helper()
		got, err := e.uc.ClaimedBy(e.ctx(), srv1, strings.ToUpper(appA))
		e.must(err)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: %+v, want %+v", when, got, want)
		}
	}
	state := func(seq int64, routes ...command.TunnelRoute) {
		e.pass(time.Minute)
		e.uc.OnState(e.ctx(), srv1, report(seq, publishes(appA, routes...)))
		e.pass(time.Minute)
	}
	want("nothing claimed")
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	want("before its server has it", AppClaim{Hostname: blog})
	state(1, to(blog, 20001))
	want("reported", AppClaim{Hostname: blog, Served: true})

	// A save without it: the user moved it off, whatever the last report says.
	e.must(e.uc.EndGraceTunnel(e.ctx(), srv1, appA, nil, time.Time{}))
	want("given up")
	state(2)
	want("being removed")

	// A rollback ends the grace of every claim, also of one the app keeps.
	e.must(e.uc.ClaimTunnel(e.ctx(), srv1, appA, []string{blog}))
	state(3, to(blog, 20001))
	e.must(e.uc.EndGraceTunnel(e.ctx(), srv1, appA, nil, time.Time{}))
	state(4, to(blog, 20001))
	want("kept through a rollback", AppClaim{Hostname: blog, Served: true})
}
