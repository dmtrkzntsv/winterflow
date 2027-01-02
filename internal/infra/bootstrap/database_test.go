package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"winterflow/internal/domain/metrics"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/localdb"
	metricrepo "winterflow/internal/infra/db/repository/metric"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/transport/bus"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// sampleAt is when addSample's sample was taken.
var sampleAt = time.Now().UTC().Truncate(time.Minute)

func addSample(t *testing.T, conn *db.DB, serverID string) {
	t.Helper()
	r, err := metricrepo.New(conn.Tx, conn.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.InsertSample(t.Context(), serverID, sampleAt, metrics.Values{"cpu": 1}, nil); err != nil {
		t.Fatal(err)
	}
}

func samples(t *testing.T, conn *db.DB, serverID string) (n int) {
	t.Helper()
	if err := conn.SQL.QueryRow(`SELECT count(*) FROM metric_samples WHERE server_id = ?`, serverID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// testStandalone has a standalone's settings, whose database is at path.
func testStandalone(t *testing.T) (cfg *config.ServerConfig, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "elsewhere", "winterflow.sqlite")
	t.Setenv("AGENT_DATA_DIR", t.TempDir())
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	t.Setenv("DATABASE_URL", sqlite.Scheme+path)
	return config.NewServerConfig("standalone"), path
}

func openStandalone(t *testing.T, cfg *config.ServerConfig) (*db.DB, *owner) {
	t.Helper()
	conn, o, err := openStandaloneDB(t.Context(), dbtest.Log, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Shutdown() })
	return conn, o
}

func register(t *testing.T, o *owner) {
	t.Helper()
	o.users.OnNewAccount(o.making)
	if _, err := o.users.BootstrapLocalAdmin(t.Context(), "Ann", "ann@example.com", "password-1"); err != nil {
		t.Fatal(err)
	}
}

func markOf(t *testing.T, cfg *config.ServerConfig) string {
	t.Helper()
	m, err := serverstate.ReadMark(cfg.GetHubCertDir())
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		return ""
	}
	return m.State
}

// seedHistory gives the only organization a server with an app, a run and a
// sample.
func seedHistory(t *testing.T, conn *db.DB, server, app string) {
	t.Helper()
	dbtest.Exec(t, conn, `INSERT INTO servers (server_id, organization_id, name, created_at) SELECT ?, organization_id, 'box', '2026-01-01 00:00:00' FROM organizations`, server)
	dbtest.SeedApp(t, conn, app, server, "Blog")
	addRun(t, conn, server, app)
	addSample(t, conn, server)
}

func addRun(t *testing.T, conn *db.DB, server, app string) {
	t.Helper()
	dbtest.Exec(t, conn, `INSERT INTO command_runs VALUES (?, ?, 'run-00001', '', 'web', '["ls"]', 0, '', '', '[]', 'exited', 0, 1, 2, 60, 0, 0, 0, '', '', '')`, server, app)
}

func runs(t *testing.T, conn *db.DB, server string) (n int) {
	t.Helper()
	if err := conn.SQL.QueryRow(`SELECT count(*) FROM command_runs WHERE server_id = ?`, server).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A server that was a standalone goes on with its database: the history is
// there under the new id, and nobody of before can sign in.
func TestConnectedUsesTheStandalonesFile(t *testing.T) {
	cfg, path := testStandalone(t)
	conn, o := openStandalone(t, cfg)
	register(t, o)
	old, app := dbtest.ID(1), dbtest.ID(21)
	seedHistory(t, conn, old, app)
	url := os.Getenv("DATABASE_URL")
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}

	in, own := testConsole(t, dbtest.ID(2))
	t.Setenv("DATABASE_URL", url)
	var log syncBuffer // the core's goroutines write to it until they end
	in.Log = &logger.Logger{Logger: slog.New(slog.NewTextHandler(&log, nil))}
	deps, stop := startConsole(t, in)
	if deps.Database.Path != path {
		t.Errorf("opened %s, want %s", deps.Database.Path, path)
	}
	if _, err := os.Stat(own); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a second database was made: %v", err)
	}
	if got := onlyServer(t, deps).ID; got != in.ServerID {
		t.Errorf("server %q, want %q", got, in.ServerID)
	}
	if samples(t, deps.Database.Conn, in.ServerID) != 1 || runs(t, deps.Database.Conn, in.ServerID) != 1 {
		t.Error("the history is not the new server's")
	}
	if apps, err := deps.AppRepository.GetApps(t.Context(), in.ServerID); err != nil || len(apps) != 1 {
		t.Errorf("apps %+v, %v; want the one", apps, err)
	}
	first := deps.Console.UserID
	stop()
	if out := log.String(); !strings.Contains(out, "old_id="+old) || !strings.Contains(out, "server_id="+in.ServerID) {
		t.Errorf("the log doesn't name both ids:\n%s", out)
	}
	deps, _ = startConsole(t, in) // nothing is moved or joined twice
	if deps.Console.UserID != first || samples(t, deps.Database.Conn, in.ServerID) != 1 {
		t.Error("a second start changed something")
	}
}

