package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	appagent "winterflow/internal/app/agent"
	agentruntime "winterflow/internal/app/agent/runtime"
	"winterflow/internal/app/web"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/transport/bus"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
	"winterflow/pkg/version"
)

func serve(p Program, args []string, stderr io.Writer) int {
	searched, none := "./.env, then "+systemEnvFile, "no .env or "+systemEnvFile+" found, using system environment variables"
	if p == Agent {
		searched, none = "./.env", ".env not found, using system environment variables"
	}
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	envFile := flags.String("env-file", "", "env file to load (default: "+searched+")")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}

	given := settingsGiven()
	env := os.Environ()
	loaded, err := loadEnv(p, *envFile)
	log := logger.NewLogger(logger.LoggerConfiguration{
		LogLevel: os.Getenv("LOG_LEVEL"),
		Service:  p.Name,
	})
	usable := func() bool {
		switch {
		case err == nil:
		case *envFile != "":
			log.Error("failed to load env file", "file", *envFile, "error", err)
			return false
		case p == Agent || errors.Is(err, fs.ErrNotExist):
			log.Info(none)
		case given && loaded != ownEnvFile:
			// The units of install.sh and ship have systemd load that file.
			log.Warn("The settings file can't be read, so the settings systemd loaded are used.", "error", err)
		default:
			// The file may say that this server is connected to the cloud. With
			// the defaults instead, anybody could claim it. That holds under
			// systemd too for ./.env, which the units don't load.
			log.Error("The settings file can't be read, so Winterflow doesn't start. Fix it, or name another one with -env-file.", "error", err)
			return false
		}
		return true
	}
	if !usable() {
		return 1
	}
	log.Info("Service starting", "pid", os.Getpid(), "version", version.GetVersion())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// What this server is, a running connect may be changing. So that is decided
	// under the lock, which connect has until the settings are written, and from
	// what they say then.
	before, _ := connected(p, config.NewServerConfig("standalone"))
	beforeLock()
	dataDir := config.NewServerConfig("standalone").GetAgentDataDir()
	release, lockErr := serverstate.Lock(dataDir)
	defer func() { release() }()
	if release == nil {
		release = func() {}
	}
	if running := (serverstate.ErrRunning{}); errors.As(lockErr, &running) {
		log.Error("Winterflow doesn't start: another process runs this server, or is connecting it. End that one, or wait for it.", "data_dir", dataDir, "pid", running.PID)
		return 1
	}
	restoreEnv(env)
	loaded, err = loadEnv(p, *envFile)
	if err != nil && !usable() {
		return 1
	}
	if err != nil {
		loaded = "" // it was only looked for
	}
	if now := config.NewServerConfig("standalone").GetAgentDataDir(); now != dataDir {
		log.Error("The settings name another data folder than a moment ago. Start Winterflow again.", "was", dataDir, "is", now)
		return 1
	}

	cfg, err := newConfig(p)
	if err != nil {
		log.Error("Whether this server is connected to Winterflow cloud can't be checked, so Winterflow doesn't start.", "error", err)
		return 1
	}
	if cfg.IsConnected() && !before && given {
		// systemd loaded the settings before they were changed.
		log.Error("This server was connected to Winterflow cloud while it started. It has to start again with its new settings.")
		return 1
	}
	if errors.Is(lockErr, errors.ErrUnsupported) {
		log.Warn("The disk of the data folder has no locks, so nothing notices when this server is started twice, or connected while it runs.", "data_dir", dataDir, "error", lockErr)
		lockErr = nil
	}
	if cfg.EverConnected() {
		// Without the lock only the UI waits, not the agent.
		var lock func() (func(), error)
		if lockErr != nil {
			lock = func() (func(), error) {
				release, err := serverstate.Lock(dataDir)
				if errors.Is(err, errors.ErrUnsupported) {
					return func() {}, nil
				}
				return release, err
			}
		}
		if cfg.IsDisconnected() {
			cfg.SetRestoreCommand(restoreCommand(p, *envFile, loaded, given))
			return runDisconnected(ctx, cfg, lock, log)
		}
		if lockErr == nil {
			if err := serverstate.ForgetCutCommit(dataDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Warn("What is left of a disconnect that was cut short can't be removed. It has the hash of a password.", "data_dir", dataDir, "error", err)
			}
		}
		return runConnected(ctx, cfg, recoveryCommand(p, *envFile, loaded, given), lock, log)
	}
	if lockErr != nil {
		log.Error("Whether another process runs this server can't be checked, so Winterflow doesn't start.", "data_dir", dataDir, "error", lockErr)
		return 1
	}
	cfg.SetRestoreCommand(restoreCommand(p, *envFile, loaded, given))
	runStandalone(ctx, cfg, log)
	return 0
}

