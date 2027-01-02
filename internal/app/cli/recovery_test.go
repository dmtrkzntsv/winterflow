package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"winterflow/internal/infra/recoverykeys"
	"winterflow/pkg/cert"
)

var keyRE = regexp.MustCompile(`WFR(-[0-9A-Z]{4}){6}`)

// recovery runs `recovery-key` with args and answers its exit code and both
// outputs.
func recovery(t *testing.T, p Program, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	code = dispatch(p, append([]string{"recovery-key"}, args...), &out, &errs, func(Program, []string, io.Writer) int {
		t.Error("it served")
		return 0
	})
	return code, out.String(), errs.String()
}

// connectedServer writes the env file of a connected server at path and answers
// its data folder.
func connectedServer(t *testing.T, path, more string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, path, "CLOUD_CONNECTED=true\nAGENT_ID=srv-1\nAGENT_DATA_DIR="+dir+"\n"+more)
	return dir
}

func TestRecoveryKeyMakesAKey(t *testing.T) {
	cleanEnv(t)
	dir := connectedServer(t, systemEnvFile, "WEB_PORT=7000\nWEB_LISTEN_ADDR=192.0.2.7\n")
	code, out, errs := recovery(t, Winterflow, "--label", " by the door ")
	if code != 0 || errs != "" {
		t.Fatalf("exit code %d, %s", code, errs)
	}
	for _, want := range []string{"by the door", "https://192.0.2.7:7000", "only time"} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	keys, err := recoverykeys.New(dir, recoverykeys.Of("srv-1")).List()
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys = %+v, %v", keys, err)
	}
	hash, ok := recoverykeys.Hash(keyRE.FindString(out))
	if k := keys[0]; !ok || k.Hash != hash || k.Label != "by the door" || k.MadeBy != "cli" || strings.Contains(out, k.Hash) {
		t.Errorf("stored %+v for:\n%s", k, out)
	}
	// Each run makes another key.
	if code, again, _ := recovery(t, Winterflow); code != 0 || keyRE.FindString(again) == keyRE.FindString(out) {
		t.Errorf("the second: exit code %d\n%s", code, again)
	}
}

func TestRecoveryKeyListAndDelete(t *testing.T) {
	cleanEnv(t)
	dir := connectedServer(t, systemEnvFile, "")
	if code, out, errs := recovery(t, Winterflow, "list"); code != 0 || !strings.Contains(out, "no recovery keys") {
		t.Errorf("an empty list: %d\n%s%s", code, out, errs)
	}
	store := recoverykeys.New(dir, recoverykeys.Of("srv-1"))
	for _, k := range []recoverykeys.Key{
		{ID: "used-key-1", Hash: strings.Repeat("a", 64), MadeBy: "a@example.test"},
		{ID: "free-key-2", Hash: strings.Repeat("b", 64), Label: "phone\x1b[2J\nx", MadeBy: "cli", CreatedAt: time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)},
	} {
		if err := store.Create(k); err != nil {
			t.Fatal(err)
		}
	}
	use := func(hash string) {
		if _, err := store.Use(context.Background(), strings.Repeat(hash, 64), func(recoverykeys.Key) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	line := func(id string) string {
		code, out, errs := recovery(t, Winterflow, "list")
		if code != 0 || errs != "" || strings.Contains(out, "aaaaaaaa") || strings.Contains(out, "bbbbbbbb") || strings.Contains(out, "\x1b") {
			t.Errorf("list: %d\n%q%s", code, out, errs)
		}
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, id) {
				return l
			}
		}
		t.Fatalf("no line of %s in\n%s", id, out)
		return ""
	}
	use("a")
	if l := line("used-key-1"); !strings.Contains(l, "a@example.test") || !strings.Contains(l, "used") || strings.Contains(l, "still") {
		t.Errorf("the used key: %s", l)
	}
	if l := line("free-key-2"); !strings.Contains(l, "not used") || !strings.Contains(l, "phone") || !strings.Contains(l, "2027-01-0") {
		t.Errorf("the free key: %s", l)
	}
	use("b") // the last one
	if l := line("free-key-2"); strings.Contains(l, "not used") || !strings.Contains(l, "used") {
		t.Errorf("the last key: %s", l)
	}

	if code, out, errs := recovery(t, Winterflow, "delete", "used-key-1"); code != 0 || !strings.Contains(out, "deleted") {
		t.Errorf("delete: %d\n%s%s", code, out, errs)
	}
	if code, _, errs := recovery(t, Winterflow, "delete", "used-key-1"); code != 1 || !strings.Contains(errs, recoverykeys.ErrNoID.Error()) {
		t.Errorf("delete again: %d\n%s", code, errs)
	}
	if keys, err := store.List(); err != nil || len(keys) != 1 || keys[0].ID != "free-key-2" {
		t.Errorf("left %+v, %v", keys, err)
	}
}

