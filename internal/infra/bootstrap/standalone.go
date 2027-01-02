package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	appagent "winterflow/internal/app/agent"
	agentruntime "winterflow/internal/app/agent/runtime"
	"winterflow/internal/domain/command"
	agentsrv "winterflow/internal/infra/agent/service"
	serverrepo "winterflow/internal/infra/db/repository/server"
	"winterflow/internal/infra/transport/bus"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

// databaseSource owns the database's problems on the agent's board.
const databaseSource = "database"

// Embedded is the agent of a standalone. It is made once and runs whether or not
// the database can be opened: the apps, their ingress, backups and source
// updates don't need it.
type Embedded struct {
	rt *agentruntime.Runtime
	// api takes the agent's events, nil until there is a database.
	api atomic.Pointer[embeddedAPI]
}

// embeddedAPI hands the agent's events to the API in the same process.
type embeddedAPI struct {
	bus   bus.Bus
	queue string
	// firstServer looks the server's id up, until there is one.
	firstServer func(context.Context) (string, bool, error)
	serverID    atomic.Pointer[string]
}

// sinkTimeout bounds the lookup of the server's id: a copy may have the
// database for itself meanwhile.
const sinkTimeout = 5 * time.Second

// StartEmbedded starts the agent of a standalone. Its events are dropped until
// BootstrapStandalone succeeded.
func StartEmbedded(ctx context.Context, log *logger.Logger, cfg *config.ServerConfig) *Embedded {
	e := &Embedded{}
	e.rt = agentruntime.New(ctx, cfg, func(kind bus.EventKind, payload []byte) error {
		if api := e.api.Load(); api != nil {
			return api.send(ctx, kind, payload)
		}
		return nil
	}, log)
	e.rt.Run(ctx)
	return e
}

// send puts an event (status, reload outcomes, command runs) straight onto the
// in-process events queue. Until the server is claimed there is no id to report
// as, so events are skipped. The id is then remembered: it never changes while
// the process runs.
func (a *embeddedAPI) send(ctx context.Context, kind bus.EventKind, payload []byte) error {
	id := a.serverID.Load()
	if id == nil {
		ctx, cancel := context.WithTimeout(ctx, sinkTimeout)
		defer cancel()
		found, ok, err := a.firstServer(ctx)
		if err != nil || !ok {
			return err
		}
		id = &found
		a.serverID.Store(id)
	}
	return a.bus.Publish(ctx, a.queue, bus.EventMessage{ServerID: *id, Kind: kind, Payload: payload})
}

// BootstrapStandalone wires the single-process topology: the API with the
// server's database (BootstrapLocal) beside the embedded agent.
//
// The app pipeline runs entirely in-process: an in-memory bus carries the same
// command/response messages the distributed topology uses, an in-process bridge
// replaces the gRPC Hub, and the Docker Compose orchestrator executes commands
// locally. This proves the layered design supports the single-server app.
//
// It answers every failure, with the database closed again, and may then be
// called again. What it started ends with ctx.
func BootstrapStandalone(ctx context.Context, log *logger.Logger, cfg *config.ServerConfig, agent *Embedded) (_ *Deps, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		if err != nil {
			cancel()
		}
	}()
	// In-process bridge: consumes the request queue and runs commands against
	// the local Docker Compose orchestrator (the standalone Hub + agent).
	b := membus.NewBus(log)
	if err := appagent.NewInProcessBridge(b, cfg, agent.rt.Dispatcher, log).Start(ctx); err != nil {
		return nil, fmt.Errorf("start the in-process bridge: %w", err)
	}
	deps, err := BootstrapLocal(ctx, agent.rt, b, cfg, log)
	if err != nil {
		return nil, err
	}

	// Only now the API gets the agent's events: it answers the first settings
	// event by reading the settings. The status reports feed the status cache
	// (doubling as the liveness pulse) and the SSE push. What was sent before is
	// made up for by sending the state again.
	servers := deps.ServerRepository.(*serverrepo.Repo)
	agent.api.Store(&embeddedAPI{bus: b, queue: cfg.GetBusEventsQueue(), firstServer: servers.FirstServerID})
	agent.rt.Announce()
	StartLocal(ctx, deps)

	// Report the embedded server's capabilities (specs, IP, version, public
	// key) through the same events path a distributed agent's registration
	// uses. Retries until the server has been claimed (no id to attach them to
	// before that), then exits.
	guard.Go(ctx, func() { publishEmbeddedCapabilities(ctx, b, servers, cfg, log, agent.rt) })
	return deps, nil
}

