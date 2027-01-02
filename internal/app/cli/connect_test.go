package cli

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winterflow/internal/app/agent/enroll"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"

	"github.com/joho/godotenv"
)

// claimedAPI is a control plane where every code is claimed at once.
func claimedAPI(t *testing.T) string {
	t.Helper()
	every := enroll.PollEvery
	t.Cleanup(func() { enroll.PollEvery = every })
	enroll.PollEvery = time.Millisecond
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	asPEM := func(template *x509.Certificate, pub any) string {
		der, err := x509.CreateCertificate(rand.Reader, template, ca, pub, caKey)
		if err != nil {
			t.Error(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	var certificate string
	answer := func(w http.ResponseWriter, data map[string]any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/enroll", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CSR string `json:"csr"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		block, _ := pem.Decode([]byte(body.CSR))
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			t.Error(err)
			return
		}
		certificate = asPEM(&x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "srv-1"}, NotBefore: ca.NotBefore,
			NotAfter: ca.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, csr.PublicKey)
		answer(w, map[string]any{"enrollment_id": "e1", "poll_secret": "s", "code": "AAAAAA", "expires_at": time.Now().Add(time.Minute), "codes_left": 9})
	})
	mux.HandleFunc("/api/v1/agent/enroll/status", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{"state": "claimed", "server_id": "srv-1", "certificate": certificate,
			"ca_certificate": asPEM(ca, &caKey.PublicKey), "hub_addr": "hub.example.com:50051", "hub_fingerprints": []string{}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// A server connected without --data-dir must not come up as a standalone that
// anybody can claim, not even once its certificate is gone.
func TestEnrollWithoutDataDir(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	write(t, systemEnvFile, "AGENT_DATA_DIR=data\nHUB_CERT_DIR=data/certs\nDATABASE_URL=sqlite://winterflow.sqlite\n")
	certs := filepath.Join(serviceDir, "data", "certs")
	var stdout, stderr bytes.Buffer
	if code := Main(Winterflow, []string{"connect", "--url", claimedAPI(t), "--cert-dir", certs, "--env-out", filepath.Join(serviceDir, "enroll.env")}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d: %s%s", code, &stdout, &stderr)
	}
	if err := os.Remove(filepath.Join(certs, "agent.crt")); err != nil {
		t.Fatal(err)
	}
	// As its unit starts it.
	for _, name := range []string{"AGENT_DATA_DIR", "HUB_CERT_DIR", "DATABASE_URL", "CLOUD_CONNECTED"} {
		os.Unsetenv(name)
	}
	t.Chdir(serviceDir)
	if _, err := loadEnv(Winterflow, ""); err != nil {
		t.Fatal(err)
	}
	if cfg, err := newConfig(Winterflow); err != nil || !cfg.IsConnected() {
		t.Errorf("not connected (%v)", err)
	}
}

// A standalone that was started but never used has made its own key and
// certificate. It may still connect, and keeps the key.
func TestConnectAStartedStandalone(t *testing.T) {
	for _, used := range []bool{false, true} {
		t.Run(fmt.Sprintf("in use %v", used), func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			write(t, systemEnvFile, "AGENT_DATA_DIR=data\nHUB_CERT_DIR=data/certs\nDATABASE_URL=sqlite://winterflow.sqlite\n")
			certs := filepath.Join(serviceDir, "data", "certs")
			if _, _, err := cert.EnsureAgentIdentity(certs, "srv-own"); err != nil {
				t.Fatal(err)
			}
			if used {
				write(t, filepath.Join(serviceDir, "data", "apps-data", "a1", ".winterflow", "config.json"), "{}")
			}
			key, err := os.ReadFile(filepath.Join(certs, "agent.key"))
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := Main(Winterflow, []string{"connect", "--url", claimedAPI(t), "--cert-dir", certs, "--env-out", filepath.Join(serviceDir, "enroll.env")}, &stdout, &stderr)
			if after, err := os.ReadFile(filepath.Join(certs, "agent.key")); err != nil || !bytes.Equal(key, after) {
				t.Errorf("the key was not kept (%v)", err)
			}
			id, ok := cert.AgentIdentityID(certs)
			_, hubErr := os.Stat(filepath.Join(serviceDir, "data", "hub.json"))
			if used {
				if code != 1 || stderr.String() != inUseText || id != "srv-own" || hubErr == nil {
					t.Errorf("exit code %d, %q, server %q", code, &stderr, id)
				}
				return
			}
			if code != 0 || !ok || id != "srv-1" || hubErr != nil {
				t.Errorf("exit code %d, server %q (%v), hub.json %v: %s%s", code, id, ok, hubErr, &stdout, &stderr)
			}
		})
	}
}

// connecting runs connect or enroll against a control plane that claims every
// code at once.
func connecting(t *testing.T, p Program, args ...string) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args = append([]string{"enroll", "--url", claimedAPI(t), "--env-out", filepath.Join(t.TempDir(), "enroll.env")}, args...)
	code := Main(p, args, &stdout, &stderr)
	return code, stderr.String()
}

// The agent program does not connect a standalone: its apps and users would be
// left behind.
func TestAgentRefusesAStandalonesCertificates(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	data := t.TempDir()
	certs := filepath.Join(data, "hub-certs")
	if _, _, err := cert.EnsureAgentIdentity(certs, "srv-own"); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(data, "apps-data", "a1", ".winterflow", "config.json"), "{}")
	code, stderr := connecting(t, Agent, "--cert-dir", certs, "--data-dir", data)
	if id, _ := cert.AgentIdentityID(certs); code != 1 || !strings.Contains(stderr, "winterflow connect") || id != "srv-own" {
		t.Errorf("exit code %d, server %q: %s", code, id, stderr)
	}
	if _, err := os.Lstat(filepath.Join(data, "hub.json")); err == nil {
		t.Error("the standalone is connected")
	}
}

