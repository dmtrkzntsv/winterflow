package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
)

// published is a rig with blog live on srv1.
func published(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	r.wantLive(srv1, blog, 20001)
	if t.Failed() {
		t.FailNow()
	}
	r.take()
	return r
}

func wantLog(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("did %q, want %q", got, want)
	}
}

func TestPublishEndToEnd(t *testing.T) {
	r := newRig(t)
	r.connect()
	check := r.foreign()
	r.save(srv1, appA, to(blog, 20001))
	r.round()
	wantLog(t, r.take(), "create tunnel", "write config", "run connector", "create record")
	r.settle()
	wantLog(t, r.take())
	r.wantLive(srv1, blog, 20001)
	if t.Failed() {
		t.FailNow()
	}
	row := r.tunnelRow(srv1)
	want := []cf.Rule{{Hostname: blog, Service: "http://127.0.0.1:20001"}, {Service: "http_status:404"}}
	if got := r.cf.Config(row.TunnelID); !reflect.DeepEqual(got, want) {
		t.Errorf("config %+v", got)
	}
	if got := r.ours(); len(got) != 1 || got[0].Name != "winterflow-"+row.CreateID || len(row.CreateID) != 16 {
		t.Errorf("tunnels %+v, row %+v", got, row)
	}
	h := r.claims(org1)[blog]
	if rec := r.named(blog)[0]; rec.Comment != "Managed by Winterflow ("+h.CreateID+")" || rec.ID != h.RecordID || len(h.CreateID) != 16 || h.CreateID == row.CreateID {
		t.Errorf("record %+v, claim %+v", rec, h)
	}
	if sets := r.agents[srv1].seen(); len(sets) != 1 || sets[0].TunnelID != row.TunnelID {
		t.Errorf("sent %+v", sets)
	}
	if row.VerifiedAt == nil {
		t.Error("never due for a read-back")
	}
	check()
}

func TestSecondHostnameReusesTunnel(t *testing.T) {
	r := published(t)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	wantLog(t, r.take(), "write config", "create record")
	r.wantLive(srv1, blog, 20001)
	r.wantLive(srv1, shop, 20002)
}

func TestPortChangeRewritesConfigOnly(t *testing.T) {
	r := published(t)
	r.edit(srv1, appA, to(blog, 20009))
	r.settle()
	wantLog(t, r.take(), "write config", "ack") // 20001 is free
	r.wantLive(srv1, blog, 20009)
	if got := r.agents[srv1].holds(); !slices.Equal(got, []int{20009}) {
		t.Errorf("held %v", got)
	}
}

func TestUnpublishOrder(t *testing.T) {
	r := published(t)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	r.take()
	there := map[string]bool{}
	r.onCloudflare(func(method, path string) {
		if method != "GET" {
			there[whatOf(path)] = r.claims(org1)[shop].Removing
		}
	})
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	wantLog(t, r.take(), "delete record", "write config", "ack")
	if !there["record"] || !there["config"] {
		t.Errorf("the claim went before what it was for: %v", there)
	}
	if _, ok := r.claims(org1)[shop]; ok || len(r.named(shop)) != 0 {
		t.Error("shop is still there")
	}
	if got := r.agents[srv1].holds(); !slices.Equal(got, []int{20001}) {
		t.Errorf("held %v", got)
	}
	r.wantLive(srv1, blog, 20001)
}

func TestLastHostnameRemovesTunnel(t *testing.T) {
	r := published(t)
	check := r.foreign()
	r.save(srv1, appA)
	r.settle()
	wantLog(t, r.take(), "delete record", "write config", "ack", "remove connector", "delete tunnel")
	r.wantNothing()
	check()
	a := r.agents[srv1]
	if len(r.claims(org1)) != 0 || a.connector() != "" || len(a.holds()) != 0 || r.tunnelRow(srv1).OrgID != "" {
		t.Errorf("claims %v, connector %q, held %v, row %+v", r.claims(org1), a.connector(), a.holds(), r.tunnelRow(srv1))
	}
	// And again.
	r.save(srv1, appA, to(blog, 20003))
	r.settle()
	r.wantLive(srv1, blog, 20003)
}

func TestConflictTouchesNothing(t *testing.T) {
	r := published(t)
	target := r.tunnelRow(srv1).TunnelID + ".cfargotunnel.com"
	for _, theirs := range []model.DNSRecord{
		{Type: "A", Name: shop, Content: "203.0.113.7", Proxied: true},
		{Type: "CNAME", Name: shop, Content: target, Proxied: true},
		{Type: "CNAME", Name: shop, Content: target, Proxied: true, Comment: "Managed by Winterflow ()"},
	} {
		rec := r.cf.AddRecord("example.com", theirs)
		r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
		r.settle()
		p := r.wantStatus(srv1, shop, StatusConflict)
		if !reflect.DeepEqual(p.Conflict, []model.DNSRecord{rec}) || !slices.Equal(r.named(shop), []model.DNSRecord{rec}) {
			t.Errorf("conflict %+v, records %+v", p.Conflict, r.named(shop))
		}
		// Taking the hostname back leaves it alone too.
		r.save(srv1, appA, to(blog, 20001))
		r.settle()
		if _, ok := r.claims(org1)[shop]; ok || !slices.Equal(r.named(shop), []model.DNSRecord{rec}) {
			t.Errorf("claim %v, records %+v", ok, r.named(shop))
		}
		if slices.ContainsFunc(r.take(), func(s string) bool { return strings.HasSuffix(s, "record") }) {
			t.Error("a record was changed")
		}
		r.cf.RemoveRecord("example.com", rec.ID)
	}
	r.wantLive(srv1, blog, 20001)
}

