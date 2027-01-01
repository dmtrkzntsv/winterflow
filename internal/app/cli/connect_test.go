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
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winterflow/pkg/cert"
)

// claimedAPI is a control plane where every code is claimed at once.
func claimedAPI(t *testing.T) string {
	t.Helper()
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

func TestConnectDataFolder(t *testing.T) {
	const here = "HERE"       // the folder it runs in
	const service = "SERVICE" // the folder the service works in
	for _, tt := range []struct {
		name          string
		program       Program
		args          []string
		env, own      string // AGENT_DATA_DIR of the process and of ./.env
		system, agent string // the installed services' env files
		want          string
	}{
		{name: "the flag", program: Winterflow, args: []string{"--data-dir", "/flag"}, env: "/env", want: "/flag"},
		{name: "a relative flag", program: Winterflow, args: []string{"--data-dir", "flag"}, system: "AGENT_DATA_DIR=data", want: here + "/flag"},
		{name: "the process", program: Winterflow, env: "/env", own: "/own", want: "/env"},
		{name: "the process, relative, as in ship run", program: Winterflow, env: "data", system: "AGENT_DATA_DIR=data", want: here + "/data"},
		{name: "./.env", program: Winterflow, own: "own", system: "AGENT_DATA_DIR=/system", want: here + "/own"},
		{name: "the installer's file", program: Winterflow, system: "AGENT_DATA_DIR=/system", want: "/system"},
		{name: "ship's file", program: Winterflow, system: "AGENT_DATA_DIR=data", want: service + "/data"},
		{name: "an installed service without the setting", program: Winterflow, system: "LOG_LEVEL=info", want: service + "/data"},
		{name: "nothing set", program: Winterflow, want: here + "/data"},

		{name: "agent: the flag", program: Agent, args: []string{"--data-dir", "flag"}, want: "flag"},
		{name: "agent: the process", program: Agent, env: "/env", agent: "AGENT_DATA_DIR=/installed", want: "/env"},
		{name: "agent: ./.env", program: Agent, own: "own", agent: "AGENT_DATA_DIR=/installed", want: here + "/own"},
		{name: "agent: the installer's file", program: Agent, agent: "AGENT_DATA_DIR=/installed", system: "AGENT_DATA_DIR=/system", want: "/installed"},
		{name: "agent: ship's file", program: Agent, agent: "AGENT_DATA_DIR=agent", want: service + "/agent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			if tt.env != "" {
				t.Setenv("AGENT_DATA_DIR", tt.env)
			}
			if tt.own != "" {
				write(t, ".env", "AGENT_DATA_DIR="+tt.own+"\n")
			}
			if tt.system != "" {
				write(t, systemEnvFile, tt.system+"\n")
			}
			if tt.agent != "" {
				write(t, agentEnvFile, tt.agent+"\n")
			}
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			got, ok := prepareConnect(tt.program, tt.args, &stderr)
			if !ok {
				t.Fatalf("refused: %s", &stderr)
			}
			if tt.want == here+"/data" && !filepath.IsAbs(got) {
				got = filepath.Join(cwd, got) // the program's default, from here
			}
			if want := strings.NewReplacer(here, cwd, service, serviceDir).Replace(tt.want); got != want {
				t.Errorf("data folder %q, want %q", got, want)
			}
		})
	}
}

// Run from another folder, connect must see the apps and users of the service
// whose env file has relative paths.
func TestConnectSeesTheServiceInUse(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	write(t, systemEnvFile, "AGENT_DATA_DIR=data\nDATABASE_URL=sqlite://winterflow.sqlite\n")
	write(t, filepath.Join(serviceDir, "data", "apps-data", "a1", ".winterflow", "config.json"), "{}")
	var stderr bytes.Buffer
	if _, ok := prepareConnect(Winterflow, nil, &stderr); ok || stderr.String() != inUseText {
		t.Errorf("an app: ok=%v %q", ok, &stderr)
	}

	cleanEnv(t)
	write(t, systemEnvFile, "AGENT_DATA_DIR=data\nDATABASE_URL=sqlite://winterflow.sqlite\n")
	write(t, filepath.Join(serviceDir, "winterflow.sqlite"), strings.Repeat("not a database ", 100))
	stderr.Reset()
	if _, ok := prepareConnect(Winterflow, nil, &stderr); ok || !strings.Contains(stderr.String(), "can't be checked") {
		t.Errorf("the service's database was not looked at: ok=%v %q", ok, &stderr)
	}
}

