package cloudflare

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/pkg/logger"
)

// What Cloudflare says is gone, and what only reads like it.

// The first write of the routes gets no answer, and a tunnel without any
// answers 404 for them: it is there all the same.
func TestUnconfiguredTunnelIsNotGone(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.cf.UnconfiguredNotFound()
	r.cf.Fail("PUT /accounts", 1000, 502)
	r.save(srv1, appA, to(blog, 20001))
	for range 30 {
		r.round()
	}
	made := r.ours()
	row := r.tunnelRow(srv1)
	if len(made) != 1 || row.TunnelID != made[0].ID {
		t.Fatalf("%d tunnels, the server's is %q", len(made), row.TunnelID)
	}
	if row.Attempts < 3 || row.Error == "" {
		t.Errorf("attempts %d, error %q", row.Attempts, row.Error)
	}
	if p := r.wantStatus(srv1, blog, StatusPublishing); p.Error == "" {
		t.Error("the page says nothing")
	}
	r.cf.Heal()
	r.pass(time.Hour)
	r.settle()
	r.wantLive(srv1, blog, 20001)
	if got := r.ours(); !slices.Equal(got, made) {
		t.Errorf("tunnels %+v, want %+v", got, made)
	}
}

// Each call that may say that a published tunnel is gone is checked: nothing
// is removed while the tunnel is listed, or can't be looked for.
func TestFalseNotFoundRemovesNothing(t *testing.T) {
	for _, call := range []string{"PUT", "GET config", "token"} {
		for _, find := range []int{200, 500, 404} {
			t.Run(call+" "+map[int]string{200: "listed", 500: "list fails", 404: "list not found"}[find], func(t *testing.T) {
				r := published(t)
				before, recs := r.ours(), r.named(blog)
				var match string
				switch call {
				case "PUT":
					match = "PUT /accounts"
					r.save(srv1, appA, to(blog, 20009))
				case "GET config":
					match = "/configurations"
					r.pass(25 * time.Hour)
				case "token":
					match = "/token"
					r.agents[srv1].lose(true) // its container is unmanaged
				}
				r.cf.FailAs(match, 1000, 404, 1003)
				if find != 200 {
					r.cf.Fail("GET /accounts/"+r.cf.AccountID+"/cfd_tunnel?", 1000, find)
				}
				for range 10 {
					r.round()
				}
				if !slices.Equal(r.ours(), before) || !slices.Equal(r.named(blog), recs) || r.tunnelRow(srv1).TunnelID != before[0].ID {
					t.Fatalf("tunnels %+v, records %+v", r.ours(), r.named(blog))
				}
				if row := r.tunnelRow(srv1); row.Attempts == 0 || row.Error == "" {
					t.Errorf("attempts %d, error %q", row.Attempts, row.Error)
				}
				r.cf.Heal()
				r.pass(time.Hour)
				r.settle()
				if !slices.Equal(r.ours(), before) {
					t.Errorf("tunnels %+v", r.ours())
				}
				want := 20001
				if call == "PUT" {
					want = 20009
				}
				r.wantLive(srv1, blog, want)
			})
		}
	}
}

// A published tunnel whose routes read as never written gets them.
func TestMissingConfigIsWritten(t *testing.T) {
	r := published(t)
	r.cf.FailAs("GET /accounts/"+r.cf.AccountID+"/cfd_tunnel/", 1, 404, 1055)
	r.pass(25 * time.Hour)
	r.settle()
	wantLog(t, r.take(), "write config")
	r.wantLive(srv1, blog, 20001)
}

