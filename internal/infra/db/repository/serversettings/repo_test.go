package serversettings

import (
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/db/dbtest"
)

var (
	org1 = dbtest.ID(1)
	srv1 = dbtest.ID(11)
)

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "mysql"); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

func TestServerSettingsPutGet(t *testing.T) {
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, org1, srv1)
	repo, err := New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx := dbtest.Ctx(t)

	if _, _, ok, err := repo.Get(ctx, srv1); ok || err != nil {
		t.Fatalf("before any put: ok %v, %v", ok, err)
	}
	first := command.Settings{Exec: command.DefaultExecSettings()}
	if err := repo.Put(ctx, srv1, first); err != nil {
		t.Fatal(err)
	}
	second := first
	second.Exec.PerApp = 9
	before := time.Now().Add(-time.Minute)
	if err := repo.Put(ctx, srv1, second); err != nil {
		t.Fatal(err)
	}
	got, at, ok, err := repo.Get(ctx, srv1)
	if err != nil || !ok || got != second {
		t.Fatalf("get = %+v, %v, %v; want %+v", got, ok, err, second)
	}
	if at.Before(before) || at.After(time.Now().Add(time.Minute)) {
		t.Fatalf("updated_at %s is not now", at)
	}
	if _, _, ok, err := repo.Get(ctx, dbtest.ID(99)); ok || err != nil {
		t.Fatalf("unknown server: ok %v, %v", ok, err)
	}

	// Deleting the server deletes its row.
	dbtest.Exec(t, d, `DELETE FROM servers WHERE server_id = ?`, srv1)
	if _, _, ok, err := repo.Get(ctx, srv1); ok || err != nil {
		t.Fatalf("after the server's delete: ok %v, %v", ok, err)
	}
}
