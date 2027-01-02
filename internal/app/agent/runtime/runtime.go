// Package runtime is the agent itself, the same in every program that has
// one: the Docker Compose orchestrator, the ingress, settings, app commands,
// reloads, backups, monitoring and the tunnel, wired once. Who sends the
// commands and where the events go is the program's business: it dispatches
// through Runtime.Dispatcher and gives New a sink.
package runtime

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/app/agent/backup"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/alertrules"
	ingresscaddy "winterflow/internal/infra/ingress/caddy"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/sysmetrics"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/logger"
)

// statusInterval is the time between two apps.status reports.
const statusInterval = 30 * time.Second

// Runtime is a wired agent. Everything in it ends with the context given to
// New and Run; there is nothing to stop or wait for.
type Runtime struct {
	Dispatcher   *appagent.Dispatcher
	Orchestrator *dockercompose.Repository
	// Board holds the agent's settings problems; everything that reports
	// one gets this board.
	Board *agentsettings.Board
	// RecoveryKeys are this server's, nil when it isn't connected to the
	// cloud. Whoever reads or writes them in this process uses this store: it
	// stays with the server id of the process's start.
	RecoveryKeys *recoverykeys.Store
	// AlertRules are the organization's, as the cloud last sent them; nil when
	// the server isn't connected to it.
	AlertRules *alertrules.Store
	// SameConnection reports whether the server still has the connection to the
	// cloud that the process started with, nil when it isn't connected.
	SameConnection func() bool

	cfg      *config.ServerConfig
	log      *logger.Logger
	sink     appagent.EventSink
	ingress  *ingresscaddy.Manager
	backups  *backup.Scheduler
	status   *appagent.StatusSnapshot
	settings *appagent.SettingsService
	tunnel   *appagent.TunnelService   // nil: not on this platform
	recovery *appagent.RecoveryService // nil: not connected to the cloud
	announce chan struct{}             // asks for a status report
	// ingressAtStart is the ingress feature: whether the proxy ran once New
	// was done. Later switches reach the API through the settings.
	ingressAtStart bool
}

// New wires everything and returns once commands may be served (the exec
// sweep is done, at most a minute). Goroutines that only queue or wait may
// already run, as may backups and monitoring, which sends its samples to
// sink. sink takes every event the agent sends by itself (status, reload
// outcomes, command runs); an error means the event was not delivered, nil only
// that sink took it (see appagent.EventSink).
func New(ctx context.Context, cfg *config.ServerConfig, sink appagent.EventSink, log *logger.Logger) *Runtime {
	orchestrator := dockercompose.NewRepository(cfg, log)
	// Settings first: a first start copies the old env options into
	// settings.json before anything reads or saves one.
	orchestrator.Settings().Init(os.LookupEnv)
	board := agentsettings.NewBoard(log)
	// The ingress manager owns the embedded reverse proxy, which follows the
	// ingress settings for the agent's lifetime; what it can't do is
	// reported on the board, never fatal.
	ingressManager := ingresscaddy.NewManager(cfg, board, log)
	ingressManager.Start(ctx, orchestrator.Settings().Load().Values.Ingress)

	// App commands talk to the Docker daemon's unix socket; the runs a
	// previous agent left live are swept (at most a minute, instant with
	// none) before any command can arrive. The feature exec says this agent
	// knows the exec commands; without a usable endpoint they answer why.
	// Each change of a run is queued as an exec.run event and sent through
	// the sink, from before the sweep on, so the sweep's don't fill the
	// queue. Those a gRPC agent has no stream for yet are dropped; the new
	// epoch in the first status report makes the API read the history
	// instead.
	execEvents := appagent.NewExecEvents(log)
	orchestrator.OnExecChange(execEvents.Publish)
	go execEvents.Run(ctx, sink)
	orchestrator.EnableExec(ctx)

	// Shared-variable reloads run on their own goroutine, never inside a
	// command handler: vars.reload only queues work.
	reloads := appagent.NewReloadWorker(orchestrator, sink, log)
	go reloads.Run(ctx)
	dispatcher := appagent.NewDispatcher(orchestrator, ingressManager, log).WithReloads(reloads)
	// Backups run on their own goroutine too, started below.
	backups := backup.New(orchestrator, cfg.GetAgentDataDir(), log)
	dispatcher.SetBackups(backups)
	// The snapshot carries each app's backup health too and lets the metrics
	// reporter reuse the status reporter's `docker ps` instead of running its
	// own.
	source := appagent.WithBackupHealth(orchestrator, backups)
	// A connected server keeps the organization's alert rules, and its reports
	// say which.
	var owner func() string
	var alertRules *alertrules.Store
	if cfg.IsConnected() {
		owner = appagent.KeyOwner(cfg)
		alertRules = alertrules.New(filepath.Join(cfg.GetAgentDataDir(), "alerts"))
		dispatcher.SetAlertRules(alertRules)
		source = appagent.WithAlertsRevision(source, alertRules, owner)
	}
	status := appagent.NewStatusSnapshot(source)
	// The processes tab reads /proc on request; the snapshot names each
	// container's app. Command lines of containers running a command given
	// a secret are hidden.
	procs := sysmetrics.NewProcesses("/", goruntime.NumCPU())
	procs.HideContainers(orchestrator.ExecSecretContainers)
	dispatcher.SetProcesses(appagent.NewProcessLister(procs, status))

	// Resource metrics: a server.metrics event every 60 s (procfs/cgroupfs
	// reads, no forks) plus the disk scan, as the monitoring settings say;
	// a save switches them while the agent runs.
	monitor := appagent.NewMonitor(cfg.GetAgentDataDir(), status, orchestrator, sink, board, log)
	monitor.Start(ctx, orchestrator.Settings().Load().Values.Monitoring)

	// Settings saves apply at once. Only now, with the proxy and the
	// monitor started, may one be served: their Start sets what they run,
	// which an earlier save would lose.
	settings := appagent.NewSettingsService(orchestrator.Settings(), ingressManager, monitor, board, log)
	dispatcher.SetSettings(settings)
	// The Cloudflare tunnel: made before any command can give out a port,
	// since it holds the ones a tunnel hostname may still lead to.
	tunnel := appagent.WireTunnel(cfg, orchestrator, dispatcher, board, log)
	// Keys are for the local UI of a connected server; elsewhere people sign in
	// with an account.
	var recovery *appagent.RecoveryService
	var keys *recoverykeys.Store
	var same func() bool
	if cfg.IsConnected() {
		keys = recoverykeys.New(cfg.GetAgentDataDir(), owner)
		recovery = appagent.NewRecoveryService(keys)
		same = appagent.SameConnection(cfg, owner)
		recovery.SetCurrent(same)
		if appagent.CertifiedOwner(cfg, owner) {
			if err := keys.DropOthers(); err != nil {
				log.Warn("the recovery keys of this server's earlier connections could not be removed", "error", err)
			}
		}
		dispatcher.SetRecovery(recovery)
	}
	// An apps folder that is back (its disk mounted late) is read again by
	// whatever read it while it was missing.
	orchestrator.OnAppsFolderBack(appagent.AfterSourceUpdate(ctx, backups.Reload, ingressManager, tunnel, log))
	// After the tunnel, whose hooks are set on the orchestrator the backups
	// use.
	go appagent.RunBackups(ctx, orchestrator, backups, log)

	return &Runtime{
		Dispatcher: dispatcher, Orchestrator: orchestrator, Board: board,
		cfg: cfg, log: log, sink: sink,
		ingress: ingressManager, backups: backups, status: status, settings: settings, tunnel: tunnel, recovery: recovery, RecoveryKeys: keys, SameConnection: same, AlertRules: alertRules,
		announce:       make(chan struct{}, 1),
		ingressAtStart: ingressManager.Status().Running,
	}
}

