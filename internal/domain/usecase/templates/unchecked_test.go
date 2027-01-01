package templates_test

import (
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/usecase/templates"
	"winterflow/internal/infra/db/dbtest"
)

// The saves of an instance are the API's own: nobody edited a copy of the app,
// so the agent is told not to ask what they were based on.
func TestInstanceSavesAreUnchecked(t *testing.T) {
	f := newFixture(t, nil)
	ctx := dbtest.Ctx(t)
	sent := func(what string) {
		t.Helper()
		req := f.disp.last(t).Payload.(command.SaveAppRequest)
		if !req.Unchecked || req.Create || req.Base != "" || req.SaveID != "" || req.After != nil {
			t.Fatalf("%s sent unchecked %t, create %t, base %q, save_id %q, after %v",
				what, req.Unchecked, req.Create, req.Base, req.SaveID, req.After)
		}
	}
	pendingInstance(t, f)
	sent("a create")
	pendingInstance(t, f)
	sent("a create's retry")
	f.disp.reply(t, port.CommandResult{Success: true})

	if _, err := f.uc.UpdateInstance(ctx, "u1", org1, templates.UpdateInput{ServerID: srv1, Key: "k1", Values: map[string]string{"VERSION": "2"}}); err != nil {
		t.Fatal(err)
	}
	sent("an update")
	if _, err := f.uc.SaveTemplate(ctx, "u1", org1, templates.SaveInput{ID: f.tpl.ID, Name: "shop", Body: body(), BaseRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.uc.UpdateInstance(ctx, "u1", org1, templates.UpdateInput{ServerID: srv1, Key: "k1", Revision: 2}); err != nil {
		t.Fatal(err)
	}
	sent("an upgrade")
	if _, err := f.uc.UnlinkInstance(ctx, "u1", org1, srv1, "k1"); err != nil {
		t.Fatal(err)
	}
	sent("an unlink")
}