func TestRecoveryKeySaysTheUIIsOff(t *testing.T) {
	cleanEnv(t)
	connectedServer(t, systemEnvFile, "WEB_PORT=0\n")
	for _, args := range [][]string{nil, {"list"}} {
		code, out, errs := recovery(t, Winterflow, args...)
		if code != 0 || !strings.Contains(out, "local UI is off (WEB_PORT=0)") || strings.Contains(out, "https://") {
			t.Errorf("%v: %d\n%s%s", args, code, out, errs)
		}
	}
}

// A key is made for a server id. Where neither the certificate nor the settings
// tell it, whatever the environment of the command says, none is made.
func TestRecoveryKeyWithoutAServerID(t *testing.T) {
	cleanEnv(t)
	dir := t.TempDir()
	write(t, systemEnvFile, "CLOUD_CONNECTED=true\nAGENT_DATA_DIR="+dir+"\n")
	t.Setenv("AGENT_ID", "srv-of-this-shell")
	code, out, errs := recovery(t, Winterflow)
	if code != 1 || out != "" || !strings.Contains(errs, recoverykeys.ErrNoServer.Error()) {
		t.Errorf("exit code %d\n%s%s", code, out, errs)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("made %v, %v", left, err)
	}
}

// agentCert makes the certificate of srv-1 in dir.
func agentCert(t *testing.T, dir string) {
	t.Helper()
	if _, err := cert.EnsureHubPKI(dir, []string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := cert.IssueAgentCert(dir, dir, "srv-1"); err != nil {
		t.Fatal(err)
	}
}

// Where the keys go, for each way a server has its settings.
func TestRecoveryKeyFindsTheServer(t *testing.T) {
	for name, tt := range map[string]struct {
		program Program
		setup   func(t *testing.T) (dir string, args []string)
	}{
		"the installer's file": {Winterflow, func(t *testing.T) (string, []string) { return connectedServer(t, systemEnvFile, ""), nil }},
		"the agent's file, without hub.json": {Winterflow, func(t *testing.T) (string, []string) {
			dir := t.TempDir()
			write(t, agentEnvFile, "AGENT_ID=srv-1\nAGENT_DATA_DIR="+dir+"\n")
			return dir, nil
		}},
		"the agent's own program": {Agent, func(t *testing.T) (string, []string) {
			connectedServer(t, systemEnvFile, "")
			return connectedServer(t, agentEnvFile, ""), nil
		}},
		"hub.json": {Winterflow, func(t *testing.T) (string, []string) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "hub.json"), "{}")
			write(t, systemEnvFile, "AGENT_ID=srv-1\nAGENT_DATA_DIR="+dir+"\n")
			return dir, nil
		}},
		"no data folder in the settings": {Winterflow, func(t *testing.T) (string, []string) {
			write(t, systemEnvFile, "CLOUD_CONNECTED=true\nAGENT_ID=srv-1\n")
			write(t, filepath.Join(serviceDir, "data", "x"), "")
			return filepath.Join(serviceDir, "data"), nil
		}},
		"the certificate's name, not a leftover AGENT_ID": {Winterflow, func(t *testing.T) (string, []string) {
			certs := t.TempDir()
			agentCert(t, certs)
			dir := t.TempDir()
			write(t, systemEnvFile, "CLOUD_CONNECTED=true\nAGENT_ID=srv-0\nAGENT_DATA_DIR="+dir+"\nHUB_CERT_DIR="+certs+"\n")
			return dir, nil
		}},
		// The service then has the certificate in the folder it runs in.
		"no certificate folder in the settings": {Winterflow, func(t *testing.T) (string, []string) {
			agentCert(t, serviceDir)
			t.Chdir(t.TempDir())
			dir := t.TempDir()
			write(t, systemEnvFile, "CLOUD_CONNECTED=true\nAGENT_DATA_DIR="+dir+"\n")
			return dir, nil
		}},
		"a file named, flags in any order": {Winterflow, func(t *testing.T) (string, []string) {
			connectedServer(t, systemEnvFile, "")
			file := filepath.Join(t.TempDir(), "my.env")
			return connectedServer(t, file, ""), []string{"--env-file", file, "--label", "x"}
		}},
		"a relative folder in a file named": {Winterflow, func(t *testing.T) (string, []string) {
			here := t.TempDir()
			t.Chdir(here)
			write(t, filepath.Join(here, "my.env"), "CLOUD_CONNECTED=true\nAGENT_ID=srv-1\nAGENT_DATA_DIR=mine\n")
			write(t, filepath.Join(here, "mine", "x"), "")
			return filepath.Join(here, "mine"), []string{"--env-file", "my.env"}
		}},
		// The one in the current folder is never this server's.
		"beside another .env": {Winterflow, func(t *testing.T) (string, []string) {
			here := t.TempDir()
			t.Chdir(here)
			connectedServer(t, filepath.Join(here, ".env"), "")
			return connectedServer(t, systemEnvFile, ""), nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			dir, args := tt.setup(t)
			if code, _, errs := recovery(t, tt.program, args...); code != 0 {
				t.Fatalf("exit code %d, %s", code, errs)
			}
			if keys, err := recoverykeys.New(dir, recoverykeys.Of("srv-1")).List(); err != nil || len(keys) != 1 {
				t.Errorf("keys = %+v, %v", keys, err)
			}
		})
	}
}

