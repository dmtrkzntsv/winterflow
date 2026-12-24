package bootstrap

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"time"
	appagent "winterflow/internal/app/agent"
	"winterflow/internal/app/agent/backup"
	agentsrv "winterflow/internal/infra/agent/service"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/db"
	serverrepo "winterflow/internal/infra/db/repository/server"
	ingresscaddy "winterflow/internal/infra/ingress/caddy"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/sysmetrics"
	"winterflow/internal/infra/transport/bus"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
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
	dbconn, err := db.Open(log, cfg.GetDbURL())
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}

	// Identical core wiring to the distributed API; Redis is replaced by an
	// in-memory bus. No hub registry: every command goes to the plain request
	// queue the in-process bridge drains (hubs.SingleQueue).
	b := membus.NewBus(log)
	deps, serverRepo := WireCore(ctx, b, dbconn, cfg, log)

	// In-process bridge: consumes the request queue and runs commands against
	// the local Docker Compose orchestrator (the standalone Hub + agent). The
	// ingress manager owns the embedded reverse proxy; a start failure
	// disables ingress but never the server.
	orchestrator := dockercompose.NewRepository(cfg, log)
	// Settings first: a first start copies the old env options into
	// settings.json before anything reads or saves one.
	orchestrator.Settings().Init(os.LookupEnv)
	// One board holds the agent's settings problems; everything that
	// reports one gets this board.
	board := agentsettings.NewBoard(log)
	// The proxy follows the ingress settings for the agent's lifetime;
	// what it can't do is reported on the board, never fatal.
	ingressManager := ingresscaddy.NewManager(cfg, board, log)
	ingressManager.Start(ctx, orchestrator.Settings().Load().Values.Ingress)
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
	// Shared-variable reloads run on their own goroutine: the bridge drains
	// every command on one goroutine, so vars.reload only queues work.
	reloads := appagent.NewReloadWorker(orchestrator, sink, log)
	go reloads.Run(ctx)
	agentDispatcher := appagent.NewDispatcher(orchestrator, ingressManager, log).WithReloads(reloads)
	// Backups run on their own goroutine, never on the bridge's.
	backups := backup.New(orchestrator, cfg.GetAgentDataDir(), log)
	agentDispatcher.SetBackups(backups)
	// The snapshot carries each app's backup health too and lets the metrics
	// reporter reuse the status reporter's `docker ps` instead of running its
	// own.
	statusSnapshot := appagent.NewStatusSnapshot(appagent.WithBackupHealth(orchestrator, backups))
	// The processes tab reads /proc on request; the snapshot names each
	// container's app. Command lines of containers running a command given
	// a secret are hidden.
	procs := sysmetrics.NewProcesses("/", runtime.NumCPU())
	procs.HideContainers(orchestrator.ExecSecretContainers)
	agentDispatcher.SetProcesses(appagent.NewProcessLister(procs, statusSnapshot))
	// Resource metrics (server.metrics every 60 s, plus the disk scan)
	// through the same events path, as the monitoring settings say; a save
	// switches them while the agent runs.
	monitor := appagent.NewMonitor(cfg.GetAgentDataDir(), statusSnapshot, orchestrator, sink, board, log)
	monitor.Start(ctx, orchestrator.Settings().Load().Values.Monitoring)
	// Settings saves apply at once; the bridge runs them off its goroutine
	// (command.OffBridge). Wired before the bridge serves a command, after
	// the proxy and the monitor started: their Start sets what they run,
	// which an earlier save would lose.
	settings := appagent.NewSettingsService(orchestrator.Settings(), ingressManager, monitor, board, log)
	agentDispatcher.SetSettings(settings)
	// The Cloudflare tunnel: made before any command can give out a port,
	// since it holds the ones a tunnel hostname may still lead to.
	tunnel := appagent.WireTunnel(cfg, orchestrator, agentDispatcher, board, log)
	go appagent.RunBackups(ctx, orchestrator, backups, log)
	// App commands talk to the Docker daemon's unix socket; the runs a
	// previous start left live are swept (at most a minute, instant with
	// none) before the bridge serves a command. Each change of a run goes
	// out as an exec.run event through the same sink.
	execEvents := appagent.NewExecEvents(log)
	orchestrator.OnExecChange(execEvents.Publish)
	go execEvents.Run(ctx, sink)
	orchestrator.EnableExec(ctx)
	bridge := appagent.NewInProcessBridge(b, cfg, agentDispatcher, log)
	if err := bridge.Start(ctx); err != nil {
		log.Fatalf("failed to start in-process bridge: %v", err)
	}
	// Only now can a dispatched command be consumed (membus drops messages
	// without a subscriber), so the rollout worker starts after the bridge,
	// and so does the settings service, which sends agent.settings on every
	// change and once a minute: the API answers its first event by reading
	// the settings.
	go settings.Run(ctx, sink)
	if tunnel != nil {
		go tunnel.Run(ctx, sink)
	}
	StartRollouts(ctx, deps)
	StartCloudflare(ctx, deps)
	StartCatalog(ctx, deps)

	// Report the embedded server's capabilities (specs, IP, version, public
	// key) through the same events path a distributed agent's registration
	// uses. Retries until the server has been claimed (no id to attach them to
	// before that), then exits.
	go publishEmbeddedCapabilities(ctx, b, serverRepo, cfg, log, ingressManager.Status().Running)

	// Standalone has no gRPC Hub forwarding agent events; the embedded agent is
	// the box itself. Run the same status reporter the distributed agent runs,
	// publishing apps.status straight onto the in-process events queue — that
	// feeds the status cache (doubling as the liveness pulse) and the SSE push.
	go appagent.RunStatusReporter(ctx, statusSnapshot, sink, 30*time.Second, backups.Changed(), log)

	// Auto-update for git-sourced apps.
	go appagent.RunSourcePoller(ctx, orchestrator, appagent.AfterSourceUpdate(ctx, backups.Reload, ingressManager, tunnel, log), log)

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
func publishEmbeddedCapabilities(ctx context.Context, b bus.Bus, serverRepo *serverrepo.Repo, cfg *config.ServerConfig, log *logger.Logger, ingressEnabled bool) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		id, ok, err := serverRepo.FirstServerID(ctx)
		if err == nil && ok {
			caps := appagent.HostCapabilities(cfg.GetAgentDataDir())
			if point, err := crypto.PublicKeyPointFromCertPath(cfg.GetAgentCertPath()); err == nil {
				caps["public_key"] = point
			}
			features := appagent.Features(ingressEnabled)
			body, err := json.Marshal(capabilitiesEvent{Capabilities: caps, Features: features})
			if err != nil {
				log.Error("marshal embedded capabilities", err)
				return
			}
			if err := b.Publish(ctx, cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: id, Kind: bus.EventCapabilities, Payload: body}); err != nil {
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