// hub.json is written before the certificate. When it ends between the two,
// the same command goes on.
func TestConnectAgainAfterAnInterruption(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	write(t, systemEnvFile, "AGENT_DATA_DIR=data\nHUB_CERT_DIR=data/certs\nDATABASE_URL=sqlite://winterflow.sqlite\n")
	certs := filepath.Join(serviceDir, "data", "certs")
	if _, _, err := cert.EnsureAgentIdentity(certs, "srv-own"); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(serviceDir, "data", "hub.json"), "{}")
	key, err := os.ReadFile(filepath.Join(certs, "agent.key"))
	if err != nil {
		t.Fatal(err)
	}
	code, stderr := connecting(t, Winterflow, "--cert-dir", certs)
	if id, _ := cert.AgentIdentityID(certs); code != 0 || id != "srv-1" {
		t.Errorf("exit code %d, server %q: %s", code, id, stderr)
	}
	if after, err := os.ReadFile(filepath.Join(certs, "agent.key")); err != nil || !bytes.Equal(key, after) {
		t.Errorf("the key was not kept (%v)", err)
	}
}

func readOnly(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

const inUseText = "Connecting a server that is already in use is not available yet.\n"

// serverSettings are the settings of a server whose folders are in dir.
func serverSettings(dir string) string {
	return fmt.Sprintf("AGENT_DATA_DIR=%[1]s/data\nHUB_CERT_DIR=%[1]s/certs\nDATABASE_URL=sqlite://%[1]s/wf.sqlite\n", dir)
}

func addApp(t *testing.T, dataDir string) {
	t.Helper()
	write(t, filepath.Join(dataDir, "apps-data", "a1", ".winterflow", "config.json"), "{}")
}

// addUser makes a database with a user, as a server that ran leaves it.
func addUser(t *testing.T, path string) {
	t.Helper()
	d, err := db.Open(dbtest.Log, "sqlite://"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Shutdown()
	dbtest.Exec(t, d, `INSERT INTO users (user_id, name) VALUES ('00000000-0000-0000-0000-000000000001', 'A')`)
}

func symlink(t *testing.T, to, link string) {
	t.Helper()
	if err := os.Symlink(to, link); err != nil {
		t.Fatal(err)
	}
}

// files are the paths below the folders, with what the files hold.
func files(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	all := map[string]string{}
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(path string, _ os.DirEntry, _ error) error {
			raw, _ := os.ReadFile(path)
			all[path] = string(raw)
			return nil
		})
	}
	return all
}

// The file connect takes the server from, and the folders it then uses.
func TestConnectSettingsFile(t *testing.T) {
	const relative = "AGENT_DATA_DIR=data\nHUB_CERT_DIR=certs\nDATABASE_URL=sqlite://wf.sqlite\n"
	for name, tt := range map[string]struct {
		own, system bool
		named       string // --env-file, in the folder it runs in
		content     string
		setup       func(t *testing.T, here string)
		base        string // where its folders are: "here" or "service"; "" for refused
		want        string // what the refusal says
	}{
		"the installed service's":      {system: true, content: relative, base: "service"},
		"./.env":                       {own: true, content: relative, base: "here"},
		"named, and both others there": {own: true, system: true, named: "my.env", content: serverSettings("HERE"), base: "here"},
		"named, ./.env":                {own: true, system: true, named: ".env", content: relative, base: "here"},
		"both":                         {own: true, system: true, content: relative, want: "two settings files"},
		"none":                         {want: "no settings file"},
		"named, not there":             {system: true, named: "gone.env", want: "gone.env can't be read"},
		"named, with relative paths":   {named: "my.env", content: relative, want: "relative path for AGENT_DATA_DIR"},
		"the service's folder is not there": {system: true, content: relative, want: "relative path for AGENT_DATA_DIR",
			setup: func(t *testing.T, _ string) { serviceDir = filepath.Join(serviceDir, "gone") }},
		"a link": {own: true, content: relative, want: "is a link",
			setup: func(t *testing.T, here string) {
				if err := os.Rename(".env", "real"); err != nil {
					t.Fatal(err)
				}
				symlink(t, "real", ".env")
			}},
		"a link to nothing": {want: "is a link",
			setup: func(t *testing.T, here string) { symlink(t, "gone", ".env") }},
		"one file under both names": {system: true, content: relative, base: "service",
			setup: func(t *testing.T, here string) { symlink(t, systemEnvFile, ".env") }},
		"a folder": {own: true, content: relative, want: "can't be read",
			setup: func(t *testing.T, _ string) { write(t, filepath.Join(systemEnvFile, "x"), ""); os.Remove(".env") }},
		"broken": {system: true, content: brokenEnv, want: "is not a valid settings file"},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			here := t.TempDir()
			t.Chdir(here)
			content := strings.ReplaceAll(tt.content, "HERE", here)
			if tt.own {
				write(t, ".env", content)
			}
			if tt.system {
				write(t, systemEnvFile, content)
			}
			var args []string
			if tt.named != "" {
				args = []string{"--env-file", tt.named}
				if content != "" {
					write(t, tt.named, content)
				}
			}
			if tt.setup != nil {
				tt.setup(t, here)
			}
			code, stderr := connecting(t, Winterflow, args...)
			if tt.base == "" {
				if code != 1 || !strings.Contains(stderr, tt.want) || strings.Contains(stderr, secret) {
					t.Errorf("exit code %d: %s", code, stderr)
				}
				return
			}
			base := map[string]string{"here": here, "service": serviceDir}[tt.base]
			_, err := os.Stat(filepath.Join(base, "data", "hub.json"))
			if id, _ := cert.AgentIdentityID(filepath.Join(base, "certs")); code != 0 || err != nil || id != "srv-1" {
				t.Errorf("exit code %d, server %q, %v: %s", code, id, err, stderr)
			}
		})
	}
}

