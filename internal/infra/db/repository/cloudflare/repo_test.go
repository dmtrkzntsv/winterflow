package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
)

var (
	org1, org2       = dbtest.ID(1), dbtest.ID(2)
	srv1, srv2, srv3 = dbtest.ID(11), dbtest.ID(12), dbtest.ID(13) // srv1 and srv3 in org1, srv2 in org2
	appA, appB       = dbtest.ID(21), dbtest.ID(22)
	t0               = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
)

const blog, shop = "blog.example.com", "shop.example.com"

func open(t *testing.T) (*Repo, *db.DB) {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box2', '2026-12-15 00:00:00')`, srv3, org1)
	r, err := New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	r.now = func() time.Time { return t0 }
	return r, d
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func claim(t *testing.T, r *Repo, serverID, appID, hostname string, now time.Time) {
	t.Helper()
	holder, err := r.Claim(dbtest.Ctx(t), claimOf(serverID, appID, hostname), now)
	if err != nil || holder != nil {
		t.Fatalf("Claim(%s) = %+v, %v", hostname, holder, err)
	}
}

func claimOf(serverID, appID, hostname string) model.CloudflareHostname {
	org := org1
	if serverID == srv2 {
		org = org2
	}
	return model.CloudflareHostname{OrgID: org, Hostname: hostname, ServerID: serverID, AppID: appID}
}

// host returns the server's claim, nil without one.
func host(t *testing.T, r *Repo, serverID, hostname string) *model.CloudflareHostname {
	t.Helper()
	list, err := r.ListServerHostnames(dbtest.Ctx(t), serverID)
	must(t, err)
	for _, h := range list {
		if h.Hostname == hostname {
			return &h
		}
	}
	return nil
}

func tunnel(t *testing.T, r *Repo, serverID string) model.CloudflareTunnel {
	t.Helper()
	tn, err := r.GetTunnel(dbtest.Ctx(t), serverID)
	must(t, err)
	return tn
}

func app(id string, routes ...command.TunnelRoute) command.TunnelApp {
	return command.TunnelApp{AppID: id, Routes: routes}
}

func to(hostname string, p int) command.TunnelRoute {
	return command.TunnelRoute{Hostname: hostname, Port: p}
}

func state(epoch, seq int64, apps ...command.TunnelApp) command.TunnelState {
	return command.TunnelState{Epoch: epoch, Seq: seq, Apps: apps, Container: command.TunnelContainerNone}
}

func report(t *testing.T, r *Repo, st command.TunnelState, now time.Time) bool {
	t.Helper()
	changed, err := r.ApplyReport(dbtest.Ctx(t), org1, srv1, st, now)
	must(t, err)
	return changed
}

func acquire(t *testing.T, r *Repo, serverID, owner string, now time.Time) port.Lease {
	t.Helper()
	l, _, ok, err := r.Acquire(dbtest.Ctx(t), serverID, owner, now, now.Add(2*time.Minute))
	if err != nil || !ok {
		t.Fatalf("Acquire = %v, %v", ok, err)
	}
	l.ConnToken = "sealed" // as connect stores it
	return l
}

func connect(t *testing.T, r *Repo, orgID string) {
	t.Helper()
	must(t, r.SaveConnection(dbtest.Ctx(t), model.CloudflareConnection{OrgID: orgID, AccountID: "acc", AccountName: "Example",
		TokenEncrypted: "sealed", State: model.CloudflareConnActive, ZonesAt: t0,
		Zones: []model.CloudflareZone{{ID: "z1", Name: "example.com", Status: "active"}}}))
}

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "mysql", dbtest.Log); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

func TestConnection(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	if _, err := r.GetConnection(ctx, org1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("no connection: %v", err)
	}
	if ok, err := r.SetConnectionState(ctx, org1, "sealed", model.CloudflareConnUnauthorized, "x"); err != nil || ok {
		t.Fatalf("state without a connection: %v, %v", ok, err)
	}
	connect(t, r, org1)
	setState(t, r, "sealed", model.CloudflareConnUnauthorized, "refu\x00sed")
	got, err := r.GetConnection(ctx, org1)
	must(t, err)
	want := model.CloudflareConnection{OrgID: org1, AccountID: "acc", AccountName: "Example", TokenEncrypted: "sealed",
		State: model.CloudflareConnUnauthorized, Zones: []model.CloudflareZone{{ID: "z1", Name: "example.com", Status: "active"}}, ZonesAt: t0, Error: "refused"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("connection = %+v", got)
	}
	// Connecting again replaces it whole.
	must(t, r.SaveConnection(ctx, model.CloudflareConnection{OrgID: org1, AccountID: "acc2", TokenEncrypted: "s2", State: model.CloudflareConnActive}))
	got, err = r.GetConnection(ctx, org1)
	must(t, err)
	if got.AccountID != "acc2" || got.TokenEncrypted != "s2" || got.Error != "" || len(got.Zones) != 0 || !got.ZonesAt.IsZero() {
		t.Fatalf("replaced = %+v", got)
	}
	// What a caller learned with the token before it says nothing about it.
	for _, token := range []string{"sealed", "", "s\x00"} {
		if ok, err := r.SetConnectionState(ctx, org1, token, model.CloudflareConnUnauthorized, "refused"); err != nil || ok {
			t.Fatalf("state with token %q = %v, %v", token, ok, err)
		}
	}
	if got, err = r.GetConnection(ctx, org1); err != nil || got.State != model.CloudflareConnActive || got.Error != "" {
		t.Fatalf("connected again = %+v, %v", got, err)
	}
}

// A refused token that arrives after the user disconnected.
func TestUnauthorizedKeepsDisconnecting(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	connect(t, r, org1)
	setState(t, r, "sealed", model.CloudflareConnDisconnecting, "")
	setState(t, r, "sealed", model.CloudflareConnUnauthorized, "refused")
	got, err := r.GetConnection(ctx, org1)
	must(t, err)
	if got.State != model.CloudflareConnDisconnecting || got.Error != "refused" {
		t.Fatalf("connection = %+v", got)
	}
	// Any other state is the caller's to set.
	setState(t, r, "sealed", model.CloudflareConnActive, "")
	if got, err = r.GetConnection(ctx, org1); err != nil || got.State != model.CloudflareConnActive || got.Error != "" {
		t.Fatalf("connection = %+v, %v", got, err)
	}
}

// A refresh that read the zones while the connection changed.
func TestSetZones(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	zones := []model.CloudflareZone{{ID: "z2", Name: "example.org", Status: "active"}}
	later := t0.Add(time.Hour)
	set := func(token string) bool {
		t.Helper()
		ok, err := r.SetZones(ctx, org1, token, zones, later)
		must(t, err)
		return ok
	}
	get := func() model.CloudflareConnection {
		t.Helper()
		c, err := r.GetConnection(ctx, org1)
		must(t, err)
		return c
	}

	if set("sealed") {
		t.Fatal("applied without a connection")
	}
	if _, err := r.GetConnection(ctx, org1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("a deleted connection came back: %v", err)
	}

	connect(t, r, org1)
	for _, state := range []model.CloudflareConnState{model.CloudflareConnActive, model.CloudflareConnDisconnecting} {
		connect(t, r, org1)
		setState(t, r, "sealed", state, "text")
		want := get()
		want.Zones, want.ZonesAt = zones, later
		if !set("sealed") {
			t.Fatalf("%s: not applied", state)
		}
		if got := get(); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: connection = %+v, want %+v", state, got, want)
		}
	}

	must(t, r.SaveConnection(ctx, model.CloudflareConnection{OrgID: org1, AccountID: "acc2", TokenEncrypted: "s2", State: model.CloudflareConnActive}))
	want := get()
	for _, token := range []string{"sealed", "", "s\x00"} {
		if set(token) || !reflect.DeepEqual(get(), want) {
			t.Fatalf("token %q: a replaced connection became %+v", token, get())
		}
	}
}

func setState(t *testing.T, r *Repo, token string, state model.CloudflareConnState, errText string) {
	t.Helper()
	if ok, err := r.SetConnectionState(dbtest.Ctx(t), org1, token, state, errText); err != nil || !ok {
		t.Fatalf("SetConnectionState = %v, %v", ok, err)
	}
}