func TestRecoveryKeyRefuses(t *testing.T) {
	for name, tt := range map[string]struct {
		setup func(t *testing.T)
		args  []string
		code  int
		want  string
	}{
		"not connected": {setup: func(t *testing.T) { write(t, systemEnvFile, "AGENT_DATA_DIR="+t.TempDir()+"\n") },
			code: 1, want: "not connected to Winterflow cloud"},
		"no settings":     {code: 1, want: "--env-file"},
		"no such file":    {args: []string{"--env-file", "/nowhere/my.env"}, code: 1, want: "/nowhere/my.env"},
		"broken settings": {setup: func(t *testing.T) { write(t, systemEnvFile, brokenEnv) }, code: 1, want: "not a valid settings file"},
		"no data folder": {setup: func(t *testing.T) { write(t, systemEnvFile, "CLOUD_CONNECTED=true\nAGENT_DATA_DIR=/nowhere/data\n") },
			code: 1, want: "/nowhere/data"},
		"two lines in a label": {setup: func(t *testing.T) { connectedServer(t, systemEnvFile, "") },
			args: []string{"--label", "a\nb"}, code: 1, want: "one line"},
		"no id":           {args: []string{"delete"}, code: 2, want: "Usage"},
		"two ids":         {args: []string{"delete", "a", "b"}, code: 2, want: "Usage"},
		"another word":    {args: []string{"make"}, code: 2, want: "Usage"},
		"list one":        {args: []string{"list", "x"}, code: 2, want: "Usage"},
		"a label to list": {args: []string{"list", "--label", "x"}, code: 2, want: "Usage"},
		"a wrong flag":    {args: []string{"--nope"}, code: 2, want: "Usage"},
		"help":            {args: []string{"--help"}, code: 0, want: "Usage"},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			if tt.setup != nil {
				tt.setup(t)
			}
			code, out, errs := recovery(t, Winterflow, tt.args...)
			if code != tt.code || out != "" || !strings.Contains(errs, tt.want) || strings.Contains(errs, secret) {
				t.Errorf("exit code %d, want %d and %q\n%s%s", code, tt.code, tt.want, out, errs)
			}
		})
	}
}

