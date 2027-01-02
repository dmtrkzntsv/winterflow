package bootstrap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/config"
)

// testLeft is a server whose disconnect "leave-1" is finished, with the database
// at path, which is closed.
func testLeft(t *testing.T) (cfg *config.ServerConfig, path string) {
	t.Helper()
	id := dbtest.ID(1)
	conn, path, _ := openConnected(t, id)
	convert(t, conn, conversion(id, nil))
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	cfg = config.NewServerConfig("disconnected")
	dir := cfg.GetAgentDataDir()
	if err := serverstate.Commit(dir, serverstate.Disconnected{ID: "leave-1", ServerID: id, Email: leaverMail, PasswordHash: leaverHash()}, dir); err != nil {
		t.Fatal(err)
	}
	return cfg, path
}

// A server that left the cloud opens only the database it got then. Whatever
// else is there is an error, without a word on how to start over, and never a
// database in which the first one to come could register.
func TestDisconnectedOpensOnlyItsDatabase(t *testing.T) {
	cfg, path := testLeft(t)
	refused := func(when, want string) {
		t.Helper()
		conn, _, err := openStandaloneDB(t.Context(), dbtest.Log, cfg)
		if err == nil {
			_ = conn.Shutdown()
			t.Errorf("%s: opened", when)
			return
		}
		if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "start over") {
			t.Errorf("%s: %v, want %q", when, err, want)
		}
	}
	refused("before it is finished", "is not finished")
	if err := serverstate.Finish(cfg.GetAgentDataDir()); err != nil {
		t.Fatal(err)
	}

	conn, _ := openStandalone(t, cfg)
	owned(t, conn, dbtest.ID(1))
	if markOf(t, cfg) != serverstate.Owned {
		t.Error("it isn't marked as one with an owner")
	}
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// The mark may be lost as well: the disconnect alone says it has an owner.
	if err := os.Remove(filepath.Join(cfg.GetHubCertDir(), serverstate.MarkFile)); err != nil {
		t.Fatal(err)
	}
	away := path + ".away"
	if err := os.Rename(path, away); err != nil {
		t.Fatal(err)
	}
	refused("without a database", path)
	if _, err := os.Stat(path); err == nil {
		t.Error("a new database was made")
	}

	other, err := localdb.Open(t.Context(), path, localdb.Options{Log: dbtest.Log})
	if err != nil {
		t.Fatal(err)
	}
	in := conversion(dbtest.ID(1), nil)
	in.ID = "leave-0"
	convert(t, other, in)
	if err := other.Shutdown(); err != nil {
		t.Fatal(err)
	}
	refused("with an earlier disconnect's", "is not the one this server got")
}