func TestClaimOnce(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	// Two apps, on two servers of the org, race for one hostname.
	claims := []model.CloudflareHostname{claimOf(srv1, appA, blog), claimOf(srv3, appB, blog)}
	holders := make([]*model.CloudflareHostname, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, c := range claims {
		wg.Add(1)
		go func() {
			defer wg.Done()
			holders[i], errs[i] = r.Claim(ctx, c, t0)
		}()
	}
	wg.Wait()
	must(t, errors.Join(errs...))
	win := 0
	if holders[0] != nil {
		win = 1
	}
	lose := 1 - win
	if holders[win] != nil || holders[lose] == nil || holders[lose].AppID != claims[win].AppID || holders[lose].ServerID != claims[win].ServerID {
		t.Fatalf("holders = %+v", holders)
	}
	if h := host(t, r, claims[win].ServerID, blog); h == nil || h.State != model.HostnamePending || h.Port != 0 || !h.ClaimedAt.Equal(t0) {
		t.Fatalf("claim = %+v", h)
	}
	if tn := tunnel(t, r, claims[win].ServerID); tn.WantRev != 1 || tn.OrgID != org1 {
		t.Fatalf("tunnel = %+v", tn)
	}
	// The loser left nothing behind.
	if _, err := r.GetTunnel(ctx, claims[lose].ServerID); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("loser's tunnel: %v", err)
	}
}

func TestClaimNeedsServerOfOrg(t *testing.T) {
	r, _ := open(t)
	for _, serverID := range []string{srv2, dbtest.ID(99), "not-a-uuid", "nul\x00"} {
		c := claimOf(srv1, appA, blog)
		c.ServerID = serverID
		if _, err := r.Claim(dbtest.Ctx(t), c, t0); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("%q: %v", serverID, err)
		}
	}
	for _, c := range []model.CloudflareHostname{claimOf(srv1, appA, "a\x00.example.com"), claimOf(srv1, "a\x00", blog), claimOf(srv1, appA, "")} {
		if _, err := r.Claim(dbtest.Ctx(t), c, t0); !errors.Is(err, model.ErrRejected) {
			t.Fatalf("%q %q: %v", c.Hostname, c.AppID, err)
		}
	}
}

func TestClaimAgainClearsRemoving(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	report(t, r, state(1, 1, app(appA, to(blog, 20001))), t0)
	recs := []model.DNSRecord{{ID: "r1", Type: "A"}}
	if ok, err := r.SetReplace(ctx, org1, blog, recs); err != nil || !ok {
		t.Fatalf("SetReplace = %v, %v", ok, err)
	}
	// A plain save keeps the port and the consent.
	claim(t, r, srv1, appA, blog, t0.Add(time.Minute))
	if h := host(t, r, srv1, blog); h.Port != 20001 || len(h.Replace) != 1 || !h.ClaimedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("renewed = %+v", h)
	}
	if ok, err := r.MarkRemoving(ctx, org1, blog); err != nil || !ok {
		t.Fatalf("MarkRemoving = %v, %v", ok, err)
	}
	if ok, err := r.MarkRemoving(ctx, org1, blog); err != nil || ok {
		t.Fatalf("second MarkRemoving = %v, %v", ok, err)
	}
	if ok, err := r.SetReplace(ctx, org1, blog, recs); err != nil || ok {
		t.Fatalf("SetReplace while removing = %v, %v", ok, err)
	}
	// Another app does not get it while it is being removed.
	if holder, err := r.Claim(ctx, claimOf(srv1, appB, blog), t0); err != nil || holder == nil || !holder.Removing {
		t.Fatalf("holder = %+v, %v", holder, err)
	}
	before := tunnel(t, r, srv1).WantRev
	claim(t, r, srv1, appA, blog, t0.Add(2*time.Minute))
	// The old port may be another app's by now: wait for a fresh report.
	if h := host(t, r, srv1, blog); h.Removing || h.Port != 0 || len(h.Replace) != 0 {
		t.Fatalf("reclaimed = %+v", h)
	}
	if got := tunnel(t, r, srv1).WantRev; got != before+1 {
		t.Fatalf("want_rev = %d, was %d", got, before)
	}
	// The same report again sets the port; its save is young, so a report
	// that still lacks the hostname would not remove it.
	if !report(t, r, state(1, 2, app(appA)), t0.Add(2*time.Minute)) || host(t, r, srv1, blog).Removing {
		t.Fatal("a claim whose save is under way was removed")
	}
	report(t, r, state(1, 3, app(appA, to(blog, 20002))), t0.Add(2*time.Minute))
	if h := host(t, r, srv1, blog); h.Port != 20002 {
		t.Fatalf("after the report = %+v", h)
	}
}

func TestReportSetsPorts(t *testing.T) {
	r, _ := open(t)
	claim(t, r, srv1, appA, blog, t0)
	claim(t, r, srv1, appB, shop, t0)
	want := tunnel(t, r, srv1).WantRev
	// appB names blog too: the claim decides.
	st := state(5, 1, app(appA, to("Blog.Example.com", 20001)), app(appB, to(blog, 20009), to(shop, 20002)))
	st.Serving, st.Held = []string{blog}, []int{20005}
	if !report(t, r, st, t0) {
		t.Fatal("not changed")
	}
	if a, b := host(t, r, srv1, blog), host(t, r, srv1, shop); a.Port != 20001 || b.Port != 20002 {
		t.Fatalf("ports = %d, %d", a.Port, b.Port)
	}
	tn := tunnel(t, r, srv1)
	if tn.WantRev != want+1 || tn.Epoch != 5 || tn.Seq != 1 || tn.ReportedAt == nil || !tn.ReportedAt.Equal(t0) {
		t.Fatalf("tunnel = %+v", tn)
	}
	var got command.TunnelState
	must(t, json.Unmarshal(tn.Report, &got))
	if got.Epoch != 5 || got.Seq != 1 || len(got.Apps) != 2 || !reflect.DeepEqual(got.Held, []int{20005}) || !reflect.DeepEqual(got.Serving, []string{blog}) {
		t.Fatalf("report = %+v", got)
	}
	// A port nothing can listen on is no port, and no removal either.
	report(t, r, state(5, 2, app(appA, to(blog, 1<<40)), app(appB, to(shop, 0))), t0)
	if a, b := host(t, r, srv1, blog), host(t, r, srv1, shop); a.Port != 20001 || b.Port != 20002 || a.Removing || b.Removing {
		t.Fatalf("after bad ports = %+v, %+v", a, b)
	}
}

func TestReportWithoutAppsRemovesNothing(t *testing.T) {
	r, _ := open(t)
	connect(t, r, org1)
	claim(t, r, srv1, appA, blog, t0)
	report(t, r, state(1, 1, app(appA, to(blog, 20001))), t0)
	for i := range int64(5) {
		report(t, r, state(1, 2+i), t0.Add(time.Duration(i)*24*time.Hour))
	}
	if h := host(t, r, srv1, blog); h == nil || h.Removing || h.Port != 20001 {
		t.Fatalf("claim = %+v", h)
	}
	// Nor after its tunnel was cleared: it was reported once.
	l := acquire(t, r, srv1, "w", t0)
	must(t, r.SetTunnelIDs(dbtest.Ctx(t), l, "c1", "t1"))
	must(t, r.ClearTunnel(dbtest.Ctx(t), l, "t1"))
	if h := host(t, r, srv1, blog); h.Port != 0 {
		t.Fatalf("port kept: %+v", h)
	}
	report(t, r, state(1, 9), t0.Add(30*24*time.Hour))
	if h := host(t, r, srv1, blog); h == nil || h.Removing {
		t.Fatalf("cleared claim = %+v", h)
	}
}