// beforeLock is a variable for the tests.
var beforeLock = func() {}

// restoreEnv makes the process's environment env again. What is right already is
// left alone, so that nobody who reads it meanwhile misses it.
func restoreEnv(env []string) {
	want := make(map[string]string, len(env))
	for _, v := range env {
		if name, value, ok := strings.Cut(v, "="); ok && name != "" {
			want[name] = value
		}
	}
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if _, ok := want[name]; !ok {
			_ = os.Unsetenv(name)
		}
	}
	for name, value := range want {
		if now, ok := os.LookupEnv(name); !ok || now != value {
			_ = os.Setenv(name, value)
		}
	}
}

// runStandalone is the API, the web UI and the agent in one process, until
// ctx is done. With WEB_PORT=0 nothing listens, and the rest goes on: the apps,
// and the recording of their history.
//
// Without its database there is no API either, so nothing listens that could let
// somebody register, but the agent runs: the apps' ingress, backups and source
// updates must not stop because of it.
func runStandalone(ctx context.Context, cfg *config.ServerConfig, log *logger.Logger) {
	listens := web.ReportWebEnv(cfg, log).Port != 0
	if !listens {
		log.Warn("WEB_PORT=0 switches the web UI off. The apps on this server keep running and its history is recorded, but they cannot be managed.")
	}
	agent := bootstrap.StartEmbedded(ctx, log, cfg)
	s := &standalone{}
	go answerCopyRequests(ctx, copyLook, cfg.GetAgentDataDir(), s.database, log)
	opened := make(chan *bootstrap.Deps, 1)
	go func() {
		defer close(opened)
		if deps := s.open(ctx, func() (*bootstrap.Deps, error) { return bootstrap.BootstrapStandalone(ctx, log, cfg, agent) }, log); deps != nil {
			opened <- deps
		}
	}()
	var deps *bootstrap.Deps
	select {
	case deps = <-opened:
	case <-ctx.Done():
		// Checking a big database, say, can't be interrupted.
		select {
		case deps = <-opened:
		case <-time.After(consoleWait):
			log.Warn("The database was still being opened. The server stops without waiting for it.")
		}
	}
	if deps == nil {
		log.Info("server gracefully stopped")
		return
	}
	if !listens {
		log.Info("Winterflow is running without the web UI.")
		<-ctx.Done()
		closeDatabase(deps, log)
		log.Info("server gracefully stopped")
		return
	}
	srv := web.NewServer(ctx, deps)

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Fatal(err)
	}
	closeDatabase(deps, log)
	log.Info("server gracefully stopped")
}

// databaseRetry is the first pause before a standalone's database is tried again.
// A variable for the tests.
var databaseRetry = consoleRetry

// standalone is the state of a standalone's database.
type standalone struct {
	mu   sync.Mutex
	deps *bootstrap.Deps // nil until it is open
	why  string          // it isn't, for people
}

// database is the server's database, or why there is none.
func (s *standalone) database() (*bootstrap.Database, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deps == nil {
		return nil, cmp.Or(s.why, "Winterflow is still opening this server's database.")
	}
	return s.deps.Database, "This server's database is not a file of its own, but the one in Postgres that DATABASE_URL names."
}