// Everything it needs belongs to root or the service user.
func TestRecoveryKeyNamesSudo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may do everything")
	}
	for name, lock := range map[string]func(t *testing.T) (path string){
		"the settings":    func(t *testing.T) string { connectedServer(t, systemEnvFile, ""); return systemEnvFile },
		"the data folder": func(t *testing.T) string { return connectedServer(t, systemEnvFile, "") },
		"hub.json": func(t *testing.T) string {
			dir := t.TempDir()
			write(t, systemEnvFile, "AGENT_DATA_DIR="+dir+"\n")
			return dir
		},
		"the key file": func(t *testing.T) string {
			dir := connectedServer(t, systemEnvFile, "")
			write(t, filepath.Join(dir, "recovery-keys.json"), `{"keys":[]}`)
			return filepath.Join(dir, "recovery-keys.json")
		},
		"a folder it may only read": func(t *testing.T) string {
			dir := connectedServer(t, systemEnvFile, "")
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			return ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			if path := lock(t); path != "" {
				if err := os.Chmod(path, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
			}
			code, out, errs := recovery(t, Winterflow)
			if code != 1 || out != "" || !strings.Contains(errs, "sudo /usr/local/bin/winterflow recovery-key") {
				t.Errorf("exit code %d\n%s%s", code, out, errs)
			}
		})
	}
}

// The command it names does what was asked for.
func TestRecoveryKeySudoRepeatsTheFlags(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may do everything")
	}
	cleanEnv(t)
	file := filepath.Join(t.TempDir(), "my server's.env")
	connectedServer(t, file, "")
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	quoted := "'" + strings.ReplaceAll(file, "'", `'\''`) + "'"
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--label", "$(id) x", "--env-file", file}, "sudo /usr/local/bin/winterflow recovery-key --env-file " + quoted + " --label '$(id) x'\n"},
		{[]string{"--label", "", "--env-file", file}, "sudo /usr/local/bin/winterflow recovery-key --env-file " + quoted + " --label ''\n"},
		{[]string{"list", "--env-file", file}, "sudo /usr/local/bin/winterflow recovery-key --env-file " + quoted + " list\n"},
		{[]string{"--env-file", file, "delete", "abc; ls"}, "sudo /usr/local/bin/winterflow recovery-key --env-file " + quoted + " delete 'abc; ls'\n"},
		{[]string{"--env-file", file, "delete", "--", "-abc"}, "sudo /usr/local/bin/winterflow recovery-key --env-file " + quoted + " delete -- -abc\n"},
	} {
		if code, _, errs := recovery(t, Winterflow, tt.args...); code != 1 || !strings.HasSuffix(errs, tt.want) {
			t.Errorf("%q: %d, %s\nwant %s", tt.args, code, errs, tt.want)
		}
	}
}