func TestReportDropsHostnameOnlyFromItsApp(t *testing.T) {
	r, _ := open(t)
	claim(t, r, srv1, appA, blog, t0)
	claim(t, r, srv1, appB, shop, t0)
	report(t, r, state(1, 1, app(appA, to(blog, 20001)), app(appB, to(shop, 20002))), t0)
	must(t, r.EndGrace(dbtest.Ctx(t), srv1, appA, nil, time.Time{}))
	want := tunnel(t, r, srv1).WantRev
	if !report(t, r, state(1, 2, app(appA)), t0.Add(time.Minute)) {
		t.Fatal("not changed")
	}
	if a, b := host(t, r, srv1, blog), host(t, r, srv1, shop); !a.Removing || b.Removing {
		t.Fatalf("claims = %+v, %+v", a, b)
	}
	if got := tunnel(t, r, srv1).WantRev; got != want+1 {
		t.Fatalf("want_rev = %d, was %d", got, want)
	}
}

func TestReportOrder(t *testing.T) {
	r, _ := open(t)
	claim(t, r, srv1, appA, blog, t0)
	at := func(p int) command.TunnelApp { return app(appA, to(blog, p)) }
	report(t, r, state(7, 5, at(20001)), t0)
	for _, st := range []command.TunnelState{state(7, 4, at(20002)), state(7, 5, at(20002)), state(6, 9, at(20002))} {
		if report(t, r, st, t0.Add(9*time.Minute)) || host(t, r, srv1, blog).Port != 20001 {
			t.Fatalf("took %d/%d", st.Epoch, st.Seq)
		}
	}
	// The dropped ones did not count as the higher epoch's: 10 minutes of
	// silence, and the lower epoch is taken. An old seq never is.
	if report(t, r, state(7, 4, at(20003)), t0.Add(time.Hour)) {
		t.Fatal("took an old seq")
	}
	if !report(t, r, state(6, 10, at(20003)), t0.Add(10*time.Minute)) || host(t, r, srv1, blog).Port != 20003 {
		t.Fatal("the lower epoch was not taken after 10 minutes")
	}
	if tn := tunnel(t, r, srv1); tn.Epoch != 6 || tn.Seq != 10 {
		t.Fatalf("tunnel = %+v", tn)
	}
}

func TestUnreportedClaimGrace(t *testing.T) {
	for _, tc := range []struct {
		name string
		apps []command.TunnelApp
	}{{"app without it", []command.TunnelApp{app(appA)}}, {"no app", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := open(t)
			connect(t, r, org1)
			ctx := dbtest.Ctx(t)
			claim(t, r, srv1, appA, blog, t0)
			report(t, r, state(1, 1, tc.apps...), t0.Add(14*time.Minute))
			if h := host(t, r, srv1, blog); h == nil || h.Removing {
				t.Fatalf("after 14 min = %+v", h)
			}
			want := tunnel(t, r, srv1).WantRev
			// The same report, later.
			if !report(t, r, state(1, 2, tc.apps...), t0.Add(16*time.Minute)) || host(t, r, srv1, blog) != nil {
				t.Fatalf("after 16 min = %+v", host(t, r, srv1, blog))
			}
			if got := tunnel(t, r, srv1).WantRev; got != want+1 {
				t.Fatalf("want_rev = %d, was %d", got, want)
			}
			// One something was made for is never forgotten, and removed only
			// when its app is there without it.
			claim(t, r, srv1, appA, shop, t0)
			l := acquire(t, r, srv1, "w", t0)
			h := claimOf(srv1, appA, shop)
			h.CreateID = "c1"
			must(t, r.SetHostname(ctx, l, h))
			report(t, r, state(1, 3, tc.apps...), t0.Add(16*time.Minute))
			if h := host(t, r, srv1, shop); h == nil || h.Removing != (len(tc.apps) > 0) {
				t.Fatalf("claim with a create id = %+v", h)
			}
		})
	}
}

// A hostname taken out and put back: the first save's report comes after the
// second save's claim.
func TestLateReportKeepsReaddedHostname(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	report(t, r, state(1, 1, app(appA, to(blog, 20001))), t0)
	l := acquire(t, r, srv1, "w", t0)
	live := claimOf(srv1, appA, blog)
	live.RecordID, live.State = "r1", model.HostnameActive
	must(t, r.SetHostname(ctx, l, live))

	now := t0.Add(time.Hour)
	must(t, r.EndGrace(ctx, srv1, appA, nil, time.Time{})) // the save without it
	must(t, r.EndGrace(ctx, srv1, appA, []string{"Blog.Example.com"}, time.Time{}))
	claim(t, r, srv1, appA, blog, now) // the save with it
	want := *host(t, r, srv1, blog)
	report(t, r, state(1, 2, app(appA)), now.Add(time.Minute))
	report(t, r, state(1, 3, app(appA, to(blog, 20001))), now.Add(2*time.Minute))
	if h := host(t, r, srv1, blog); !reflect.DeepEqual(*h, want) || h.Port != 20001 || h.State != model.HostnameActive {
		t.Fatalf("claim = %+v, want %+v", h, want)
	}
	// Left out for longer than a save takes, it is removed.
	report(t, r, state(1, 4, app(appA)), now.Add(14*time.Minute))
	if host(t, r, srv1, blog).Removing {
		t.Fatal("removed within the grace")
	}
	report(t, r, state(1, 5, app(appA)), now.Add(16*time.Minute))
	if !host(t, r, srv1, blog).Removing {
		t.Fatal("not removed after the grace")
	}
}

func TestEndGrace(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	const other = "other.example.com"
	claim(t, r, srv1, appA, blog, t0)
	claim(t, r, srv1, appA, shop, t0)
	claim(t, r, srv1, appB, other, t0)
	claim(t, r, srv3, appA, "third.example.com", t0) // the same app id on another server
	first := state(1, 1, app(appA, to(blog, 20001), to(shop, 20002)), app(appB, to(other, 20003)))
	report(t, r, first, t0)
	all := func() []model.CloudflareHostname {
		list, err := r.ListHostnames(ctx, org1)
		must(t, err)
		return list
	}
	before, want := all(), tunnel(t, r, srv1).WantRev

	// Another server's app, or no app at all.
	for _, ids := range [][2]string{{srv2, appA}, {srv3, appB}, {srv1, dbtest.ID(99)}, {"x", appA}, {srv1, "a\x00"}} {
		must(t, r.EndGrace(ctx, ids[0], ids[1], nil, time.Time{}))
	}
	if got := all(); !reflect.DeepEqual(got, before) {
		t.Fatalf("claims = %+v, were %+v", got, before)
	}

	must(t, r.EndGrace(ctx, srv1, appA, []string{shop}, time.Time{}))
	for i, h := range all() {
		if h.Hostname == blog {
			if t0.Sub(h.ClaimedAt) < 24*time.Hour {
				t.Fatalf("grace not over: %+v", h)
			}
			h.ClaimedAt = t0
		}
		if !reflect.DeepEqual(h, before[i]) {
			t.Fatalf("claim = %+v, was %+v", h, before[i])
		}
	}
	if got := tunnel(t, r, srv1).WantRev; got != want {
		t.Fatalf("want_rev = %d, was %d", got, want)
	}
	// The first report without them: only the dropped one goes.
	report(t, r, state(1, 2, app(appA), app(appB)), t0.Add(time.Minute))
	if a, b, c := host(t, r, srv1, blog), host(t, r, srv1, shop), host(t, r, srv1, other); !a.Removing || b.Removing || c.Removing {
		t.Fatalf("claims = %+v, %+v, %+v", a, b, c)
	}
}

// A late answer of an earlier save ends no grace of what a later one claimed,
// the second they share included: claimed_at has whole seconds.
func TestEndGraceSparesLaterClaims(t *testing.T) {
	r, _ := open(t)
	sent := t0.Truncate(time.Second).Add(700 * time.Millisecond)
	const same, later = "same.example.com", "later.example.com"
	claim(t, r, srv1, appA, blog, sent.Add(-time.Second))
	claim(t, r, srv1, appA, same, sent.Add(100*time.Millisecond))
	claim(t, r, srv1, appA, later, sent.Add(time.Minute))
	ended := func(hostname string) bool { return host(t, r, srv1, hostname).ClaimedAt.Year() < 2000 }

	must(t, r.EndGrace(dbtest.Ctx(t), srv1, appA, nil, sent))
	if !ended(blog) || ended(same) || ended(later) {
		t.Fatalf("ended: before %v, same second %v, later %v", ended(blog), ended(same), ended(later))
	}
	must(t, r.EndGrace(dbtest.Ctx(t), srv1, appA, nil, time.Time{}))
	if !ended(same) || !ended(later) {
		t.Fatal("without a limit some were spared")
	}
}

