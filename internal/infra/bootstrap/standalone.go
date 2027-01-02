package bootstrap

import (
	"context"
	"encoding/json"
	"time"
	appagent "winterflow/internal/app/agent"
	agentruntime "winterflow/internal/app/agent/runtime"
	agentsrv "winterflow/internal/infra/agent/service"
	serverrepo "winterflow/internal/infra/db/repository/server"
	"winterflow/internal/infra/transport/bus"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

// BootstrapStandalone wires the single-process topology: SQLite-backed services
// and the embedded agent. Until a server is claimed it keeps the agent's
// identity (agent.key + agent.crt in HUB_CERT_DIR; no CA or hub certificate:
// nothing dials a hub) and one claimable registration for it.
//
// The app pipeline runs entirely in-process: an in-memory bus carries the same
// command/response messages the distributed topology uses, an in-process bridge
// replaces the gRPC Hub, and the Docker Compose orchestrator executes commands
// locally. This proves the layered design supports the single-server app.
func BootstrapStandalone(ctx context.Context, log *logger.Logger, cfg *config.ServerConfig) *Deps {
	if err := cfg.ValidateDatabaseURL(); err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}
	dbconn, owner, err := openStandaloneDB(ctx, log, cfg)
	if err != nil {
		log.Fatalf("The database can't be used, so Winterflow doesn't start: %v", err)
	}

	// Identical core wiring to the distributed API; Redis is replaced by an
	// in-memory bus. No hub registry: every command goes to the plain request
	// queue the in-process bridge drains (hubs.SingleQueue).
	b := membus.NewBus(log)
	deps, serverRepo := WireCore(ctx, b, dbconn, cfg, log, func(o *coreOptions) { o.onNewAccount = owner.making })
	if path := cfg.DatabasePath(); path != "" {
		deps.Database = &Database{Conn: dbconn, Path: path}
		startDailyCopy(ctx, cfg, deps.Database, log)
	}

	// One sink for every embedded-agent event (status, reload outcomes,
	// command runs):
	// straight onto the in-process events queue. Until the embedded server
	// is claimed there is no server id to report as, so events are skipped.
	sink := func(kind bus.EventKind, payload []byte) error {
		id, ok, err := serverRepo.FirstServerID(ctx)
		if err != nil || !ok {
			return err
		}
		return b.Publish(ctx, cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: id, Kind: kind, Payload: payload})
	}
	rt := agentruntime.New(ctx, cfg, sink, log)
	// In-process bridge: consumes the request queue and runs commands against
	// the local Docker Compose orchestrator (the standalone Hub + agent).
	bridge := appagent.NewInProcessBridge(b, cfg, rt.Dispatcher, log)
	if err := bridge.Start(ctx); err != nil {
		log.Fatalf("failed to start in-process bridge: %v", err)
	}
	// Only now can a dispatched command be consumed (membus drops messages
	// without a subscriber), so the rollout worker starts after the bridge,
	// and so does what the runtime sends: the API answers its first settings
	// event by reading the settings. Its status reports feed the status cache
	// (doubling as the liveness pulse) and the SSE push.
	rt.Run(ctx)
	StartRollouts(ctx, deps)
	StartCloudflare(ctx, deps)
	StartCatalog(ctx, deps)

	// Report the embedded server's capabilities (specs, IP, version, public
	// key) through the same events path a distributed agent's registration
	// uses. Retries until the server has been claimed (no id to attach them to
	// before that), then exits.
	go publishEmbeddedCapabilities(ctx, b, serverRepo, cfg, log, rt)

	// Standalone keeps exactly one claimable registration for its embedded
	// agent until a server is claimed. Gating on "is a server claimed?" (rather
	// than "do certs exist?") means an expired or leftover registration is
	// replaced with a fresh one on boot, so the box stays claimable. Once
	// claimed, the first login's auto-claim materialized the server and this is
	// skipped.
	agentservice := agentsrv.NewAgentService(log, cfg.GetHubCertDir(), serverRepo)
	claimed, err := serverRepo.HasAnyServer(context.TODO())
	if err != nil {
		log.Fatalf("Failed to check server registration state: %v", err)
	}
	if !claimed {
		if err := serverRepo.ClearPendingRegistrations(context.TODO()); err != nil {
			log.Fatalf("Failed to clear stale registrations: %v", err)
		}
		// The code is an internal detail in standalone: the embedded server is
		// claimed automatically on first login, so there is nothing for the
		// user to "visit and enter". Keep registration silent (debug only) — no
		// pairing instructions in the CLI output.
		code := util.GenerateRandomCode(6)
		serverID, err := agentservice.Register(context.TODO(), code)
		if err != nil {
			log.Fatalf("Failed to register server: %v", err)
		}
		log.Debug("standalone server registered", "server_id", serverID)
	}

	return deps
}

// publishEmbeddedCapabilities reports the standalone box's capabilities on the
// events queue — the same EventCapabilities a distributed agent's registration
// produces — so the DB and the UI see specs/IP/version without a hub. The
// embedded server may not be claimed yet at boot; poll until it exists.
func publishEmbeddedCapabilities(ctx context.Context, b bus.Bus, serverRepo *serverrepo.Repo, cfg *config.ServerConfig, log *logger.Logger, rt *agentruntime.Runtime) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		id, ok, err := serverRepo.FirstServerID(ctx)
		if err == nil && ok {
			// Read only now: the key behind public_key is made when the
			// server registers.
			if err := PublishCapabilities(ctx, b, cfg, id, rt); err != nil {
				log.Error("publish embedded capabilities", err)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// PublishCapabilities tells the API on b what the agent in this process can do,
// as a hub does when an agent registers.
func PublishCapabilities(ctx context.Context, b bus.Bus, cfg *config.ServerConfig, serverID string, rt *agentruntime.Runtime) error {
	body, err := json.Marshal(capabilitiesEvent{Capabilities: rt.Capabilities(), Features: rt.Features()})
	if err != nil {
		return err
	}
	return b.Publish(ctx, cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: serverID, Kind: bus.EventCapabilities, Payload: body})
}