func TestReplaceOnlyWhatWasShown(t *testing.T) {
	r := published(t)
	theirs := r.cf.AddRecord("example.com", model.DNSRecord{Type: "A", Name: shop, Content: "203.0.113.7"})
	also := r.cf.AddRecord("example.com", model.DNSRecord{Type: "A", Name: shop, Content: "203.0.113.8"})
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	shown := r.wantStatus(srv1, shop, StatusConflict).Conflict
	if len(shown) != 2 {
		t.Fatalf("shown %+v", shown)
	}
	// Edited after the user agreed: nothing is replaced, the page shows it.
	r.must(r.uc.Replace(r.ctx(), org1, srv1, shop, shown))
	if p := r.wantStatus(srv1, shop, StatusPublishing); len(p.Conflict) != 0 {
		t.Errorf("still shown: %+v", p.Conflict)
	}
	r.cf.EditRecord("example.com", theirs.ID, func(rec *model.DNSRecord) { rec.Content = "203.0.113.9" })
	r.take()
	r.settle()
	wantLog(t, r.take())
	p := r.wantStatus(srv1, shop, StatusConflict)
	if len(p.Conflict) != 2 || p.Conflict[0].Content != "203.0.113.9" || len(r.claims(org1)[shop].Replace) != 0 || len(r.named(shop)) != 2 {
		t.Errorf("conflict %+v, claim %+v", p.Conflict, r.claims(org1)[shop])
	}
	_ = also
	// Agreed again, and nothing changed since.
	r.must(r.uc.Replace(r.ctx(), org1, srv1, shop, p.Conflict))
	r.settle()
	wantLog(t, r.take(), "create batch")
	r.wantLive(srv1, shop, 20002)
	if h := r.claims(org1)[shop]; len(h.Replace) != 0 || len(h.Conflict) != 0 {
		t.Errorf("claim %+v", h)
	}
}

// The answer to each create is lost, and the user changes their mind before
// anything else happens.
func TestLostCreateAnswerThenUnpublish(t *testing.T) {
	for _, match := range []string{"POST /accounts", "POST /zones"} {
		t.Run(match, func(t *testing.T) {
			r := newRig(t)
			r.connect()
			check := r.foreign()
			r.cf.DropAnswer(match, 1)
			// What could settle it at once fails too.
			r.onCloudflare(func(method, path string) {
				if "POST /"+strings.Split(path, "/")[1] == match && method == "POST" {
					r.cf.Fail("GET ", 1, 500)
				}
			})
			r.save(srv1, appA, to(blog, 20001))
			r.round()
			r.onCloudflare(nil)
			if row, h := r.tunnelRow(srv1), r.claims(org1)[blog]; row.TunnelID != "" && h.RecordID != "" {
				t.Fatalf("nothing was lost: %+v, %+v", row, h)
			}
			r.save(srv1, appA)
			r.settle()
			r.wantNothing()
			check()
			if len(r.claims(org1)) != 0 {
				t.Errorf("claims %v", r.claims(org1))
			}
		})
	}
}

// A create that shows up only between the two looks is still found.
func TestLateRecordIsFound(t *testing.T) {
	r := published(t)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.cf.Fail("POST /zones", 1, 500)
	r.round()
	h := r.claims(org1)[shop]
	if h.CreateID == "" || h.RecordID != "" {
		t.Fatalf("claim %+v", h)
	}
	r.save(srv1, appA, to(blog, 20001))
	r.round()
	if _, ok := r.claims(org1)[shop]; !ok {
		t.Fatal("one look was enough")
	}
	r.cf.AddRecord("example.com", model.DNSRecord{Type: "CNAME", Name: shop, Proxied: true,
		Content: r.tunnelRow(srv1).TunnelID + ".cfargotunnel.com", Comment: "Managed by Winterflow (" + h.CreateID + ")"})
	r.settle()
	if _, ok := r.claims(org1)[shop]; ok || len(r.named(shop)) != 0 {
		t.Errorf("claim %v, records %+v", ok, r.named(shop))
	}
}

func TestLostCreateAnswerIsFoundAgain(t *testing.T) {
	for _, match := range []string{"POST /accounts", "POST /zones"} {
		r := newRig(t)
		r.connect()
		r.cf.DropAnswer(match, 1)
		r.save(srv1, appA, to(blog, 20001))
		r.settle()
		r.wantLive(srv1, blog, 20001)
		if len(r.ours()) != 1 {
			t.Errorf("%s: tunnels %+v", match, r.ours())
		}
	}
}

// The hostname is saved again while it is being removed, at every request of
// the removal.
func TestPublishDuringRemoval(t *testing.T) {
	for _, all := range []bool{true, false} {
		for n := 1; ; n++ {
			r := published(t)
			keep := []command.TunnelRoute{}
			if !all {
				keep = append(keep, to(shop, 20002))
				r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
				r.settle()
			}
			r.save(srv1, appA, keep...)
			r.report()
			count, hit := 0, false
			r.onCloudflare(func(string, string) {
				if count++; count == n {
					hit = true
					r.save(srv1, appA, append(slices.Clone(keep), to(blog, 20001))...)
				}
			})
			r.look()
			r.onCloudflare(nil)
			if !hit {
				if n < 4 {
					t.Fatalf("a removal of %d requests", n-1)
				}
				break
			}
			r.settle()
			r.wantLive(srv1, blog, 20001)
			if len(r.ours()) != 1 {
				t.Errorf("tunnels %+v", r.ours())
			}
			if t.Failed() {
				t.Fatalf("all %v, request %d", all, n)
			}
		}
	}
}

func TestStaleHolderWritesNothing(t *testing.T) {
	r := published(t)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.report()
	r.take()
	r.onCloudflare(func(method, path string) {
		if method == "GET" && whatOf(path) == "record" {
			// Its process slept for three minutes, and another took over.
			r.onCloudflare(nil)
			r.steal()
		}
	})
	r.look()
	wantLog(t, r.take(), "write config") // before the takeover
	if h := r.claims(org1)[shop]; h.CreateID != "" || h.State != model.HostnamePending {
		t.Errorf("claim %+v", h)
	}
	if row := r.tunnelRow(srv1); row.LeaseOwner != "other" || row.DoneRev == row.WantRev {
		t.Errorf("row %+v", row)
	}
	r.pass(2 * time.Minute)
	r.settle()
	r.wantLive(srv1, shop, 20002)
}

// steal has another worker take srv1 over, as after a pass that slept.
func (r *rig) steal() {
	r.t.Helper()
	r.pass(3 * time.Minute)
	now := r.clock()
	if _, takeover, ok, err := r.repo.Acquire(context.Background(), srv1, "other", now, now.Add(time.Minute)); !ok || !takeover || err != nil {
		r.t.Errorf("Acquire = %v, %v, %v", takeover, ok, err)
	}
}

