package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"
	appagent "winterflow/internal/app/agent"
	"winterflow/internal/app/agent/enroll"
	agentruntime "winterflow/internal/app/agent/runtime"
	backupcli "winterflow/internal/app/backup/cli"
	"winterflow/internal/infra/transport/bus"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
	"winterflow/pkg/version"

	"github.com/joho/godotenv"
)

func main() {
	// Hidden: what the agent runs inside a backup helper container (the
	// binary is mounted there at /wf), before anything reads config or logs.
	if len(os.Args) > 1 && os.Args[1] == "backup" {
		os.Exit(backupcli.Main(os.Args[2:], os.Stdout, os.Stderr))
	}
	// Hidden: first-run enrollment (shows a code, stores the signed
	// certificate). Runs before config load: no cert exists yet.
	if len(os.Args) > 1 && os.Args[1] == "enroll" {
		os.Exit(enroll.Main(os.Args[2:], os.Stdout, os.Stderr))
	}
	err := godotenv.Load()
	cfg := config.NewServerConfig("distributed")
	log := logger.NewLogger(logger.LoggerConfiguration{
		LogLevel: os.Getenv("LOG_LEVEL"),
		Service:  "winterflow-agent",
	})
	if err != nil {
		log.Info(".env not found, using system environment variables")
	}
	log.Info("Service starting", "pid", os.Getpid())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Stable identity: AGENT_ID env > agent cert CommonName (the claimed
	// server id) > an id persisted under the data dir. Never per-run.
	agentID := appagent.ResolveAgentID(cfg, log)

	agent := grpcagent.NewAgent(log, cfg, agentID)

	// One sink for every agent-initiated event (status, reload outcomes,
	// command runs).
	sink := func(kind bus.EventKind, payload []byte) error {
		return agent.SendEvent(string(kind), payload)
	}
	rt := agentruntime.New(ctx, cfg, sink, log)

	apps := []*proto.App{
		{
			AppId:           "winterflow-agent",
			Name:            "Winterflow Agent",
			Version:         version.GetVersion(),
			ProtocolVersion: "1.0.0",
		},
	}

	agent.SetCapabilities(rt.Capabilities())
	agent.SetFeatures(rt.Features())
	agent.SetApps(apps)
	// Incoming hub commands are executed by the runtime's dispatcher.
	agent.SetDispatcher(rt.Dispatcher)

	// Supervise the connection: connect, register, stream, and reconnect with
	// backoff on failure, until ctx is canceled. Runs in the background so the
	// signal handler below stays responsive.
	log.Info("Starting agent connection supervisor", "agent_id", agentID)
	go func() {
		if err := agent.Run(ctx); errors.Is(err, grpcagent.ErrRevoked) {
			log.Error("The hub no longer accepts this server; stopping for good. Re-enroll it with a new code.", "error", err)
			os.Exit(grpcagent.ExitRevoked)
		}
	}()

	// Settings, tunnel and status events, and the source poller. What they
	// send while the stream is down is skipped.
	rt.Run(ctx)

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
					"connected", agent.IsConnected(),
					"registered", agent.IsRegistered(),
					"stream_active", agent.IsStreamActive())
			}
		}
	}()

	log.Info("Agent is running", "agent_id", agentID)

	<-ctx.Done()
	log.Info("Shutdown signal received, starting graceful shutdown")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := agent.Stop(shutdownCtx); err != nil {
		log.Error("Error during shutdown", "error", err)
		os.Exit(1)
	}
	log.Info("Agent gracefully stopped")
}
