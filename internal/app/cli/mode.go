package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"

	"winterflow/internal/infra/serverstate"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"

	"github.com/joho/godotenv"
)

// systemEnvFile is the config written by scripts/install.sh. Loading it as a
// fallback lets the installed `winterflow` run from any directory, not just
// one containing a .env. A variable for the tests.
var systemEnvFile = "/etc/winterflow/winterflow.env"

// serviceDir is where the service with that file works (WorkingDirectory in
// the installer's unit and in ship's for /etc/winterflow), so what its
// relative paths count from.
var serviceDir = "/var/lib/winterflow"

// ownEnvFile is the one in the current folder.
const ownEnvFile = ".env"

// loadEnv loads the file named, else ./.env, else, for winterflow, the
// installer's file, and answers which one that was, or which one the error is
// about. What the process has already set wins. fs.ErrNotExist says that there
// is no file; a file that is there but can't be used is an error also when the
// next one loaded.
func loadEnv(p Program, named string) (string, error) {
	if named != "" {
		return named, loadEnvFile(named)
	}
	err := loadEnvFile(ownEnvFile)
	if err == nil || p == Agent {
		return ownEnvFile, err
	}
	system := loadEnvFile(systemEnvFile)
	if !errors.Is(err, fs.ErrNotExist) {
		return ownEnvFile, err
	}
	return systemEnvFile, system
}

func loadEnvFile(path string) error { return envFileError(path, godotenv.Load(path)) }

// envFileError leaves out why a file does not parse: that text quotes the
// file, and with it the secrets in it.
func envFileError(path string, err error) error {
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
// hub.json could not be looked for or read, so the server may be either.
func connected(p Program, cfg *config.ServerConfig) (bool, error) {
	if p.Connected || cfg.GetCloudConnected() {
		return true, nil
	}
	return hasHubFile(cfg.GetAgentDataDir())
}

// hasHubFile reports whether hub.json is in dataDir. Something else in its
// place, or a folder that a link says should be there, is an error.
func hasHubFile(dataDir string) (bool, error) {
	path := grpcagent.HubFilePath(dataDir)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return false, fsutil.Absent(path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() { // opening a pipe would wait
		return false, fmt.Errorf("%s is not a file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	return true, f.Close()
}

// disconnected reports whether this server left Winterflow cloud. It goes before
// everything that says it is connected, the program included: none of that is
// changed by a disconnect. So without the file, as when the data disk is missing,
// the server is the connected one it was, which nobody can claim. An error says
// that it may be either.
func disconnected(cfg *config.ServerConfig) (bool, error) {
	d, err := serverstate.ReadDisconnected(cfg.GetAgentDataDir())
	return d != nil, err
}

// newConfig is the configuration to serve with. Call it after loadEnv.
func newConfig(p Program) (*config.ServerConfig, error) {
	mode := "standalone"
	isDisconnected, err := disconnected(config.NewServerConfig(mode))
	if err != nil {
		return nil, err
	}
	if isDisconnected {
		mode = "disconnected"
	} else if isConnected, err := connected(p, config.NewServerConfig(mode)); err != nil {
		return nil, err
	} else if isConnected {
		mode = "connected"
	}
	cfg := config.NewServerConfig(mode)
	cfg.SetReleaseAsset(p.releaseAsset())
	return cfg, nil
}