// The server is taken over right before each kind of write to Cloudflare, after
// the last thing that would have failed by itself.
func TestLeaseIsCheckedBeforeEachWrite(t *testing.T) {
	both := []command.TunnelRoute{to(blog, 20001), to(shop, 20002)}
	for _, tt := range []struct {
		write, after string // after "": the read before it
		routes       []command.TunnelRoute
		from         []command.TunnelRoute
	}{
		{write: "create tunnel", after: "SetTunnelIDs", routes: both},
		{write: "write config", after: "SetConfigHash", from: both[:1], routes: both},
		{write: "create record", after: "SetHostname", from: both[:1], routes: both},
		{write: "delete record", from: both, routes: both[:1]},
		{write: "delete tunnel", after: "stop", from: both[:1]},
	} {
		for _, slow := range []bool{false, true} {
			t.Run(fmt.Sprint(tt.write, " slow ", slow), func(t *testing.T) {
				r := newRig(t)
				r.connect()
				if tt.from != nil {
					r.save(srv1, appA, tt.from...)
					r.settle()
				}
				r.save(srv1, appA, tt.routes...)
				r.report()
				r.take()
				repo := &hookedRepo{CloudflareRepository: r.deps.Repo}
				d := r.deps
				d.Repo, d.Dispatcher = repo, hookedAgents{r, func(req command.TunnelSetRequest) {
					if req.Remove != "" && tt.after == "stop" {
						repo.ran("stop")
					}
				}}
				r.start(d)
				hit := func() {
					repo.after = nil
					r.onCloudflare(nil)
					if !slow {
						r.steal()
						return
					}
					// The renewal itself takes longer than the lease can spare.
					repo.after = map[string]func(){"Renew": func() { r.pass(61 * time.Second) }}
				}
				if tt.after != "" {
					repo.after = map[string]func(){tt.after: hit}
				} else {
					r.onCloudflare(func(method, path string) {
						if method == "GET" && whatOf(path) == "record" {
							hit()
						}
					})
				}
				r.look()
				if r.tunnelRow(srv1).LeaseOwner == "" {
					t.Error("the pass finished")
				}
				if did := r.take(); slices.Contains(did, tt.write) {
					t.Errorf("did %q", did)
				}
			})
		}
	}
}

// hookedAgents runs a function after each command.
type hookedAgents struct {
	port.CommandDispatcher
	after func(command.TunnelSetRequest)
}

func (a hookedAgents) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	id, err := a.CommandDispatcher.Dispatch(ctx, in)
	a.after(in.Payload.(command.TunnelSetRequest))
	return id, err
}

// abandon is a pass that ended without a word a while ago.
func (r *rig) abandon() {
	r.t.Helper()
	now := r.clock()
	if _, _, ok, err := r.repo.Acquire(r.ctx(), srv1, "dead", now, now.Add(time.Minute)); !ok || err != nil {
		r.t.Fatal(ok, err)
	}
	r.must(r.repo.Bump(r.ctx(), srv1))
	r.pass(2 * time.Minute)
}

func TestTakeoverReadsBack(t *testing.T) {
	r := published(t)
	row := r.tunnelRow(srv1)
	r.must(r.api.PutConfig(r.ctx(), r.cf.Token, r.cf.AccountID, row.TunnelID, []cf.Rule{{Hostname: blog, Service: "http://127.0.0.1:1"}}))
	r.cf.RemoveRecord("example.com", r.named(blog)[0].ID)
	r.abandon()
	r.look()
	r.settle()
	r.wantLive(srv1, blog, 20001)

	// A tunnel that was made but not written down.
	r = newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	now := r.clock()
	l, _, _, err := r.repo.Acquire(r.ctx(), srv1, "dead", now, now.Add(time.Minute))
	r.must(err)
	l.ConnToken = r.conn().TokenEncrypted
	r.must(r.repo.SetTunnelIDs(r.ctx(), l, "00112233445566aa", ""))
	id, err := r.api.CreateTunnel(r.ctx(), r.cf.Token, r.cf.AccountID, "winterflow-00112233445566aa")
	r.must(err)
	r.pass(2 * time.Minute)
	r.settle()
	r.wantLive(srv1, blog, 20001)
	if got := r.tunnelRow(srv1).TunnelID; got != id || len(r.ours()) != 1 {
		t.Errorf("tunnel %s, want %s", got, id)
	}
}

func TestChangedRecordIsLeftAlone(t *testing.T) {
	for name, change := range map[string]func(*model.DNSRecord){
		"target": func(rec *model.DNSRecord) { rec.Content = "example.org" },
		"type":   func(rec *model.DNSRecord) { rec.Type, rec.Content = "A", "203.0.113.7" },
	} {
		r := published(t)
		r.cf.EditRecord("example.com", r.named(blog)[0].ID, change)
		want := r.named(blog)
		r.save(srv1, appA)
		r.settle()
		if !slices.Equal(r.named(blog), want) || len(r.claims(org1)) != 0 || len(r.ours()) != 0 {
			t.Errorf("%s: records %+v, claims %v, tunnels %v", name, r.named(blog), r.claims(org1), r.ours())
		}
	}
}

func TestUnauthorizedStopsWithoutRemoving(t *testing.T) {
	for _, how := range []struct {
		status int
		codes  []int
	}{{401, nil}, {403, []int{9109}}, {400, []int{6003}}, {403, []int{10000}}} {
		t.Run(fmt.Sprint(how), func(t *testing.T) {
			r := published(t)
			r.save(srv1, appA, to(shop, 20002)) // blog goes, shop comes
			r.cf.RevokeAs(how.status, how.codes...)
			r.report()
			r.look()
			if c := r.conn(); c.State != model.CloudflareConnUnauthorized || c.Error == "" || strings.Contains(c.Error, r.cf.Token) {
				t.Fatalf("connection %+v", c)
			}
			if len(r.named(blog)) != 1 || len(r.ours()) != 1 || len(r.claims(org1)) != 2 {
				t.Error("something was removed")
			}
			n := r.asked()
			for range 40 {
				r.round()
			}
			r.pass(48 * time.Hour)
			r.round()
			if r.asked() != n {
				t.Errorf("%d more requests with a refused token", r.asked()-n)
			}
			// 20001 is still routed: not acknowledged, whatever is reported.
			if got := r.agents[srv1].holds(); !slices.Equal(got, []int{20001, 20002}) {
				t.Errorf("held %v", got)
			}
			if _, err := r.uc.Connect(r.ctx(), org1, r.cf.ReissueToken(), ""); err != nil {
				t.Fatal(err)
			}
			r.settle()
			r.wantLive(srv1, shop, 20002)
			if len(r.claims(org1)) != 1 || len(r.named(blog)) != 0 {
				t.Errorf("claims %v", r.claims(org1))
			}
		})
	}
}

