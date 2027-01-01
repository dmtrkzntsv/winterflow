package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"winterflow/internal/app/agent/enroll"
	"winterflow/internal/infra/appsfolder"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/sqlite"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"

	"github.com/joho/godotenv"
)

// systemEnvFile is the config written by scripts/install.sh. Loading it as a
// fallback lets the installed `winterflow` run from any directory, not just
// one containing a .env. A variable for the tests.
var systemEnvFile = "/etc/winterflow/winterflow.env"

// agentEnvFile is the one written by scripts/install-agent.sh (and ship). Only
// systemd loads it; connect reads from it where the agent's data is.
var agentEnvFile = "/etc/winterflow/agent.env"

// serviceDir is where the service with those files works (WorkingDirectory in
// the installers' units and in ship's for /etc/winterflow), so what their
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

// prepareConnect finds the agent's data folder for `connect` when args name
// none, and refuses, saying why, when it can't be known, or on a standalone
// that has apps or users, which connecting would leave behind. So it also
// refuses folders that may be such a standalone's.
func prepareConnect(p Program, args []string, stderr io.Writer) (dataDir string, ok bool) {
	certDir, dataDir, err := enroll.Folders(args)
	if err != nil {
		return "", true // help or a wrong flag: enroll says so and changes nothing
	}
	if p.Connected && certDir != "" && cert.SelfSigned(filepath.Join(certDir, cert.AgentCertFile)) {
		// An agent's comes from the control plane.
		fmt.Fprintf(stderr, "%s has the certificate of a standalone Winterflow. Connect that server with: winterflow connect\n", certDir)
		return "", false
	}
	if p.Connected && dataDir != "" {
		return dataDir, true // how the installers call it
	}
	if dataDir != "" {
		if dataDir, err = filepath.Abs(dataDir); err != nil {
			fmt.Fprintln(stderr, err)
			return "", false
		}
	}
	databaseGiven := os.Getenv("DATABASE_URL") != ""
	if err := loadServiceEnv(p); err != nil {
		fmt.Fprintln(stderr, err)
		return "", false
	}
	if p.Connected {
		return config.NewServerConfig("connected").GetAgentDataDir(), true
	}
	configured := config.NewServerConfig("standalone").GetAgentDataDir()
	other := "" // another server's data folder
	if dataDir == "" {
		dataDir = configured
	} else if !sameFolder(dataDir, configured) {
		other = dataDir
	}
	used, err := inUse(p, other, databaseGiven)
	switch {
	case errors.Is(err, errDatabaseUnknown):
		fmt.Fprintf(stderr, "%s is not the data folder in the settings found here (AGENT_DATA_DIR: %s), so whether that server has users can't be checked. Put its database in front of this command: DATABASE_URL=sqlite:///full/path\n", other, configured)
		return "", false
	case err != nil:
		fmt.Fprintf(stderr, "Whether this server is already in use can't be checked: %v\n", err)
		return "", false
	case used:
		fmt.Fprintln(stderr, "Connecting a server that is already in use is not available yet.")
		return "", false
	}
	if other != "" || certDir == "" { // enroll reports a missing --cert-dir
		return dataDir, true
	}
	switch want := os.Getenv("HUB_CERT_DIR"); {
	case want == "":
		fmt.Fprintln(stderr, "The settings found here name no certificate folder, so which server to connect can't be told. Put that server's settings in front of this command: AGENT_DATA_DIR, HUB_CERT_DIR and DATABASE_URL, with full paths.")
		return "", false
	case !sameFolder(certDir, want):
		fmt.Fprintf(stderr, "%s is not the certificate folder in this server's settings (HUB_CERT_DIR: %s). Use that one.\n", certDir, want)
		return "", false
	}
	return dataDir, true
}

// sameFolder reports whether a and b are one folder, there or not yet.
func sameFolder(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if fa, err := os.Stat(a); err == nil {
		fb, err := os.Stat(b)
		return err == nil && os.SameFile(fa, fb)
	}
	a, errA := filepath.Abs(a)
	b, errB := filepath.Abs(b)
	return errA == nil && errB == nil && a == b
}