// open tries until the database is open or ctx is done, when it answers nil. The
// reason is logged at once, when it changes and every hour: nothing else says
// it, since there is no UI.
func (s *standalone) open(ctx context.Context, try func() (*bootstrap.Deps, error), log *logger.Logger) *bootstrap.Deps {
	var logged time.Time
	for wait := databaseRetry; ; wait = min(wait*2, consoleRetryMax) {
		deps, err := try()
		if err == nil {
			if !logged.IsZero() {
				log.Info("The database is open now.")
			}
			s.mu.Lock()
			s.deps = deps
			s.mu.Unlock()
			return deps
		}
		if ctx.Err() != nil {
			return nil
		}
		why := "The database can't be used, so there is no web UI and no history is recorded: " + sentence(err.Error())
		if why != s.why || time.Since(logged) >= refusalEvery {
			log.Error(why + " The apps, their ingress, backups and source updates go on. It is tried again by itself.")
			logged = time.Now()
		}
		s.mu.Lock()
		s.why = why
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// closeDatabase leaves the database as one complete file, for who reads it
// while Winterflow is stopped.
func closeDatabase(deps *bootstrap.Deps, log *logger.Logger) {
	if deps.Database == nil {
		return
	}
	if err := deps.Database.Conn.Shutdown(); err != nil {
		log.Warn("The database was not closed cleanly. The next start goes on from there.", "error", err)
	}
}

// runConnected is the agent of a server connected to Winterflow cloud: the
// commands come over its stream to a hub, and from the local UI, which runs
// beside it. Each gets the answers to its own, and both the events. It returns
// the exit code once ctx is done, and not before: without the cloud, for
// however long, the apps, the backups and the local UI go on. makeKey is the
// command that makes a recovery key, which the UI shows, and lock what it has
// to take before it opens the database, if anything. Once the server was
// disconnected it ends with an error code, so that it is started again as what
// it is now.
func runConnected(ctx context.Context, cfg *config.ServerConfig, makeKey string, lock func() (func(), error), log *logger.Logger) int {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var left atomic.Bool
	go watchDisconnect(ctx, cfg.GetAgentDataDir(), func() { left.Store(true); stop() }, log)

	// Without an id there is no certificate either, and without a certificate
	// the agent doesn't connect and says why.
	agentID := appagent.ConnectedServerID(cfg)

	agent := grpcagent.NewAgent(log, cfg, agentID)

	rt, ui := newConnected(ctx, cfg, func(kind bus.EventKind, payload []byte) error {
		return agent.SendEvent(string(kind), payload)
	}, log)
	ui.cloud, ui.command, ui.lock = agent.CloudState, makeKey, lock

	agent.SetCapabilities(rt.Capabilities())
	agent.SetFeatures(rt.Features())
	// The name the control plane knows an agent by, whatever it was built as.
	agent.SetApps([]*proto.App{{
		AppId:           "winterflow-agent",
		Name:            "Winterflow Agent",
		Version:         version.GetVersion(),
		ProtocolVersion: "1.0.0",
	}})
	// Incoming hub commands are executed by the runtime's dispatcher.
	agent.SetDispatcher(rt.Dispatcher)
	agent.SetOnStream(spaced(ctx, announceGap, rt.Announce))

	// Supervise the connection: connect, register, stream, and reconnect with
	// backoff on failure, until ctx is canceled.
	log.Info("Starting agent connection supervisor", "agent_id", agentID)
	ended := make(chan error, 1)
	go func() { ended <- agent.Run(ctx) }()

	// Settings, tunnel and status events, and the source poller. What they
	// send while the stream is down is skipped, and the state is sent again
	// once it is back.
	rt.Run(ctx)

	consoleCtx, stopConsole := context.WithCancel(ctx)
	consoleEnded := ui.start(consoleCtx)
	go answerCopyRequests(ctx, copyLook, cfg.GetAgentDataDir(), ui.database, log)
	defer func() {
		stopConsole()
		waitForConsole(consoleEnded, consoleWait, log)
	}()

	// Status monitoring routine
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				log.Info("Agent status",
					"agent_id", agentID,
					"cloud", agent.CloudState().State,
					"connected", agent.IsConnected(),
					"registered", agent.IsRegistered(),
					"stream_active", agent.IsStreamActive())
			}
		}
	}()

	log.Info("Agent is running", "agent_id", agentID)
	if code := waitForAgent(ctx, ended, agent.Stop, log); !left.Load() {
		return code
	}
	return 1
}