// A tunnel that is gone each time it was made: the deletion is asked for all
// the same, the tries get rarer, and the page says why.
func TestVanishingTunnelBacksOff(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.onCloudflare(func(method, path string) {
		if method != "PUT" {
			return
		}
		for _, tun := range r.ours() {
			if strings.Contains(path, tun.ID) {
				if err := r.api.DeleteTunnel(context.Background(), r.cf.Token, r.cf.AccountID, tun.ID); err != nil {
					t.Error(err)
				}
			}
		}
	})
	r.save(srv1, appA, to(blog, 20001))
	for range 30 {
		r.round()
	}
	did := r.take()
	made := len(slices.DeleteFunc(slices.Clone(did), func(s string) bool { return s != "create tunnel" }))
	if made < 2 || made > 7 {
		t.Errorf("%d tunnels made in 30 minutes", made)
	}
	// Once by the hook, once by the pass.
	if gone := len(slices.DeleteFunc(did, func(s string) bool { return s != "delete tunnel" })); gone != 2*made {
		t.Errorf("%d deletions of %d tunnels", gone, made)
	}
	if row := r.tunnelRow(srv1); row.Attempts < 3 || !strings.Contains(row.Error, "deleted at Cloudflare") {
		t.Errorf("attempts %d, error %q", row.Attempts, row.Error)
	}
	if p := r.wantStatus(srv1, blog, StatusPublishing); p.Error == "" {
		t.Error("the page says nothing")
	}
	r.onCloudflare(nil)
	r.pass(time.Hour)
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

// inZone are the records of that name in one zone.
func (r *rig) inZone(zone, hostname string) []model.DNSRecord {
	return slices.DeleteFunc(r.cf.Records(zone), func(rec model.DNSRecord) bool { return rec.Name != hostname })
}

// A domain that was removed at Cloudflare and added again has another id.
func TestDomainAddedAgain(t *testing.T) {
	for _, how := range []string{"refreshed", "read back", "changed"} {
		t.Run(how, func(t *testing.T) {
			r := published(t)
			r.cf.RemoveZone("example.com")
			zone := r.cf.AddZone("example.com")
			switch how {
			case "refreshed":
				r.must(r.uc.RefreshZones(r.ctx(), org1))
			case "read back": // nobody tells Winterflow
				r.pass(25 * time.Hour)
			case "changed":
				r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
			}
			r.settle()
			if how == "changed" {
				r.wantLive(srv1, shop, 20002)
				r.pass(25 * time.Hour)
				r.settle()
			}
			r.wantLive(srv1, blog, 20001)
			if h := r.claims(org1)[blog]; h.ZoneID != zone || !slices.ContainsFunc(r.conn().Zones, func(z model.CloudflareZone) bool { return z.ID == zone }) {
				t.Errorf("claim %+v", h)
			}
			r.save(srv1, appA)
			r.settle()
			r.wantNothing()
		})
	}
}

// A closer domain takes the hostname over: the record leaves the old one.
func TestCloserDomainTakesOver(t *testing.T) {
	r := published(t)
	r.cf.AddZone(blog)
	r.must(r.uc.RefreshZones(r.ctx(), org1))
	r.settle()
	wantLog(t, r.take(), "delete record", "create record")
	if old, now := r.inZone("example.com", blog), r.inZone(blog, blog); len(old) != 0 || len(now) != 1 {
		t.Errorf("old %+v, new %+v", old, now)
	}
	r.wantStatus(srv1, blog, StatusLive)
}

// One 404 for a zone that is still there does not make its record forgotten.
func TestZoneNotFoundOnce(t *testing.T) {
	for _, act := range []string{"unpublish", "disconnect"} {
		t.Run(act, func(t *testing.T) {
			r := published(t)
			if act == "unpublish" {
				r.save(srv1, appA)
			} else if _, err := r.uc.Disconnect(r.ctx(), org1, false); err != nil {
				t.Fatal(err)
			}
			r.cf.Fail("/dns_records", 1, 404)
			r.round()
			if h := r.claims(org1)[blog]; h.RecordID == "" {
				t.Error("the record is forgotten")
			}
			r.settle()
			r.wantNothing()
		})
	}
	t.Run("zones can't be read", func(t *testing.T) {
		r := published(t)
		r.save(srv1, appA)
		r.cf.RemoveZone("example.com")
		r.cf.Fail("GET /zones?", 1, 500)
		r.round()
		if h := r.claims(org1)[blog]; h.RecordID == "" {
			t.Error("the record is forgotten")
		}
		r.settle()
		if len(r.claims(org1)) != 0 {
			t.Errorf("claims %+v", r.claims(org1))
		}
	})
}

// A token that lost sight of every domain says nothing about any of them.
func TestNoDomainIsNoAnswer(t *testing.T) {
	r := published(t)
	r.save(srv1, appA)
	for _, z := range r.conn().Zones {
		r.cf.RemoveZone(z.ID)
	}
	r.round()
	if h := r.claims(org1)[blog]; h.RecordID == "" || h.Error == "" {
		t.Errorf("claim %+v", h)
	}
	if len(r.conn().Zones) == 0 {
		t.Error("the domains are forgotten")
	}
}

// 9109 for one resource is not a refused token.
func TestOneRefusedResource(t *testing.T) {
	r := published(t)
	r.cf.FailAs("name.exact="+shop, 1000, 403, 9109)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002), to("docs.example.com", 20003))
	r.round()
	r.report()
	if c := r.conn(); c.State != model.CloudflareConnActive {
		t.Fatalf("connection %+v", c)
	}
	if p := r.wantStatus(srv1, shop, StatusError); p.Error == "" {
		t.Error("the page says nothing")
	}
	r.wantLive(srv1, "docs.example.com", 20003)
	r.wantLive(srv1, blog, 20001)
}