// Refused before a code is asked for, with nothing changed.
func TestConnectRefuses(t *testing.T) {
	for name, tt := range map[string]struct {
		// a is the folder of the server in the settings file, b another
		// standalone's, which is in use.
		setup func(t *testing.T, a, b string)
		args  func(a, b string) []string
		want  string
	}{
		"an app": {setup: func(t *testing.T, a, _ string) { addApp(t, a+"/data") }, want: inUseText},
		"a user": {setup: func(t *testing.T, a, _ string) { addUser(t, a+"/wf.sqlite") }, want: inUseText},
		"the apps' disk is not mounted": {want: "apps folder is missing",
			setup: func(t *testing.T, a, _ string) { write(t, a+"/certs/apps-folder.mark", "id\n") }},
		"the apps folder is a link to nothing": {want: "can't be checked",
			setup: func(t *testing.T, a, _ string) { write(t, a+"/data/x", ""); symlink(t, a+"/gone", a+"/data/apps-data") }},
		"the database is behind a link to nothing": {want: "can't be checked",
			setup: func(t *testing.T, a, _ string) { symlink(t, a+"/gone", a+"/wf.sqlite") }},
		"the database can't be read": {want: "can't be checked",
			setup: func(t *testing.T, a, _ string) { write(t, a+"/wf.sqlite", strings.Repeat("not a database ", 100)) }},
		"a postgres URL that is wrong": {want: "can't be checked", setup: database("postgres://u@127.0.0.1:1/db?password=" + secret + "&sslmode=bogus")},
		"a postgres that isn't there":  {want: "can't be checked", setup: database("postgres://" + secret + "@127.0.0.1:1/db")},
		"another kind of database":     {want: "can't be checked", setup: database("mysql://" + secret + "@127.0.0.1:1/db")},
		"the marker can't be read": {want: "can't be checked",
			setup: func(t *testing.T, a, _ string) { write(t, a+"/data/hub.json/x", "") }},
		"the data folder is a file": {want: "can't be checked",
			setup: func(t *testing.T, a, _ string) { write(t, a+"/data", "") }},
		"no AGENT_DATA_DIR": {setup: without("AGENT_DATA_DIR"), want: "Add a line AGENT_DATA_DIR=..."},
		"no HUB_CERT_DIR":   {setup: without("HUB_CERT_DIR"), want: "Add a line HUB_CERT_DIR=..."},
		"a DATABASE_URL only one of the two reads": {want: "DATABASE_URL='...'", setup: func(t *testing.T, a, _ string) {
			write(t, systemEnvFile, strings.ReplaceAll(serverSettings(a), "DATABASE_URL=", "DATABASE_URL= #"))
		}},
		"no DATABASE_URL, and a user in the service's own": {want: inUseText, setup: func(t *testing.T, a, b string) {
			without("DATABASE_URL")(t, a, b)
			addUser(t, filepath.Join(serviceDir, "winterflow.sqlite"))
		}},
		"no DATABASE_URL, and another in the process": {want: "DATABASE_URL is set to something else", setup: func(t *testing.T, a, b string) {
			without("DATABASE_URL")(t, a, b)
			t.Setenv("DATABASE_URL", "sqlite://"+b+"/wf.sqlite")
		}},
		"an owner whose database is missing": {want: inUseText,
			setup: func(t *testing.T, a, _ string) { mark(t, a, serverstate.Owned) }},
		"a first account that may be lost": {want: "may have an account",
			setup: func(t *testing.T, a, _ string) { mark(t, a, serverstate.Claiming) }},
		"a mark that can't be read": {want: "can't be checked",
			setup: func(t *testing.T, a, _ string) { write(t, a+"/certs/database.mark", "x") }},
		"a data folder the service reads differently": {want: "AGENT_DATA_DIR='...'", setup: func(t *testing.T, a, _ string) {
			write(t, systemEnvFile, "NAME="+secret+"\nHUB_CERT_DIR="+a+"/certs\nAGENT_DATA_DIR="+a+"/$NAME\nDATABASE_URL=sqlite://"+a+"/wf.sqlite\n")
		}},
		"a database the service reads differently": {want: "DATABASE_URL='...'", setup: database(`"postgres://u:a$B` + secret + `@127.0.0.1:1/db"`)},
		"a damaged certificate, connected": {want: "is damaged", setup: func(t *testing.T, a, _ string) {
			write(t, systemEnvFile, serverSettings(a)+"CLOUD_CONNECTED=true\n")
			write(t, a+"/certs/agent.crt", "x")
			write(t, a+"/data/x", "")
		}},
		"an id in the settings": {want: "AGENT_ID",
			setup: func(t *testing.T, a, _ string) { write(t, systemEnvFile, serverSettings(a)+"AGENT_ID=srv-0\n") }},

		// Another server than the file's.
		"the process names another server, and the file's is connected": {want: "AGENT_DATA_DIR is set to something else",
			setup: func(t *testing.T, a, b string) {
				write(t, systemEnvFile, serverSettings(a)+"CLOUD_CONNECTED=true\n")
				t.Setenv("AGENT_DATA_DIR", b+"/data")
				t.Setenv("HUB_CERT_DIR", b+"/certs")
				t.Setenv("DATABASE_URL", "sqlite://"+b+"/wf.sqlite")
			}, args: func(_, b string) []string { return []string{"--cert-dir", b + "/certs"} }},
		"the process names other certificates": {want: "HUB_CERT_DIR is set to something else",
			setup: func(t *testing.T, _, b string) { t.Setenv("HUB_CERT_DIR", b+"/certs") }},
		"the process names another database": {want: "DATABASE_URL is set to something else",
			setup: func(t *testing.T, _, b string) { t.Setenv("DATABASE_URL", "sqlite://"+b+"/wf.sqlite") }},
		"the process says connected": {want: inUseText,
			setup: func(t *testing.T, a, _ string) { addApp(t, a+"/data"); t.Setenv("CLOUD_CONNECTED", "true") }},
		"another data folder": {want: "--data-dir is not the folder",
			args: func(_, b string) []string { return []string{"--data-dir", b + "/data"} }},
		"another certificate folder": {want: "--cert-dir is not the folder",
			args: func(_, b string) []string { return []string{"--cert-dir", b + "/certs"} }},
		"a new data folder and database, this server's certificates": {want: "is set to something else",
			setup: func(t *testing.T, a, b string) { t.Setenv("DATABASE_URL", "sqlite://"+b+"/new.sqlite") },
			args:  func(a, b string) []string { return []string{"--data-dir", b + "/new", "--cert-dir", a + "/certs"} }},
		"a new data folder, and this server is connected and has apps": {want: "--data-dir is not the folder",
			setup: func(t *testing.T, a, _ string) {
				write(t, systemEnvFile, serverSettings(a)+"CLOUD_CONNECTED=true\n")
				write(t, a+"/certs/apps-folder.mark", "id\n")
			},
			args: func(_, b string) []string { return []string{"--data-dir", b + "/new"} }},

		// Settings that could not be changed once the code was claimed.
		"the settings' folder can't be written": {want: "can't be changed",
			setup: func(t *testing.T, _, _ string) { readOnly(t, filepath.Dir(systemEnvFile)) }},
		"the settings can't be written": {want: "with sudo",
			setup: func(t *testing.T, _, _ string) {
				if os.Geteuid() == 0 {
					t.Skip("root writes everywhere")
				}
				if err := os.Chmod(systemEnvFile, 0o400); err != nil {
					t.Fatal(err)
				}
			}},
		"another setting would change": {want: "can't be changed",
			setup: func(t *testing.T, a, _ string) {
				write(t, systemEnvFile, serverSettings(a)+"NOTE=\"x\nCLOUD_CONNECTED=false\n\"\n")
			}},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			a, b := t.TempDir(), t.TempDir()
			write(t, systemEnvFile, serverSettings(a))
			addApp(t, b+"/data")
			addUser(t, b+"/wf.sqlite")
			if tt.setup != nil {
				tt.setup(t, a, b)
			}
			args := []string{"connect", "--url", "http://127.0.0.1:1"} // nothing answers there
			if tt.args != nil {
				args = append(args, tt.args(a, b)...)
			}
			before := files(t, a, b, filepath.Dir(systemEnvFile))
			var stdout, stderr bytes.Buffer
			code := Main(Winterflow, args, &stdout, &stderr)
			if got := stderr.String(); code != 1 || strings.Contains(got, secret) || !strings.Contains(got, tt.want) || tt.want == inUseText && got != inUseText {
				t.Errorf("exit code %d, stderr %q, want %q", code, got, tt.want)
			}
			after := files(t, a, b, filepath.Dir(systemEnvFile))
			delete(after, a+"/data/disconnect.lock") // stays for good
			if !maps.Equal(before, after) {
				t.Errorf("changed:\n%q\n%q", before, after)
			}
		})
	}
}

