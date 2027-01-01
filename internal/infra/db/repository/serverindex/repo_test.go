package serverindex

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	apprepo "winterflow/internal/infra/db/repository/app"
	appdomainrepo "winterflow/internal/infra/db/repository/appdomain"
	commandrunrepo "winterflow/internal/infra/db/repository/commandrun"
	serverrepo "winterflow/internal/infra/db/repository/server"
	serverdomainrepo "winterflow/internal/infra/db/repository/serverdomain"
	serverstoragerepo "winterflow/internal/infra/db/repository/serverstorage"
)

var (
	org1       = dbtest.ID(1)
	srv1       = dbtest.ID(11)
	srvGone    = dbtest.ID(19)
	appA, appB = dbtest.ID(21), dbtest.ID(22)
)

type fixture struct {
	*Repo
	d        *db.DB
	apps     *apprepo.Repo
	domains  *appdomainrepo.Repo
	servers  *serverdomainrepo.Repo
	storages *serverstoragerepo.Repo
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, org1, srv1)
	f := fixture{d: d}
	var err error
	must := func() {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	f.apps, err = apprepo.New(d.Tx, d.Driver, dbtest.Log)
	must()
	f.domains, err = appdomainrepo.New(d.Tx, d.Driver, dbtest.Log)
	must()
	f.servers, err = serverdomainrepo.New(d.Tx, d.Driver, dbtest.Log)
	must()
	f.storages, err = serverstoragerepo.New(d.Tx, d.Driver, dbtest.Log)
	must()
	f.Repo, err = New(d.Tx, d.Driver, f.apps, f.domains, f.servers, f.storages)
	must()
	return f
}

func lists(epoch, seq int64, names ...string) port.Lists {
	l := port.Lists{
		Rev:      command.IndexRev{Epoch: epoch, Seq: seq},
		Domains:  []model.RegisteredDomain{{Name: "*.example.com", TLS: model.DomainTLSOff}},
		Storages: []model.StorageSummary{{Name: "disk", Type: model.StorageLocal, Location: "/mnt/disk"}},
	}
	ids := []string{appA, appB}
	for i, n := range names {
		l.Apps = append(l.Apps, model.App{ID: ids[i], Name: n, Ingress: &model.Ingress{
			Domains: []model.IngressDomain{{Domain: n + ".example.com", UpstreamPort: 80}}}})
	}
	return l
}

func (f fixture) apply(t *testing.T, ctx context.Context, l port.Lists, want bool) {
	t.Helper()
	got, err := f.Apply(ctx, srv1, l)
	if err != nil || got.Stored != want {
		t.Fatalf("apply %+v = %+v, %v; want %v", l.Rev, got, err, want)
	}
}

func (f fixture) names(t *testing.T, ctx context.Context) string {
	t.Helper()
	apps, err := f.apps.GetApps(ctx, srv1)
	if err != nil {
		t.Fatal(err)
	}
	out := ""
	for _, a := range apps {
		out += a.Name + " "
	}
	return out
}

func (f fixture) rev(t *testing.T, ctx context.Context) *command.IndexRev {
	t.Helper()
	rev, err := f.Rev(ctx, srv1)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "mysql", nil, nil, nil, nil); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

func TestApplyStoresEveryListWithItsRevision(t *testing.T) {
	f, ctx := newFixture(t), dbtest.Ctx(t)
	if rev := f.rev(t, ctx); rev != nil {
		t.Fatalf("revision before any list = %+v", rev)
	}
	f.apply(t, ctx, lists(5, 1, "a", "b"), true)
	if rev := f.rev(t, ctx); rev == nil || *rev != (command.IndexRev{Epoch: 5, Seq: 1}) {
		t.Fatalf("revision = %+v", rev)
	}
	if got := f.names(t, ctx); got != "a b " {
		t.Fatalf("apps = %q", got)
	}
	hosts, err := f.domains.ListForServer(ctx, srv1)
	if err != nil || len(hosts[appA]) != 1 || len(hosts[appB]) != 1 {
		t.Fatalf("app domains = %+v, %v", hosts, err)
	}
	doms, err := f.servers.ListForServer(ctx, srv1)
	if err != nil || len(doms) != 1 {
		t.Fatalf("domains = %+v, %v", doms, err)
	}
	stores, err := f.storages.ListForServer(ctx, srv1)
	if err != nil || len(stores) != 1 {
		t.Fatalf("storages = %+v, %v", stores, err)
	}

	// An app that could not be read keeps its row and its hostnames.
	l := lists(5, 2, "a2")
	l.KeepApps = []string{appB}
	l.Domains, l.KeepDomains = nil, []string{"*.example.com"}
	l.Storages, l.KeepStorages = nil, []string{"disk"}
	f.apply(t, ctx, l, true)
	hosts, err = f.domains.ListForServer(ctx, srv1)
	if got := f.names(t, ctx); got != "a2 b " || err != nil || len(hosts[appB]) != 1 {
		t.Fatalf("apps = %q, app domains = %+v, %v", got, hosts, err)
	}
	if doms, err := f.servers.ListForServer(ctx, srv1); err != nil || len(doms) != 1 {
		t.Fatalf("domains = %+v, %v", doms, err)
	}
	if stores, err := f.storages.ListForServer(ctx, srv1); err != nil || len(stores) != 1 {
		t.Fatalf("storages = %+v, %v", stores, err)
	}
}