// A published hostname that can't be read back is shown after a few failures
// in a row, not after one, whatever fails beside it.
func TestFailedReadBackShows(t *testing.T) {
	for _, match := range []string{"name.exact=" + blog, "/configurations"} {
		t.Run(match, func(t *testing.T) {
			r := published(t)
			r.cf.Fail(match, 1000, 500)
			r.pass(25 * time.Hour)
			n := r.asked()
			r.round()
			r.report()
			r.wantStatus(srv1, blog, StatusLive)
			for range 60 {
				r.round()
			}
			r.report()
			if p := r.wantStatus(srv1, blog, StatusError); !strings.Contains(p.Error, "injected failure") {
				t.Errorf("error %q", p.Error)
			}
			if got := r.asked() - n; got > 30 {
				t.Errorf("%d requests in an hour", got)
			}
			r.cf.Heal()
			r.pass(time.Hour)
			r.settle()
			r.wantLive(srv1, blog, 20001)
		})
	}
	t.Run("one failure beside a lasting one", func(t *testing.T) {
		r := published(t)
		r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
		r.settle()
		r.cf.Fail("name.exact="+shop, 1000, 500)
		r.pass(25 * time.Hour)
		for range 60 {
			r.round()
		}
		r.cf.Fail("name.exact="+blog, 1, 500)
		for range 60 {
			r.round()
			r.report()
			r.wantStatus(srv1, blog, StatusLive)
		}
		r.wantStatus(srv1, shop, StatusError)
	})
}

// The records are read once more right before they are replaced.
func TestReplaceReadsAgain(t *testing.T) {
	r := published(t)
	theirs := r.cf.AddRecord("example.com", model.DNSRecord{Type: "A", Name: shop, Content: "203.0.113.7"})
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	r.must(r.uc.Replace(r.ctx(), org1, srv1, shop, r.wantStatus(srv1, shop, StatusConflict).Conflict))
	r.take()
	edited := false
	d := r.deps
	d.Repo = &hookedRepo{CloudflareRepository: r.deps.Repo, after: map[string]func(){
		// The last database call before the batch.
		"Renew": func() {
			if !edited && r.claims(org1)[shop].CreateID != "" {
				edited = true
				r.cf.EditRecord("example.com", theirs.ID, func(rec *model.DNSRecord) { rec.Content = "203.0.113.9" })
			}
		},
	}}
	r.start(d)
	r.settle()
	if !edited {
		t.Fatal("not reached")
	}
	wantLog(t, r.take())
	p := r.wantStatus(srv1, shop, StatusConflict)
	if len(p.Conflict) != 1 || p.Conflict[0].Content != "203.0.113.9" || len(r.named(shop)) != 1 {
		t.Errorf("conflict %+v, records %+v", p.Conflict, r.named(shop))
	}
	if h := r.claims(org1)[shop]; h.CreateID != "" || len(h.Replace) != 0 {
		t.Errorf("claim %+v", h)
	}
}

// Organizations whose agents don't answer leave the slots to the others.
func TestSilentAgentsHoldNoSlots(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.second("secret.example.org")
	block := make(chan struct{})
	r.agents[srv2].block = block
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	for i := range maxOrgs - 1 { // the others work at Cloudflare
		r.w.busy["organization "+string(rune('a'+i))] = true
	}
	r.w.busy[org1] = true
	delete(r.w.busy, "organization a")
	r.w.look(context.Background()) // org2 has the last slot
	eventually(t, "the silent agent is waited for", func() bool { return r.tunnelRow(srv2).ConfigHash != "" })
	select {
	case <-r.w.over:
	case <-time.After(5 * time.Second):
		t.Error("nobody is told of the free slot")
	}
	r.w.mu.Lock()
	r.w.busy["organization a"] = true
	delete(r.w.busy, org1)
	r.w.mu.Unlock()
	r.w.look(context.Background())
	eventually(t, "published", func() bool { return r.claims(org1)[blog].State == model.HostnameActive })
	close(block)
	r.w.wait()
}

