package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/infra/recoverykeys"
)

// What the local UI shows is a command that works as it is, also where the
// program is not on PATH or the settings are not where recovery-key looks.
func TestRecoveryCommand(t *testing.T) {
	const agent = "/usr/local/bin/winterflow-agent"
	for name, tt := range map[string]struct {
		program Program
		exe     string
		named   string // -env-file of serve
		loaded  string // what it loaded without one
		given   bool   // by systemd
		there   []string
		want    string
	}{
		"install.sh":       {program: Winterflow, exe: "/usr/local/bin/winterflow", loaded: "SYSTEM", given: true, there: []string{"SYSTEM"}, want: "sudo /usr/local/bin/winterflow recovery-key"},
		"install-agent.sh": {program: Agent, exe: agent, given: true, there: []string{"AGENT"}, want: "sudo " + agent + " recovery-key"},
		"ship":             {program: Agent, exe: "ROOT/opt/winterflow/winterflow-agent", given: true, there: []string{"AGENT"}, want: "sudo ROOT/opt/winterflow/winterflow-agent recovery-key"},
		"ship, a service of another name": {program: Agent, exe: "ROOT/opt/wf-home/winterflow-agent", given: true, there: []string{"ROOT/etc/wf-home/agent.env"},
			want: "sudo ROOT/opt/wf-home/winterflow-agent recovery-key"},
		"an unusual path":                    {program: Agent, exe: "/srv/my apps/it's/winterflow-agent", given: true, there: []string{"AGENT"}, want: `sudo '/srv/my apps/it'\''s/winterflow-agent' recovery-key`},
		"a named file":                       {program: Agent, exe: agent, named: "ROOT/my files/a.env", there: []string{"AGENT", "ROOT/my files/a.env"}, want: "sudo " + agent + " recovery-key --env-file 'ROOT/my files/a.env'"},
		"the named file is the one it finds": {program: Agent, exe: agent, named: "AGENT", there: []string{"AGENT"}, want: "sudo " + agent + " recovery-key"},
		"the named file is found second":     {program: Agent, exe: agent, named: "SYSTEM", there: []string{"AGENT", "SYSTEM"}, want: "sudo " + agent + " recovery-key --env-file SYSTEM"},
		// Its relative paths count from there.
		"the folder's own .env":      {program: Winterflow, exe: "/srv/winterflow", loaded: ownEnvFile, there: []string{".env"}, want: "cd HERE && sudo /srv/winterflow recovery-key --env-file .env"},
		"a file named in the folder": {program: Winterflow, exe: "/srv/winterflow", named: "my.env", there: []string{"my.env"}, want: "cd HERE && sudo /srv/winterflow recovery-key --env-file my.env"},
		// systemd has the unit's own file, and a .env adds only what is not in it.
		"a stray .env under systemd": {program: Agent, exe: agent, loaded: ownEnvFile, given: true, there: []string{".env", "AGENT"}, want: "sudo " + agent + " recovery-key"},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			here := t.TempDir()
			t.Chdir(here)
			fill := strings.NewReplacer("ROOT", shipRoot, "SYSTEM", systemEnvFile, "AGENT", agentEnvFile, "HERE", here).Replace
			mine := t.TempDir()
			t.Setenv("AGENT_DATA_DIR", mine)
			for _, f := range tt.there {
				write(t, fill(f), "AGENT_DATA_DIR="+mine+"\n")
			}
			runsAt(fill(tt.exe))
			if got := recoveryCommand(tt.program, fill(tt.named), fill(tt.loaded), tt.given); got != fill(tt.want) {
				t.Errorf("got  %s\nwant %s", got, fill(tt.want))
			}
			want := strings.ReplaceAll(fill(tt.want), "recovery-key", "restore-database")
			if got := restoreCommand(tt.program, fill(tt.named), fill(tt.loaded), tt.given); got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
	t.Run("the program's path isn't known", func(t *testing.T) {
		cleanEnv(t)
		executable = func() (string, error) { return "", errors.New("no /proc") }
		if got := recoveryCommand(Agent, "", "", true); got != "sudo winterflow-agent recovery-key" {
			t.Errorf("got %s", got)
		}
	})
}

// ship gives every service its own folders, and the settings count their
// relative paths from the data folder.
func TestRecoveryKeyOfAShipService(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	runsAt(filepath.Join(shipRoot, "opt/wf-home/winterflow-agent"))
	data := filepath.Join(shipRoot, "var/lib/wf-home")
	if err := os.MkdirAll(filepath.Join(data, "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(shipRoot, "etc/wf-home/agent.env"), "CLOUD_CONNECTED=true\nAGENT_ID=srv-1\nAGENT_DATA_DIR=agent\nHUB_CERT_DIR=agent/certs\n")
	connectedServer(t, agentEnvFile, "") // another server's
	if code, _, errs := recovery(t, Agent); code != 0 {
		t.Fatalf("exit code %d, %s", code, errs)
	}
	keys, err := recoverykeys.New(filepath.Join(data, "agent"), recoverykeys.Of("srv-1")).List()
	if err != nil || len(keys) != 1 {
		t.Errorf("keys = %+v, %v", keys, err)
	}
}

// A unit somebody wrote has its own settings file, which only systemd knows.
// Beside another connected server, the plain command would make that one's key.
func TestRecoveryCommandBesideAnotherServer(t *testing.T) {
	const plain = "sudo /usr/local/bin/winterflow recovery-key"
	for name, tt := range map[string]struct {
		file string // the settings file recovery-key finds
		want string
	}{
		"another server's":           {file: "AGENT_DATA_DIR=OTHER\n", want: plain + " --env-file SETTINGS_FILE"},
		"another's, a relative path": {file: "AGENT_DATA_DIR=data\n", want: plain + " --env-file SETTINGS_FILE"},
		"this server's":              {file: "AGENT_DATA_DIR=MINE\n", want: plain},
		// recovery-key takes the default folder for such a file.
		"another's, the default": {file: "CLOUD_CONNECTED=true\n", want: plain + " --env-file SETTINGS_FILE"},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			mine := t.TempDir()
			t.Setenv("AGENT_DATA_DIR", mine)
			write(t, systemEnvFile, strings.NewReplacer("MINE", mine, "OTHER", t.TempDir()).Replace(tt.file))
			if got := recoveryCommand(Winterflow, "", systemEnvFile, true); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
	// This service has the default folder, which its environment doesn't name.
	t.Run("this one in the default folder", func(t *testing.T) {
		cleanEnv(t)
		t.Chdir(t.TempDir())
		t.Setenv("AGENT_DATA_DIR", "")
		write(t, systemEnvFile, "AGENT_DATA_DIR="+t.TempDir()+"\n")
		if got := recoveryCommand(Winterflow, "", systemEnvFile, true); got != plain+" --env-file SETTINGS_FILE" {
			t.Errorf("got %s", got)
		}
	})
	// Typed as it is, it says what is missing and makes no key.
	t.Run("as it is", func(t *testing.T) {
		cleanEnv(t)
		t.Chdir(t.TempDir())
		other := connectedServer(t, systemEnvFile, "")
		code, _, errs := recovery(t, Winterflow, "--env-file", "SETTINGS_FILE")
		if code == 0 || !strings.Contains(errs, "Name the file with --env-file") {
			t.Errorf("exit code %d, %s", code, errs)
		}
		if _, err := os.Stat(filepath.Join(other, "recovery-keys.json")); err == nil {
			t.Error("the other server has a key")
		}
	})
}

func TestRecoveryKeyListSaysHowToMakeOne(t *testing.T) {
	cleanEnv(t)
	runsAt("/opt/x/winterflow-agent")
	file := filepath.Join(t.TempDir(), "my.env")
	connectedServer(t, file, "")
	if code, out, errs := recovery(t, Agent, "list", "--env-file", file); code != 0 || !strings.Contains(out, "sudo /opt/x/winterflow-agent recovery-key --env-file "+file+"\n") {
		t.Errorf("exit code %d\n%s%s", code, out, errs)
	}
}

// Off or on, the cloud's page can name the command.
func TestConsoleInfoHasTheCommand(t *testing.T) {
	c := &console{command: "sudo x recovery-key"}
	if got := c.info(); got.Command != c.command || got.Enabled {
		t.Errorf("off: %+v", got)
	}
}

// Only a settings file that serve really loaded may be named in the command.
func TestServedRecoveryCommand(t *testing.T) {
	for name, tt := range map[string]struct {
		env  string // the folder's .env, if any
		want string
	}{
		"no .env":                  {want: "sudo /opt/x/winterflow-agent recovery-key"},
		"a .env that isn't loaded": {env: brokenEnv, want: "sudo /opt/x/winterflow-agent recovery-key"},
		"a .env":                   {env: "LOG_LEVEL=error\n", want: "cd HERE && sudo /opt/x/winterflow-agent recovery-key --env-file .env"},
	} {
		t.Run(name, func(t *testing.T) {
			port := freePort(t)
			e := newServeEnv(t, map[string]string{"AGENT_ID": "srv-1", "WEB_PORT": port, "WEB_LISTEN_ADDR": "127.0.0.1", "WEB_TLS": "off"})
			runsAt("/opt/x/winterflow-agent")
			here, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if tt.env != "" {
				write(t, filepath.Join(here, ownEnvFile), tt.env)
			}
			var state struct {
				Data struct{ Recovery struct{ Command string } }
			}
			code := e.serveUntil(t, Agent, []string{"serve"}, func() bool {
				resp, err := http.Get("http://127.0.0.1:" + port + "/api/v1/auth/state")
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				return json.NewDecoder(resp.Body).Decode(&state) == nil && e.reports()
			})
			if want := strings.ReplaceAll(tt.want, "HERE", here); code != 0 || state.Data.Recovery.Command != want {
				t.Errorf("exit code %d\ngot  %s\nwant %s", code, state.Data.Recovery.Command, want)
			}
		})
	}
}
