package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"winterflow/internal/app/agent/enroll"
	"winterflow/internal/infra/appsfolder"
	"winterflow/internal/infra/db"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/pkg/config"

	"github.com/joho/godotenv"
)

// systemEnvFile is the config written by scripts/install.sh. Loading it as a
// fallback lets the installed `winterflow` run from any directory, not just
// one containing a .env. A variable for the tests.
var systemEnvFile = "/etc/winterflow/winterflow.env"

// loadEnv loads the file named, else ./.env, else, for winterflow, the
// installer's file. What the process has already set wins. fs.ErrNotExist
// says that there is no file.
func loadEnv(p Program, named string) error {
	if named != "" {
		return godotenv.Load(named)
	}
	err := godotenv.Load()
	if err == nil || p == Agent {
		return err
	}
	// A file that is there but can't be read is the better reason.
	if system := godotenv.Load(systemEnvFile); system == nil || errors.Is(err, fs.ErrNotExist) {
		err = system
	}
	return err
}

// connected reports whether this server belongs to Winterflow cloud. That is
// written down (CLOUD_CONNECTED, hub.json), never guessed from the
// certificate: with a missing or broken one the server stays connected, for it
// must not come up as a standalone that anybody can claim. For the same
// reason a hub.json that can't be looked for counts.
func connected(p Program, cfg *config.ServerConfig) bool {
	if p.Connected || cfg.GetCloudConnected() {
		return true
	}
	_, err := os.Stat(grpcagent.HubFilePath(cfg.GetAgentDataDir()))
	return !errors.Is(err, fs.ErrNotExist)
}

// newConfig is the configuration to serve with. Call it after loadEnv.
func newConfig(p Program) *config.ServerConfig {
	mode := "standalone"
	if connected(p, config.NewServerConfig(mode)) {
		mode = "connected"
	}
	cfg := config.NewServerConfig(mode)
	cfg.SetReleaseAsset(p.releaseAsset())
	return cfg
}

// mayConnect refuses `connect` on a standalone that has apps or users, which
// it would leave behind, and says so. An agent always may.
func mayConnect(p Program, args []string, stderr io.Writer) bool {
	if p.Connected {
		return true
	}
	dataDir, err := enroll.DataDir(args)
	if err != nil {
		return true // help or a wrong flag: enroll says so and changes nothing
	}
	// The installed service's env file names its folders and database.
	if err := loadEnv(p, ""); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "The settings file can't be read: %v.\n", err)
		return false
	}
	if dataDir != "" {
		_ = os.Setenv("AGENT_DATA_DIR", dataDir)
	}
	cfg := config.NewServerConfig("standalone")
	if connected(p, cfg) {
		return true
	}
	used, err := inUse(cfg)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "Whether this server is already in use can't be checked: %v\n", err)
		return false
	case used:
		fmt.Fprintln(stderr, "Connecting a server that is already in use is not available yet.")
		return false
	}
	return true
}

// inUse reports whether a standalone has an app or a user.
func inUse(cfg *config.ServerConfig) (bool, error) {
	apps, err := appsfolder.Read(cfg)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if len(apps.Apps) > 0 {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return db.HasUser(ctx, cfg.GetDbURL())
}