func TestConnectRefusesAnUnknownFolder(t *testing.T) {
	for name, tt := range map[string]struct {
		program Program
		setup   func(t *testing.T)
		want    string
	}{
		"the service's folder is not there": {Winterflow, func(t *testing.T) {
			write(t, systemEnvFile, "AGENT_DATA_DIR=data\n")
			serviceDir = filepath.Join(serviceDir, "gone")
		}, "with AGENT_DATA_DIR=/full/path in front"},
		"only the database counts from it": {Winterflow, func(t *testing.T) {
			write(t, systemEnvFile, "AGENT_DATA_DIR=/data\nDATABASE_URL=sqlite://wf.sqlite\n")
			serviceDir = filepath.Join(serviceDir, "gone")
		}, "with DATABASE_URL=sqlite:///full/path in front"},
		"agent: the same": {Agent, func(t *testing.T) {
			write(t, agentEnvFile, "AGENT_DATA_DIR=agent\n")
			serviceDir = filepath.Join(serviceDir, "gone")
		}, "with AGENT_DATA_DIR=/full/path in front"},
		"agent: a file it can't read": {Agent, func(t *testing.T) {
			write(t, filepath.Join(agentEnvFile, "x"), "")
		}, "--data-dir"},
		"agent: a broken file": {Agent, func(t *testing.T) { write(t, agentEnvFile, brokenEnv) }, "is not a valid settings file"},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			tt.setup(t)
			var stderr bytes.Buffer
			if _, ok := prepareConnect(tt.program, nil, &stderr); ok || !strings.Contains(stderr.String(), tt.want) || strings.Contains(stderr.String(), secret) {
				t.Errorf("ok=%v, stderr %q, want %q", ok, &stderr, tt.want)
			}
		})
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

func TestConnectCertificateFolder(t *testing.T) {
	settings := func(t *testing.T) {
		write(t, systemEnvFile, "AGENT_DATA_DIR=data\nHUB_CERT_DIR=data/certs\nDATABASE_URL=sqlite://winterflow.sqlite\n")
	}
	for name, tt := range map[string]struct {
		setup func(t *testing.T) // the service's settings
		args  func(t *testing.T, certs string) []string
		want  string // refused with this
	}{
		"a service that isn't found": {args: func(t *testing.T, certs string) []string {
			return []string{"--cert-dir", certs}
		}, want: "--data-dir"},
		"another folder": {setup: settings, args: func(t *testing.T, certs string) []string {
			return []string{"--cert-dir", t.TempDir()}
		}, want: "data/certs"},
		"the folder in the settings": {setup: settings, args: func(t *testing.T, certs string) []string {
			return []string{"--cert-dir", certs}
		}},
		"the same through a link": {setup: settings, args: func(t *testing.T, certs string) []string {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(filepath.Dir(certs), link); err != nil {
				t.Fatal(err)
			}
			return []string{"--cert-dir", filepath.Join(link, "certs")}
		}},
		"with the data folder": {args: func(t *testing.T, certs string) []string {
			return []string{"--cert-dir", certs, "--data-dir", filepath.Dir(certs)}
		}},
		"with the data folder of a server in use": {args: func(t *testing.T, certs string) []string {
			write(t, filepath.Join(filepath.Dir(certs), "apps-data", "a1", ".winterflow", "config.json"), "{}")
			return []string{"--cert-dir", certs, "--data-dir", filepath.Dir(certs)}
		}, want: inUseText},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			t.Chdir(t.TempDir())
			if tt.setup != nil {
				tt.setup(t)
			}
			certs := filepath.Join(serviceDir, "data", "certs")
			if err := os.MkdirAll(certs, 0o700); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			got, ok := prepareConnect(Winterflow, tt.args(t, certs), &stderr)
			if tt.want == "" {
				if !ok || got != filepath.Dir(certs) {
					t.Errorf("ok=%v, data folder %q: %s", ok, got, &stderr)
				}
				return
			}
			if ok || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("ok=%v, %q, want %q", ok, &stderr, tt.want)
			}
		})
	}
}

// The folder of a service that never started is not there yet.
func TestConnectBeforeTheFirstStart(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	write(t, systemEnvFile, "AGENT_DATA_DIR=data\nHUB_CERT_DIR=data/certs\n")
	certs := filepath.Join(serviceDir, "data", "certs")
	var stderr bytes.Buffer
	if got, ok := prepareConnect(Winterflow, []string{"--cert-dir", certs + "/"}, &stderr); !ok || got != filepath.Dir(certs) {
		t.Errorf("ok=%v, data folder %q: %s", ok, got, &stderr)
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