// Waiting for an agent is free, but not without end.
func TestBusyOrganizationsHaveACeiling(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	for i := range maxBusy {
		r.w.busy[strconv.Itoa(i)] = true
	}
	r.w.waiting = maxBusy
	r.look()
	if row := r.tunnelRow(srv1); row.TunnelID != "" {
		t.Fatal("one more is worked on")
	}
	delete(r.w.busy, "0")
	r.w.waiting--
	r.look()
	if row := r.tunnelRow(srv1); row.TunnelID == "" {
		t.Fatal("not worked on with room for it")
	}
}

// The agent's token shows that the tunnel is gone, and its deletion fails:
// nothing is made again for the dead tunnel.
func TestLostTunnelIsNotPublishedAgain(t *testing.T) {
	r := published(t)
	dead := r.tunnelRow(srv1).TunnelID
	r.must(r.api.DeleteTunnel(r.ctx(), r.cf.Token, r.cf.AccountID, dead))
	r.agents[srv1].lose(true) // so it needs the token again
	r.take()
	r.cf.Fail("DELETE /accounts", 1000, 500)
	for range 10 {
		r.round()
	}
	if did := r.take(); slices.Contains(did, "create record") || !slices.Contains(did, "delete record") {
		t.Errorf("did %q", did)
	}
	if row := r.tunnelRow(srv1); row.TunnelID != dead || row.Attempts == 0 || row.Error == "" {
		t.Errorf("tunnel %q, attempts %d, error %q", row.TunnelID, row.Attempts, row.Error)
	}
	r.cf.Heal()
	r.pass(time.Hour)
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

// The same, and the agent is offline at the next pass, which has no reason to
// ask for the tunnel again.
func TestLostTunnelIsNotPublishedAgainOffline(t *testing.T) {
	r := published(t)
	r.must(r.api.DeleteTunnel(r.ctx(), r.cf.Token, r.cf.AccountID, r.tunnelRow(srv1).TunnelID))
	r.agents[srv1].lose(true)
	r.take()
	r.cf.Fail("DELETE /accounts", 1000, 500)
	r.round()
	if did := r.take(); !slices.Contains(did, "delete record") {
		t.Fatalf("did %q", did)
	}
	r.agents[srv1].setOffline(true)
	for range 10 {
		r.round()
	}
	if did := r.take(); slices.Contains(did, "create record") {
		t.Errorf("did %q", did)
	}
	r.cf.Heal()
	r.agents[srv1].setOffline(false)
	r.pass(time.Hour)
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

// The pass that finds the domains changed has the organization's other
// servers look too.
func TestChangedDomainsWakeTheOtherServers(t *testing.T) {
	r := published(t)
	r.save(srv3, appB, to("docs.example.com", 20005))
	r.settle()
	r.cf.RemoveZone("example.com")
	zone := r.cf.AddZone("example.com")
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	r.wantLive(srv3, "docs.example.com", 20005)
	if h := r.claims(org1)["docs.example.com"]; h.ZoneID != zone {
		t.Errorf("claim %+v", h)
	}
}

// A record given up with its domain is named in the log.
func TestRecordGoneWithItsDomainIsLogged(t *testing.T) {
	r := published(t)
	var logs bytes.Buffer
	d := r.deps
	d.Log = &logger.Logger{Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	r.start(d)
	zone := r.claims(org1)[blog].ZoneID
	r.save(srv1, appA)
	r.cf.RemoveZone("example.com")
	r.settle()
	if text := logs.String(); strings.Count(text, "hostname="+blog) != 1 || !strings.Contains(text, "zone_id="+zone) {
		t.Errorf("log %s", text)
	}
}

// The user deletes the records right before they are replaced.
func TestRecordsChangedMeanwhileSaysSo(t *testing.T) {
	r := published(t)
	theirs := r.cf.AddRecord("example.com", model.DNSRecord{Type: "A", Name: shop, Content: "203.0.113.7"})
	zone := r.claims(org1)[blog].ZoneID
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	r.must(r.uc.Replace(r.ctx(), org1, srv1, shop, r.wantStatus(srv1, shop, StatusConflict).Conflict))
	reads := 0
	r.onCloudflare(func(method, path string) {
		if method != "GET" || !strings.HasSuffix(path, "/dns_records") {
			return
		}
		if reads++; reads == 2 { // the one right before the batch
			if err := r.api.DeleteRecord(context.Background(), r.cf.Token, zone, theirs.ID); err != nil {
				t.Error(err)
			}
		}
	})
	r.look()
	if h := r.claims(org1)[shop]; !strings.Contains(h.Error, "changed") || strings.Contains(h.Error, "could not be asked") {
		t.Errorf("after %d reads: claim %+v", reads, h)
	}
	r.settle()
	r.wantLive(srv1, shop, 20002)
}
