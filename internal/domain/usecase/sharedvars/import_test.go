package sharedvars_test

import (
	"errors"
	"reflect"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/db/dbtest"
)

// sentTo is what the next vars.sync to a server holds.
func sentTo(t *testing.T, e *env, serverID string) command.SyncVarsRequest {
	t.Helper()
	if err := e.uc.Sync(dbtest.Ctx(t), serverID); err != nil {
		t.Fatal(err)
	}
	return e.disp.lastTo(t, command.TypeVarsSync, serverID).Payload.(command.SyncVarsRequest)
}

// Each scope becomes what the snapshot says, and nothing moves between them.
func TestImportKeepsScopes(t *testing.T) {
	e := newEnv(t)
	ctx := dbtest.Ctx(t)
	save := func(server string, in sharedvars.SaveInput) sharedvars.VariableView {
		t.Helper()
		var v sharedvars.VariableView
		var err error
		if server == "" {
			v, err = e.uc.SaveOrg(ctx, "u1", org2, in)
		} else {
			v, err = e.uc.SaveServer(ctx, "u1", server, in)
		}
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	kept := save("", sharedvars.SaveInput{Name: "HOST", Value: ptr("old"), Description: "the relay"})
	save("", sharedvars.SaveInput{Name: "GONE", Value: ptr("x")})
	save("", sharedvars.SaveInput{Name: "PASS", IsSecret: true, Ciphertexts: map[string]string{srvX: "old-ct"}})
	save("", sharedvars.SaveInput{Name: "LOST", IsSecret: true, Ciphertexts: map[string]string{srvX: "older-ct"}})
	save("", sharedvars.SaveInput{Name: "KIND", Value: ptr("plain")})
	save(srvX, sharedvars.SaveInput{Name: "HOST", Value: ptr("own")})
	save(srvX, sharedvars.SaveInput{Name: "OWN_GONE", IsSecret: true, Ciphertexts: map[string]string{srvX: "c"}})
	if _, err := e.uc.SaveOrg(ctx, "u1", org1, sharedvars.SaveInput{Name: "HOST", Value: ptr("another org's")}); err != nil {
		t.Fatal(err)
	}
	syncs := len(e.disp.of(command.TypeVarsSync))

	in := command.SyncVarsRequest{
		Revision: 40, ServerID: srvX, ServerName: "foreign", OrgID: org2,
		Org: []command.SharedVar{
			{Name: "HOST", Value: "new"},
			{Name: "KIND", IsSecret: true, Ciphertext: "kind-ct"},
			{Name: "LOST", IsSecret: true}, // nobody encrypted it for this server
			{Name: "PASS", IsSecret: true, Ciphertext: "new-ct"},
		},
		Server: []command.SharedVar{{Name: "PASS", Value: "the server's"}, {Name: "TOKEN", IsSecret: true, Ciphertext: "token-ct"}},
	}
	if newer, err := e.uc.Newer(ctx, srvX, in); err != nil || !newer {
		t.Fatalf("newer: %v, %v", newer, err)
	}
	for range 2 { // again, it changes nothing
		if err := e.uc.Import(ctx, org2, srvX, in); err != nil {
			t.Fatal(err)
		}
		if got := len(e.disp.of(command.TypeVarsSync)); got != syncs {
			t.Errorf("%d syncs, were %d: importing sends nothing", got, syncs)
		}
		if newer, err := e.uc.Newer(ctx, srvX, in); err != nil || newer {
			t.Errorf("after the import: newer %v, %v", newer, err)
		}
	}
	if got := sentTo(t, e, srvX); !reflect.DeepEqual(got, in) {
		t.Errorf("sent afterwards:\n%+v\nwant\n%+v", got, in)
	}
	if v, err := e.repo.Get(ctx, kept.ID); err != nil || v.Value != "new" || v.Description != "the relay" {
		t.Errorf("HOST = %+v, %v; want the same one with its description", v, err)
	}
	if got := sentTo(t, e, srvA); !reflect.DeepEqual(got.Org, []command.SharedVar{{Name: "HOST", Value: "another org's"}}) {
		t.Errorf("the other organization has %+v", got.Org)
	}
}

func TestImportRefuses(t *testing.T) {
	e := newEnv(t)
	ctx := dbtest.Ctx(t)
	if _, err := e.uc.SaveOrg(ctx, "u1", org2, sharedvars.SaveInput{Name: "HOST", Value: ptr("x")}); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		org string
		in  command.SyncVarsRequest
	}{
		"another server's":     {org2, command.SyncVarsRequest{Revision: 9, ServerID: srvA}},
		"nobody's":             {org2, command.SyncVarsRequest{Revision: 9}},
		"another org":          {org1, command.SyncVarsRequest{Revision: 9, ServerID: srvX}},
		"a name that can't be": {org2, command.SyncVarsRequest{Revision: 9, ServerID: srvX, Org: []command.SharedVar{{Name: "WF_ORG_ID"}}}},
	} {
		if err := e.uc.Import(ctx, tt.org, srvX, tt.in); err == nil {
			t.Errorf("%s: imported", name)
		}
	}
	if got := sentTo(t, e, srvX); got.Revision != 1 || len(got.Org) != 1 {
		t.Errorf("changed: %+v", got)
	}
}