// Apply tells whether a list reads differently now, and from which revision.
func TestApplyTellsWhatChanged(t *testing.T) {
	f, ctx := newFixture(t), dbtest.Ctx(t)
	l := lists(5, 1, "a")
	for _, tc := range []struct {
		what    string
		edit    func()
		changed bool
		prev    *command.IndexRev
	}{
		{"first", func() {}, true, nil},
		{"same again", func() { l.Rev.Seq = 2 }, false, &command.IndexRev{Epoch: 5, Seq: 1}},
		{"app name", func() { l.Apps[0].Name = "b" }, true, &command.IndexRev{Epoch: 5, Seq: 2}},
		{"app host", func() { l.Apps[0].Ingress = nil }, true, &command.IndexRev{Epoch: 5, Seq: 2}},
		{"domain", func() { l.Domains[0].TLS = model.DomainTLSAuto }, true, &command.IndexRev{Epoch: 5, Seq: 2}},
		{"storage", func() { l.Storages = nil }, true, &command.IndexRev{Epoch: 5, Seq: 2}},
		{"to be read again", func() {
			if err := f.Forget(ctx, srv1); err != nil {
				t.Fatal(err)
			}
		}, false, nil},
	} {
		tc.edit()
		got, err := f.Apply(ctx, srv1, l)
		if err != nil || !got.Stored || got.Changed != tc.changed || !reflect.DeepEqual(got.Prev, tc.prev) {
			t.Fatalf("%s = %+v (prev %+v), %v", tc.what, got, got.Prev, err)
		}
	}
}

// Lists from before the stored revision change nothing; the same revision
// is stored again.
func TestApplyRefusesOlderLists(t *testing.T) {
	f, ctx := newFixture(t), dbtest.Ctx(t)
	f.apply(t, ctx, lists(5, 7, "a", "b"), true)
	f.apply(t, ctx, lists(5, 5), false)
	f.apply(t, ctx, lists(4, 99), false)
	if got := f.names(t, ctx); got != "a b " {
		t.Fatalf("apps after older lists = %q", got)
	}
	f.apply(t, ctx, lists(5, 7, "a3", "b"), true)
	f.apply(t, ctx, lists(6, 0, "a4"), true)
	if rev := f.rev(t, ctx); rev == nil || rev.Epoch != 6 || rev.Seq != 0 {
		t.Fatalf("revision = %+v", rev)
	}
}

// Forget makes the revision unknown, still refusing older lists.
func TestForgetKeepsTheOrder(t *testing.T) {
	f, ctx := newFixture(t), dbtest.Ctx(t)
	if err := f.Forget(ctx, srv1); err != nil { // nothing stored yet
		t.Fatal(err)
	}
	f.apply(t, ctx, lists(5, 7, "a"), true)
	if err := f.Forget(ctx, srv1); err != nil {
		t.Fatal(err)
	}
	if rev := f.rev(t, ctx); rev != nil {
		t.Fatalf("revision after Forget = %+v", rev)
	}
	f.apply(t, ctx, lists(5, 6), false)
	if rev := f.rev(t, ctx); rev != nil {
		t.Fatalf("revision after refused lists = %+v", rev)
	}
	f.apply(t, ctx, lists(5, 7, "a"), true)
	if rev := f.rev(t, ctx); rev == nil {
		t.Fatal("the lists are still to be read again")
	}
}

// Forget is undone with the transaction it is in.
func TestForgetRollsBack(t *testing.T) {
	f, ctx := newFixture(t), dbtest.Ctx(t)
	f.apply(t, ctx, lists(5, 7, "a"), true)
	boom := errors.New("boom")
	err := f.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := f.Forget(ctx, srv1); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) || f.rev(t, ctx) == nil {
		t.Fatalf("err = %v, revision = %+v", err, f.rev(t, ctx))
	}
}

func TestUnknownServer(t *testing.T) {
	f, ctx := newFixture(t), dbtest.Ctx(t)
	got, err := f.Apply(ctx, srvGone, lists(1, 1, "a"))
	if got.Stored || err != nil {
		t.Fatalf("apply = %+v, %v", got, err)
	}
	if err := f.Forget(ctx, srvGone); err != nil {
		t.Fatal(err)
	}
}

