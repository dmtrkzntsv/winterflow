package cli

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/pkg/config"
)

// cleanEnv unsets what decides the mode and what an env file of these tests
// sets, and points the system's env file away from this machine's own.
func cleanEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"CLOUD_CONNECTED", "AGENT_DATA_DIR", "HUB_CERT_DIR", "DATABASE_URL", "AGENT_ID", "LOG_LEVEL",
		"WEB_PORT", "API_PORT", "WEB_LISTEN_ADDR", "API_LISTEN_ADDR", "INGRESS_HTTP_PORT", "INGRESS_HTTPS_PORT",
		"WF_TEST_FROM",
	} {
		t.Setenv(name, "") // restores the value after the test
		os.Unsetenv(name)
	}
	old := systemEnvFile
	t.Cleanup(func() { systemEnvFile = old })
	systemEnvFile = filepath.Join(t.TempDir(), "winterflow.env")
}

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
			if got := connected(tt.program, config.NewServerConfig("standalone")); got != tt.want {
				t.Errorf("connected = %v, want %v", got, tt.want)
			}
		})
	}
}

// A data folder that can't be looked into may be a connected server's, which
// must never come up as one that anybody can claim.
func TestConnectedUnreadableDataFolder(t *testing.T) {
	cleanEnv(t)
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "")
	t.Setenv("AGENT_DATA_DIR", file)
	if !connected(Winterflow, config.NewServerConfig("standalone")) {
		t.Error("not connected, though hub.json could not be looked for")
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
		cfg := newConfig(tt.program)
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
			err := loadEnv(tt.program, chosen)
			if errors.Is(err, fs.ErrNotExist) != tt.missing || !tt.missing && err != nil {
				t.Errorf("loadEnv = %v, want missing %v", err, tt.missing)
			}
			if got := os.Getenv("WF_TEST_FROM"); got != tt.want {
				t.Errorf("loaded %q, want %q", got, tt.want)
			}
		})
	}
}

const inUseText = "Connecting a server that is already in use is not available yet.\n"

func TestConnectRefusesStandaloneInUse(t *testing.T) {
	// enroll itself stops at its missing flags, after the check.
	const passed = "--cert-dir and --env-out are required"
	app := func(t *testing.T, dir string) {
		write(t, filepath.Join(dir, "apps-data", "a1", ".winterflow", "config.json"), "{}")
	}
	user := func(t *testing.T, _ string) {
		url := dbtest.URL(t)
		t.Setenv("DATABASE_URL", url)
		d, err := db.Open(dbtest.Log, url)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Shutdown()
		dbtest.Exec(t, d, `INSERT INTO users (user_id, name) VALUES (?, 'A')`, dbtest.ID(1))
	}
	for _, tt := range []struct {
		name    string
		program Program
		setup   func(t *testing.T, dir string)
		args    []string
		want    string
	}{
		{name: "new server", program: Winterflow, want: passed},
		{name: "an app", program: Winterflow, setup: app, want: inUseText},
		{name: "an app in the folder named", program: Winterflow, want: inUseText,
			setup: func(t *testing.T, dir string) { app(t, filepath.Join(dir, "other")) },
			args:  []string{"--data-dir", "other"}},
		{name: "an empty apps folder", program: Winterflow, want: passed,
			setup: func(t *testing.T, dir string) {
				if err := os.MkdirAll(filepath.Join(dir, "apps-data"), 0o755); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "the apps' disk is not mounted", program: Winterflow, want: "The apps folder is missing",
			setup: func(t *testing.T, dir string) { write(t, filepath.Join(dir, "apps-folder.mark"), "id\n") }},
		{name: "a user", program: Winterflow, want: inUseText, setup: user},
		{name: "a database without users", program: Winterflow, want: passed,
			setup: func(t *testing.T, _ string) { t.Setenv("DATABASE_URL", dbtest.URL(t)) }},
		{name: "an unreadable database", program: Winterflow, want: "can't be checked",
			setup: func(t *testing.T, dir string) {
				write(t, filepath.Join(dir, "winterflow.sqlite"), strings.Repeat("not a database ", 100))
			}},
		{name: "settings that can't be read", program: Winterflow, want: "settings file can't be read",
			setup: func(t *testing.T, _ string) { write(t, filepath.Join(systemEnvFile, "x"), "") }},
		{name: "in use, but connected", program: Winterflow, want: passed,
			setup: func(t *testing.T, dir string) { app(t, dir); t.Setenv("CLOUD_CONNECTED", "true") }},
		{name: "the agent", program: Agent, want: passed, setup: app},
		{name: "a wrong flag", program: Winterflow, want: "flag provided but not defined", setup: app, args: []string{"--nope"}},
	} {
		for _, command := range []string{"connect", "enroll"} {
			t.Run(tt.name+" "+command, func(t *testing.T) {
				cleanEnv(t)
				dir := t.TempDir()
				t.Chdir(dir)
				t.Setenv("AGENT_DATA_DIR", dir)
				t.Setenv("HUB_CERT_DIR", dir)
				if tt.setup != nil {
					tt.setup(t, dir)
				}
				var stdout, stderr bytes.Buffer
				if code := Main(tt.program, append([]string{command}, tt.args...), &stdout, &stderr); code != 1 {
					t.Errorf("exit code %d, want 1", code)
				}
				if got := stderr.String(); !strings.Contains(got, tt.want) || tt.want == inUseText && got != inUseText {
					t.Errorf("stderr = %q, want %q", got, tt.want)
				}
			})
		}
	}
}

// The env file of the installed service names the folders the check reads.
func TestConnectReadsTheEnvFile(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	data := t.TempDir()
	write(t, filepath.Join(data, "apps-data", "a1", ".winterflow", "config.json"), "{}")
	write(t, systemEnvFile, "AGENT_DATA_DIR="+data+"\n")
	var stderr bytes.Buffer
	if code := Main(Winterflow, []string{"connect"}, &bytes.Buffer{}, &stderr); code != 1 || stderr.String() != inUseText {
		t.Errorf("exit code %d, stderr %q", code, &stderr)
	}
}