// announceGap is the least time between two announces that new streams cause: a
// hub that accepts the agent and drops it again would otherwise cost a docker
// ps and a tunnel pass each second.
const announceGap = 10 * time.Second

// spaced has f called at most once every gap: a call that comes too early is made
// up for by one at the end of the gap, so f always runs after the last call.
// The first is not delayed. Nothing is made up for once ctx is done.
func spaced(ctx context.Context, gap time.Duration, f func()) func() {
	var mu sync.Mutex
	var last time.Time
	waiting := false
	return func() {
		mu.Lock()
		if waiting {
			mu.Unlock()
			return
		}
		if early := gap - time.Since(last); !last.IsZero() && early > 0 {
			waiting = true
			mu.Unlock()
			time.AfterFunc(early, func() {
				mu.Lock()
				waiting, last = false, time.Now()
				mu.Unlock()
				if ctx.Err() == nil {
					f()
				}
			})
			return
		}
		last = time.Now()
		mu.Unlock()
		f()
	}
}

// newRuntime is a variable for the tests, which count the agents.
var newRuntime = agentruntime.New

// newConnected is the agent's runtime and the local UI beside it. The events go
// to cloud, unless it is nil, and to the UI, neither of which can hold up the
// other or the agent.
func newConnected(ctx context.Context, cfg *config.ServerConfig, cloud appagent.EventSink, log *logger.Logger) (*agentruntime.Runtime, *console) {
	var ui *console
	sinks := []appagent.EventSink{func(kind bus.EventKind, payload []byte) error { return ui.event(kind, payload) }}
	if cloud != nil {
		sinks = append([]appagent.EventSink{cloud}, sinks...)
	}
	events := appagent.NewFanout(log, sinks...)
	rt := newRuntime(ctx, cfg, events.Send, log)
	ui = newConsole(cfg, rt, log)
	// Only now, as it uses ui. What was sent before waits in the queues.
	go events.Run(ctx)
	return rt, ui
}

// consoleWait is how long the local UI may take to end. By itself it needs at
// most consoleStop and consoleClose, but checking a big database, say, can't be
// interrupted. A variable for the test.
var consoleWait = 15 * time.Second

// waitForConsole waits for the local UI to end, but not for ever: it must not
// hold up the agent's own end.
func waitForConsole(ended <-chan struct{}, atMost time.Duration, log *logger.Logger) {
	select {
	case <-ended:
	case <-time.After(atMost):
		log.Warn("The local UI did not end in time. The server stops without waiting for it.")
	}
}

// refusalEvery is how often the log repeats that the cloud refuses this server.
const refusalEvery = time.Hour

// waitForAgent waits for ctx, then stops the agent and returns the exit code.
// The end of the connection, because the cloud does not know this server any
// more, ends nothing else. It is logged at once and then again and again: with
// WEB_PORT=0 the log is the only place that says it.
func waitForAgent(ctx context.Context, ended <-chan error, stop func(context.Context) error, log *logger.Logger) int {
	var again <-chan time.Time
	for waiting := true; waiting; {
		select {
		case err := <-ended:
			ended = nil
			if errors.Is(err, grpcagent.ErrRevoked) {
				log.Error(grpcagent.RefusedReason)
				ticker := time.NewTicker(refusalEvery)
				defer ticker.Stop()
				again = ticker.C
			}
		case <-again:
			log.Error(grpcagent.RefusedReason)
		case <-ctx.Done():
			waiting = false
		}
	}
	log.Info("Shutdown signal received, starting graceful shutdown")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := stop(shutdownCtx); err != nil {
		log.Error("Error during shutdown", "error", err)
		return 1
	}
	log.Info("Agent gracefully stopped")
	return 0
}