// A disconnect is not undone by a token that is refused.
func TestUnauthorizedDisconnectStays(t *testing.T) {
	for _, how := range []struct {
		status int
		codes  []int
	}{{401, []int{1000}}, {403, []int{9109}}, {400, []int{6003}}} {
		r := published(t)
		r.cf.RevokeAs(how.status, how.codes...)
		if _, err := r.uc.Disconnect(r.ctx(), org1, false); err != nil {
			t.Fatal(err)
		}
		r.round()
		if c := r.conn(); c.State != model.CloudflareConnDisconnecting || c.Error == "" {
			t.Fatalf("%v: connection %+v", how, c)
		}
		if _, err := r.uc.Connect(r.ctx(), org1, r.cf.ReissueToken(), ""); err != nil {
			t.Fatal(err)
		}
		if _, err := r.uc.Disconnect(r.ctx(), org1, false); err != nil {
			t.Fatal(err)
		}
		r.settle()
		r.wantNothing()
	}
}

func TestMissingPermissionIsNamed(t *testing.T) {
	r := published(t)
	r.cf.Permit(cftest.PermDNSEdit, false)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.round()
	if p := r.wantStatus(srv1, shop, StatusError); !strings.Contains(p.Error, permDNSEdit) {
		t.Errorf("error %q", p.Error)
	}
	if r.conn().State != model.CloudflareConnActive {
		t.Errorf("connection %+v", r.conn())
	}
	r.wantStatus(srv1, blog, StatusLive)
	r.cf.Permit(cftest.PermDNSEdit, true)
	r.cf.Fail("POST /zones", 1, 403) // may read, not change
	r.pass(time.Hour)
	r.round()
	if h := r.claims(org1)[shop]; h.CreateID != "" || !strings.Contains(h.Error, permDNSEdit) {
		t.Errorf("claim after a refused create: %+v", h)
	}
	r.settle()
	r.wantLive(srv1, shop, 20002)

	r = newRig(t)
	r.connect()
	r.cf.Permit(cftest.PermTunnelEdit, false)
	r.save(srv1, appA, to(blog, 20001))
	r.round()
	if p := r.wantStatus(srv1, blog, StatusPublishing); !strings.Contains(p.Error, permTunnelEdit) {
		t.Errorf("error %q", p.Error)
	}
	if row := r.tunnelRow(srv1); row.CreateID != "" {
		t.Errorf("a refused create is remembered: %+v", row)
	}
	r.cf.Permit(cftest.PermTunnelEdit, true)
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

func TestOneBadHostnameHoldsNothingUp(t *testing.T) {
	const docs = "docs.example.com"
	r := published(t)
	r.cf.Fail("name.exact="+docs, 1000, 500)
	r.save(srv1, appA, to(blog, 20001), to(docs, 20002), to(shop, 20003))
	r.round()
	r.report()
	r.wantLive(srv1, shop, 20003)
	r.wantStatus(srv1, docs, StatusError)
	// Neither does one that can't be removed.
	r.cf.Fail("name.exact="+shop, 1000, 500)
	r.save(srv1, appA, to(blog, 20001), to("new.example.com", 20004))
	r.round()
	r.report()
	if p := r.wantStatus(srv1, shop, StatusRemoving); p.Error == "" || len(r.named(shop)) != 1 {
		t.Errorf("publication %+v, records %+v", p, r.named(shop))
	}
	if _, ok := r.claims(org1)[docs]; ok {
		t.Error("nothing was made for it, and it is still there")
	}
	r.wantLive(srv1, "new.example.com", 20004)
}

func TestLostDomainIsAnError(t *testing.T) {
	r := published(t)
	r.cf.RemoveZone("example.com")
	r.must(r.uc.RefreshZones(r.ctx(), org1))
	r.settle()
	if p := r.wantStatus(srv1, blog, StatusError); !strings.Contains(p.Error, "not on a connected domain") {
		t.Errorf("error %q", p.Error)
	}
}

func TestDowngradedAgentLosesRoutes(t *testing.T) {
	r := published(t)
	r.features.off = true
	r.agents[srv1].setOffline(true) // it sends no tunnel.state
	r.pass(time.Hour)
	r.must(r.uc.Retry(r.ctx(), org1, srv1))
	r.look()
	wantLog(t, r.take(), "write config")
	id := r.tunnelRow(srv1).TunnelID
	if got := r.cf.Config(id); len(got) != 1 {
		t.Errorf("config %+v", got)
	}
	if len(r.named(blog)) != 1 || r.claims(org1)[blog].State != model.HostnameActive {
		t.Error("the record or the claim went")
	}
	if got := r.tunnelRow(srv1).Error; !strings.Contains(strings.ToLower(got), "update the server's agent") {
		t.Errorf("error %q", got)
	}
	n := r.asked()
	for range 30 {
		r.round()
	}
	if r.asked() != n || len(r.take()) != 0 {
		t.Error("it keeps trying")
	}
	// Updated: the same report as before brings the routes back.
	r.features.off = false
	r.agents[srv1].setOffline(false)
	r.round()
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

func TestOfflineAgentPublishesLater(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	r.agents[srv1].setOffline(true)
	r.pass(10 * time.Minute)
	for range 30 {
		r.look()
		r.pass(time.Minute)
	}
	wantLog(t, r.take(), "create tunnel", "write config", "create record")
	r.wantStatus(srv1, blog, StatusOffline)
	// Back, with the report it had: live within the minute.
	r.agents[srv1].setOffline(false)
	r.round()
	r.report()
	r.wantLive(srv1, blog, 20001)

	// One that went away a moment ago is tried, and tried again.
	r = newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	r.agents[srv1].setOffline(true)
	r.look()
	if row := r.tunnelRow(srv1); !strings.Contains(row.Error, "not connected") || row.NextAt == nil {
		t.Errorf("row %+v", row)
	}
	r.agents[srv1].setOffline(false)
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

func TestUnmanagedConnectorGetsItsTokenAgain(t *testing.T) {
	for _, container := range []bool{true, false} {
		r := published(t)
		a := r.agents[srv1]
		a.lose(container)
		r.settle()
		r.wantLive(srv1, blog, 20001)
		if sets := a.seen(); len(sets) < 2 || sets[1].Token == "" {
			t.Errorf("sent %+v", sets)
		}
		if got := a.holds(); !slices.Equal(got, []int{20001}) {
			t.Errorf("held %v", got)
		}
	}
}

// After a lost state the agent takes an acknowledgement and the connector's
// configuration as the truth about every port: the routes come first.
func TestRoutesComeBeforeTheAgent(t *testing.T) {
	for _, container := range []bool{true, false} {
		r := published(t)
		r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
		r.settle()
		r.take()
		a := r.agents[srv1]
		a.lose(container)
		r.save(srv1, appA, to(blog, 20001)) // 20002 is only in the old configuration
		r.cf.Fail("/configurations", 1, 500)
		n := len(a.seen())
		r.round()
		for _, s := range a.seen()[n:] {
			t.Errorf("sent %+v without the routes", s)
		}
		r.settle()
		wantLog(t, r.take(), "delete record", "write config", "write config", "run connector", "ack")
		r.wantLive(srv1, blog, 20001)
		if got := a.holds(); !slices.Equal(got, []int{20001}) {
			t.Errorf("held %v", got)
		}
	}
}

// A connector is not started, nor a port acknowledged, on a configuration
// that could not be written.
func TestNoAcknowledgementWithoutTheConfig(t *testing.T) {
	r := published(t)
	r.edit(srv1, appA, to(blog, 20009))
	r.cf.Fail("PUT ", 3, 500)
	for range 3 {
		r.round()
		if r.agents[srv1].ack != (command.TunnelAck{}) {
			t.Fatal("acknowledged")
		}
		r.pass(5 * time.Minute)
	}
	r.settle()
	r.wantLive(srv1, blog, 20009)
	if got := r.agents[srv1].holds(); !slices.Equal(got, []int{20009}) {
		t.Errorf("held %v", got)
	}
}

// Taken out by hand within the claim's grace: the claim keeps its old port,
// which another app may get as soon as it is acknowledged.
func TestFreedPortIsNotRouted(t *testing.T) {
	r := published(t)
	a := r.agents[srv1]
	r.save(srv1, appA, to(blog, 20001))
	r.edit(srv1, appA)
	r.round()
	r.round()
	if got := r.cf.Config(r.tunnelRow(srv1).TunnelID); len(got) != 1 {
		t.Errorf("config %+v", got)
	}
	if got := a.holds(); !slices.Equal(got, []int{20001}) || len(r.claims(org1)) != 1 {
		t.Errorf("held %v, claims %v", got, r.claims(org1))
	}
	// Put back: it is live again.
	r.edit(srv1, appA, to(blog, 20001))
	r.settle()
	r.wantLive(srv1, blog, 20001)
	// Out for good: it goes once the grace is over.
	r.edit(srv1, appA)
	for range 20 {
		r.round()
	}
	r.settle()
	r.wantNothing()
	if len(a.holds()) != 0 {
		t.Errorf("held %v", a.holds())
	}
}

// An app that can't be read keeps its site and its port, also when the agent
// lost its state on top.
func TestUnreadableAppStaysPublished(t *testing.T) {
	for _, container := range []bool{true, false} {
		r := published(t)
		r.agents[srv1].setUnreadable(appA, true)
		for range 30 {
			r.round()
		}
		r.wantLive(srv1, blog, 20001)
		r.agents[srv1].lose(container)
		for range 30 {
			r.round()
		}
		r.report()
		r.wantLive(srv1, blog, 20001)
		if got := r.agents[srv1].holds(); !slices.Equal(got, []int{20001}) {
			t.Errorf("container %v: held %v", container, got)
		}
	}
}

func TestDisconnectRemovesEverything(t *testing.T) {
	r := published(t)
	check := r.foreign()
	r.save(srv3, appB, to(shop, 20002))
	r.settle()
	r.wantLive(srv3, shop, 20002)
	r.agents[srv3].setOffline(true)
	if _, err := r.uc.Disconnect(r.ctx(), org1, false); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.wantNothing()
	check()
	if c, err := r.uc.connection(r.ctx(), org1); c != nil || err != nil {
		t.Errorf("connection %+v, %v", c, err)
	}
	r.wantStatus(srv1, blog, StatusDisconnected)
	r.wantStatus(srv3, shop, StatusDisconnected)
	if r.agents[srv1].connector() != "" || r.agents[srv3].connector() == "" {
		t.Error("connectors")
	}
	r.agents[srv3].setOffline(false)
	r.settle()
	if r.agents[srv3].connector() != "" {
		t.Error("the connector of the server that was offline still runs")
	}
	for _, h := range r.claims(org1) {
		if h.RecordID != "" || h.CreateID != "" || h.State == model.HostnameActive {
			t.Errorf("claim %+v", h)
		}
	}
	// Connected again, everything comes back.
	if _, err := r.uc.Connect(r.ctx(), org1, r.cf.Token, ""); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.wantLive(srv1, blog, 20001)
	r.wantLive(srv3, shop, 20002)
}

// The account is disconnected at each request and each write of a first
// publish: whatever that pass made is removed, and it makes nothing more
// once it could have known.
func TestDisconnectDuringPass(t *testing.T) {
	for _, step := range []string{"lease", "create id", "create", "record id"} {
		t.Run(step, func(t *testing.T) {
			r := newRig(t)
			r.connect()
			check := r.foreign()
			r.save(srv1, appA, to(blog, 20001))
			r.report()
			d := r.deps
			hooked := &hookedRepo{CloudflareRepository: r.deps.Repo}
			d.Repo = hooked
			r.start(d)
			disconnect := func() {
				r.onCloudflare(nil)
				hooked.after = nil
				if _, err := r.uc.Disconnect(context.Background(), org1, false); err != nil {
					t.Error(err)
				}
			}
			switch step {
			case "lease":
				hooked.after = map[string]func(){"Acquire": disconnect}
			case "create id":
				hooked.after = map[string]func(){"SetTunnelIDs": disconnect}
			case "record id":
				hooked.after = map[string]func(){"SetHostname": disconnect}
			case "create":
				r.onCloudflare(func(method, path string) {
					if method == "POST" {
						disconnect()
					}
				})
			}
			r.look()
			if hooked.after != nil {
				t.Fatal("not reached")
			}
			did := r.take()
			if made := slices.Contains(did, "create tunnel"); made != (step == "create" || step == "record id") {
				t.Errorf("did %q", did)
			}
			if slices.Contains(did, "create record") {
				t.Errorf("did %q", did)
			}
			r.settle()
			r.wantNothing()
			check()
			if c, err := r.uc.connection(r.ctx(), org1); c != nil || err != nil {
				t.Errorf("connection %+v, %v", c, err)
			}
			if r.agents[srv1].connector() != "" {
				t.Error("the connector still runs")
			}
			r.wantStatus(srv1, blog, StatusDisconnected)
		})
	}
}

func TestForcedDisconnectKeepsClaims(t *testing.T) {
	r := published(t)
	r.cf.Revoke()
	r.connState(model.CloudflareConnUnauthorized)
	left, err := r.uc.Disconnect(r.ctx(), org1, true)
	if err != nil || len(left) != 2 {
		t.Fatalf("left %q, %v", left, err)
	}
	r.take()
	n := r.asked()
	r.settle()
	wantLog(t, r.take(), "remove connector")
	if r.asked() != n {
		t.Error("Cloudflare was asked")
	}
	if h := r.claims(org1)[blog]; h.Hostname == "" || h.RecordID != "" || r.agents[srv1].connector() != "" {
		t.Errorf("claim %+v, connector %q", h, r.agents[srv1].connector())
	}
	// Unpublished without an account: the claim goes.
	r.save(srv1, appA)
	r.settle()
	if len(r.claims(org1)) != 0 || len(r.agents[srv1].holds()) != 0 {
		t.Errorf("claims %v, held %v", r.claims(org1), r.agents[srv1].holds())
	}
}

func TestReconnectWaitsForReport(t *testing.T) {
	r := published(t)
	if _, err := r.uc.Disconnect(r.ctx(), org1, false); err != nil {
		t.Fatal(err)
	}
	r.look()
	r.pass(time.Minute)
	r.look()
	r.wantNothing()
	r.edit(srv1, appA, to(blog, 20005)) // the port changed meanwhile
	if _, err := r.uc.Connect(r.ctx(), org1, r.cf.Token, ""); err != nil {
		t.Fatal(err)
	}
	r.take()
	r.look()
	wantLog(t, r.take())
	r.settle()
	r.wantLive(srv1, blog, 20005)
}

func TestRemovedServerIsCleaned(t *testing.T) {
	r := published(t)
	check := r.foreign()
	r.removeServer(srv1)
	n := len(r.agents[srv1].seen())
	r.settle()
	r.wantNothing()
	check()
	if len(r.claims(org1)) != 0 || r.tunnelRow(srv1).OrgID != "" || len(r.agents[srv1].seen()) != n {
		t.Errorf("claims %v, row %+v", r.claims(org1), r.tunnelRow(srv1))
	}
}

func TestDailyReadBack(t *testing.T) {
	r := published(t)
	n := r.asked()
	r.pass(23 * time.Hour)
	r.round()
	if r.asked() != n {
		t.Error("read before the day was over")
	}
	r.cf.RemoveRecord("example.com", r.named(blog)[0].ID)
	id := r.tunnelRow(srv1).TunnelID
	r.must(r.api.PutConfig(r.ctx(), r.cf.Token, r.cf.AccountID, id, nil))
	r.take()
	r.pass(2 * time.Hour)
	r.settle()
	wantLog(t, r.take(), "write config", "create record")
	r.wantLive(srv1, blog, 20001)
	n = r.asked()
	r.round()
	if r.asked() != n {
		t.Error("read twice")
	}

	// Changed by hand: left as it is, and shown.
	r.cf.EditRecord("example.com", r.named(blog)[0].ID, func(rec *model.DNSRecord) { rec.Content = "example.org" })
	theirs := r.named(blog)
	r.pass(25 * time.Hour)
	r.settle()
	wantLog(t, r.take())
	if p := r.wantStatus(srv1, blog, StatusConflict); !slices.Equal(p.Conflict, theirs) {
		t.Errorf("conflict %+v", p.Conflict)
	}
	r.must(r.uc.Replace(r.ctx(), org1, srv1, blog, theirs))
	r.settle()
	r.wantLive(srv1, blog, 20001)

	// The tunnel deleted by hand: a new one, and the records follow it.
	r.must(r.api.DeleteTunnel(r.ctx(), r.cf.Token, r.cf.AccountID, id))
	r.pass(25 * time.Hour)
	r.round()
	r.settle()
	r.wantLive(srv1, blog, 20001)
	if len(r.ours()) != 1 || r.tunnelRow(srv1).TunnelID == id {
		t.Errorf("tunnels %+v", r.ours())
	}
}

func TestServerWithoutKeyGetsNoToken(t *testing.T) {
	r := newRig(t)
	r.connect()
	if _, err := r.d.SQL.Exec(`DELETE FROM server_capabilities`); err != nil {
		t.Fatal(err)
	}
	r.save(srv1, appA, to(blog, 20001))
	r.round()
	if row := r.tunnelRow(srv1); !strings.Contains(row.Error, "key") || len(r.agents[srv1].seen()) != 0 {
		t.Errorf("row %+v, sent %+v", row, r.agents[srv1].seen())
	}
}

// Disconnect relies on it: it either is seen by the pass or sees the lease.
func TestLeaseComesBeforeTheConnection(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.save(srv1, appA, to(blog, 20001))
	r.report()
	c := &cut{at: -1}
	r.start(r.under(c))
	r.look()
	lease, conn := slices.Index(c.names, "Acquire"), slices.Index(c.names, "GetConnection")
	if lease < 0 || conn < lease {
		t.Errorf("calls %q", c.names)
	}
}

// The process ends after the last pass of a disconnect, before the connection
// is deleted: the sweep of the next one does it.
func TestSweepEndsDisconnect(t *testing.T) {
	r := published(t)
	if _, err := r.uc.Disconnect(r.ctx(), org1, false); err != nil {
		t.Fatal(err)
	}
	r.report()
	c := &cut{at: -1}
	d := r.under(c)
	d.Repo = &hookedRepo{CloudflareRepository: d.Repo, after: map[string]func(){"Finish": func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.dead = true
	}}}
	r.start(d)
	r.look()
	if c.alive() || r.due(srv1) || r.conn().State != model.CloudflareConnDisconnecting {
		t.Fatalf("alive %v, due %v, connection %+v", c.alive(), r.due(srv1), r.conn())
	}
	r.start(r.deps)
	r.run()
	eventually(t, "deleted", func() bool {
		conn, err := r.uc.connection(r.ctx(), org1)
		return conn == nil && err == nil
	})
	r.wantNothing()
}

// An agent that lost its state and never gets the connector up is not sent
// the token twice a minute for ever.
func TestConnectorThatNeverRunsIsRetriedLessOften(t *testing.T) {
	r := published(t)
	a := r.agents[srv1]
	a.setUnreadable(appA, true)
	a.lose(false)
	r.report()
	a.setOffline(true) // no report ever says that it runs
	n := len(a.seen())
	r.must(r.repo.Bump(r.ctx(), srv1))
	var waits []time.Duration
	for range 3 {
		a.setOffline(false)
		r.look()
		a.setOffline(true)
		next := r.tunnelRow(srv1).NextAt
		if next == nil {
			t.Fatal("nobody looks again")
		}
		waits = append(waits, next.Sub(r.clock()))
		r.pass(next.Sub(r.clock()))
	}
	if want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}; !slices.Equal(waits, want) || len(a.seen()) != n+3 {
		t.Errorf("waits %v, %d commands", waits, len(a.seen())-n)
	}
}

// While Winterflow looks for a record whose create was not answered, the user
// makes one alike: it has not our create id, so it is theirs.
func TestRecordLikeALostOneIsTheUsers(t *testing.T) {
	r := published(t)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.cf.Fail("POST /zones", 1, 500)
	r.round()
	if h := r.claims(org1)[shop]; h.CreateID == "" || h.RecordID != "" {
		t.Fatalf("claim %+v", h)
	}
	theirs := r.cf.AddRecord("example.com", model.DNSRecord{Type: "CNAME", Name: shop, Proxied: true,
		Content: r.tunnelRow(srv1).TunnelID + ".cfargotunnel.com", Comment: "Managed by Winterflow (0011223344556677)"})
	r.settle()
	r.wantStatus(srv1, shop, StatusConflict)
	r.save(srv1, appA, to(blog, 20001))
	r.settle()
	if _, ok := r.claims(org1)[shop]; ok || !slices.Equal(r.named(shop), []model.DNSRecord{theirs}) {
		t.Errorf("claim %v, records %+v", ok, r.named(shop))
	}
}

// The routes were written, but nobody knows: going back to the ones before is
// a change.
func TestUnknownConfigIsWrittenAgain(t *testing.T) {
	r := published(t)
	r.edit(srv1, appA, to(blog, 20009))
	r.onCloudflare(func(method, path string) {
		if method == "PUT" {
			r.onCloudflare(nil)
			r.cf.DropAnswer("PUT ", 1)
			r.cf.Fail("GET ", 1, 500)
		}
	})
	r.round()
	id := r.tunnelRow(srv1).TunnelID
	if got := rulePorts(r.cf.Config(id)); !slices.Equal(got, []int{20009}) || r.tunnelRow(srv1).Error == "" {
		t.Fatalf("routed %v, row %+v", got, r.tunnelRow(srv1))
	}
	r.edit(srv1, appA, to(blog, 20001))
	r.settle()
	r.wantLive(srv1, blog, 20001)
}

// A hostname that is still routed keeps its claim.
func TestClaimStaysUntilItsRouteIsGone(t *testing.T) {
	r := published(t)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.settle()
	r.cf.Fail("PUT ", 1, 500)
	r.save(srv1, appA, to(blog, 20001))
	r.round()
	if h, ok := r.claims(org1)[shop]; !ok || !h.Removing {
		t.Errorf("claim %+v, %v", h, ok)
	}
	r.settle()
	if _, ok := r.claims(org1)[shop]; ok {
		t.Error("shop is still there")
	}
}

// The claim goes while its record is being made: nobody would remove that.
func TestRecordOfAVanishedClaimIsRemoved(t *testing.T) {
	r := published(t)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.onCloudflare(func(method, path string) {
		if method == "POST" && whatOf(path) == "record" {
			r.onCloudflare(nil)
			if _, err := r.d.SQL.Exec(`DELETE FROM cloudflare_hostnames WHERE hostname = '` + shop + `'`); err != nil {
				t.Error(err)
			}
		}
	})
	r.round()
	if got := r.named(shop); len(got) != 0 {
		t.Errorf("records %+v", got)
	}
}

// The pass that removed the last of a disconnected account ends it itself.
func TestDisconnectEndsWithItsPass(t *testing.T) {
	r := published(t)
	if _, err := r.uc.Disconnect(r.ctx(), org1, false); err != nil {
		t.Fatal(err)
	}
	r.w.look(context.Background()) // no sweep
	r.w.wait()
	if c, err := r.uc.connection(r.ctx(), org1); c != nil || err != nil {
		t.Errorf("connection %+v, %v", c, err)
	}
}

func TestMayAck(t *testing.T) {
	const ours, running, unmanaged = "t1", command.TunnelContainerRunning, command.TunnelContainerUnmanaged
	claim := func(port int) []model.CloudflareHostname {
		return []model.CloudflareHostname{{Hostname: blog, AppID: appA, Port: port}}
	}
	named, without := publishes(appA, to(blog, 20001)), publishes(appA)
	for _, tt := range []struct {
		name      string
		tunnel    string // the server's
		reported  string
		container string
		held      []int
		apps      []command.TunnelApp
		claims    []model.CloudflareHostname
		given     bool
		unwritten bool
		want      bool
	}{
		{name: "nothing held", tunnel: ours, reported: ours, container: running},
		{name: "a free port", tunnel: ours, reported: ours, container: running, held: []int{20005}, want: true},
		{name: "routes not written", tunnel: ours, reported: ours, container: running, held: []int{20005}, unwritten: true},
		{name: "no tunnel", held: []int{20005}, want: true},
		{name: "a stray connector", reported: "t0", container: running, held: []int{20005}},
		{name: "a stray connector, replaced", tunnel: ours, reported: "t0", container: running, held: []int{20005}, given: true, want: true},
		{name: "the app has it", tunnel: ours, reported: ours, container: running, held: []int{20005}, apps: []command.TunnelApp{named}, claims: claim(20001), want: true},
		{name: "a claim keeps the port", tunnel: ours, reported: ours, container: running, held: []int{20001}, apps: []command.TunnelApp{without}, claims: claim(20001)},
		{name: "a claim of an unreadable app keeps it", tunnel: ours, reported: ours, container: running, held: []int{20001}, claims: claim(20001)},
		{name: "a claim keeps another", tunnel: ours, reported: ours, container: running, held: []int{20005}, apps: []command.TunnelApp{without}, claims: claim(20001), want: true},
		{name: "every port, runs", tunnel: ours, reported: ours, container: running, held: []int{0}, want: true},
		{name: "every port, unmanaged", tunnel: ours, reported: ours, container: unmanaged, held: []int{0}},
		{name: "every port, nothing runs", tunnel: ours, held: []int{0}},
		{name: "every port, just given", tunnel: ours, reported: ours, container: unmanaged, held: []int{0}, given: true, want: true},
		{name: "every port, no tunnel", held: []int{0}, want: true},
		{name: "every port, a claim out of its app", tunnel: ours, reported: ours, container: running, held: []int{0}, apps: []command.TunnelApp{without}, claims: claim(20001)},
		{name: "every port, unreadable app, just given", tunnel: ours, reported: ours, container: unmanaged, held: []int{0}, claims: claim(20001), given: true},
		{name: "every port, unreadable app, runs", tunnel: ours, reported: ours, container: running, held: []int{0}, claims: claim(20001), want: true},
		{name: "every port, unreadable app, no tunnel", held: []int{0}, claims: claim(20001)},
	} {
		p := &pass{knows: true, conn: &model.CloudflareConnection{State: model.CloudflareConnActive,
			Zones: []model.CloudflareZone{{ID: "z", Name: "example.com", Status: "active"}}}}
		p.t.TunnelID, p.claims = tt.tunnel, tt.claims
		p.st = command.TunnelState{TunnelID: tt.reported, Container: tt.container, Held: tt.held, Apps: tt.apps}
		if !tt.unwritten {
			p.t.ConfigHash = p.hash(p.rules())
		}
		if got := p.mayAck(tt.given); got != tt.want {
			t.Errorf("%s: %v", tt.name, got)
		}
	}
}

// The renewals end before the lease is given back: one that comes later finds
// no lease, and must not cut off what the pass does last.
func TestPassEndsAfterItsLease(t *testing.T) {
	r := published(t)
	d := r.deps
	d.Timing = Timing{Renew: time.Millisecond}
	d.Repo = &hookedRepo{CloudflareRepository: r.deps.Repo, after: map[string]func(){
		"Finish": func() { time.Sleep(100 * time.Millisecond) },
	}}
	r.start(d)
	if _, err := r.uc.Disconnect(r.ctx(), org1, false); err != nil {
		t.Fatal(err)
	}
	r.w.look(context.Background()) // no sweep
	r.w.wait()
	if c, err := r.uc.connection(r.ctx(), org1); c != nil || err != nil {
		t.Errorf("connection %+v, %v", c, err)
	}
}

// A token refused in a pass that began before the disconnect does not end the
// disconnect.
func TestRefusedWhileDisconnectBegins(t *testing.T) {
	r := published(t)
	r.save(srv1, appA, to(blog, 20001), to(shop, 20002))
	r.report()
	reached := false
	r.onCloudflare(func(string, string) {
		if reached {
			return
		}
		reached = true
		r.cf.RevokeAs(401, 1000)
		if _, err := r.uc.Disconnect(context.Background(), org1, false); err != nil {
			t.Error(err)
		}
	})
	r.look()
	if c := r.conn(); !reached || c.State != model.CloudflareConnDisconnecting || c.Error == "" {
		t.Errorf("reached %v, connection %+v", reached, c)
	}
	if !r.due(srv1) {
		t.Error("nothing goes on with the disconnect")
	}
}

// A server that left the cloud loses what Winterflow made for it at
// Cloudflare, as a deleted one does, and nothing makes it again: neither a
// late report nor a save. What was published stays readable.
func TestDisconnectedServerLosesItsTunnel(t *testing.T) {
	r := published(t)
	check := r.foreign()
	r.disconnectServer(srv1)
	n := len(r.agents[srv1].seen())
	r.settle()
	r.wantNothing()
	check()
	if len(r.claims(org1)) != 0 || r.tunnelRow(srv1).OrgID != "" || len(r.agents[srv1].seen()) != n {
		t.Errorf("claims %v, row %+v", r.claims(org1), r.tunnelRow(srv1))
	}

	r.uc.OnState(r.ctx(), srv1, command.TunnelState{Epoch: 9, Seq: 9, Apps: []command.TunnelApp{{AppID: appA, Routes: []command.TunnelRoute{to(blog, 20001)}}}})
	for name, err := range map[string]error{
		"check":   r.uc.CheckTunnel(r.ctx(), srv1, appA, []string{blog}),
		"claim":   r.uc.ClaimTunnel(r.ctx(), srv1, appA, []string{blog}),
		"retry":   r.uc.Retry(r.ctx(), org1, srv1),
		"publish": r.uc.Publish(r.ctx(), org1, srv1, appA, blog),
	} {
		if !errors.Is(err, model.ErrServerDisconnected) {
			t.Errorf("%s = %v", name, err)
		}
	}
	// A claim that passed its check before the server left.
	if _, err := r.repo.Claim(r.ctx(), model.CloudflareHostname{OrgID: org1, Hostname: blog, ServerID: srv1, AppID: appA}, r.clock()); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("a late claim = %v", err)
	}
	r.settle()
	r.wantNothing()
	if r.tunnelRow(srv1).OrgID != "" {
		t.Errorf("a tunnel row came back: %+v", r.tunnelRow(srv1))
	}
	if v, err := r.uc.Publications(r.ctx(), org1, srv1, ""); err != nil || len(v.Publications) != 0 {
		t.Errorf("publications = %+v, %v", v, err)
	}
}