// A standalone's file may be left over from before the agent was installed.
func TestRecoveryKeyNamesTheOtherFile(t *testing.T) {
	cleanEnv(t)
	write(t, systemEnvFile, "AGENT_DATA_DIR="+t.TempDir()+"\n")
	hint := "--env-file " + agentEnvFile
	if code, _, errs := recovery(t, Winterflow); code != 1 || strings.Contains(errs, hint) {
		t.Errorf("without the agent's file: %d, %s", code, errs)
	}
	dir := connectedServer(t, agentEnvFile, "")
	os.Unsetenv("AGENT_DATA_DIR")
	code, _, errs := recovery(t, Winterflow)
	if code != 1 || !strings.Contains(errs, "not connected") || !strings.Contains(errs, systemEnvFile) || !strings.Contains(errs, hint) {
		t.Errorf("with it: %d, %s", code, errs)
	}
	os.Unsetenv("AGENT_DATA_DIR")
	if code, _, errs := recovery(t, Winterflow, "--env-file", agentEnvFile); code != 0 {
		t.Errorf("as told: %d, %s", code, errs)
	}
	if keys, err := recoverykeys.New(dir, recoverykeys.Of("srv-1")).List(); err != nil || len(keys) != 1 {
		t.Errorf("keys = %+v, %v", keys, err)
	}
	os.Unsetenv("AGENT_DATA_DIR")
	if _, _, errs := recovery(t, Winterflow, "--env-file", systemEnvFile); strings.Contains(errs, hint) {
		t.Errorf("a file named on purpose: %s", errs)
	}
}

// The address and the fingerprint are what the server uses, from its settings
// and its files alone.
func TestRecoveryKeyAddress(t *testing.T) {
	for name, tt := range map[string]struct {
		env, want string
		cert      bool // the server has made its certificate
	}{
		"the defaults":   {env: "WEB_LISTEN_ADDR=192.0.2.7\n", want: "https://192.0.2.7:7443\n", cert: true},
		"never started":  {env: "WEB_LISTEN_ADDR=192.0.2.7\n", want: "https://192.0.2.7:7443\n"},
		"a port":         {env: "WEB_LISTEN_ADDR=192.0.2.7\nWEB_PORT=9000\n", want: "https://192.0.2.7:9000\n", cert: true},
		"behind a proxy": {env: "WEB_LISTEN_ADDR=127.0.0.1\nWEB_TLS=off\n", want: "http://127.0.0.1:7443\n", cert: true},
		"switched off":   {env: "WEB_PORT=0\n", want: "local UI is off", cert: true},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			certs, fingerprint := filepath.Join(t.TempDir(), "certs"), ""
			if tt.cert {
				var err error
				if _, fingerprint, err = cert.EnsureConsole(certs); err != nil {
					t.Fatal(err)
				}
			}
			connectedServer(t, systemEnvFile, "HUB_CERT_DIR="+certs+"\n"+tt.env)
			code, out, errs := recovery(t, Winterflow)
			if code != 0 || errs != "" || !strings.Contains(out, tt.want) {
				t.Errorf("exit code %d, want %q\n%s%s", code, tt.want, out, errs)
			}
			shown := tt.cert && strings.HasPrefix(tt.want, "https:")
			if strings.Contains(out, "ingerprint") != shown || shown && !strings.Contains(out, fingerprint) {
				t.Errorf("fingerprint shown, want %v %s\n%s", shown, fingerprint, out)
			}
			if _, err := os.Stat(certs); !tt.cert && err == nil {
				t.Error("it made the certificate")
			}
		})
	}
}

func TestConsoleURL(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1": "https://127.0.0.1:7000", "::1": "https://[::1]:7000", "box.example.test": "https://box.example.test:7000",
	} {
		if got := consoleURL("https", addr, "7000"); got != want {
			t.Errorf("%q: %s, want %s", addr, got, want)
		}
	}
	// Every interface is not an address to open.
	for _, addr := range []string{"", "0.0.0.0", "::"} {
		if got := consoleURL("https", addr, "7000"); !strings.HasSuffix(got, ":7000") || strings.Contains(got, "//:") || strings.Contains(got, "0.0.0.0") || strings.Contains(got, "[::]") {
			t.Errorf("%q: %s", addr, got)
		}
	}
}

