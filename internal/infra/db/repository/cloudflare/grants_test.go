package cloudflare

import (
	"errors"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/db/dbtest"
)

func grantIn(org, id string) model.CloudflareGrant {
	return model.CloudflareGrant{ID: id, OrgID: org, UserID: "u1", AccessEncrypted: "a1", RefreshEncrypted: "r1", ExpiresAt: t0.Add(time.Hour), CreatedAt: t0}
}

func connWith(grant string) model.CloudflareConnection {
	return model.CloudflareConnection{OrgID: org1, AccountID: "acc", AccountName: "Example Account", TokenEncrypted: "sealed " + grant,
		GrantID: grant, State: model.CloudflareConnActive, Zones: []model.CloudflareZone{}, ZonesAt: t0}
}

func TestFlowIsTakenOnce(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	f := model.CloudflareOAuthFlow{StateHash: "s1", FlowHash: "f1", OrgID: org1, UserID: "u1", Verifier: "v", ExpiresAt: t0.Add(time.Minute)}
	must(t, r.SaveFlow(ctx, f))
	late := f
	late.StateHash, late.ExpiresAt = "s2", t0
	must(t, r.SaveFlow(ctx, late))
	must(t, r.DeleteExpiredFlows(ctx, t0))
	if _, err := r.TakeFlow(ctx, "s2"); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("an expired flow: %v", err)
	}
	if got, err := r.TakeFlow(ctx, "s1"); err != nil || got != f {
		t.Errorf("TakeFlow = %+v, %v", got, err)
	}
	if _, err := r.TakeFlow(ctx, "s1"); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("again: %v", err)
	}
}

func TestConnectGrant(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	must(t, r.AddGrant(ctx, grantIn(org1, "g1")))
	must(t, r.AddGrant(ctx, grantIn(org2, "g2")))
	for name, c := range map[string]struct {
		grant, user string
		since       time.Time
	}{
		"unknown":              {"nope", "u1", t0.Add(-time.Minute)},
		"another organization": {"g2", "u1", t0.Add(-time.Minute)},
		"another user":         {"g1", "u2", t0.Add(-time.Minute)},
		"too old":              {"g1", "u1", t0},
	} {
		if ok, err := r.ConnectGrant(ctx, connWith(c.grant), c.user, t0, c.since); ok || err != nil {
			t.Errorf("%s: %v, %v", name, ok, err)
		}
	}
	if _, err := r.GetConnection(ctx, org1); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("a refused grant left a connection: %v", err)
	}
	var wg sync.WaitGroup
	var linked [2]bool
	for i := range linked {
		wg.Go(func() {
			var err error
			if linked[i], err = r.ConnectGrant(ctx, connWith("g1"), "u1", t0, t0.Add(-time.Minute)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if linked[0] == linked[1] {
		t.Errorf("linked = %v", linked)
	}
	if c, err := r.GetConnection(ctx, org1); err != nil || c.GrantID != "g1" {
		t.Errorf("connection = %+v, %v", c, err)
	}
	// Connecting with a token lets go of the grant.
	token := connWith("")
	token.TokenEncrypted = "sealed token"
	must(t, r.SaveConnection(ctx, token))
	if c, err := r.GetConnection(ctx, org1); err != nil || c.GrantID != "" {
		t.Errorf("connection = %+v, %v", c, err)
	}
	if ok, err := r.ConnectGrant(ctx, connWith("g1"), "u1", t0, t0.Add(-time.Minute)); ok || err != nil {
		t.Errorf("a used grant: %v, %v", ok, err)
	}
}

func TestRenewGrant(t *testing.T) {
	r, _ := open(t)
	ctx := dbtest.Ctx(t)
	must(t, r.AddGrant(ctx, grantIn(org1, "g1")))
	lease := func(gen int64, owner string, now time.Time, want bool) {
		t.Helper()
		if ok, err := r.LeaseGrant(ctx, "g1", gen, owner, now, now.Add(time.Minute)); ok != want || err != nil {
			t.Fatalf("LeaseGrant(%s) = %v, %v", owner, ok, err)
		}
	}
	renew := func(gen int64, access string, want bool) {
		t.Helper()
		if ok, err := r.RenewGrant(ctx, "g1", gen, access, access, t0.Add(2*time.Hour)); ok != want || err != nil {
			t.Fatalf("RenewGrant(%s) = %v, %v", access, ok, err)
		}
	}
	lease(2, "a", t0, false) // not that generation
	lease(1, "a", t0, true)
	lease(1, "b", t0, false)
	must(t, r.ReleaseGrant(ctx, "g1", "b")) // not its lease
	lease(1, "b", t0, false)
	must(t, r.ReleaseGrant(ctx, "g1", "a"))
	lease(1, "b", t0, true)
	lease(1, "c", t0.Add(time.Minute), true) // b's ran out
	renew(1, "from b, late", true)
	renew(1, "from c", false)
	g, err := r.GetGrant(ctx, "g1")
	if err != nil || g.Gen != 2 || g.AccessEncrypted != "from b, late" || !g.ExpiresAt.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("grant = %+v, %v", g, err)
	}
	lease(2, "d", t0, true) // storing the tokens ended the lease
}

func TestEndGrants(t *testing.T) {
	r, d := open(t)
	ctx := dbtest.Ctx(t)
	for _, id := range []string{"left", "fresh", "used", "replaced", "renewing"} {
		must(t, r.AddGrant(ctx, grantIn(org1, id)))
	}
	dbtest.Exec(t, d, `UPDATE cloudflare_grants SET created_at = '2026-12-23 11:00:00' WHERE grant_id = 'fresh'`)
	for _, id := range []string{"replaced", "used"} {
		if ok, err := r.ConnectGrant(ctx, connWith(id), "u1", t0, t0.Add(-time.Minute)); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	now := t0.Add(time.Hour)
	if ok, err := r.LeaseGrant(ctx, "renewing", 1, "a", now, now.Add(time.Minute)); !ok || err != nil {
		t.Fatal(ok, err)
	}
	ending := func() (ids []string) {
		must(t, r.EndGrants(ctx, now, now.Add(-15*time.Minute)))
		list, err := r.RevokingGrants(ctx)
		must(t, err)
		for _, g := range list {
			ids = append(ids, g.ID)
		}
		return ids
	}
	if got := ending(); len(got) != 2 || got[0] != "left" || got[1] != "replaced" {
		t.Errorf("ending %v", got)
	}
	// One that ends is renewed no more, but a late answer is still stored, and
	// then the grant is not deleted with the tokens of before.
	if ok, err := r.LeaseGrant(ctx, "left", 1, "a", now, now.Add(time.Minute)); ok || err != nil {
		t.Errorf("LeaseGrant = %v, %v", ok, err)
	}
	if ok, err := r.RenewGrant(ctx, "left", 1, "a2", "r2", now); !ok || err != nil {
		t.Errorf("RenewGrant = %v, %v", ok, err)
	}
	if ok, err := r.DeleteGrant(ctx, "left", 1); ok || err != nil {
		t.Errorf("DeleteGrant of before = %v, %v", ok, err)
	}
	if ok, err := r.DeleteGrant(ctx, "left", 2); !ok || err != nil {
		t.Errorf("DeleteGrant = %v, %v", ok, err)
	}
	now = now.Add(time.Minute)
	if got := ending(); len(got) != 2 || got[0] != "replaced" || got[1] != "renewing" {
		t.Errorf("then ending %v", got)
	}
}
