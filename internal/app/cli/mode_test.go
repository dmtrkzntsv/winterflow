package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"winterflow/pkg/config"
)

// cleanEnv unsets what decides the mode and what an env file of these tests
// sets, and points the installed service's file away from this machine's own.
func cleanEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"CLOUD_CONNECTED", "AGENT_DATA_DIR", "HUB_CERT_DIR", "DATABASE_URL", "AGENT_ID", "LOG_LEVEL",
		"WEB_PORT", "API_PORT", "WEB_LISTEN_ADDR", "API_LISTEN_ADDR", "WEB_TLS", "INGRESS_HTTP_PORT", "INGRESS_HTTPS_PORT",
		"WINTERFLOW_API_URL", "PGHOST", "WF_TEST_FROM", "INVOCATION_ID", "SYSTEMD_EXEC_PID",
	} {
		t.Setenv(name, "") // restores the value after the test
		os.Unsetenv(name)
	}
	oldSystem, oldAgent, oldDir := systemEnvFile, agentEnvFile, serviceDir
	oldRoot, oldExe := shipRoot, executable
	t.Cleanup(func() {
		systemEnvFile, agentEnvFile, serviceDir = oldSystem, oldAgent, oldDir
		shipRoot, executable = oldRoot, oldExe
	})
	shipRoot = t.TempDir()
	runsAt("/usr/local/bin/winterflow")
	etc := t.TempDir()
	systemEnvFile, agentEnvFile, serviceDir = filepath.Join(etc, "winterflow.env"), filepath.Join(etc, "agent.env"), t.TempDir()
}