// A key goes to the folder the service uses, or nowhere.
func TestRecoveryKeyNeverGuessesTheServer(t *testing.T) {
	for name, tt := range map[string]struct {
		// setup answers the folders that must stay without keys, and the args.
		setup func(t *testing.T) (dirs []string, args []string)
		want  string
	}{
		"systemd reads the line differently": {want: "differently", setup: func(t *testing.T) ([]string, []string) {
			dir := t.TempDir()
			write(t, systemEnvFile, "CLOUD_CONNECTED=true\nAGENT_DATA_DIR="+dir+" # the data\n")
			return []string{dir}, nil
		}},
		"systemd skips the line": {want: "differently", setup: func(t *testing.T) ([]string, []string) {
			dir := t.TempDir()
			write(t, systemEnvFile, "CLOUD_CONNECTED=true\nexport AGENT_DATA_DIR="+dir+"\n")
			write(t, filepath.Join(serviceDir, "data", "x"), "")
			return []string{dir, filepath.Join(serviceDir, "data")}, nil
		}},
		"another folder in this process": {want: "something else", setup: func(t *testing.T) ([]string, []string) {
			dir, other := connectedServer(t, systemEnvFile, ""), t.TempDir()
			t.Setenv("AGENT_DATA_DIR", other)
			return []string{dir, other}, nil
		}},
		"a folder in this process, none in the file": {want: "something else", setup: func(t *testing.T) ([]string, []string) {
			write(t, systemEnvFile, "CLOUD_CONNECTED=true\n")
			write(t, filepath.Join(serviceDir, "data", "x"), "")
			other := t.TempDir()
			t.Setenv("AGENT_DATA_DIR", other)
			return []string{other, filepath.Join(serviceDir, "data")}, nil
		}},
		"another certificate folder in this process": {want: "HUB_CERT_DIR", setup: func(t *testing.T) ([]string, []string) {
			dir := connectedServer(t, systemEnvFile, "")
			t.Setenv("HUB_CERT_DIR", t.TempDir())
			return []string{dir}, nil
		}},
		"connected only in this process": {want: "not connected", setup: func(t *testing.T) ([]string, []string) {
			dir := t.TempDir()
			write(t, systemEnvFile, "AGENT_DATA_DIR="+dir+"\n")
			t.Setenv("CLOUD_CONNECTED", "true")
			return []string{dir}, nil
		}},
		"a relative folder in a file elsewhere": {want: "relative path", setup: func(t *testing.T) ([]string, []string) {
			here, file := t.TempDir(), filepath.Join(t.TempDir(), "my.env")
			t.Chdir(here)
			write(t, filepath.Join(here, "mine", "x"), "")
			write(t, file, "CLOUD_CONNECTED=true\nAGENT_DATA_DIR=mine\n")
			return []string{filepath.Join(here, "mine")}, []string{"--env-file", file}
		}},
		"no folder in a file elsewhere": {want: "doesn't set AGENT_DATA_DIR", setup: func(t *testing.T) ([]string, []string) {
			here, file := t.TempDir(), filepath.Join(t.TempDir(), "my.env")
			t.Chdir(here)
			write(t, filepath.Join(here, "data", "x"), "")
			write(t, file, "CLOUD_CONNECTED=true\n")
			return []string{filepath.Join(here, "data")}, []string{"--env-file", file}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			dirs, args := tt.setup(t)
			code, out, errs := recovery(t, Winterflow, args...)
			if code != 1 || out != "" || !strings.Contains(errs, tt.want) {
				t.Errorf("exit code %d, want 1 and %q\n%s%s", code, tt.want, out, errs)
			}
			for _, dir := range dirs {
				if keys, err := recoverykeys.New(dir, recoverykeys.Of("srv-1")).List(); err != nil || len(keys) != 0 {
					t.Errorf("keys in %s: %+v, %v", dir, keys, err)
				}
			}
		})
	}
}

func TestRecoveryKeyAddressIsTheFiles(t *testing.T) {
	cleanEnv(t)
	connectedServer(t, systemEnvFile, "WEB_LISTEN_ADDR=192.0.2.7\n")
	t.Setenv("WEB_PORT", "0")
	t.Setenv("WEB_LISTEN_ADDR", "192.0.2.99")
	code, out, errs := recovery(t, Winterflow)
	if code != 0 || !strings.Contains(out, "https://192.0.2.7:7443\n") {
		t.Errorf("exit code %d\n%s%s", code, out, errs)
	}
}