func TestSameReportChangesNothing(t *testing.T) {
	r, d := open(t)
	claim(t, r, srv1, appA, blog, t0)
	st := state(1, 1, app(appA, to(blog, 20001)), app(appB))
	st.Held, st.Serving, st.TunnelID = []int{20005, 20003}, []string{shop, blog}, "t1"
	report(t, r, st, t0)
	before, claimBefore := tunnel(t, r, srv1), *host(t, r, srv1, blog)
	updated := func() string {
		return dbtest.QueryString(t, d, `SELECT CAST(updated_at AS TEXT) FROM cloudflare_hostnames WHERE hostname = ?`, blog)
	}
	updatedBefore := updated()
	r.now = func() time.Time { return t0.Add(time.Hour) }

	// The same content in another order.
	st = state(1, 2, app(appB), app(appA, to(blog, 20001)))
	st.Held, st.Serving, st.TunnelID = []int{20003, 20005}, []string{blog, shop}, "t1"
	if report(t, r, st, t0.Add(time.Minute)) {
		t.Fatal("changed")
	}
	after := tunnel(t, r, srv1)
	if after.Seq != 2 || !after.ReportedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("not taken: %+v", after)
	}
	after.Seq, after.ReportedAt, after.Report = before.Seq, before.ReportedAt, before.Report
	if !reflect.DeepEqual(after, before) || !reflect.DeepEqual(*host(t, r, srv1, blog), claimBefore) || updated() != updatedBefore {
		t.Fatalf("rewritten: %+v, was %+v", after, before)
	}
}

// What only the pages show does not wake the worker; what it acts on does.
func TestReportWakesWorker(t *testing.T) {
	r, _ := open(t)
	connect(t, r, org1)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	l := acquire(t, r, srv1, "w", t0)
	must(t, r.SetTunnelIDs(ctx, l, "c1", "t1"))
	base := state(1, 1, app(appA, to(blog, 20001)))
	report(t, r, base, t0)
	want := tunnel(t, r, srv1).WantRev
	seq := int64(1)
	step := func(name string, bump int64, edit func(*command.TunnelState)) {
		t.Helper()
		seq++
		base.Seq = seq
		edit(&base)
		if !report(t, r, base, t0) {
			t.Fatalf("%s: not changed", name)
		}
		got := tunnel(t, r, srv1).WantRev
		if got-want != bump {
			t.Fatalf("%s: want_rev +%d, expected +%d", name, got-want, bump)
		}
		want = got
	}
	step("runs our tunnel", 0, func(s *command.TunnelState) { s.TunnelID, s.Container = "t1", command.TunnelContainerRunning })
	step("connected", 0, func(s *command.TunnelState) { s.Connections, s.Serving = 4, []string{blog} })
	step("error text", 0, func(s *command.TunnelState) { s.Error = "bad\x00 text \xff" })
	step("lost the tunnel", 1, func(s *command.TunnelState) { s.TunnelID = "" })
	step("holds a port", 1, func(s *command.TunnelState) { s.Held = []int{20007} })
	if report(t, r, func() command.TunnelState { s := base; s.Seq = 100; return s }(), t0) {
		t.Fatal("the same ports woke the worker again")
	}
	// A restarted agent holds them without the acknowledgement it had.
	seq = 0
	step("restarted with a port", 1, func(s *command.TunnelState) { s.Epoch++ })
	step("released it", 0, func(s *command.TunnelState) { s.Held = nil })
	base.Epoch++
	if base.Seq = 1; report(t, r, base, t0) || tunnel(t, r, srv1).WantRev != want {
		t.Fatal("a restart without held ports woke the worker")
	}
	seq = 1
	// Taken out by hand and put back within the claim's grace.
	step("without its hostname", 0, func(s *command.TunnelState) { s.Apps = []command.TunnelApp{app(appA)} })
	step("with it again, same port", 1, func(s *command.TunnelState) { s.Apps = []command.TunnelApp{app(appA, to(blog, 20001))} })
	step("unclaimed hostname", 0, func(s *command.TunnelState) { s.Apps = append(s.Apps, app(appB, to(shop, 20002))) })
}

func TestReportCreatesTunnelRow(t *testing.T) {
	r, d := open(t)
	ctx := dbtest.Ctx(t)
	if report(t, r, state(1, 1, app(appA)), t0) {
		t.Fatal("a server that publishes nothing changed")
	}
	if _, err := r.GetTunnel(ctx, srv1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("row for nothing: %v", err)
	}
	// A route without a claim: the row holds the report, no work.
	if !report(t, r, state(1, 2, app(appA, to(blog, 20001))), t0) {
		t.Fatal("not changed")
	}
	if tn := tunnel(t, r, srv1); tn.Seq != 2 || tn.WantRev != 0 {
		t.Fatalf("tunnel = %+v", tn)
	}
	if changed, err := r.ApplyReport(ctx, org1, srv3, command.TunnelState{Epoch: 1, Seq: 1, Held: []int{20001}}, t0); err != nil || !changed {
		t.Fatalf("held only = %v, %v", changed, err)
	}
	if tn := tunnel(t, r, srv3); tn.WantRev != 1 {
		t.Fatalf("held only: %+v", tn)
	}
	// A deleted server's late report, and another org's, leave nothing.
	for _, serverID := range []string{dbtest.ID(99), srv2, "x\x00"} {
		if changed, err := r.ApplyReport(ctx, org1, serverID, state(1, 1, app(appA, to(blog, 1))), t0); err != nil || changed {
			t.Fatalf("%q = %v, %v", serverID, changed, err)
		}
	}
	if n := dbtest.QueryString(t, d, `SELECT count(*) FROM cloudflare_tunnels`); n != "2" {
		t.Fatalf("rows = %s", n)
	}
}

// Text and ids an agent makes up never fail a statement.
func TestReportHostileText(t *testing.T) {
	r, _ := open(t)
	claim(t, r, srv1, appA, blog, t0)
	st := state(1<<62, 1, app("nul\x00 id"), app("not-a-uuid", to("a\x00\xff", -5)), app(appA, to(blog, 20001)), app(strings.Repeat("x", 5000)))
	st.Error, st.TunnelID, st.Container, st.Serving = "a\x00b\xff", "t\x00", "c\x00", []string{"\x00"}
	if !report(t, r, st, t0) || host(t, r, srv1, blog).Port != 20001 {
		t.Fatal("not applied")
	}
	st.Seq = 2
	if report(t, r, st, t0) {
		t.Fatal("the same report changed something")
	}
}