// runsAt makes path the program's own.
func runsAt(path string) { executable = func() (string, error) { return path, nil } }

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConnected(t *testing.T) {
	for _, tt := range []struct {
		name    string
		program Program
		env     string            // CLOUD_CONNECTED
		files   map[string]string // below the data folder, which has the certificates too
		want    bool
	}{
		{name: "nothing", program: Winterflow},
		{name: "built as the agent", program: Agent, want: true},
		{name: "the agent, whatever the env says", program: Agent, env: "false", want: true},
		{name: "true", program: Winterflow, env: "true", want: true},
		{name: "1", program: Winterflow, env: "1", want: true},
		{name: "false", program: Winterflow, env: "false"},
		{name: "another value", program: Winterflow, env: "maybe"},
		{name: "hub.json", program: Winterflow, files: map[string]string{"hub.json": "{}"}, want: true},
		{name: "a broken hub.json", program: Winterflow, files: map[string]string{"hub.json": "x"}, want: true},
		{name: "hub.json, whatever the env says", program: Winterflow, env: "false", files: map[string]string{"hub.json": "{}"}, want: true},
		{name: "hub.json and a broken certificate", program: Winterflow, files: map[string]string{"hub.json": "{}", "agent.crt": "x"}, want: true},
		{name: "the env and a broken certificate", program: Winterflow, env: "true", files: map[string]string{"agent.crt": "x"}, want: true},
		{name: "only a key and a certificate", program: Winterflow, files: map[string]string{"agent.key": "x", "agent.crt": "x"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			dir := t.TempDir()
			t.Setenv("AGENT_DATA_DIR", dir)
			t.Setenv("HUB_CERT_DIR", dir)
			t.Setenv("CLOUD_CONNECTED", tt.env)
			for name, content := range tt.files {
				write(t, filepath.Join(dir, name), content)
			}
			if got, err := connected(tt.program, config.NewServerConfig("standalone")); got != tt.want || err != nil {
				t.Errorf("connected = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

// A data folder that can't be looked into may be a standalone's or a connected
// server's. Taken for the first anybody could claim it, for the second it
// would lose its web UI. Where something else decides, it does not matter.
func TestConnectedUnreadableDataFolder(t *testing.T) {
	cleanEnv(t)
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "")
	t.Setenv("AGENT_DATA_DIR", file)
	cfg := config.NewServerConfig("standalone")
	if got, err := connected(Winterflow, cfg); got || err == nil {
		t.Errorf("connected = %v, %v, want an error", got, err)
	}
	if got, err := connected(Agent, cfg); !got || err != nil {
		t.Errorf("agent: connected = %v, %v", got, err)
	}
	t.Setenv("CLOUD_CONNECTED", "true")
	if got, err := connected(Winterflow, cfg); !got || err != nil {
		t.Errorf("CLOUD_CONNECTED: connected = %v, %v", got, err)
	}
}

// Something is at hub.json's place, so this was a connected server: it must not
// come up as a standalone that anybody can claim.
func TestConnectedHubFileThatCantBeRead(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir, hub string) string{
		"a link to nothing": func(t *testing.T, dir, hub string) string {
			if err := os.Symlink(filepath.Join(dir, "gone"), hub); err != nil {
				t.Fatal(err)
			}
			return dir
		},
		"a folder": func(t *testing.T, dir, hub string) string {
			if err := os.Mkdir(hub, 0o700); err != nil {
				t.Fatal(err)
			}
			return dir
		},
		"not allowed": func(t *testing.T, dir, hub string) string {
			if os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			write(t, hub, "{}")
			if err := os.Chmod(hub, 0); err != nil {
				t.Fatal(err)
			}
			return dir
		},
		"the data folder is a link to nothing": func(t *testing.T, dir, _ string) string {
			link := filepath.Join(dir, "data")
			if err := os.Symlink(filepath.Join(dir, "gone"), link); err != nil {
				t.Fatal(err)
			}
			return link
		},
		"the data folder is below a link to nothing": func(t *testing.T, dir, _ string) string {
			link := filepath.Join(dir, "disk")
			if err := os.Symlink(filepath.Join(dir, "gone"), link); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(link, "data")
		},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			dir := t.TempDir()
			t.Setenv("AGENT_DATA_DIR", setup(t, dir, filepath.Join(dir, "hub.json")))
			if got, err := connected(Winterflow, config.NewServerConfig("standalone")); got || err == nil {
				t.Errorf("connected = %v, %v, want an error", got, err)
			}
		})
	}
}

// An installed agent's unit starts it without a command, so a self-update must
// bring the agent's build again, and winterflow's its own, connected or not.
func TestNewConfig(t *testing.T) {
	for _, tt := range []struct {
		program   Program
		env       string
		connected bool
		asset     string
	}{
		{Winterflow, "", false, "winterflow"},
		{Winterflow, "true", true, "winterflow"},
		{Agent, "", true, "agent"},
	} {
		cleanEnv(t)
		t.Setenv("AGENT_DATA_DIR", t.TempDir())
		t.Setenv("CLOUD_CONNECTED", tt.env)
		cfg, err := newConfig(tt.program)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.IsConnected() != tt.connected || cfg.GetReleaseAsset() != tt.asset {
			t.Errorf("%s, CLOUD_CONNECTED=%q: connected %v, asset %q; want %v, %q", tt.program.Name, tt.env,
				cfg.IsConnected(), cfg.GetReleaseAsset(), tt.connected, tt.asset)
		}
	}
}

func TestEnvFile(t *testing.T) {
	for _, tt := range []struct {
		name                string
		program             Program
		own, system, chosen bool
		want                string // where WF_TEST_FROM came from
		missing             bool
	}{
		{name: "agent: its own", program: Agent, own: true, system: true, want: "own"},
		{name: "agent: no fallback", program: Agent, system: true, missing: true},
		{name: "winterflow: its own", program: Winterflow, own: true, system: true, want: "own"},
		{name: "winterflow: the fallback", program: Winterflow, system: true, want: "system"},
		{name: "winterflow: none", program: Winterflow, missing: true},
		{name: "winterflow: the one named", program: Winterflow, own: true, system: true, chosen: true, want: "chosen"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			if tt.own {
				write(t, ".env", "WF_TEST_FROM=own\n")
			}
			if tt.system {
				write(t, systemEnvFile, "WF_TEST_FROM=system\n")
			}
			chosen := ""
			if tt.chosen {
				chosen = filepath.Join(t.TempDir(), "chosen.env")
				write(t, chosen, "WF_TEST_FROM=chosen\n")
			}
			_, err := loadEnv(tt.program, chosen)
			if errors.Is(err, fs.ErrNotExist) != tt.missing || !tt.missing && err != nil {
				t.Errorf("loadEnv = %v, want missing %v", err, tt.missing)
			}
			if got := os.Getenv("WF_TEST_FROM"); got != tt.want {
				t.Errorf("loaded %q, want %q", got, tt.want)
			}
		})
	}
}

const secret = "s3cretvalue"

// brokenEnv is a line godotenv refuses with an error that quotes it.
const brokenEnv = "WF_TEST_FROM=broken\nENCRYPTION KEY " + secret + "\n"

// asSystemdService makes the process look like the main process of a system
// unit with the installer's env file.
func asSystemdService(t *testing.T) {
	t.Helper()
	old := getppid
	t.Cleanup(func() { getppid = old })
	getppid = func() int { return 1 }
	t.Setenv("INVOCATION_ID", "0123456789abcdef0123456789abcdef")
	t.Setenv("SYSTEMD_EXEC_PID", strconv.Itoa(os.Getpid()))
	if os.Getenv("AGENT_DATA_DIR") == "" {
		t.Setenv("AGENT_DATA_DIR", t.TempDir())
	}
}

func TestSettingsGiven(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(t *testing.T)
		want   bool
	}{
		"a system service":                {func(*testing.T) {}, true},
		"before systemd 248":              {func(t *testing.T) { t.Setenv("SYSTEMD_EXEC_PID", "") }, true},
		"from a shell in a session":       {func(t *testing.T) { getppid = func() int { return 4242 }; t.Setenv("SYSTEMD_EXEC_PID", "4242") }, false},
		"a session's process left alone":  {func(t *testing.T) { t.Setenv("SYSTEMD_EXEC_PID", "4242") }, false},
		"another init, as in a container": {func(t *testing.T) { t.Setenv("INVOCATION_ID", ""); t.Setenv("SYSTEMD_EXEC_PID", "") }, false},
		"a unit without an env file":      {func(t *testing.T) { t.Setenv("AGENT_DATA_DIR", "") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			asSystemdService(t)
			tt.change(t)
			if got := settingsGiven(); got != tt.want {
				t.Errorf("settingsGiven = %v, want %v", got, tt.want)
			}
		})
	}
}
