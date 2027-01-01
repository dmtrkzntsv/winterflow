package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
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
// says that there is no file; a file that is there but can't be used is an
// error also when the next one loaded.
func loadEnv(p Program, named string) error {
	if named != "" {
		return loadEnvFile(named)
	}
	err := loadEnvFile(".env")
	if err == nil || p == Agent {
		return err
	}
	if system := loadEnvFile(systemEnvFile); errors.Is(err, fs.ErrNotExist) {
		err = system
	}
	return err
}

// loadEnvFile leaves out why a file does not parse: that text quotes the file,
// and with it the secrets in it.
func loadEnvFile(path string) error {
	err := godotenv.Load(path)
	var pathErr *fs.PathError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pathErr):
		return pathErr
	}
	return fmt.Errorf("%s is not a valid settings file", path)
}

// getppid is a variable for the tests.
var getppid = os.Getppid

// settingsGiven reports whether systemd started this process with the env file
// of its unit loaded. Then it does not matter that the process can't read the
// file itself. Ask before loadEnv, which sets the same variables.
//
// INVOCATION_ID alone is not enough: a shell in a session has it too, as has
// every process started from there. But only systemd itself is the parent (1)
// of a unit's main process, and it says which process that is, since version
// 248. Both units name their env file without "-", so systemd does not start
// them without it; the variables tell them from a unit that has no env file.
func settingsGiven() bool {
	if getppid() != 1 || os.Getenv("INVOCATION_ID") == "" {
		return false
	}
	if pid := os.Getenv("SYSTEMD_EXEC_PID"); pid != "" && pid != strconv.Itoa(os.Getpid()) {
		return false
	}
	for _, name := range []string{"AGENT_DATA_DIR", "HUB_CERT_DIR", "DATABASE_URL"} {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

// connected reports whether this server belongs to Winterflow cloud. That is
// written down (CLOUD_CONNECTED, hub.json), never guessed from the
// certificate: with a missing or broken one the server stays connected, for it
// must not come up as a standalone that anybody can claim. An error says that
// hub.json could not be looked for, so the server may be either.
func connected(p Program, cfg *config.ServerConfig) (bool, error) {
	if p.Connected || cfg.GetCloudConnected() {
		return true, nil
	}
	_, err := os.Stat(grpcagent.HubFilePath(cfg.GetAgentDataDir()))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// newConfig is the configuration to serve with. Call it after loadEnv.
func newConfig(p Program) (*config.ServerConfig, error) {
	mode := "standalone"
	isConnected, err := connected(p, config.NewServerConfig(mode))
	if err != nil {
		return nil, err
	}
	if isConnected {
		mode = "connected"
	}
	cfg := config.NewServerConfig(mode)
	cfg.SetReleaseAsset(p.releaseAsset())
	return cfg, nil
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
	used, err := inUse(p, dataDir)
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

// inUse reports whether a standalone has an app or a user: the configured one,
// or one in dataDir ("" for none), where enroll puts hub.json. What is
// connected already may be connected again.
func inUse(p Program, dataDir string) (bool, error) {
	cfg := config.NewServerConfig("standalone")
	isConnected, err := connected(p, cfg)
	if err != nil {
		return false, err
	}
	if !isConnected {
		if used, err := hasApps(cfg); used || err != nil {
			return used, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if used, err := db.HasUser(ctx, cfg.GetDbURL()); used || err != nil {
			return used, err
		}
	}
	if dataDir == "" {
		return false, nil
	}
	_ = os.Setenv("AGENT_DATA_DIR", dataDir) // where cfg looks from here on
	if isConnected, err = connected(p, cfg); isConnected || err != nil {
		return false, err
	}
	return hasApps(cfg)
}

func hasApps(cfg *config.ServerConfig) (bool, error) {
	apps, err := appsfolder.Read(cfg)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return len(apps.Apps) > 0, err
}