func TestForceDisconnectFencesWorker(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	connect(t, r, org1)
	connect(t, r, org2)
	claim(t, r, srv1, appA, blog, t0)
	claim(t, r, srv1, appA, shop, t0)
	claim(t, r, srv2, appB, blog, t0)
	report(t, r, state(1, 1, app(appA, to(blog, 20001), to(shop, 20002))), t0)
	l := acquire(t, r, srv1, "w", t0)
	must(t, r.SetTunnelIDs(ctx, l, "c1", "t1"))
	must(t, r.SetConfigHash(ctx, l, "hash"))
	h := claimOf(srv1, appA, blog)
	h.ZoneID, h.CreateID, h.RecordID, h.State = "z1", "c2", "rec1", model.HostnameActive
	must(t, r.SetHostname(ctx, l, h))
	other := acquire(t, r, srv2, "w", t0)
	must(t, r.SetTunnelIDs(ctx, other, "c9", "t9"))

	left, err := r.ForceDisconnect(ctx, org1)
	must(t, err)
	if !reflect.DeepEqual(left, []string{"tunnel winterflow-c1", "DNS record " + blog}) {
		t.Fatalf("left = %q", left)
	}
	if _, err := r.GetConnection(ctx, org1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("connection: %v", err)
	}
	// The worker in flight writes nothing any more.
	if err := r.SetHostname(ctx, l, h); !errors.Is(err, port.ErrLeaseLost) {
		t.Fatalf("SetHostname = %v", err)
	}
	if err := r.SetTunnelIDs(ctx, l, "c1", "t1"); !errors.Is(err, port.ErrLeaseLost) {
		t.Fatalf("SetTunnelIDs = %v", err)
	}
	tn := tunnel(t, r, srv1)
	if tn.TunnelID != "" || tn.CreateID != "" || tn.ConfigHash != "" || tn.LeaseGen != l.Gen+1 || len(tn.Report) == 0 {
		t.Fatalf("tunnel = %+v", tn)
	}
	for _, name := range []string{blog, shop} {
		c := host(t, r, srv1, name)
		if c == nil || c.Port != 0 || c.RecordID != "" || c.CreateID != "" || c.ZoneID != "" || c.State != model.HostnamePending || c.Removing {
			t.Fatalf("%s = %+v", name, c)
		}
	}
	// The next pass starts at once and reads Cloudflare first.
	if _, takeover, ok, err := r.Acquire(ctx, srv1, "w2", t0, t0.Add(time.Minute)); err != nil || !ok || !takeover {
		t.Fatalf("Acquire = %v, %v, %v", takeover, ok, err)
	}
	// The same report fills the ports again.
	if !report(t, r, state(1, 2, app(appA, to(blog, 20001), to(shop, 20002))), t0) || host(t, r, srv1, blog).Port != 20001 {
		t.Fatal("ports not refilled")
	}
	// The other organization is untouched.
	if _, err := r.GetConnection(ctx, org2); err != nil {
		t.Fatal(err)
	}
	if tn := tunnel(t, r, srv2); tn.TunnelID != "t9" {
		t.Fatalf("other org = %+v", tn)
	}
	must(t, r.SetConfigHash(ctx, other, "h"))
}

// Postgres: a pass's write that waited for a forced disconnect's transaction
// sees the new generation.
func TestForceDisconnectFencesWaitingWrite(t *testing.T) {
	r, d := open(t)
	if d.Driver != backend.Postgres {
		t.Skip("one connection on SQLite: nothing waits")
	}
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	l := acquire(t, r, srv1, "w", t0)
	h := claimOf(srv1, appA, blog)
	h.RecordID = "rec1"
	writes := map[string]func() error{
		"SetHostname":  func() error { return r.SetHostname(ctx, l, h) },
		"SetTunnelIDs": func() error { return r.SetTunnelIDs(ctx, l, "c", "t") },
		"Renew":        func() error { return r.Renew(ctx, l, t0.Add(time.Hour)) },
		"Finish":       func() error { return r.Finish(ctx, l, 1, nil, 0, "", true) },
	}
	errs := make(chan error, len(writes))
	must(t, d.Tx.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := r.ForceDisconnect(txCtx, org1); err != nil {
			return err
		}
		for name, write := range writes {
			go func() {
				if err := write(); !errors.Is(err, port.ErrLeaseLost) {
					errs <- errors.New(name + " was not fenced")
					return
				}
				errs <- nil
			}()
		}
		waitForLocks(t, d, len(writes))
		return nil
	}))
	for range writes {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if c := host(t, r, srv1, blog); c.RecordID != "" {
		t.Fatalf("claim = %+v", c)
	}
}