func mark(t *testing.T, dir, state string) {
	t.Helper()
	if err := serverstate.WriteMark(dir+"/certs", serverstate.Mark{State: state}); err != nil {
		t.Fatal(err)
	}
}

func database(url string) func(*testing.T, string, string) {
	return func(t *testing.T, a, _ string) { write(t, systemEnvFile, serverSettings(a)+"DATABASE_URL="+url+"\n") }
}

func without(name string) func(*testing.T, string, string) {
	return func(t *testing.T, a, _ string) {
		write(t, systemEnvFile, strings.ReplaceAll(serverSettings(a), name+"=", "#"+name+"="))
	}
}

// What systemd gives the service and what the program reads from the file must
// be one value. systemd expands nothing.
func TestConnectSettingsReadAlike(t *testing.T) {
	for line, ok := range map[string]bool{
		`X=/a b`: true, `X="/a b"`: true, `X='/a$B #c'`: true, ` X = /a `: true, "X=/a\r": true, `X='/a'`: true,
		`X=/a$B`: false, `X="/a$B"`: false, `X=/a${B}`: false, `X=/a\b`: false, `X=/a # note`: false, `X='/a' # note`: false, `X=/a'b'`: false,
		"X=/$B\nX=/a": false, `Y=/a`: false, `export X=/a`: false, `X: /a`: false, "Y=1\\\nX=/a": false,
	} {
		if got := readAlike([]byte("B=1\n"+line+"\n"), "X"); got != ok {
			t.Errorf("%q: %v, want %v", line, got, ok)
		}
		if env, err := godotenv.Unmarshal("B=1\n" + line); ok && (err != nil || env["X"] != strings.TrimRight(env["X"], " ") || !strings.HasPrefix(env["X"], "/a")) {
			t.Errorf("%q: %q, %v", line, env["X"], err)
		}
	}
	// Why: the program would look at another folder than the service.
	if env, _ := godotenv.Unmarshal("B=1\nX=/a$B"); env["X"] != "/a1" {
		t.Errorf("$B is not expanded any more: %q", env["X"])
	}
}

// Its apps and users are no reason to refuse a server that is connected.
// ship gives a service of another name its own folders, and its settings count
// their paths from the data folder.
func TestConnectAShipService(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	runsAt(filepath.Join(shipRoot, "opt/wf-home/winterflow"))
	data := filepath.Join(shipRoot, "var/lib/wf-home")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(shipRoot, "etc/wf-home/winterflow.env")
	write(t, file, "AGENT_DATA_DIR=data\nHUB_CERT_DIR=data/hub-certs\nDATABASE_URL=sqlite://winterflow.sqlite\nCLOUD_CONNECTED=true\n")
	code, stderr := connecting(t, Winterflow, "--reenroll", "--env-file", file)
	if id, _ := cert.AgentIdentityID(filepath.Join(data, "data/hub-certs")); code != 0 || id != "srv-1" {
		t.Errorf("exit code %d, server %q: %s", code, id, stderr)
	}
}

func TestConnectAgain(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir string){
		"the settings say so": func(t *testing.T, dir string) {
			write(t, systemEnvFile, serverSettings(dir)+"CLOUD_CONNECTED=true\n")
		},
		"hub.json says so": func(t *testing.T, dir string) { write(t, dir+"/data/hub.json", "{}") },
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			dir := t.TempDir()
			write(t, systemEnvFile, serverSettings(dir))
			addApp(t, dir+"/data")
			addUser(t, dir+"/wf.sqlite")
			if _, _, err := cert.EnsureAgentIdentity(dir+"/certs", "srv-own"); err != nil { // the key of its secrets
				t.Fatal(err)
			}
			setup(t, dir)
			code, stderr := connecting(t, Winterflow)
			if id, _ := cert.AgentIdentityID(dir + "/certs"); code != 0 || id != "srv-1" {
				t.Errorf("exit code %d, server %q: %s", code, id, stderr)
			}
		})
	}
}