// loadServiceEnv loads the settings as the server's service has them, whatever
// folder this runs from: the env file in use is ./.env, else the installed
// service's, and the paths in it become absolute.
func loadServiceEnv(p Program) error {
	here, err := os.Getwd()
	if err != nil {
		return err
	}
	// What the process itself has set counts from the folder it runs in.
	if err := absolutePaths("", here); err != nil {
		return err
	}
	file, err := serviceEnvFile(p)
	if errors.Is(err, errWhichEnvFile) {
		return err
	}
	switch {
	case err != nil:
	case file == ownEnvFile || p != Agent:
		err = loadEnvFile(file)
	case os.Getenv("AGENT_DATA_DIR") == "":
		// Of this file only the data folder matters to enroll.
		var env map[string]string
		if env, err = godotenv.Read(file); err == nil {
			_ = os.Setenv("AGENT_DATA_DIR", env["AGENT_DATA_DIR"])
		}
		err = envFileError(file, err)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		hint := ""
		if p == Agent {
			hint = " Name the agent's data folder with --data-dir."
		}
		return fmt.Errorf("The settings file can't be read: %w.%s", err, hint)
	}
	if err != nil || file == ownEnvFile {
		return absolutePaths("", here)
	}
	// Not set, these have relative defaults.
	cfg := config.NewServerConfig("standalone")
	_ = os.Setenv("AGENT_DATA_DIR", cfg.GetAgentDataDir())
	if p != Agent {
		_ = os.Setenv("DATABASE_URL", cfg.GetDbURL())
	}
	return absolutePaths(file, serviceDir)
}

// errWhichEnvFile: ./.env and the installed service's file may both be it.
var errWhichEnvFile = errors.New("which settings are this server's can't be told")

// serviceEnvFile is ./.env when it is Winterflow's, else the installed
// service's, there or not. Beside an installed service, only a ./.env that
// names a data folder says that it is about another server.
func serviceEnvFile(p Program) (string, error) {
	installed := systemEnvFile
	if p == Agent {
		installed = agentEnvFile
	}
	env, err := godotenv.Read(ownEnvFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return installed, nil
	case err != nil:
		return ownEnvFile, envFileError(ownEnvFile, err)
	case !isWinterflows(env):
		return installed, nil
	case env["AGENT_DATA_DIR"] != "" || p == Agent && os.Getenv("AGENT_DATA_DIR") != "":
		return ownEnvFile, nil
	}
	if _, err := os.Lstat(installed); !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: %s here names no AGENT_DATA_DIR, and there is %s too. Run this from another folder to use that one.", errWhichEnvFile, ownEnvFile, installed)
	}
	return ownEnvFile, nil
}

// isWinterflows reports whether an env file has one of the settings that say
// where a Winterflow keeps its data or how it is reached.
func isWinterflows(env map[string]string) bool {
	for _, name := range []string{"AGENT_DATA_DIR", "HUB_CERT_DIR", "DATABASE_URL", "CLOUD_CONNECTED",
		"WEB_PORT", "API_PORT", "WEB_LISTEN_ADDR", "API_LISTEN_ADDR", "WEB_URL", "ENCRYPTION_KEY", "JWT_SECRET"} {
		if env[name] != "" {
			return true
		}
	}
	return false
}

// absolutePaths makes the relative paths among the settings connect uses
// absolute, counted from dir. file is where they come from, for the error.
func absolutePaths(file, dir string) error {
	for _, name := range []string{"AGENT_DATA_DIR", "HUB_CERT_DIR", "DATABASE_URL"} {
		value, scheme := os.Getenv(name), ""
		if name == "DATABASE_URL" {
			if !strings.HasPrefix(value, sqlite.Scheme) {
				continue
			}
			value, scheme = strings.TrimPrefix(value, sqlite.Scheme), sqlite.Scheme
		}
		if value == "" || filepath.IsAbs(value) {
			continue
		}
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s has a relative path for %s, and the folder it counts from, %s, is not there. Run this again with %s=%s/full/path in front.", file, name, dir, name, scheme)
		}
		if err := os.Setenv(name, scheme+filepath.Join(dir, value)); err != nil {
			return err
		}
	}
	return nil
}

// errDatabaseUnknown: the settings with the database are another server's.
var errDatabaseUnknown = errors.New("the server's database is not known")