// waitForLocks returns once n statements wait for a lock.
func waitForLocks(t *testing.T, d *db.DB, n int) {
	t.Helper()
	for range 200 {
		var got int
		must(t, d.SQL.QueryRowContext(dbtest.Ctx(t),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got))
		if got >= n {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Error("the statements never waited")
}

// Postgres: every kind of writer at once ends without a deadlock.
func TestConcurrentWriters(t *testing.T) {
	r, d := open(t)
	if d.Driver != backend.Postgres {
		t.Skip("one connection on SQLite: nothing runs at once")
	}
	ctx := dbtest.Ctx(t)
	const rounds = 25
	var wg sync.WaitGroup
	run := func(fn func(i int) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range rounds {
				if err := fn(i); err != nil && !errors.Is(err, port.ErrLeaseLost) && !errors.Is(err, model.ErrNotFound) && !errors.Is(err, port.ErrNotConnected) {
					t.Error(err)
					return
				}
			}
		}()
	}
	for _, s := range []string{srv1, srv3} {
		for _, name := range []string{blog, shop} {
			run(func(int) error { _, err := r.Claim(ctx, claimOf(s, appA, name), t0); return err })
		}
		for range 2 { // two replicas handle the same agent's events
			run(func(i int) error {
				_, err := r.ApplyReport(ctx, org1, s, state(1, int64(i+1), app(appA, to(blog, 20000+i), to(shop, 21000+i))), t0)
				return err
			})
			run(func(int) error {
				l, _, ok, err := r.Acquire(ctx, s, uuid.NewString(), t0, t0)
				if err != nil || !ok {
					return err
				}
				h := claimOf(s, appA, blog)
				h.CreateID = "c"
				return errors.Join(r.SetTunnelIDs(ctx, l, "c", ""), r.SetHostname(ctx, l, h), r.Finish(ctx, l, 1, nil, 0, "", false))
			})
			// A worker that removes what is being removed, the row included.
			run(func(int) error {
				tn, err := r.GetTunnel(ctx, s)
				if err != nil {
					return err
				}
				l, _, ok, err := r.Acquire(ctx, s, uuid.NewString(), t0, t0)
				if err != nil || !ok {
					return err
				}
				for _, name := range []string{blog, shop} {
					if _, err := r.DeleteHostname(ctx, l, name, tn.WantRev); err != nil {
						return err
					}
				}
				if deleted, err := r.DeleteTunnel(ctx, l, tn.WantRev); err != nil || deleted {
					return err
				}
				return r.Finish(ctx, l, tn.WantRev, nil, 0, "", false)
			})
		}
	}
	run(func(int) error { _, err := r.ForceDisconnect(ctx, org1); return err })
	run(func(int) error {
		c := model.CloudflareConnection{OrgID: org1, AccountID: "acc", TokenEncrypted: "sealed", State: model.CloudflareConnActive}
		return r.SaveConnection(ctx, c)
	})
	run(func(int) error {
		_, err := r.SetConnectionState(ctx, org1, "sealed", model.CloudflareConnDisconnecting, "")
		return err
	})
	run(func(int) error { return r.BumpOrg(ctx, org1) })
	run(func(int) error { _, err := r.DeleteConnectionIfClean(ctx, org1); return err })
	run(func(int) error { return r.RemoveForApp(ctx, srv1, appA) })
	run(func(int) error { _, err := r.MarkRemoving(ctx, org1, shop); return err })
	run(func(int) error { _, err := r.MarkRemoving(ctx, org1, blog); return err })
	wg.Wait()
	for name, query := range map[string]string{
		"claims without a tunnel row": `SELECT CAST(count(*) AS TEXT) FROM cloudflare_hostnames AS h
			WHERE NOT EXISTS (SELECT 1 FROM cloudflare_tunnels AS t WHERE t.server_id = h.server_id AND t.org_id = h.org_id)`,
		"hostnames held twice": `SELECT CAST(count(*) - count(DISTINCT (org_id, LOWER(hostname))) AS TEXT) FROM cloudflare_hostnames`,
	} {
		if n := dbtest.QueryString(t, d, query); n != "0" {
			t.Errorf("%s: %s", name, n)
		}
	}
}

// The user's answer settles what held the claim up.
func TestSetReplaceClearsTheError(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	claim(t, r, srv1, appA, shop, t0)
	l := acquire(t, r, srv1, "w", t0)
	recs := []model.DNSRecord{{ID: "r1", Type: "A", Name: blog, Content: "203.0.113.7"}}
	for _, name := range []string{blog, shop} {
		h := claimOf(srv1, appA, name)
		h.State, h.Conflict, h.Error = model.HostnameConflict, recs, "it failed"
		must(t, r.SetHostname(ctx, l, h))
	}
	if ok, err := r.SetReplace(ctx, org1, blog, recs); err != nil || !ok {
		t.Fatalf("SetReplace = %v, %v", ok, err)
	}
	if h := host(t, r, srv1, blog); h.Error != "" || h.State != model.HostnameConflict || len(h.Replace) != 1 || len(h.Conflict) != 1 {
		t.Errorf("claim = %+v", h)
	}
	if h := host(t, r, srv1, shop); h.Error != "it failed" {
		t.Errorf("another claim = %+v", h)
	}
}

func TestClearReplaceKeepsNewerConsent(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	old := []model.DNSRecord{{ID: "r1", Type: "A", Name: blog, Content: "203.0.113.7", Proxied: true, ModifiedOn: "m1"}}
	newer := []model.DNSRecord{{ID: "r1", Type: "A", Name: blog, Content: "203.0.113.7", Proxied: true, ModifiedOn: "m2"}}
	set := func(recs []model.DNSRecord) {
		t.Helper()
		if ok, err := r.SetReplace(ctx, org1, blog, recs); err != nil || !ok {
			t.Fatalf("SetReplace = %v, %v", ok, err)
		}
	}
	want := tunnel(t, r, srv1).WantRev
	set(old)
	if got := tunnel(t, r, srv1).WantRev; got != want+1 {
		t.Fatalf("want_rev = %d, was %d", got, want)
	}
	l := acquire(t, r, srv1, "w", t0)
	consumed := host(t, r, srv1, blog).Replace
	set(newer)
	if ok, err := r.ClearReplace(ctx, l, blog, consumed); err != nil || ok {
		t.Fatalf("cleared a newer consent: %v, %v", ok, err)
	}
	if got := host(t, r, srv1, blog).Replace; !reflect.DeepEqual(got, newer) {
		t.Fatalf("replace = %+v", got)
	}
	if ok, err := r.ClearReplace(ctx, l, blog, newer); err != nil || !ok || len(host(t, r, srv1, blog).Replace) != 0 {
		t.Fatalf("ClearReplace = %v, %v", ok, err)
	}
}

func TestUnresolvedCreateBlocksDisconnect(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	connect(t, r, org1)
	claim(t, r, srv1, appA, blog, t0)
	l := acquire(t, r, srv1, "w", t0)
	must(t, r.Renew(ctx, l, t0)) // out of the way
	clean := func(want bool, why string) {
		t.Helper()
		setState(t, r, "sealed", model.CloudflareConnDisconnecting, "")
		if ok, err := r.DeleteConnectionIfClean(ctx, org1); err != nil || ok != want {
			t.Fatalf("%s: DeleteConnectionIfClean = %v, %v", why, ok, err)
		}
		if !want {
			setState(t, r, "sealed", model.CloudflareConnActive, "") // or no create id is stored
		}
	}
	if ok, err := r.DeleteConnectionIfClean(ctx, org1); err != nil || ok {
		t.Fatalf("not disconnecting: %v, %v", ok, err)
	}
	must(t, r.SetTunnelIDs(ctx, l, "c1", ""))
	clean(false, "tunnel create id")
	must(t, r.SetTunnelIDs(ctx, l, "c1", "t1"))
	clean(false, "tunnel id")
	must(t, r.ClearTunnel(ctx, l, "t1"))
	h := claimOf(srv1, appA, blog)
	h.CreateID = "c2"
	must(t, r.SetHostname(ctx, l, h))
	clean(false, "record create id")
	h.RecordID, h.State = "rec1", model.HostnameActive
	must(t, r.SetHostname(ctx, l, h))
	clean(false, "record id")
	must(t, r.ClearRecord(ctx, l, blog, "another"))
	clean(false, "another record")
	must(t, r.ClearRecord(ctx, l, blog, "rec1"))
	if c := host(t, r, srv1, blog); c.CreateID != "" || c.RecordID != "" || c.State != model.HostnamePending {
		t.Fatalf("claim = %+v", c)
	}
	clean(true, "clean")
	if host(t, r, srv1, blog) == nil {
		t.Fatal("the claim went with the connection")
	}
}

func TestLeaseGeneration(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	if _, _, ok, err := r.Acquire(ctx, srv3, "w1", t0, t0.Add(time.Minute)); err != nil || ok {
		t.Fatalf("lease without a row = %v, %v", ok, err)
	}
	old, takeover, ok, err := r.Acquire(ctx, srv1, "w1", t0, t0.Add(2*time.Minute))
	if err != nil || !ok || takeover || old != (port.Lease{ServerID: srv1, Owner: "w1", Gen: 1}) {
		t.Fatalf("Acquire = %+v, %v, %v, %v", old, takeover, ok, err)
	}
	if _, _, ok, _ := r.Acquire(ctx, srv1, "w2", t0.Add(time.Minute), t0.Add(3*time.Minute)); ok {
		t.Fatal("a live lease was taken")
	}
	must(t, r.Renew(ctx, old, t0.Add(4*time.Minute)))
	if _, _, ok, _ := r.Acquire(ctx, srv1, "w2", t0.Add(3*time.Minute), t0.Add(5*time.Minute)); ok {
		t.Fatal("a renewed lease was taken")
	}
	// The same owner again: only the generation tells them apart.
	cur, takeover, ok, err := r.Acquire(ctx, srv1, "w1", t0.Add(4*time.Minute), t0.Add(6*time.Minute))
	if err != nil || !ok || !takeover || cur.Gen != 2 {
		t.Fatalf("takeover = %+v, %v, %v, %v", cur, takeover, ok, err)
	}
	h := claimOf(srv1, appA, blog)
	h.CreateID = "stale"
	writes := func(l port.Lease) map[string]error {
		out := map[string]error{
			"Renew":        r.Renew(ctx, l, t0.Add(time.Hour)),
			"SetTunnelIDs": r.SetTunnelIDs(ctx, l, "stale", "stale"),
			"SetConfig":    r.SetConfigHash(ctx, l, "stale"),
			"SetHostname":  r.SetHostname(ctx, l, h),
			"ClearRecord":  r.ClearRecord(ctx, l, blog, ""),
			"ClearTunnel":  r.ClearTunnel(ctx, l, ""),
			"Finish":       r.Finish(ctx, l, 9, nil, 9, "stale", true),
		}
		_, out["ClearReplace"] = r.ClearReplace(ctx, l, blog, nil)
		_, out["DeleteHostname"] = r.DeleteHostname(ctx, l, blog, 1)
		_, out["DeleteTunnel"] = r.DeleteTunnel(ctx, l, 1)
		return out
	}
	before, claimBefore := tunnel(t, r, srv1), host(t, r, srv1, blog)
	for _, l := range []port.Lease{old, {ServerID: srv1, Owner: "w2", Gen: 2}, {ServerID: srv3, Owner: "w1", Gen: 2}, {ServerID: srv1}} {
		for name, err := range writes(l) {
			if !errors.Is(err, port.ErrLeaseLost) {
				t.Errorf("%+v: %s = %v", l, name, err)
			}
		}
	}
	if got := tunnel(t, r, srv1); !reflect.DeepEqual(got, before) || !reflect.DeepEqual(host(t, r, srv1, blog), claimBefore) {
		t.Fatalf("a stale lease wrote: %+v", got)
	}
	must(t, r.Finish(ctx, cur, 1, nil, 0, "", true))
	if err := r.SetConfigHash(ctx, cur, "x"); !errors.Is(err, port.ErrLeaseLost) {
		t.Fatalf("a finished pass wrote: %v", err)
	}
	if err := r.Finish(ctx, port.Lease{ServerID: srv1, Gen: 2}, 1, nil, 0, "", true); !errors.Is(err, port.ErrLeaseLost) {
		t.Fatalf("an empty owner matched a free row: %v", err)
	}
	if _, takeover, ok, _ := r.Acquire(ctx, srv1, "w2", t0, t0.Add(time.Minute)); !ok || takeover {
		t.Fatalf("after Finish = %v, %v", takeover, ok)
	}
}

// Of several workers one gets the lease.
func TestAcquireOnce(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	const workers = 8
	got := make(chan bool, workers)
	for i := range workers {
		go func() {
			_, _, ok, err := r.Acquire(ctx, srv1, dbtest.ID(100+i), t0, t0.Add(time.Minute))
			if err != nil {
				t.Error(err)
			}
			got <- ok
		}()
	}
	n := 0
	for range workers {
		if <-got {
			n++
		}
	}
	if tn := tunnel(t, r, srv1); n != 1 || tn.LeaseGen != 1 {
		t.Fatalf("%d got the lease, tunnel = %+v", n, tn)
	}
}

func TestDueAndFinish(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	due := func(now time.Time, want ...string) {
		t.Helper()
		got, err := r.ListDue(ctx, now)
		must(t, err)
		if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
			t.Fatalf("due at %v = %v, want %v", now, got, want)
		}
	}
	claim(t, r, srv1, appA, blog, t0)
	claim(t, r, srv3, appB, shop, t0)
	due(t0, srv1, srv3)
	l3 := acquire(t, r, srv3, "w", t0)
	must(t, r.Finish(ctx, l3, 1, nil, 0, "", true))
	l := acquire(t, r, srv1, "w", t0)
	due(t0)
	due(t0.Add(2*time.Minute), srv1) // the lease ran out
	// A failed pass waits, unless something changed.
	next := t0.Add(30 * time.Second)
	must(t, r.Finish(ctx, l, 0, &next, 1, "try\x00 again", false))
	if tn := tunnel(t, r, srv1); tn.Attempts != 1 || tn.Error != "try again" || tn.NextAt == nil || !tn.NextAt.Equal(next) || tn.VerifiedAt != nil || tn.LeaseOwner != "" {
		t.Fatalf("tunnel = %+v", tn)
	}
	due(t0)
	due(next, srv1)
	must(t, r.Bump(ctx, srv1))
	due(t0, srv1)
	if tn := tunnel(t, r, srv1); tn.WantRev != 2 || tn.Attempts != 0 {
		t.Fatalf("bumped = %+v", tn)
	}
	// A change during a pass that fails is not held up by its retry's wait.
	l = acquire(t, r, srv1, "w", t0)
	must(t, r.Bump(ctx, srv1))
	must(t, r.Finish(ctx, l, 0, &next, 5, "again", false))
	due(t0, srv1)
	if tn := tunnel(t, r, srv1); tn.Attempts != 0 {
		t.Fatalf("attempts = %d", tn.Attempts)
	}
	// Done: nothing until the daily read-back.
	l = acquire(t, r, srv1, "w", t0)
	must(t, r.Finish(ctx, l, 3, nil, 0, "", true))
	due(t0.Add(23 * time.Hour))
	due(t0.Add(24*time.Hour), srv1, srv3)
	// One that did not read back keeps the time of the last that did.
	l = acquire(t, r, srv1, "w", t0)
	must(t, r.Finish(ctx, l, 3, nil, 0, "", false))
	due(t0.Add(24*time.Hour), srv1, srv3)

	must(t, r.BumpOrg(ctx, org1))
	due(t0, srv1, srv3)
	must(t, r.BumpOrg(ctx, org2))
}