// Without the disk with its data, a server that was disconnected reads as
// connected. Connecting it would put a cloud's certificate beside a standalone.
func TestConnectAsksForTheDataDisk(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	write(t, systemEnvFile, serverSettings(dir)+"CLOUD_CONNECTED=true\n")
	if _, _, err := cert.EnsureAgentIdentity(dir+"/certs", "srv-own"); err != nil {
		t.Fatal(err)
	}
	mark(t, dir, serverstate.Owned)
	code, stderr := connecting(t, Winterflow, "--reenroll")
	if id, _ := cert.AgentIdentityID(dir + "/certs"); code != 1 || id != "srv-own" || !strings.Contains(stderr, "Check that the disk with "+dir+"/data is mounted.") {
		t.Errorf("exit code %d, server %q: %s", code, id, stderr)
	}
	// As the message says for a disk that never comes back.
	if err := os.Remove(filepath.Join(dir, "certs", serverstate.MarkFile)); err != nil {
		t.Fatal(err)
	}
	if code, stderr := connecting(t, Winterflow, "--reenroll"); code != 0 {
		t.Errorf("without the mark: exit code %d: %s", code, stderr)
	}
}

// What says the same as the file is no other server.
func TestConnectSameServer(t *testing.T) {
	cleanEnv(t)
	t.Chdir(serviceDir) // as `ship run` does, with the file's values set
	write(t, systemEnvFile, "AGENT_DATA_DIR=data\nHUB_CERT_DIR=certs\nDATABASE_URL=sqlite://wf.sqlite\n")
	t.Setenv("AGENT_DATA_DIR", "data")
	t.Setenv("HUB_CERT_DIR", "certs")
	t.Setenv("DATABASE_URL", "sqlite://wf.sqlite")
	if err := os.MkdirAll("certs", 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	symlink(t, serviceDir, link)
	if code, stderr := connecting(t, Winterflow, "--data-dir", "data/", "--cert-dir", filepath.Join(link, "certs")); code != 0 {
		t.Errorf("exit code %d: %s", code, stderr)
	}
}

// A postgres:// URL may leave the host and more to PG* variables. Those are
// the service's, not the ones of the shell.
func TestConnectPostgresVariables(t *testing.T) {
	cleanEnv(t)
	t.Setenv("PGHOST", "elsewhere.example")
	t.Setenv("PGPORT", "1")
	(&settings{env: map[string]string{"PGHOST": "mine.example"}}).apply(nil)
	if _, set := os.LookupEnv("PGPORT"); set || os.Getenv("PGHOST") != "mine.example" {
		t.Errorf("PGHOST=%s, PGPORT set %v", os.Getenv("PGHOST"), set)
	}
}

// Both lines must be in the settings: the first keeps the server connected when
// its data folder isn't there, the second names the API its agent asks.
func TestConnectWritesTheSettings(t *testing.T) {
	const connected = "CLOUD_CONNECTED=true\n"
	for name, tt := range map[string]struct {
		add, want string // after the server's settings, before and after
		ownURL    bool   // connected to another API than the default one
	}{
		"added":                    {want: connected},
		"no newline at the end":    {add: "LOG_LEVEL=info", want: "LOG_LEVEL=info\n" + connected},
		"another value":            {add: "CLOUD_CONNECTED=false\n# mine\n", want: "# mine\n" + connected},
		"there already":            {add: "CLOUD_CONNECTED=1\n# mine\n", want: "CLOUD_CONNECTED=1\n# mine\n"},
		"another API":              {ownURL: true, want: connected + "WINTERFLOW_API_URL=URL\n"},
		"another API instead":      {ownURL: true, add: "WINTERFLOW_API_URL=https://old.example\n", want: connected + "WINTERFLOW_API_URL=URL\n"},
		"the same API":             {ownURL: true, add: "WINTERFLOW_API_URL=URL/\n", want: "WINTERFLOW_API_URL=URL/\n" + connected},
		"the default API":          {add: "WINTERFLOW_API_URL=https://api.winterflow.dev\n", want: "WINTERFLOW_API_URL=https://api.winterflow.dev\n" + connected},
		"back to the default API":  {add: "WINTERFLOW_API_URL=https://old.example\n", want: connected + "WINTERFLOW_API_URL=https://api.winterflow.dev\n"},
		"a secret beside it stays": {add: "ENCRYPTION_KEY='a$b #c'\n", want: "ENCRYPTION_KEY='a$b #c'\n" + connected},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			url := config.DefaultWinterflowAPIURL
			if tt.ownURL {
				url = "https://own.example"
			}
			file := filepath.Join(t.TempDir(), "my.env")
			own := strings.NewReplacer("=URL", "="+url)
			write(t, file, serverSettings("/x")+own.Replace(tt.add))
			if err := os.Chmod(file, 0o640); err != nil {
				t.Fatal(err)
			}
			s, err := findSettings(file)
			if err != nil {
				t.Fatal(err)
			}
			s.apply(nil)
			if err := fsutil.Rewrite(file, withLines(s.missing(url))); err != nil {
				t.Fatal(err)
			}
			if raw, _ := os.ReadFile(file); string(raw) != serverSettings("/x")+own.Replace(tt.want) {
				t.Errorf("settings:\n%s", raw)
			}
			if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o640 {
				t.Errorf("%v, %v", fi.Mode(), err)
			}
		})
	}
}

