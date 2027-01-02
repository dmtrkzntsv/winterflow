package bootstrap

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	serverrepo "winterflow/internal/infra/db/repository/server"
	"winterflow/internal/infra/db/repository/sharedvar"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/vars"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/logger"
)

// varsServer is a standalone with an account whose database has one shared
// variable at revision 1, and its agent's key.
type varsServer struct {
	cfg     *config.ServerConfig
	org, id string
	key     string // the agent's public one
	store   *vars.Store
}

func newVarsServer(t *testing.T) varsServer {
	t.Helper()
	cfg, _ := testStandalone(t)
	s := varsServer{cfg: cfg, id: dbtest.ID(11), store: vars.NewStore(filepath.Join(cfg.GetAgentDataDir(), "vars"))}
	if _, _, err := cert.EnsureAgentIdentity(cfg.GetHubCertDir(), s.id); err != nil {
		t.Fatal(err)
	}
	var err error
	if s.key, err = crypto.PublicKeyPointFromKeyPath(cfg.GetAgentKeyPath()); err != nil {
		t.Fatal(err)
	}
	conn, o := openStandalone(t, cfg)
	register(t, o)
	dbtest.Exec(t, conn, `INSERT INTO servers (server_id, organization_id, name, created_at) SELECT ?, organization_id, 'box', '2026-01-01 00:00:00' FROM organizations`, s.id)
	s.org = dbtest.QueryString(t, conn, `SELECT organization_id FROM organizations`)
	repo := s.repo(t, conn)
	if err := repo.Save(t.Context(), model.SharedVariableSave{Create: true, Bump: []string{s.id},
		Variable: model.SharedVariable{ID: dbtest.ID(100), OrgID: s.org, Name: "HOST", Value: "old"}}); err != nil {
		t.Fatal(err)
	}
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s varsServer) repo(t *testing.T, conn *db.DB) *sharedvar.Repo {
	t.Helper()
	r, err := sharedvar.New(conn.Tx, conn.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// next starts the standalone and answers what its first vars.sync would hold.
func (s varsServer) next(t *testing.T) (*db.DB, command.SyncVarsRequest) {
	t.Helper()
	conn, _ := openStandalone(t, s.cfg)
	d := &varsDispatcher{}
	if err := sharedvars.New(&sharedvars.Deps{Repo: s.repo(t, conn), Dispatcher: d, Log: dbtest.Log}).Sync(t.Context(), s.id); err != nil {
		t.Fatal(err)
	}
	return conn, d.syncs()[0].Payload.(command.SyncVarsRequest)
}

func (s varsServer) agentHas(t *testing.T, in command.SyncVarsRequest) {
	t.Helper()
	if ok, err := s.store.Apply(in); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

// A database that is older than what the agent has takes the agent's set, before
// it could be sent the old one.
func TestStandaloneTakesTheAgentsNewerVariables(t *testing.T) {
	s := newVarsServer(t)
	ct, err := crypto.Encrypt(s.key, "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	in := command.SyncVarsRequest{Revision: 7, ServerID: s.id, ServerName: "box", OrgID: s.org,
		Org:    []command.SharedVar{{Name: "HOST", Value: "new"}},
		Server: []command.SharedVar{{Name: "PASS", IsSecret: true, Ciphertext: ct}}}
	s.agentHas(t, in)
	// The copy is from before the server had this key. Were that noticed after the
	// import, every secret would be deleted as one for the older key.
	conn, err := db.Open(dbtest.Log, s.cfg.GetDbURL())
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, conn, `INSERT INTO server_capabilities (server_id, name, value, updated_at) VALUES (?, 'public_key', 'older', '2026-01-01 00:00:00')`, s.id)
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}

	conn, got := s.next(t)
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("the next sync sends\n%+v\nwant\n%+v", got, in)
	}
	if plain, err := crypto.DecryptWithPrivateKey(s.cfg.GetAgentKeyPath(), got.Server[0].Ciphertext); err != nil || plain != "hunter2" {
		t.Errorf("the secret: %q, %v", plain, err)
	}
	servers, err := serverrepo.New(conn.Tx, conn.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	uc := sharedvars.New(&sharedvars.Deps{Repo: s.repo(t, conn), Servers: servers, Log: dbtest.Log})
	if uc.KeyObserved(t.Context(), s.id, map[string]string{"public_key": s.key}) {
		t.Error("the secrets were deleted as ones for another key")
	}
}

// Without a file there is nothing to take, which is not that there are no
// variables.
func TestNoSnapshotFileErasesNothing(t *testing.T) {
	want := []command.SharedVar{{Name: "HOST", Value: "old"}}
	s := newVarsServer(t)
	if _, got := s.next(t); got.Revision != 1 || !reflect.DeepEqual(got.Org, want) {
		t.Errorf("without a file: %+v", got)
	}
	for name, content := range map[string]string{"empty": "", "not JSON": "{", "no snapshot": "{}", "null": "null",
		"a name that can't be": `{"revision":9,"server_id":"` + dbtest.ID(11) + `","org":[{"name":"no such name"}]}`} {
		t.Run(name, func(t *testing.T) {
			s := newVarsServer(t)
			path := filepath.Join(s.cfg.GetAgentDataDir(), "vars", "snapshot.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, got := s.next(t); got.Revision != 1 || !reflect.DeepEqual(got.Org, want) {
				t.Errorf("%+v", got)
			}
		})
	}
}

func TestAnotherServersSnapshotIsNotTaken(t *testing.T) {
	s := newVarsServer(t)
	s.agentHas(t, command.SyncVarsRequest{Revision: 9, ServerID: dbtest.ID(12), Org: []command.SharedVar{{Name: "HOST", Value: "theirs"}}})
	if _, got := s.next(t); got.Revision != 1 || len(got.Org) != 1 || got.Org[0].Value != "old" {
		t.Errorf("taken: %+v", got)
	}
}

// Without the import the older set would be sent over the agent's newer one.
func TestVariablesThatCantBeTakenStopTheStart(t *testing.T) {
	s := newVarsServer(t)
	s.agentHas(t, command.SyncVarsRequest{Revision: 9, ServerID: s.id, Org: []command.SharedVar{{Name: "HOST", Value: "new"}}})
	conn, err := db.Open(dbtest.Log, s.cfg.GetDbURL())
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, conn, `CREATE TRIGGER no BEFORE UPDATE ON shared_variables BEGIN SELECT RAISE(ABORT, 'no'); END`)
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	agent := embedded(t, s.cfg)
	for range 2 {
		if _, err = BootstrapStandalone(t.Context(), dbtest.Log, s.cfg, agent); err == nil || !strings.Contains(err.Error(), "shared variables") {
			t.Fatalf("error %v", err)
		}
	}
	// The same process goes on once it works: the file was let go each time.
	if conn, err = db.Open(dbtest.Log, s.cfg.GetDbURL()); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, conn, `DROP TRIGGER no`)
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	deps, err := BootstrapStandalone(t.Context(), dbtest.Log, s.cfg, agent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(deps.Database.Conn) })
	var value string
	if err := deps.Database.Conn.SQL.QueryRow(`SELECT value FROM shared_variables WHERE name = 'HOST'`).Scan(&value); err != nil || value != "new" {
		t.Errorf("value %q, %v", value, err)
	}
}