func TestSetHostname(t *testing.T) {
	r, _ := open(t)
	connect(t, r, org1)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	report(t, r, state(1, 1, app(appA, to(blog, 20001))), t0)
	l := acquire(t, r, srv1, "w", t0)
	h := model.CloudflareHostname{Hostname: blog, ZoneID: "z1", CreateID: "c1", RecordID: "r1", State: model.HostnameConflict,
		Conflict: []model.DNSRecord{{ID: "x", Type: "TXT", Content: "nul\x00"}}, Error: "bad\x00\xff",
		// The claim's own columns are never written.
		AppID: appB, ServerID: srv3, Port: 5, Removing: true, ClaimedAt: t0.Add(time.Hour), Replace: []model.DNSRecord{{ID: "y"}}}
	must(t, r.SetHostname(ctx, l, h))
	want := model.CloudflareHostname{OrgID: org1, Hostname: blog, ServerID: srv1, AppID: appA, ClaimedAt: t0, Port: 20001,
		ZoneID: "z1", CreateID: "c1", RecordID: "r1", State: model.HostnameConflict, Conflict: h.Conflict, Error: "bad", UpdatedAt: t0}
	if got := host(t, r, srv1, blog); !reflect.DeepEqual(*got, want) {
		t.Fatalf("claim = %+v\nwant %+v", *got, want)
	}
	h.Hostname = shop
	if err := r.SetHostname(ctx, l, h); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("a claim that is gone: %v", err)
	}
}

// A hostname is stored and matched in lower case, whatever the caller gives.
func TestHostnameCase(t *testing.T) {
	r, _ := open(t)
	connect(t, r, org1)
	ctx := dbtest.Ctx(t)
	const mixed = "Blog.Example.com"
	recs := []model.DNSRecord{{ID: "r9"}}
	claim(t, r, srv1, appA, mixed, t0)
	if holder, err := r.Claim(ctx, claimOf(srv1, appB, "BLOG.example.com"), t0); err != nil || holder == nil || holder.Hostname != blog {
		t.Fatalf("holder = %+v, %v", holder, err)
	}
	if ok, err := r.SetReplace(ctx, org1, mixed, recs); err != nil || !ok {
		t.Fatalf("SetReplace = %v, %v", ok, err)
	}
	l := acquire(t, r, srv1, "w", t0)
	h := claimOf(srv1, appA, mixed)
	h.RecordID, h.CreateID = "r1", "c1"
	must(t, r.SetHostname(ctx, l, h))
	if ok, err := r.ClearReplace(ctx, l, mixed, recs); err != nil || !ok {
		t.Fatalf("ClearReplace = %v, %v", ok, err)
	}
	must(t, r.ClearRecord(ctx, l, mixed, "r1"))
	if got := host(t, r, srv1, blog); got == nil || got.RecordID != "" {
		t.Fatalf("claim = %+v", got)
	}
	if ok, err := r.MarkRemoving(ctx, org1, mixed); err != nil || !ok {
		t.Fatalf("MarkRemoving = %v, %v", ok, err)
	}
	if ok, err := r.DeleteHostname(ctx, l, mixed, tunnel(t, r, srv1).WantRev); err != nil || !ok {
		t.Fatalf("DeleteHostname = %v, %v", ok, err)
	}
}

func TestDeleteHostnameConditions(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	l := acquire(t, r, srv1, "w", t0)
	del := func(rev int64, want bool, why string) {
		t.Helper()
		if ok, err := r.DeleteHostname(ctx, l, blog, rev); err != nil || ok != want {
			t.Fatalf("%s: %v, %v", why, ok, err)
		}
	}
	del(tunnel(t, r, srv1).WantRev, false, "not removing")
	if _, err := r.MarkRemoving(ctx, org1, blog); err != nil {
		t.Fatal(err)
	}
	rev := tunnel(t, r, srv1).WantRev
	// Renewed meanwhile: it stays, even when it is being removed again.
	claim(t, r, srv1, appA, blog, t0)
	del(rev, false, "renewed")
	if _, err := r.MarkRemoving(ctx, org1, blog); err != nil {
		t.Fatal(err)
	}
	del(rev, false, "an older want_rev")
	rev = tunnel(t, r, srv1).WantRev
	if ok, err := r.DeleteTunnel(ctx, l, rev); err != nil || ok {
		t.Fatalf("DeleteTunnel with a claim = %v, %v", ok, err)
	}
	del(rev, true, "removing")
	if ok, err := r.DeleteTunnel(ctx, l, rev-1); err != nil || ok {
		t.Fatalf("DeleteTunnel with an older want_rev = %v, %v", ok, err)
	}
	if ok, err := r.DeleteTunnel(ctx, l, rev); err != nil || !ok {
		t.Fatalf("DeleteTunnel = %v, %v", ok, err)
	}
	if _, err := r.GetTunnel(ctx, srv1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("tunnel: %v", err)
	}
}