// Early releases could be installed both on one machine: the agent, whose data
// folder is the service's and whose settings name no database, and the
// standalone, which has its data in a folder below and its database where the
// agent's would be. Whoever starts first, the agent leaves it alone.
func TestAgentBesideAStandalone(t *testing.T) {
	in, path := testConsole(t, dbtest.ID(2))
	shared := filepath.Dir(path)
	// each has the settings of one of the two.
	agents := func() {
		t.Setenv("AGENT_DATA_DIR", shared)
		t.Setenv("HUB_CERT_DIR", filepath.Join(shared, "certs"))
		t.Setenv("DATABASE_URL", "")
	}
	standalones := func() *config.ServerConfig {
		t.Setenv("AGENT_DATA_DIR", filepath.Join(shared, "data"))
		t.Setenv("HUB_CERT_DIR", filepath.Join(shared, "data", "hub-certs"))
		t.Setenv("DATABASE_URL", sqlite.Scheme+path)
		return config.NewServerConfig("standalone")
	}
	conn, o := openStandalone(t, standalones())
	register(t, o)
	old, app := dbtest.ID(1), dbtest.ID(21)
	seedHistory(t, conn, old, app)
	dbtest.Exec(t, conn, `INSERT INTO access_tokens (id, user_id, kind, token_hash, scope) SELECT 's', user_id, 'session', 'h', 'full' FROM users`)

	files := func() (out []string) {
		t.Helper()
		if err := filepath.WalkDir(shared, func(p string, d fs.DirEntry, err error) error {
			if err == nil {
				fi, ierr := d.Info()
				out, err = append(out, p+" "+fi.Mode().String()), ierr
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	refused := func(when string) {
		t.Helper()
		agents()
		before := files()
		for range 2 {
			_, err := BootstrapConsole(t.Context(), membus.NewBus(in.Log), in)
			if err == nil {
				t.Fatalf("%s: the agent opened it", when)
			}
			for _, want := range []string{path, "standalone", "connected to Winterflow cloud", "DATABASE_URL="} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %v\nwant %q in it", when, err, want)
				}
			}
		}
		if after := files(); !slices.Equal(before, after) {
			t.Errorf("%s: the folder was %v, is %v", when, before, after)
		}
	}
	whole := func(when string) {
		t.Helper()
		var id string
		if err := conn.SQL.QueryRow(`SELECT server_id FROM servers`).Scan(&id); err != nil || id != old {
			t.Errorf("%s: server %q, %v; want %q", when, id, err, old)
		}
		var sessions int
		if err := conn.SQL.QueryRow(`SELECT count(*) FROM access_tokens`).Scan(&sessions); err != nil || sessions != 1 {
			t.Errorf("%s: %d sessions, %v; want 1", when, sessions, err)
		}
	}
	refused("the standalone runs")
	whole("while it runs")
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	refused("the agent is first")
	conn, _ = openStandalone(t, standalones())
	whole("after the agent")
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// Who names the file means it.
	agents()
	t.Setenv("DATABASE_URL", sqlite.Scheme+path)
	deps, _ := startConsole(t, in)
	if got := onlyServer(t, deps).ID; got != in.ServerID {
		t.Errorf("server %q, want %q", got, in.ServerID)
	}
}

// spoilTable damages the database where only this table is, as a bad disk does
// years before anybody notices.
func spoilTable(t *testing.T, path, table string) {
	t.Helper()
	c, done, err := sqlite.OpenReadOnly(t.Context(), sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	var root int64
	err = c.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name = ?`, table).Scan(&root)
	done()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xa5}, 4096), (root-1)*4096); err != nil {
		t.Fatal(err)
	}
}

// A standalone goes on with a damaged database, as releases before the check
// did. Where a sound copy could take its place somebody has to decide that.
func TestDamagedStandalone(t *testing.T) {
	cfg, path := testStandalone(t)
	conn, o := openStandalone(t, cfg)
	register(t, o)
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	sound, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	spoilTable(t, path, "metric_samples")
	conn, o = openStandalone(t, cfg)
	if n, err := o.users.CountUsers(t.Context()); n != 1 || err != nil || !sqlite.Corrupt(o.damage) {
		t.Errorf("%d users, %v, damage %v", n, err, o.damage)
	}
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".copy-1", sound, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = openStandaloneDB(t.Context(), dbtest.Log, cfg)
	if err == nil || !strings.Contains(err.Error(), "sudo winterflow restore-database") || !strings.Contains(err.Error(), path+".copy-1") {
		t.Errorf("with a sound copy: %v", err)
	}
}

// The events wait for the database only until the server's id is known, and
// never for long: a copy may have it for itself.
func TestEmbeddedEventsDontWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := membus.NewBus(dbtest.Log)
		got, _, err := b.Subscribe(t.Context(), "events")
		if err != nil {
			t.Fatal(err)
		}
		busy := true
		a := &embeddedAPI{bus: b, queue: "events", firstServer: func(ctx context.Context) (string, bool, error) {
			if busy {
				<-ctx.Done()
				return "", false, ctx.Err()
			}
			return "srv-1", true, nil
		}}
		start := time.Now()
		if err := a.send(t.Context(), bus.EventServerMetrics, []byte(`{}`)); err == nil || time.Since(start) != sinkTimeout {
			t.Errorf("answered %v after %v", err, time.Since(start))
		}
		for _, busy = range []bool{false, true} {
			start := time.Now()
			if err := a.send(t.Context(), bus.EventServerMetrics, []byte(`{}`)); err != nil || time.Since(start) != 0 {
				t.Errorf("busy %v: answered %v after %v", busy, err, time.Since(start))
			}
			if m := <-got; !strings.Contains(m.Payload, "srv-1") {
				t.Errorf("sent %s", m.Payload)
			}
		}
	})
}

// A database in Postgres isn't a server's own: the local one is used.
func TestConnectedWithPostgresURL(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	t.Setenv("DATABASE_URL", "postgres://127.0.0.1:1/none")
	deps, _ := startConsole(t, in)
	if deps.Database.Path != path {
		t.Errorf("opened %s, want %s", deps.Database.Path, path)
	}
}

// Connected again, the server has another id and all its history. The sessions
// of before end: it may be somebody else who connected it.
func TestReenrollKeepsHistory(t *testing.T) {
	in, _ := testConsole(t, dbtest.ID(1))
	deps, stop := startConsole(t, in)
	raw, err := deps.Authn.IssueSession(t.Context(), deps.Console.UserID, "test")
	if err != nil {
		t.Fatal(err)
	}
	conn, app := deps.Database.Conn, dbtest.ID(21)
	dbtest.SeedApp(t, conn, app, in.ServerID, "Blog")
	addRun(t, conn, in.ServerID, app)
	addSample(t, conn, in.ServerID)
	user := deps.Console.UserID
	stop()

	in.ServerID = dbtest.ID(2)
	deps, _ = startConsole(t, in)
	if got := onlyServer(t, deps).ID; got != in.ServerID {
		t.Errorf("server %q, want %q", got, in.ServerID)
	}
	if samples(t, deps.Database.Conn, in.ServerID) != 1 || runs(t, deps.Database.Conn, in.ServerID) != 1 {
		t.Error("the history is not the new server's")
	}
	if n, err := deps.UserService.CountUsers(t.Context()); n != 1 || err != nil || deps.Console.UserID != user {
		t.Errorf("%d users, %v, user %s; want the one of before, %s", n, err, deps.Console.UserID, user)
	}
	if _, err := deps.Authn.Authenticate(t.Context(), raw); err == nil {
		t.Error("a session of before still works")
	}
}

// What an older release kept for the local UI becomes the server's database.
func TestConsoleSqliteIsAdopted(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	deps, stop := startConsole(t, in)
	addSample(t, deps.Database.Conn, "srv-1")
	stop()
	old := filepath.Join(filepath.Dir(path), ConsoleDBFile)
	if err := os.Rename(path, old); err != nil {
		t.Fatal(err)
	}
	deps, _ = startConsole(t, in)
	if deps.Database.Path != path || samples(t, deps.Database.Conn, "srv-1") != 1 {
		t.Errorf("%s has no history", deps.Database.Path)
	}
	if _, err := os.Stat(old); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is still there: %v", old, err)
	}
}

func TestMarkedStandaloneWithoutDatabaseIsNotClaimable(t *testing.T) {
	cfg, path := testStandalone(t)
	conn, o := openStandalone(t, cfg)
	if got := markOf(t, cfg); got != "" {
		t.Errorf("mark %q before there is an account", got)
	}
	register(t, o)
	if got := markOf(t, cfg); got != serverstate.Owned {
		t.Errorf("mark %q, want owned", got)
	}
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	conn, _ = openStandalone(t, cfg) // as it is, it opens
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	refused := func(when, want string) {
		t.Helper()
		conn, _, err := openStandaloneDB(t.Context(), dbtest.Log, cfg)
		if err == nil {
			_ = conn.Shutdown()
			t.Errorf("%s: opened", when)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v\nwant %q in it", when, err, want)
		}
	}
	away := path + ".away"
	if err := os.Rename(path, away); err != nil {
		t.Fatal(err)
	}
	refused("without the file", path)
	refused("without the file", "delete "+filepath.Join(cfg.GetHubCertDir(), serverstate.MarkFile))
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a new database was made: %v", err)
	}
	// With a copy it takes more to start over, and there is a better way.
	if err := os.Link(away, path+".copy-1"); err != nil {
		t.Fatal(err)
	}
	refused("with a copy", serverstate.MarkFile+" and the copies: then")
	refused("with a copy", "sudo winterflow restore-database")
	if err := os.Remove(filepath.Join(cfg.GetHubCertDir(), serverstate.MarkFile)); err != nil {
		t.Fatal(err)
	}
	refused("without the mark, with a copy", path)
	if err := os.Remove(path + ".copy-1"); err != nil {
		t.Fatal(err)
	}
	o.markOwned()
	// One that has no account is not it either.
	empty, err := db.Open(dbtest.Log, sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	if err := empty.Shutdown(); err != nil {
		t.Fatal(err)
	}
	refused("without an account", path)
	mark := filepath.Join(cfg.GetHubCertDir(), serverstate.MarkFile)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mark, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("with a mark that can't be read", mark)
}

// A server that had accounts before there was a mark gets one.
func TestStartWithAccountsMarks(t *testing.T) {
	cfg, _ := testStandalone(t)
	conn, o := openStandalone(t, cfg)
	if _, err := o.users.BootstrapLocalAdmin(t.Context(), "Ann", "ann@example.com", "password-1"); err != nil { // without making
		t.Fatal(err)
	}
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	openStandalone(t, cfg)
	if got := markOf(t, cfg); got != serverstate.Owned {
		t.Errorf("mark %q, want owned", got)
	}
}

// Wherever the process ends while the first account is made, the server can be
// registered on only while there is no account and the database is there.
func TestDyingWhileClaiming(t *testing.T) {
	create := func(t *testing.T, o *owner) {
		if _, err := o.users.BootstrapLocalAdmin(t.Context(), "Ann", "ann@example.com", "password-1"); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		die   func(t *testing.T, o *owner)
		mark  string
		users int
	}{
		"after the mark": {func(t *testing.T, o *owner) {
			_ = o.making(t.Context(), func() error { panic("dead") })
		}, serverstate.Claiming, 0},
		"after the account": {func(t *testing.T, o *owner) {
			_ = o.making(t.Context(), func() error { create(t, o); panic("dead") })
		}, serverstate.Claiming, 1},
		"after the session": {func(t *testing.T, o *owner) {
			if err := o.making(t.Context(), func() error { create(t, o); return nil }); err != nil {
				t.Fatal(err)
			}
			panic("dead")
		}, serverstate.Owned, 1},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, path := testStandalone(t)
			conn, o := openStandalone(t, cfg)
			func() {
				defer func() { _ = recover() }()
				c.die(t, o)
			}()
			if err := conn.Shutdown(); err != nil {
				t.Fatal(err)
			}
			if got := markOf(t, cfg); got != c.mark {
				t.Fatalf("mark %q, want %q", got, c.mark)
			}
			conn, o = openStandalone(t, cfg)
			if n, err := o.users.CountUsers(t.Context()); n != c.users || err != nil {
				t.Errorf("%d users, %v; want %d", n, err, c.users)
			}
			if err := conn.Shutdown(); err != nil {
				t.Fatal(err)
			}
			if err := localdb.Remove(path); err != nil {
				t.Fatal(err)
			}
			if conn, _, err := openStandaloneDB(t.Context(), dbtest.Log, cfg); err == nil {
				_ = conn.Shutdown()
				t.Error("without the database: opened a new one")
			}
		})
	}
}

// Without the mark there is no account.
func TestUnwritableMarkRefusesTheRegistration(t *testing.T) {
	cfg, _ := testStandalone(t)
	_, o := openStandalone(t, cfg)
	o.dir = filepath.Join(o.dir, "file")
	if err := os.WriteFile(o.dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	o.users.OnNewAccount(o.making)
	if _, err := o.users.BootstrapLocalAdmin(t.Context(), "Ann", "ann@example.com", "password-1"); err == nil {
		t.Error("registered without a mark")
	}
	if n, _ := o.users.CountUsers(t.Context()); n != 0 {
		t.Errorf("%d users, want none", n)
	}
}

func TestDailyCopy(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	deps, stop := startConsole(t, in)
	adopted := filepath.Join(filepath.Dir(path), ConsoleDBFile)
	for _, name := range []string{".adopted", ".adopted-wal", ".adopted-2", ".adopted-2-wal"} {
		if err := os.WriteFile(adopted+name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	c := &dailyCopy{db: deps.Database, adopted: adopted, now: func() time.Time { return now }}
	copies := func(want int) {
		t.Helper()
		if got := localdb.Copies(path); len(got) != want {
			t.Errorf("copies %v, want %d", got, want)
		}
	}
	for range 2 { // the second one is too early
		if err := c.run(t.Context()); err != nil {
			t.Fatal(err)
		}
		copies(1)
	}
	if left, _ := filepath.Glob(adopted + ".adopted*"); len(left) != 0 {
		t.Errorf("still there: %v", left)
	}
	now = now.Add(24 * time.Hour)
	if err := c.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	copies(2)
	// One that fails is not tried again each hour.
	now = now.Add(24 * time.Hour)
	stop()
	if err := c.run(t.Context()); err == nil {
		t.Error("copied a closed database")
	}
	if err := c.run(t.Context()); err != nil {
		t.Errorf("an hour later: %v", err)
	}
}

// Both modes give the database away once, so that two starts never share it.
func TestConsoleAfterFailureCanOpenAgain(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := BootstrapConsole(context.Background(), membus.NewBus(in.Log), in); err == nil {
		t.Fatal("opened a folder")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	startConsole(t, in)
}

// Where a copy can help, the server says which command takes it.
func TestRestoreCommandIsNamed(t *testing.T) {
	garbage := func(p string) error { return os.WriteFile(p, []byte("not a database"), 0o600) }
	withItsCopy := func(spoil func(string) error) func(string) error {
		return func(p string) error { return errors.Join(spoil(p), garbage(p+".copy-1")) }
	}
	for name, tt := range map[string]struct {
		state string
		copy  bool
		spoil func(path string) error
		named bool
		says  string
	}{
		"damaged":                               {serverstate.Owned, true, garbage, true, "stop Winterflow and run"},
		"missing":                               {serverstate.Owned, true, os.Remove, true, "stop Winterflow and run"},
		"missing while claimed":                 {serverstate.Claiming, true, os.Remove, true, "stop Winterflow and run"},
		"damaged, without copies":               {serverstate.Owned, false, garbage, false, "There is no copy of"},
		"missing, without copies":               {serverstate.Owned, false, os.Remove, false, "There is no copy of"},
		"missing while claimed, without copies": {serverstate.Claiming, false, os.Remove, false, "There is no copy of"},
		"damaged, like its copy":                {serverstate.Owned, true, withItsCopy(garbage), false, "No copy of the database is sound"},
		"missing, with a damaged copy":          {serverstate.Owned, true, withItsCopy(os.Remove), false, "No copy of the database is sound"},
		"missing while claimed, damaged copy":   {serverstate.Claiming, true, withItsCopy(os.Remove), false, "No copy of the database is sound"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := testStandalone(t)
			conn, o := openStandalone(t, cfg)
			register(t, o)
			path := cfg.DatabasePath()
			if tt.copy {
				if err := localdb.Copy(t.Context(), conn, path); err != nil {
					t.Fatal(err)
				}
			}
			if err := conn.Shutdown(); err != nil {
				t.Fatal(err)
			}
			if err := o.write(tt.state); err != nil {
				t.Fatal(err)
			}
			if err := tt.spoil(path); err != nil {
				t.Fatal(err)
			}
			for _, command := range []string{"sudo winterflow restore-database", "sudo /opt/x/winterflow restore-database"} {
				_, _, err := openStandaloneDB(t.Context(), dbtest.Log, cfg)
				if err == nil || strings.Contains(err.Error(), command) != tt.named || !strings.Contains(err.Error(), tt.says) {
					t.Errorf("error %v, want %q in it: %v, and %q", err, command, tt.named, tt.says)
				}
				cfg.SetRestoreCommand("sudo /opt/x/winterflow restore-database")
			}
		})
	}
}
