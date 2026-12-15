package app

import (
	"context"
	"testing"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/dbtest"
	apprepo "winterflow/internal/infra/db/repository/app"
	"winterflow/internal/infra/db/repository/appdomain"
)

// A delete addressed to one server whose success names another server's
// app removes nothing of that app: not its row, nor its domain rows.
func TestDeleteCallbackOtherServerRemovesNothing(t *testing.T) {
	d := dbtest.Open(t)
	org1, org2, srv1, srv2, appID := dbtest.ID(1), dbtest.ID(2), dbtest.ID(11), dbtest.ID(12), dbtest.ID(21)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.SeedApp(t, d, appID, srv2, "theirs")
	apps, err := apprepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	domains, err := appdomain.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := domains.ReplaceForApp(ctx, appID, srv2, &model.Ingress{Domains: []model.IngressDomain{{Domain: "theirs.example.com", UpstreamPort: 80}}}); err != nil {
		t.Fatal(err)
	}

	disp := &captureDispatcher{}
	uc := NewUseCase(&Deps{CommandDispatcher: disp, AppRepository: apps, AppDomainRepository: domains, Log: dbtest.Log})
	if _, err := uc.DeleteApp(ctx, "u", srv1, appID, false, false); err != nil {
		t.Fatal(err)
	}
	disp.last.OnResult(port.CommandResult{Success: true})

	if got, err := apps.GetApp(ctx, appID); err != nil || got.ServerID != srv2 {
		t.Fatalf("app = %+v, %v", got, err)
	}
	if hosts, err := domains.ListForApp(ctx, srv2, appID); err != nil || len(hosts) != 1 {
		t.Fatalf("domains = %v, %v", hosts, err)
	}
}
