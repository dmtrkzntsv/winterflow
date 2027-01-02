package cli

import (
	"context"
	"errors"
	"flag"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	appagent "winterflow/internal/app/agent"
	agentruntime "winterflow/internal/app/agent/runtime"
	"winterflow/internal/app/web"
	"winterflow/internal/infra/bootstrap"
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
	loaded, err := loadEnv(p, *envFile)
	log := logger.NewLogger(logger.LoggerConfiguration{
		LogLevel: os.Getenv("LOG_LEVEL"),
		Service:  p.Name,
	})
	switch {
	case err == nil:
	case *envFile != "":
		log.Error("failed to load env file", "file", *envFile, "error", err)
		return 1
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
		return 1
	}
	if err != nil {
		loaded = "" // it was only looked for
	}
	log.Info("Service starting", "pid", os.Getpid(), "version", version.GetVersion())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := newConfig(p)
	if err != nil {
		log.Error("Whether this server is connected to Winterflow cloud can't be checked, so Winterflow doesn't start.", "error", err)
		return 1
	}
	switch {
	case cfg.IsConnected():
		return runConnected(ctx, cfg, recoveryCommand(p, *envFile, loaded, given), log)
	case web.ReportWebEnv(cfg, log).Port == 0:
		runWithoutWeb(ctx, cfg, log)
	default:
		runStandalone(ctx, cfg, log)
	}
	return 0
}

// runStandalone is the API, the web UI and the agent in one process, until
// ctx is done.
func runStandalone(ctx context.Context, cfg *config.ServerConfig, log *logger.Logger) {
	deps := bootstrap.BootstrapStandalone(ctx, log, cfg)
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
	log.Info("server gracefully stopped")
}

// runWithoutWeb is the agent alone, for WEB_PORT=0: the apps, their ingress,
// backups and source updates go on, but there is no database, API or bridge,
// so nothing can send a command and the events go nowhere.
func runWithoutWeb(ctx context.Context, cfg *config.ServerConfig, log *logger.Logger) {
	log.Warn("WEB_PORT=0 switches the web UI off. The apps on this server keep running, but they cannot be managed.")
	drop := func(bus.EventKind, []byte) error { return nil }
	agentruntime.New(ctx, cfg, drop, log).Run(ctx)
	log.Info("Winterflow is running without the web UI.")
	<-ctx.Done()
	log.Info("server gracefully stopped")
}

// runConnected is the agent of a server connected to Winterflow cloud: the
// commands come over its stream to a hub, and from the local UI, which runs
// beside it. Each gets the answers to its own, and both the events. It returns
// the exit code once ctx is done, and not before: without the cloud, for
// however long, the apps, the backups and the local UI go on. makeKey is the
// command that makes a recovery key, which the UI shows.
func runConnected(ctx context.Context, cfg *config.ServerConfig, makeKey string, log *logger.Logger) int {
	// Without an id there is no certificate either, and without a certificate
	// the agent doesn't connect and says why.
	agentID := appagent.ConnectedServerID(cfg)

	agent := grpcagent.NewAgent(log, cfg, agentID)

	rt, ui := newConnected(ctx, cfg, func(kind bus.EventKind, payload []byte) error {
		return agent.SendEvent(string(kind), payload)
	}, log)
	ui.cloud, ui.command = agent.CloudState, makeKey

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
	if cfg.GetWebPort().Port != 0 {
		agent.SetOnStream(spaced(ctx, announceGap, rt.Announce))
	}

	// Supervise the connection: connect, register, stream, and reconnect with
	// backoff on failure, until ctx is canceled.
	log.Info("Starting agent connection supervisor", "agent_id", agentID)
	ended := make(chan error, 1)
	go func() { ended <- agent.Run(ctx) }()

	// Settings, tunnel and status events, and the source poller. What they
	// send while the stream is down is skipped; with a local UI the state is
	// sent again once it is back.
	rt.Run(ctx)

	consoleCtx, stopConsole := context.WithCancel(ctx)
	consoleEnded := ui.start(consoleCtx)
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
	return waitForAgent(ctx, ended, agent.Stop, log)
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

// newConnected is the agent's runtime and the local UI beside it. The events go
// to cloud and to the UI, neither of which can hold up the other or the agent.
// With WEB_PORT=0 they go to cloud alone, straight away.
func newConnected(ctx context.Context, cfg *config.ServerConfig, cloud appagent.EventSink, log *logger.Logger) (*agentruntime.Runtime, *console) {
	if cfg.GetWebPort().Port == 0 {
		rt := agentruntime.New(ctx, cfg, cloud, log)
		return rt, newConsole(cfg, rt, log)
	}
	var ui *console
	events := appagent.NewFanout(log, cloud, func(kind bus.EventKind, payload []byte) error {
		return ui.event(kind, payload)
	})
	rt := agentruntime.New(ctx, cfg, events.Send, log)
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