// Run starts what talks upstream (settings service, tunnel, status reporter,
// source poller) and returns. Call it once the command path is up: the API
// answers the first events with commands, which would be lost before that.
func (r *Runtime) Run(ctx context.Context) {
	// The service sends agent.settings on every change and once a minute.
	go r.settings.Run(ctx, r.sink)
	if r.tunnel != nil {
		go r.tunnel.Run(ctx, r.sink)
	}
	// Periodic apps-status push: feeds the API's status cache (its liveness
	// pulse too) and the SSE live-status pipeline. A report the sink does
	// not take is skipped. A change of a backup or of the lists (the report
	// carries their revision) sends one at once, and so does Announce.
	go appagent.RunStatusReporter(ctx, r.status, r.sink, statusInterval,
		mergeNudges(ctx, mergeNudges(ctx, r.backups.Changed(), r.Orchestrator.IndexChanges()), r.announce), r.log)
	// Auto-update for git-sourced apps: polls upstreams on each app's own
	// interval and redeploys on new commits.
	go appagent.RunSourcePoller(ctx, r.Orchestrator, appagent.AfterSourceUpdate(ctx, r.backups.Reload, r.ingress, r.tunnel, r.log), r.log)
}

// Announce sends the whole state again at once: the apps' status, the settings
// event and the tunnel's state. It is for a receiver that was not there when
// they were sent, such as a new stream to the cloud. It doesn't wait, and
// several calls in a row may be one.
func (r *Runtime) Announce() {
	select {
	case r.announce <- struct{}{}:
	default:
	}
	r.settings.Announce()
	if r.tunnel != nil {
		r.tunnel.Announce()
	}
}

// mergeNudges delivers after either a or b did; nudges not taken yet are one.
func mergeNudges(ctx context.Context, a, b <-chan struct{}) <-chan struct{} {
	out := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-a:
			case <-b:
			}
			select {
			case out <- struct{}{}:
			default:
			}
		}
	}()
	return out
}

// Capabilities are the host's facts (platform, hardware, outbound IP), the
// Go version and public_key, the agent's EC public key, which the API hands
// to the browser to encrypt app secrets with. They are read at each call: a
// new standalone makes its key only when it registers, after New.
func (r *Runtime) Capabilities() map[string]string {
	caps := appagent.HostCapabilities(r.cfg.GetAgentDataDir())
	caps["go_version"] = goruntime.Version()
	// From the key itself, so it outlives a lost certificate.
	if point, err := crypto.PublicKeyPointFromKeyPath(r.cfg.GetAgentKeyPath()); err == nil {
		caps["public_key"] = point
	} else {
		r.log.Warn("failed to export agent public key", "error", err)
	}
	return caps
}

// Features are the features this agent reports when it registers.
func (r *Runtime) Features() map[string]bool {
	features := appagent.Features(r.ingressAtStart)
	if r.recovery != nil {
		features[command.FeatureRecoveryKeys] = true
		// Nobody else asks for the history of this server's own database.
		features[command.FeatureHistory] = true
	}
	if r.AlertRules != nil {
		features[command.FeatureAlertsSync] = true
	}
	return features
}

// SetConsole gives what says where the local UI of a connected server is,
// which recovery.list answers with the keys. Until then it reads as off.
func (r *Runtime) SetConsole(info func() command.ConsoleInfo) {
	if r.recovery != nil {
		r.recovery.SetConsole(info)
	}
}