// BootstrapLocal is the API of a server that is managed here and not in
// Winterflow cloud, with its database, beside the agent rt, which the caller made
// and which takes the commands from b. Until a server is claimed it keeps the
// agent's identity (agent.key + agent.crt in HUB_CERT_DIR; no CA or hub
// certificate: nothing dials a hub) and one claimable registration for it. One
// that was disconnected from the cloud has its owner and its server since then:
// without them it is an error and never a server that anybody can claim.
//
// It answers every failure, with the database closed again, and may then be
// called again. What it started ends with ctx, but for the database, which the
// caller closes (Database.CloseAfter).
func BootstrapLocal(ctx context.Context, rt *agentruntime.Runtime, b bus.Bus, cfg *config.ServerConfig, log *logger.Logger) (_ *Deps, err error) {
	if err := cfg.ValidateDatabaseURL(); err != nil {
		return nil, err
	}
	dbconn, owner, err := openStandaloneDB(ctx, log, cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	done := false // also after a panic, which the caller may catch
	defer func() {
		if !done {
			cancel()
			shutdown(dbconn)
		}
	}()

	// Identical core wiring to the distributed API; Redis is replaced by an
	// in-memory bus. No hub registry: every command goes to the plain request
	// queue the in-process bridge drains (hubs.SingleQueue).
	deps, serverRepo, err := wireCore(ctx, b, dbconn, cfg, log, func(o *coreOptions) { o.onNewAccount = owner.making })
	if err != nil {
		return nil, err
	}

	claimed, err := serverRepo.HasAnyServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("check whether this server is registered: %w", err)
	}
	if !claimed {
		if cfg.IsDisconnected() {
			return nil, errors.New("The database doesn't have this server, although it was disconnected from Winterflow cloud with it. Put the right database back.")
		}
		if err := registerEmbedded(ctx, cfg, serverRepo, log); err != nil {
			return nil, err
		}
	}

	if path := cfg.DatabasePath(); path != "" {
		deps.Database = &Database{Conn: dbconn, Path: path, Damaged: owner.damage != nil}
		if owner.damage == nil {
			rt.Board.Clear(databaseSource, databaseDamaged)
			startDailyCopy(ctx, cfg, deps.Database, log)
		} else {
			rt.Board.Set(databaseSource, damagedProblem(path, owner.damage))
		}
	}
	done = true
	return deps, nil
}

// StartLocal starts what sends the agent commands by itself. Call it once the
// bridge takes them from the bus, which drops messages without a subscriber.
func StartLocal(ctx context.Context, deps *Deps) {
	StartRollouts(ctx, deps)
	StartCloudflare(ctx, deps)
	StartCatalog(ctx, deps)
}

// registerEmbedded makes the one claimable registration of a standalone that
// nobody has claimed. Asking that, rather than whether there are certificates,
// means an expired or leftover registration is replaced with a fresh one on
// boot, so the box stays claimable. Once claimed, the first login's auto-claim
// materialized the server.
func registerEmbedded(ctx context.Context, cfg *config.ServerConfig, servers *serverrepo.Repo, log *logger.Logger) error {
	if err := servers.ClearPendingRegistrations(ctx); err != nil {
		return fmt.Errorf("clear stale registrations: %w", err)
	}
	// The code is an internal detail in standalone: the embedded server is
	// claimed automatically on first login, so there is nothing for the
	// user to "visit and enter". Keep registration silent (debug only) - no
	// pairing instructions in the CLI output.
	serverID, err := agentsrv.NewAgentService(log, cfg.GetHubCertDir(), servers).Register(ctx, util.GenerateRandomCode(6))
	if err != nil {
		return fmt.Errorf("register this server: %w", err)
	}
	log.Debug("standalone server registered", "server_id", serverID)
	return nil
}

const databaseDamaged = "database.damaged"

// damagedProblem is shown for as long as Winterflow runs on a damaged database.
func damagedProblem(path string, damage error) command.Problem {
	return command.Problem{ID: databaseDamaged, Section: "file", Severity: command.SeverityError,
		Message: fmt.Sprintf("The database %s is damaged, and there is no sound copy of it. Winterflow goes on with it as before, but parts of its data may be missing, and no copies are made of it. Stop Winterflow and put a sound copy of your own in its place, or save what can be read into a new file, and put that there: sqlite3 %s .recover | sqlite3 recovered.sqlite. What was found: %s",
			path, path, command.ExternalText(damage.Error()))}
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