// The revision goes with its server.
func TestServerDeleteRemovesTheRevision(t *testing.T) {
	f, ctx := newFixture(t), dbtest.Ctx(t)
	f.apply(t, ctx, lists(1, 1), true)
	dbtest.Exec(t, f.d, "DELETE FROM servers WHERE server_id = '"+srv1+"'")
	if got := dbtest.QueryString(t, f.d, "SELECT CAST(COUNT(*) AS VARCHAR) FROM server_index_revs"); got != "0" {
		t.Fatalf("rows left = %s", got)
	}
}

// A read being stored, an agent's run events and the server's deletion take
// their row locks in one order, so Postgres never ends one as a deadlock.
func TestApplyRunsAndServerDeleteDoNotDeadlock(t *testing.T) {
	if dbtest.Driver(t) != backend.Postgres {
		t.Skip("Postgres only: SQLite runs one transaction at a time")
	}
	f, ctx := newFixture(t), dbtest.Ctx(t)
	runs, err := commandrunrepo.New(f.d.Tx, f.d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	servers, err := serverrepo.New(f.d.Tx, f.d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	run := func(app string) command.Run {
		return command.Run{RunID: "run-" + app[len(app)-8:], AppID: app, Service: "web", Argv: []string{"true"},
			Status: command.RunRunning, StartedAt: start, TimeoutSeconds: 300}
	}
	for round := 0; round < 25; round++ {
		if round > 0 {
			dbtest.Exec(t, f.d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', '2027-01-01 12:00:00')`, srv1, org1)
		}
		f.apply(t, ctx, lists(1, 1, "a", "b"), true)
		var wg sync.WaitGroup
		errs := make([]error, 3)
		for i, step := range []func(n int) error{
			func(n int) error {
				l := lists(1, int64(n)+2, "a", "b")
				if n%2 == 0 {
					l = lists(1, int64(n)+2, "a2") // b goes missing
				}
				_, err := f.Apply(ctx, srv1, l)
				return err
			},
			func(int) error {
				_, err := runs.UpsertRuns(ctx, srv1, []command.Run{run(appB), run(appA)})
				return err
			},
			func(n int) error {
				if n < 9 {
					time.Sleep(time.Millisecond)
					return nil
				}
				return servers.DeleteServer(ctx, srv1)
			},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := 0; n < 10 || (i < 2 && n < 30); n++ {
					if errs[i] = step(n); errs[i] != nil {
						return
					}
				}
			}()
		}
		wg.Wait()
		for i, who := range []string{"apply", "run events", "server delete"} {
			if errs[i] != nil {
				t.Errorf("round %d, %s: %v", round+1, who, errs[i])
			}
		}
		if t.Failed() {
			return
		}
	}
}

// A folder in the agent's apps folder can have any name, such as a copy's.
// An app whose id this database can't store is left out with its domains, and
// the lists count as read.
func TestApplyWithAnAppOfAnotherKindOfID(t *testing.T) {
	f, ctx := newFixture(t), dbtest.Ctx(t)
	stray := appA + ".bak" // sorts after appA
	l := lists(5, 1, "a", "b")
	l.Apps = append(l.Apps, model.App{ID: stray, Name: "copy", TemplateID: "none", Ingress: &model.Ingress{
		Domains: []model.IngressDomain{{Domain: "a.example.com", UpstreamPort: 80}, {Domain: "copy.example.com", UpstreamPort: 80}}}})
	l.Apps[0].TemplateID = "not an id"
	l.KeepApps = []string{appB + ".old"}
	f.apply(t, ctx, l, true)

	if rev := f.rev(t, ctx); rev == nil || *rev != l.Rev {
		t.Fatalf("revision = %+v", rev)
	}
	apps, strays := "a copy b ", 1
	if f.d.Driver == backend.Postgres {
		apps, strays = "a b ", 0
	}
	if got := f.names(t, ctx); got != apps {
		t.Errorf("apps = %q, want %q", got, apps)
	}
	hosts, err := f.domains.ListForServer(ctx, srv1)
	if err != nil || len(hosts[appA]) != 1 || len(hosts[appB]) != 1 || len(hosts[stray]) != strays {
		t.Errorf("app domains = %+v, %v", hosts, err)
	}
	if doms, err := f.servers.ListForServer(ctx, srv1); err != nil || len(doms) != 1 {
		t.Errorf("domains = %+v, %v", doms, err)
	}
	if stores, err := f.storages.ListForServer(ctx, srv1); err != nil || len(stores) != 1 {
		t.Errorf("storages = %+v, %v", stores, err)
	}
}