// connectAt runs connect against url and answers all it says.
func connectAt(url string, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = Main(Winterflow, append([]string{"connect", "--url", url}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestConnectSaysToRestart(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	url, dir := claimedAPI(t), t.TempDir()
	write(t, systemEnvFile, serverSettings(dir))
	code, stdout, stderr := connectAt(url)
	if code != 0 || !strings.Contains(stdout, "sudo systemctl restart winterflow") || !strings.Contains(stdout, "can register") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	want := serverSettings(dir) + "CLOUD_CONNECTED=true\nWINTERFLOW_API_URL=" + url + "\n"
	if raw, _ := os.ReadFile(systemEnvFile); string(raw) != want {
		t.Errorf("settings:\n%s", raw)
	}

	// Again, because the last time ended before the settings were changed.
	// Which API it was connected to isn't known then.
	write(t, systemEnvFile, serverSettings(dir))
	code, stdout, stderr = connectAt(url)
	if code != 3 || !strings.Contains(stdout, "restart winterflow") || !strings.Contains(stdout, "WINTERFLOW_API_URL") || !strings.Contains(stdout, url) {
		t.Errorf("again: exit code %d: %s%s", code, stdout, stderr)
	}
	if raw, _ := os.ReadFile(systemEnvFile); string(raw) != serverSettings(dir)+"CLOUD_CONNECTED=true\n" {
		t.Errorf("again: settings:\n%s", raw)
	}

	// Not the installed service's file.
	for _, name := range locations {
		os.Unsetenv(name)
	}
	other := t.TempDir()
	file := filepath.Join(other, "my.env")
	write(t, file, serverSettings(other))
	if code, stdout, stderr = connectAt(url, "--env-file", file); code != 0 || strings.Contains(stdout, "systemctl") || !strings.Contains(stdout, "restart Winterflow") {
		t.Errorf("named file: exit code %d: %s%s", code, stdout, stderr)
	}
}

// An installer starts the service itself, so there is nothing to do and nobody
// to warn.
func TestConnectForAnInstaller(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	url, dir := claimedAPI(t), t.TempDir()
	write(t, systemEnvFile, serverSettings(dir))
	code, stdout, stderr := connectAt(url, "--no-restart-hint")
	if code != 0 || strings.Contains(stdout, "restart") || strings.Contains(stdout, "register") || !strings.Contains(stdout, "says that this server is connected") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
}

// The code is claimed, so the server is connected whatever happens to the
// settings then.
func TestConnectSettingsThatCantBeChangedAnyMore(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	write(t, systemEnvFile, serverSettings(dir))
	api, err := neturl.Parse(claimedAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(api)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := os.Remove(systemEnvFile); err == nil {
			write(t, filepath.Join(systemEnvFile, "x"), "")
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	code, stdout, stderr := connectAt(srv.URL)
	for _, want := range []string{"This server is connected, but", "\n    CLOUD_CONNECTED=true\n", "\n    WINTERFLOW_API_URL=" + srv.URL + "\n", "restart"} {
		if code != 1 || !strings.Contains(stderr, want) {
			t.Errorf("exit code %d, want %q: %s%s", code, want, stdout, stderr)
		}
	}
	if id, _ := cert.AgentIdentityID(filepath.Join(dir, "certs")); id != "srv-1" {
		t.Errorf("server %q", id)
	}
}

// A server that was removed in the cloud keeps its valid certificate. connect
// says how to go on, and --reenroll does it. The process that runs meanwhile
// does not notice, and both commands say so.
func TestConnectARemovedServer(t *testing.T) {
	const earlier = "keeps its earlier connection"
	cleanEnv(t)
	t.Chdir(t.TempDir())
	url, dir := claimedAPI(t), t.TempDir()
	write(t, systemEnvFile, serverSettings(dir))
	if code, stdout, stderr := connectAt(url); code != 0 {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}
	addApp(t, dir+"/data")
	crt := filepath.Join(dir, "certs", "agent.crt")
	old, err := os.ReadFile(crt)
	if err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := connectAt(url)
	if code != 3 || !strings.Contains(stdout, "--reenroll") || strings.Contains(stdout, "restart") {
		t.Errorf("without the flag: exit code %d: %s%s", code, stdout, stderr)
	}
	if raw, _ := os.ReadFile(crt); !bytes.Equal(raw, old) {
		t.Error("without the flag the certificate was replaced")
	}
	code, stdout, stderr = connectAt(url, "--reenroll")
	if code != 0 || !strings.Contains(stdout, earlier) || !strings.Contains(stdout, "restart") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if raw, _ := os.ReadFile(crt); bytes.Equal(raw, old) {
		t.Error("the certificate is still the old one")
	}

	// The agent's own command, for its first connection and for another.
	agent := t.TempDir()
	enroll := func(more ...string) string {
		var out, errs bytes.Buffer
		args := append([]string{"enroll", "--url", url, "--cert-dir", agent, "--data-dir", agent, "--env-out", filepath.Join(agent, "env")}, more...)
		if code := Main(Agent, args, &out, &errs); code != 0 {
			t.Fatalf("enroll = %d: %s%s", code, &out, &errs)
		}
		return out.String()
	}
	if out := enroll(); strings.Contains(out, earlier) {
		t.Errorf("the first time:\n%s", out)
	}
	if out := enroll("--reenroll"); !strings.Contains(out, earlier) || !strings.Contains(out, "restart") {
		t.Errorf("another time:\n%s", out)
	}
}

// whenAsked is url's control plane behind one that first runs f at the request
// for a code.
func whenAsked(t *testing.T, url string, f func()) string {
	t.Helper()
	api, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(api)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/enroll" {
			f()
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Somebody can register while the code is typed, on a Winterflow of an older
// release that runs unnoticed. Then the server is theirs, and stays as it is.
func TestConnectLooksAgainBeforeTheSettings(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	write(t, systemEnvFile, serverSettings(dir))
	url := whenAsked(t, claimedAPI(t), func() { addUser(t, dir+"/wf.sqlite") })
	code, stdout, stderr := connectAt(url)
	if code != 1 || !strings.Contains(stderr, "already in use") || !strings.Contains(stderr, "This server was not connected. Remove it in Winterflow") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if raw, _ := os.ReadFile(systemEnvFile); string(raw) != serverSettings(dir) {
		t.Errorf("settings:\n%s", raw)
	}
	for _, file := range []string{"data/hub.json", "certs/agent.crt"} {
		if _, err := os.Lstat(filepath.Join(dir, file)); err == nil {
			t.Errorf("%s was written", file)
		}
	}
}

// Without DATABASE_URL the standalone's database is in the folder the service
// works in, and a connected server's in the data folder. So the line is written,
// wherever connect runs, and the next start opens the same file.
func TestConnectKeepsTheStandalonesFile(t *testing.T) {
	for name, folder := range map[string]string{"plain": "wf", "odd": "my files #1 $HOME"} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			serviceDir = filepath.Join(serviceDir, folder)
			path := filepath.Join(serviceDir, "winterflow.sqlite")
			d, err := db.Open(dbtest.Log, "sqlite://"+path)
			if name == "odd" { // no database can have such a name
				if err == nil {
					t.Fatal("opened")
				}
				write(t, path, "")
			} else if err != nil {
				t.Fatal(err)
			} else if err := d.Shutdown(); err != nil {
				t.Fatal(err)
			}
			write(t, systemEnvFile, "AGENT_DATA_DIR=data\nHUB_CERT_DIR=certs\n")
			code, stdout, stderr := connectAt(claimedAPI(t))
			if name == "odd" {
				if code != 1 || stderr == "" {
					t.Errorf("exit code %d: %s%s", code, stdout, stderr)
				}
				return
			}
			if code != 0 {
				t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
			}
			env, err := godotenv.Read(systemEnvFile)
			if err != nil || env["DATABASE_URL"] != "sqlite://"+path || env["CLOUD_CONNECTED"] != "true" {
				t.Errorf("settings %v, %v", env, err)
			}
			for name, value := range env {
				t.Setenv(name, value)
			}
			if got := config.NewServerConfig("connected").DatabasePath(); got != path {
				t.Errorf("the connected server opens %s, want %s", got, path)
			}
		})
	}
}

// A path that isn't plain is quoted so that both readers see it as it is.
func TestConnectQuotesTheDatabase(t *testing.T) {
	cleanEnv(t)
	base := filepath.Join(t.TempDir(), "my files")
	write(t, filepath.Join(base, "winterflow.sqlite"), "")
	s := &settings{path: "x.env", base: base, env: map[string]string{}}
	if err := s.findDatabase(false, base, ""); err != nil {
		t.Fatal(err)
	}
	if want := "DATABASE_URL='sqlite://" + base + "/winterflow.sqlite'"; s.database != want {
		t.Errorf("line %q, want %q", s.database, want)
	}
	out, err := withLines([]string{s.database})([]byte("A=1\n"))
	if env, perr := godotenv.UnmarshalBytes(out); err != nil || perr != nil || env["DATABASE_URL"] != "sqlite://"+base+"/winterflow.sqlite" {
		t.Errorf("%q, %v, %v", out, err, perr)
	}
}

func TestTwoConnectsAtOnce(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	write(t, systemEnvFile, serverSettings(dir))
	var second int
	var said string
	url := claimedAPI(t)
	first := whenAsked(t, url, func() {
		var stdout, stderr bytes.Buffer
		second = Main(Agent, []string{"enroll", "--url", url, "--cert-dir", t.TempDir(), "--data-dir", dir + "/data", "--env-out", filepath.Join(t.TempDir(), "env")}, &stdout, &stderr)
		said = stderr.String()
	})
	if code, stdout, stderr := connectAt(first); code != 0 {
		t.Errorf("the first: exit code %d: %s%s", code, stdout, stderr)
	}
	if second != 1 || !strings.Contains(said, "another command") || !strings.Contains(said, "Wait for it to end") {
		t.Errorf("the second: exit code %d: %s", second, said)
	}
	if id, _ := cert.AgentIdentityID(dir + "/certs"); id != "srv-1" {
		t.Errorf("server %q", id)
	}
}

// running holds the lock that the Winterflow of a data folder has.
func running(t *testing.T, dataDir string) (stop func()) {
	t.Helper()
	release, err := serverstate.Lock(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return release
}

func TestConnectNeedsTheStandaloneStopped(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	write(t, systemEnvFile, serverSettings(dir))
	stop := running(t, dir+"/data")
	before := files(t, dir, filepath.Dir(systemEnvFile))
	url, held := claimedAPI(t), false
	url = whenAsked(t, url, func() { _, held, _ = serverstate.Running(dir + "/data") })
	code, _, stderr := connectAt(url)
	if code != 1 || !strings.Contains(stderr, "Winterflow is running on this server") || !strings.Contains(stderr, "sudo systemctl stop winterflow") || held {
		t.Errorf("exit code %d, asked for a code: %v: %s", code, held, stderr)
	}
	if after := files(t, dir, filepath.Dir(systemEnvFile)); !maps.Equal(before, after) {
		t.Errorf("changed:\n%q\n%q", before, after)
	}
	stop()
	if code, stdout, stderr := connectAt(url); code != 0 || !held {
		t.Errorf("stopped: exit code %d, kept from starting: %v: %s%s", code, held, stdout, stderr)
	}
	if _, yes, _ := serverstate.Running(dir + "/data"); yes {
		t.Error("it can't be started afterwards")
	}
}

// serverWithHistory is a connected one in dir with a database at path that has a user.
func serverWithHistory(t *testing.T, dir, path string) {
	t.Helper()
	cleanEnv(t)
	t.Chdir(t.TempDir())
	write(t, systemEnvFile, fmt.Sprintf("AGENT_DATA_DIR=%[1]s/data\nHUB_CERT_DIR=%[1]s/certs\nDATABASE_URL=sqlite://%[2]s\nCLOUD_CONNECTED=true\n", dir, path))
	addUser(t, path)
	write(t, dir+"/data/exec/a1/r1.json", "{}")
	write(t, dir+"/data/console.sqlite", "old")
}

func TestNewOwnerNeedsTheServiceStopped(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/wf.sqlite"
	serverWithHistory(t, dir, path)
	stop := running(t, dir+"/data")
	asked := false
	url := whenAsked(t, claimedAPI(t), func() { asked = true })
	agent := []string{"enroll", "--url", url, "--cert-dir", t.TempDir(), "--data-dir", dir + "/data", "--env-out", filepath.Join(t.TempDir(), "env"),
		"--reenroll", "--new-owner", "--database", path}
	var out, errs bytes.Buffer
	for name, run := range map[string]func() int{
		"winterflow": func() int {
			return Main(Winterflow, []string{"connect", "--url", url, "--reenroll", "--new-owner"}, &out, &errs)
		},
		"agent": func() int { return Main(Agent, agent, &out, &errs) },
	} {
		errs.Reset()
		if code := run(); code != 1 || asked || !strings.Contains(errs.String(), "is running on this server") || !strings.Contains(errs.String(), "systemctl stop") {
			t.Errorf("%s: exit code %d, asked for a code: %v: %s", name, code, asked, &errs)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the database: %v", err)
	}
	// Without the flag it may run: nothing of it is removed.
	if code, stdout, stderr := connectAt(url, "--reenroll"); code != 0 {
		t.Errorf("without the flag: exit code %d: %s%s", code, stdout, stderr)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("without the flag the database went: %v", err)
	}
	stop()
	if code := Main(Agent, agent, &out, &errs); code != 0 {
		t.Errorf("stopped: exit code %d: %s", code, &errs)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("the database is still there")
	}
}

// The database goes wherever the settings say it is.
func TestNewOwnerRemovesADatabaseElsewhere(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	path := filepath.Join(elsewhere, "history.db")
	serverWithHistory(t, dir, path)
	write(t, path+".copy-1", "x")
	write(t, filepath.Join(elsewhere, "mine"), "x")
	if code, stdout, stderr := connectAt(claimedAPI(t), "--reenroll", "--new-owner"); code != 0 {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}
	for _, file := range []string{path, path + ".copy-1", dir + "/data/console.sqlite", dir + "/data/exec"} {
		if _, err := os.Lstat(file); err == nil {
			t.Errorf("%s is still there", file)
		}
	}
	if _, err := os.Lstat(filepath.Join(elsewhere, "mine")); err != nil {
		t.Error(err)
	}
}

// In the data folder of a server that early releases put beside a standalone is
// the standalone's database, which settings without DATABASE_URL don't name.
func TestNewOwnerLeavesAStandalonesDatabase(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/data/winterflow.sqlite"
	if err := os.MkdirAll(dir+"/data", 0o700); err != nil {
		t.Fatal(err)
	}
	serverWithHistory(t, dir, path)
	folders := fmt.Sprintf("AGENT_DATA_DIR=%[1]s/data\nHUB_CERT_DIR=%[1]s/certs\nCLOUD_CONNECTED=true\n", dir)
	write(t, systemEnvFile, folders)
	asked := false
	url := whenAsked(t, claimedAPI(t), func() { asked = true })
	before := files(t, dir)
	code, _, stderr := connectAt(url, "--reenroll", "--new-owner")
	if code != 1 || asked || !strings.Contains(stderr, path) || !strings.Contains(stderr, "DATABASE_URL=sqlite://") {
		t.Errorf("exit code %d, asked for a code: %v: %s", code, asked, stderr)
	}
	if after := files(t, dir); !maps.Equal(before, after) {
		t.Error("something was changed")
	}
	// Named, it is this server's.
	write(t, systemEnvFile, folders+"DATABASE_URL=sqlite://"+path+"\n")
	if code, _, stderr := connectAt(url, "--reenroll", "--new-owner"); code != 0 {
		t.Errorf("named: exit code %d: %s", code, stderr)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("named: the database is still there")
	}
}

// Settings that name a file that isn't there, as after their line was cut, don't
// say that the one that is there is somebody else's.
func TestNewOwnerWithAnotherDatabase(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/data/winterflow.sqlite"
	if err := os.MkdirAll(dir+"/data", 0o700); err != nil {
		t.Fatal(err)
	}
	serverWithHistory(t, dir, path)
	folders := fmt.Sprintf("AGENT_DATA_DIR=%[1]s/data\nHUB_CERT_DIR=%[1]s/certs\nCLOUD_CONNECTED=true\n", dir)
	write(t, systemEnvFile, folders+"DATABASE_URL=sqlite://"+dir+"/data/winterfl\n")
	asked := false
	url := whenAsked(t, claimedAPI(t), func() { asked = true })
	before := files(t, dir)
	code, _, stderr := connectAt(url, "--reenroll", "--new-owner")
	if code != 1 || asked || !strings.Contains(stderr, path) || !strings.Contains(stderr, "can't tell which history") {
		t.Errorf("exit code %d, asked for a code: %v: %s", code, asked, stderr)
	}
	if !maps.Equal(before, files(t, dir)) {
		t.Error("something was changed")
	}
	// The service went on with that name: both are there.
	history, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/data/winterfl", string(history))
	code, _, stderr = connectAt(url, "--reenroll", "--new-owner")
	if code != 0 || !strings.Contains(stderr, path+" stays") {
		t.Errorf("both there: exit code %d: %s", code, stderr)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
}

func TestNewOwnerWithoutSettingsIsRefused(t *testing.T) {
	dir := t.TempDir()
	serverWithHistory(t, dir, dir+"/wf.sqlite")
	if err := os.Remove(systemEnvFile); err != nil {
		t.Fatal(err)
	}
	asked := false
	url := whenAsked(t, claimedAPI(t), func() { asked = true })
	if code, _, stderr := connectAt(url, "--reenroll", "--new-owner"); code != 1 || asked || !strings.Contains(stderr, "no settings file") {
		t.Errorf("exit code %d, %v: %s", code, asked, stderr)
	}
	code, stderr := connecting(t, Agent, "--cert-dir", dir+"/certs", "--data-dir", dir+"/data", "--reenroll", "--new-owner")
	if code != 1 || !strings.Contains(stderr, "--database") {
		t.Errorf("agent: exit code %d: %s", code, stderr)
	}
	if _, err := os.Stat(dir + "/wf.sqlite"); err != nil {
		t.Error(err)
	}
}