// A damaged database that is used all the same must not stay closed because the
// variables are on the damaged page. The agent's are left as they are.
func TestDamagedVariablesDontStopTheStart(t *testing.T) {
	s := newVarsServer(t)
	in := command.SyncVarsRequest{Revision: 9, ServerID: s.id, Org: []command.SharedVar{{Name: "HOST", Value: "new"}}}
	s.agentHas(t, in)
	spoilTable(t, s.cfg.DatabasePath(), "shared_variables")
	var out bytes.Buffer
	log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(&out, nil))}
	conn, o, err := openStandaloneDB(t.Context(), log, s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !sqlite.Corrupt(o.damage) || !strings.Contains(out.String(), "The apps keep the agent's") {
		t.Errorf("damage %v, log:\n%s", o.damage, out.String())
	}
	shutdown(conn)
	// The whole start too, and nothing it sends changes what the agent has.
	deps, err := BootstrapStandalone(t.Context(), dbtest.Log, s.cfg, embedded(t, s.cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(deps.Database.Conn) })
	uc := sharedvars.New(&sharedvars.Deps{Repo: s.repo(t, deps.Database.Conn), Dispatcher: &varsDispatcher{}, Log: dbtest.Log})
	if err := uc.Sync(t.Context(), s.id); err == nil {
		t.Error("variables that can't be read were sent")
	}
	if got, _, err := s.store.ReadFile(); err != nil || !reflect.DeepEqual(got, in) {
		t.Errorf("the agent has %+v, %v", got, err)
	}
}

// embedded is the agent of a standalone, without the machine's Docker. Its
// goroutines end by themselves shortly after the test, and one may still write
// in its folders, so these are removed until they stay away.
func embedded(t *testing.T, cfg *config.ServerConfig) *Embedded {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(bin, "none.sock"))
	dirs := []string{cfg.GetAgentDataDir(), cfg.GetHubCertDir()}
	t.Cleanup(func() {
		for gone, tries := 0, 0; gone < 5 && tries < 200; tries++ {
			gone++
			for _, dir := range dirs {
				if _, err := os.Lstat(dir); err == nil {
					gone = 0
					_ = os.RemoveAll(dir)
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return StartEmbedded(t.Context(), dbtest.Log, cfg)
}