// inUse reports whether a standalone has an app or a user: the configured one,
// or the one whose data folder is other ("" for none), where enroll puts
// hub.json then. The database is the configured one's, unless databaseGiven
// says that the user named it for this command. What is connected already may
// be connected again.
func inUse(p Program, other string, databaseGiven bool) (bool, error) {
	cfg := config.NewServerConfig("standalone")
	isConnected, err := connected(p, cfg)
	if err != nil {
		return false, err
	}
	otherNew := false // other is there to be connected for the first time
	if other != "" {
		hub, err := hasHubFile(other)
		if err != nil {
			return false, err
		}
		otherNew = !hub
	}
	if !isConnected {
		if used, err := hasApps(cfg); used || err != nil {
			return used, err
		}
	}
	if !isConnected || otherNew && databaseGiven {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if used, err := db.HasUser(ctx, cfg.GetDbURL()); used || err != nil {
			return used, err
		}
	}
	if !otherNew {
		return false, nil
	}
	_ = os.Setenv("AGENT_DATA_DIR", other) // where cfg looks from here on
	if used, err := hasApps(cfg); used || err != nil {
		return used, err
	}
	if !databaseGiven {
		return false, errDatabaseUnknown
	}
	return false, nil
}

// noteConnected writes CLOUD_CONNECTED=true into the settings of the service
// whose data folder is dataDir, so that the server stays connected while that
// folder, and hub.json with it, isn't there. Where it can't, it says what the
// user has to add.
func noteConnected(dataDir string, stdout, stderr io.Writer) {
	file, written := envFileOf(dataDir)
	if written {
		return
	}
	why := "their file was not found"
	if file != "" {
		err := fsutil.Rewrite(file, withConnected)
		if err == nil {
			fmt.Fprintf(stdout, "%s says that this server is connected (%s).\n", file, connectedLine)
			return
		}
		why = fmt.Sprintf("%s can't be changed: %v", file, err)
	}
	fmt.Fprintf(stderr, "Add this line to the settings of this server's service (%s):\n\n    %s\n\nWithout it, the server starts as a new one that anybody can claim when its data folder isn't there.\n", why, connectedLine)
}

const connectedLine = "CLOUD_CONNECTED=true"

// envFileOf is the env file of the service whose data folder is dataDir: the
// installed one's or ./.env, "" when it is neither's. written says that it has
// CLOUD_CONNECTED already.
func envFileOf(dataDir string) (file string, written bool) {
	here, err := os.Getwd()
	if err != nil {
		return "", false
	}
	for _, in := range []struct{ file, base string }{{systemEnvFile, serviceDir}, {filepath.Join(here, ownEnvFile), here}} {
		env, err := godotenv.Read(in.file)
		if err != nil || !isWinterflows(env) {
			continue
		}
		dir := env["AGENT_DATA_DIR"]
		if dir == "" {
			dir = "data" // the program's default
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(in.base, dir)
		}
		if sameFolder(dir, dataDir) {
			v := strings.ToLower(strings.TrimSpace(env["CLOUD_CONNECTED"]))
			return in.file, v == "true" || v == "1" // as GetCloudConnected
		}
	}
	return "", false
}

var connectedLineRe = regexp.MustCompile(`^\s*(export\s+)?CLOUD_CONNECTED\s*[=:]`)

// withConnected is an env file with CLOUD_CONNECTED=true, and nothing else
// changed.
func withConnected(raw []byte) ([]byte, error) {
	before, err := godotenv.UnmarshalBytes(raw)
	if err != nil {
		return nil, errors.New("not a valid settings file") // err quotes it
	}
	var out []byte
	for line := range bytes.Lines(raw) {
		if !connectedLineRe.Match(line) {
			out = append(out, line...)
		}
	}
	if len(out) > 0 && !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}
	out = append(out, connectedLine+"\n"...)
	// A value over several lines may hold what looks like the line.
	before["CLOUD_CONNECTED"] = "true"
	if after, err := godotenv.UnmarshalBytes(out); err != nil || !maps.Equal(before, after) {
		return nil, errors.New("its other settings would change")
	}
	return out, nil
}

func hasApps(cfg *config.ServerConfig) (bool, error) {
	apps, err := appsfolder.Read(cfg)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return len(apps.Apps) > 0, err
}
