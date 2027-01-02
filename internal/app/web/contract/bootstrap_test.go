package contract_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/cloudflare/cftest"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	certpkg "winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

type bootFunc func(context.Context, *logger.Logger, *config.ServerConfig) *bootstrap.Deps

// bootPublishes boots a binary's real wiring and expects a hostname to reach
// Cloudflare, which only its worker does. Docker is out of reach, so the
// standalone's embedded agent touches nothing on the machine.
func bootPublishes(t *testing.T, topology string, boot bootFunc) {
	t.Helper()
	fake := cftest.New(t)
	fake.AddZone("example.com")
	// Not t.TempDir: a goroutine may still write there while it is removed.
	dir, err := os.MkdirTemp("", "wf-boot-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if _, err := certpkg.EnsureHubPKI(dir+"/certs", []string{"hub.test"}); err != nil {
		t.Fatal(err)
	}
	dsn := dbtest.URL(t)
	for k, v := range map[string]string{
		"DATABASE_URL": dsn, "CLOUDFLARE_API_URL": fake.URL(), "CATALOG_URL": "",
		"HUB_CERT_DIR": dir + "/certs", "AGENT_DATA_DIR": dir + "/data", "INGRESS_ENABLED": "false",
		"PATH": dir, "DOCKER_HOST": "unix://" + dir + "/none.sock",
	} {
		t.Setenv(k, v)
	}
	org, first, server, app := dbtest.ID(1), dbtest.ID(11), dbtest.ID(12), dbtest.ID(21)
	conn, err := db.Open(testLog, dsn)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.SeedServer(t, conn, org, first) // the oldest server: the standalone's embedded agent reports as this one
	dbtest.Exec(t, conn, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box2', '2100-01-01 00:00:00')`, server, org)
	dbtest.SeedApp(t, conn, app, server, "Blog")
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	deps := boot(ctx, testLog, config.NewServerConfig(topology))
	if _, err := deps.ServerRepository.SaveCapabilities(ctx, server, nil, map[string]bool{command.FeatureTunnel: true}); err != nil {
		t.Fatal(err)
	}
	cf := deps.Cloudflare
	if _, err := cf.Connect(ctx, org, fake.Token, ""); err != nil {
		t.Fatal(err)
	}
	if err := cf.ClaimTunnel(ctx, server, app, []string{"blog.example.com"}); err != nil {
		t.Fatal(err)
	}
	cf.OnState(ctx, server, command.TunnelState{Epoch: 1, Seq: 1, Container: command.TunnelContainerNone,
		Apps: []command.TunnelApp{{AppID: app, Routes: []command.TunnelRoute{{Hostname: "blog.example.com", Port: 20001}}}}})
	for deadline := time.Now().Add(resultTimeout); len(fake.Tunnels()) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no tunnel: the Cloudflare worker does not run")
		}
	}
}

// Not parallel, like the one below: both change the environment.
func TestBootstrapStandaloneStartsCloudflare(t *testing.T) {
	bootPublishes(t, "standalone", func(ctx context.Context, log *logger.Logger, cfg *config.ServerConfig) *bootstrap.Deps {
		deps, err := bootstrap.BootstrapStandalone(ctx, log, cfg, bootstrap.StartEmbedded(ctx, log, cfg))
		if err != nil {
			t.Fatal(err)
		}
		return deps
	})
}

func TestBootstrapAPIStartsCloudflare(t *testing.T) {
	if dbtest.Driver(t) != backend.Postgres {
		t.Skip("the distributed API needs Postgres (make test-pg)")
	}
	t.Setenv("REDIS_ADDR", miniredis.RunT(t).Addr())
	t.Setenv("REDIS_TLS", "false")
	t.Setenv("REDIS_USERNAME", "")
	t.Setenv("REDIS_PASSWORD", "")
	bootPublishes(t, "distributed", bootstrap.BootstrapAPI)
}