// Which of the two sets is newer.
func TestNewer(t *testing.T) {
	e := newEnv(t)
	ctx := dbtest.Ctx(t)
	if _, err := e.uc.SaveOrg(ctx, "u1", org2, sharedvars.SaveInput{Name: "HOST", Value: ptr("x")}); err != nil {
		t.Fatal(err)
	}
	pass, err := e.uc.SaveServer(ctx, "u1", srvX, sharedvars.SaveInput{Name: "PASS", IsSecret: true, Ciphertexts: map[string]string{srvX: "ct"}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(what string, want bool, change func(*command.SyncVarsRequest)) {
		t.Helper()
		in := command.SyncVarsRequest{Revision: 2, ServerID: srvX, Org: []command.SharedVar{{Name: "HOST", Value: "x"}},
			Server: []command.SharedVar{{Name: "PASS", IsSecret: true, Ciphertext: "ct"}}}
		change(&in)
		if got, err := e.uc.Newer(ctx, srvX, in); err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", what, got, err, want)
		}
	}
	check("the same", false, func(*command.SyncVarsRequest) {})
	check("another name of the server", false, func(in *command.SyncVarsRequest) { in.ServerName = "renamed" })
	check("higher", true, func(in *command.SyncVarsRequest) { in.Revision = 3 })
	check("lower, other contents", false, func(in *command.SyncVarsRequest) { in.Revision, in.Org = 1, nil })
	check("another value", true, func(in *command.SyncVarsRequest) { in.Org[0].Value = "y" })
	check("one less", true, func(in *command.SyncVarsRequest) { in.Org = nil })
	check("another scope", true, func(in *command.SyncVarsRequest) { in.Org, in.Server = in.Server, in.Org })
	check("another ciphertext", true, func(in *command.SyncVarsRequest) { in.Server[0].Ciphertext = "ct-2" })
	check("another server's", false, func(in *command.SyncVarsRequest) { in.Revision, in.ServerID = 9, srvA })
	// The agent said that it can't decrypt this one, so the database dropped it
	// without a new revision. Taken again, it would come and go at every start.
	if err := e.repo.DropCiphertexts(ctx, srvX, []string{pass.ID}); err != nil {
		t.Fatal(err)
	}
	check("a secret that was dropped", false, func(*command.SyncVarsRequest) {})
	gone := dbtest.ID(99)
	if _, err := e.uc.Newer(ctx, gone, command.SyncVarsRequest{ServerID: gone}); !errors.Is(err, model.ErrServerNotFound) {
		t.Errorf("a server that isn't there: %v", err)
	}
}

// Of a secret of the organization only this server's ciphertext is taken, and
// a value that came from elsewhere names nobody who changed it.
func TestImportOfASharedSecret(t *testing.T) {
	e := newEnv(t)
	ctx := dbtest.Ctx(t)
	save := func(name string) sharedvars.VariableView {
		v, err := e.uc.SaveOrg(ctx, "u1", org1, sharedvars.SaveInput{Name: name, IsSecret: true, Ciphertexts: map[string]string{srvA: "A-" + name, srvB: "B-" + name}})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	same, other := save("SAME"), save("OTHER")
	if err := e.uc.Import(ctx, org1, srvA, command.SyncVarsRequest{Revision: 9, ServerID: srvA, Org: []command.SharedVar{
		{Name: "OTHER", IsSecret: true, Ciphertext: "new"}, {Name: "SAME", IsSecret: true, Ciphertext: "A-SAME"}}}); err != nil {
		t.Fatal(err)
	}
	a, _ := e.repo.CiphertextsForServer(ctx, srvA)
	b, _ := e.repo.CiphertextsForServer(ctx, srvB)
	if a[same.ID] != "A-SAME" || a[other.ID] != "new" || b[same.ID] != "B-SAME" || b[other.ID] != "B-OTHER" {
		t.Errorf("this server has %v, the other one %v", a, b)
	}
	for id, by := range map[string]string{same.ID: "u1", other.ID: ""} {
		if v, err := e.repo.Get(ctx, id); err != nil || v.UpdatedBy != by {
			t.Errorf("%s was changed by %q, %v; want %q", v.Name, v.UpdatedBy, err, by)
		}
	}
}