func TestOrgScope(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	claim(t, r, srv1, appA, blog, t0)
	claim(t, r, srv2, appB, blog, t0) // org2 has the same hostname
	claim(t, r, srv2, appB, shop, t0)
	list, err := r.ListHostnames(ctx, org1)
	must(t, err)
	if len(list) != 1 || list[0].ServerID != srv1 {
		t.Fatalf("org1 lists %+v", list)
	}
	if ok, err := r.MarkRemoving(ctx, org1, shop); err != nil || ok {
		t.Fatalf("MarkRemoving = %v, %v", ok, err)
	}
	if ok, err := r.SetReplace(ctx, org1, shop, []model.DNSRecord{{ID: "x"}}); err != nil || ok {
		t.Fatalf("SetReplace = %v, %v", ok, err)
	}
	if ok, err := r.MarkRemoving(ctx, org1, "x\x00"); err != nil || ok {
		t.Fatalf("NUL hostname = %v, %v", ok, err)
	}
	if _, err := r.MarkRemoving(ctx, org1, blog); err != nil {
		t.Fatal(err)
	}
	// A pass of srv1 names only its own server's claims.
	l := acquire(t, r, srv1, "w", t0)
	if err := r.SetHostname(ctx, l, model.CloudflareHostname{Hostname: shop, OrgID: org2, State: model.HostnameActive}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("SetHostname = %v", err)
	}
	for _, name := range []string{blog, shop} {
		if h := host(t, r, srv2, name); h == nil || h.Removing || len(h.Replace) != 0 || h.State != model.HostnamePending {
			t.Fatalf("%s = %+v", name, h)
		}
	}
}

// Every method takes an id in another spelling as the id it is on Postgres
// and as naming nothing on SQLite; none is ever stored.
func TestIDSpelling(t *testing.T) {
	const org, srv, appID = "0a1b2c3d-0000-7000-8000-00000000abcc", "0a1b2c3d-0000-7000-8000-00000000abcd", "0a1b2c3d-0000-7000-8000-00000000abce"
	upOrg, upSrv, upApp := strings.ToUpper(org), strings.ToUpper(srv), strings.ToUpper(appID)
	r, d := open(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org, srv)
	same := d.Driver == backend.Postgres // the spellings are one id

	for _, ids := range [][3]string{{upOrg, srv, appID}, {org, upSrv, appID}, {org, srv, upApp}, {org, "{" + srv + "}", appID}} {
		_, err := r.Claim(ctx, model.CloudflareHostname{OrgID: ids[0], Hostname: blog, ServerID: ids[1], AppID: ids[2]}, t0)
		if braced := strings.HasPrefix(ids[1], "{"); (err == nil) != (same && !braced) {
			t.Fatalf("Claim %v = %v", ids, err)
		}
	}
	if _, err := r.Claim(ctx, model.CloudflareHostname{OrgID: org, Hostname: blog, ServerID: srv, AppID: appID}, t0); err != nil {
		t.Fatal(err)
	}
	if h := host(t, r, srv, blog); h == nil || h.OrgID != org || h.ServerID != srv || h.AppID != appID {
		t.Fatalf("claim = %+v", h)
	}
	check := func(name string, did bool, err error) {
		t.Helper()
		if err != nil && !errors.Is(err, model.ErrNotFound) && !errors.Is(err, port.ErrLeaseLost) {
			t.Fatalf("%s: %v", name, err)
		}
		if did != same {
			t.Errorf("%s: did = %v, want %v", name, did, same)
		}
	}
	want := func() int64 { return tunnel(t, r, srv).WantRev }

	err := r.SaveConnection(ctx, model.CloudflareConnection{OrgID: upOrg, TokenEncrypted: "sealed", State: model.CloudflareConnActive})
	check("SaveConnection", err == nil, err)
	must(t, r.SaveConnection(ctx, model.CloudflareConnection{OrgID: org, TokenEncrypted: "sealed", State: model.CloudflareConnActive}))
	_, err = r.GetConnection(ctx, upOrg)
	check("GetConnection", err == nil, err)
	ok, err := r.SetConnectionState(ctx, upOrg, "sealed", model.CloudflareConnActive, "")
	check("SetConnectionState", ok, err)
	ok, err = r.SetZones(ctx, upOrg, "sealed", nil, t0)
	check("SetZones", ok, err)
	list, err := r.ListHostnames(ctx, upOrg)
	check("ListHostnames", len(list) == 1, err)
	list, err = r.ListServerHostnames(ctx, upSrv)
	check("ListServerHostnames", len(list) == 1, err)
	_, err = r.GetTunnel(ctx, upSrv)
	check("GetTunnel", err == nil, err)
	for name, bump := range map[string]func() error{
		"Bump": func() error { return r.Bump(ctx, upSrv) }, "BumpOrg": func() error { return r.BumpOrg(ctx, upOrg) },
	} {
		before := want()
		err = bump()
		check(name, want() > before, err)
	}
	// The report's own app ids too.
	changed, err := r.ApplyReport(ctx, upOrg, upSrv, state(1, 1, app(upApp, to(blog, 20001))), t0)
	check("ApplyReport", changed && host(t, r, srv, blog).Port == 20001, err)
	err = r.EndGrace(ctx, upSrv, upApp, nil, time.Time{})
	check("EndGrace", host(t, r, srv, blog).ClaimedAt.Before(t0), err)
	ok, err = r.SetReplace(ctx, upOrg, blog, []model.DNSRecord{{ID: "x"}})
	check("SetReplace", ok, err)
	l, _, ok, err := r.Acquire(ctx, upSrv, "w", t0, t0.Add(time.Minute))
	check("Acquire", ok, err)
	if !ok {
		l = acquire(t, r, srv, "w", t0)
	}
	if l.ServerID != srv {
		t.Errorf("the lease names %s", l.ServerID)
	}
	l.ServerID, l.ConnToken = upSrv, "sealed"
	err = r.Renew(ctx, l, t0.Add(time.Hour))
	check("Renew", err == nil, err)
	err = r.SetConfigHash(ctx, l, "h")
	check("SetConfigHash", err == nil, err)
	err = r.SetTunnelIDs(ctx, l, "c", "t")
	check("SetTunnelIDs", err == nil, err)
	err = r.SetHostname(ctx, l, model.CloudflareHostname{Hostname: blog, State: model.HostnameActive})
	check("SetHostname", err == nil, err)
	must(t, r.RemoveForApp(ctx, upSrv, upApp))
	check("RemoveForApp", host(t, r, srv, blog).Removing, nil)
	ok, err = r.DeleteHostname(ctx, l, blog, want())
	check("DeleteHostname", ok, err)

	claim := model.CloudflareHostname{OrgID: org, Hostname: shop, ServerID: srv, AppID: appID}
	_, err = r.Claim(ctx, claim, t0)
	must(t, err)
	ok, err = r.MarkRemoving(ctx, upOrg, shop)
	check("MarkRemoving", ok, err)
	_, err = r.Claim(ctx, claim, t0)
	must(t, err)
	must(t, r.RemoveForServer(ctx, upSrv))
	check("RemoveForServer", host(t, r, srv, shop).Removing, nil)
	_, err = r.ForceDisconnect(ctx, upOrg)
	_, connErr := r.GetConnection(ctx, org)
	check("ForceDisconnect", errors.Is(connErr, model.ErrNotFound), err)
	must(t, r.SaveConnection(ctx, model.CloudflareConnection{OrgID: org, State: model.CloudflareConnDisconnecting}))
	must(t, func() error {
		l := acquire(t, r, srv, "w2", t0.Add(2*time.Hour))
		return errors.Join(r.SetTunnelIDs(ctx, l, "", ""), r.Finish(ctx, l, 0, nil, 0, "", false))
	}())
	ok, err = r.DeleteConnectionIfClean(ctx, upOrg)
	check("DeleteConnectionIfClean", ok, err)

	if n := dbtest.QueryString(t, d, `SELECT CAST((SELECT count(*) FROM cloudflare_hostnames WHERE server_id <> LOWER(server_id) OR app_id <> LOWER(app_id))
		+ (SELECT count(*) FROM cloudflare_tunnels WHERE server_id <> LOWER(server_id)) AS TEXT)`); n != "0" {
		t.Fatalf("%s rows hold another spelling", n)
	}
}
