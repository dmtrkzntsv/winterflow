package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/app/web/middleware/authn"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/bootstrap"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/recoverykeys"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/logger"
)

const consoleServer = "11111111-1111-7111-8111-111111111111"

// console is the local UI of a connected server with an empty database.
type console struct {
	deps *bootstrap.Deps
	cfg  *config.ServerConfig
	http http.Handler
}

// newConsole starts one. prepare, when given, runs before it with the
// certificate folder.
func newConsole(t *testing.T, prepare func(certs string)) *console {
	t.Helper()
	data, certs := t.TempDir(), t.TempDir()
	t.Setenv("AGENT_DATA_DIR", data)
	t.Setenv("HUB_CERT_DIR", certs)
	if prepare != nil {
		prepare(certs)
	}
	ctx, cancel := context.WithCancel(context.Background())
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})
	cfg := config.NewServerConfig("connected")
	b := membus.NewBus(log)
	// The agent itself: its files are all these tests look at. It deploys
	// with a docker that always fails.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	orchestrator := dockercompose.NewRepository(cfg, log)
	if err := appagent.NewInProcessBridge(b, cfg, appagent.NewDispatcher(orchestrator, nil, log), log).Start(ctx); err != nil {
		t.Fatal(err)
	}
	deps, err := bootstrap.BootstrapConsole(ctx, b, bootstrap.ConsoleInput{
		Cfg: cfg, ServerID: consoleServer, Keys: recoverykeys.New(data), Log: log,
		Vars: func() (sharedvars.Snapshot, error) {
			return sharedvars.SnapshotOf(consoleServer, orchestrator.SharedSnapshot()), nil
		},
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		// Its database is closed by then, and the folders can go.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if _, err := deps.UserService.CountUsers(context.Background()); err != nil {
				return
			}
		}
	})
	return &console{deps: deps, cfg: cfg, http: NewConsoleServer(ctx, deps).Handler}
}

func (c *console) do(method, path, body string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for name, values := range header {
		req.Header[name] = values
	}
	rec := httptest.NewRecorder()
	c.http.ServeHTTP(rec, req)
	return rec
}

// signedIn are the headers of a browser with a session.
func (c *console) signedIn(t *testing.T) http.Header {
	t.Helper()
	raw, err := c.deps.Authn.IssueSession(context.Background(), c.deps.Console.UserID, "test")
	if err != nil {
		t.Fatal(err)
	}
	return http.Header{"Cookie": {authn.CookieName + "=" + raw}, authn.CSRFHeader: {"1"}}
}

// TestConsoleRoutes: the golden file is the whole local API. Everything else
// says who has it, whatever the method.
func TestConsoleRoutes(t *testing.T) {
	c := newConsole(t, nil)
	in := c.signedIn(t)
	var on []string
	paths := map[string]bool{}
	for _, rt := range APIRoutes() {
		if onConsole(rt) {
			on = append(on, rt.Method+" "+rt.Path)
			paths[rt.Path] = true
		}
	}
	slices.Sort(on)
	got := strings.Join(on, "\n") + "\n"
	golden := filepath.Join("testdata", "console_routes.golden")
	if *updateGolden {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want, err := os.ReadFile(golden); err != nil || got != string(want) {
		t.Errorf("the local API changed (%v).\n--- got ---\n%s\n--- want ---\n%s", err, got, want)
	}
	// A name that is no route any more allows nothing, and hides a typo.
	for name := range consoleRoutes {
		if !slices.Contains(on, name) {
			t.Errorf("%s is allowed but there is no such route", name)
		}
	}
	for _, rt := range APIRoutes() {
		if onConsole(rt) {
			continue
		}
		methods := []string{rt.Method}
		if !paths[rt.Path] {
			methods = []string{http.MethodGet, http.MethodPost, http.MethodDelete}
		}
		path := strings.ReplaceAll(rt.Path, "{provider}", "google")
		for _, method := range methods {
			rec := c.do(method, path, "{}", in)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"This is managed in Winterflow cloud."`) {
				t.Errorf("%s %s = %d %s, want 404 and who manages it", method, path, rec.Code, rec.Body)
			}
		}
	}
}

func TestConnectedNeverClaimable(t *testing.T) {
	// What would switch each sign-in on elsewhere.
	for name, value := range map[string]string{
		"WEB_URL": "https://panel.example.com", "REGISTRATION_ENABLED": "true", "ENCRYPTION_KEY": "test-secret",
		"AUTH_GOOGLE_CLIENT_ID": "id", "AUTH_GOOGLE_CLIENT_SECRET": "secret",
		"AUTH_GITHUB_CLIENT_ID": "id", "AUTH_GITHUB_CLIENT_SECRET": "secret",
	} {
		t.Setenv(name, value)
	}
	for name, prepare := range map[string]func(string){
		"good certificate": func(dir string) {
			if _, _, err := cert.EnsureAgentIdentity(dir, consoleServer); err != nil {
				t.Fatal(err)
			}
		},
		"missing certificate": nil,
		"broken certificate": func(dir string) {
			if err := os.WriteFile(filepath.Join(dir, "agent.crt"), []byte("-----BEGIN CERTIFICATE-----\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newConsole(t, prepare)
			users := func() int {
				t.Helper()
				n, err := c.deps.UserService.CountUsers(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := users()
			app := http.Header{authn.CSRFHeader: {"1"}, "Content-Type": {"application/json"}}
			account := `{"name":"Eve","email":"eve@example.com","password":"correct horse battery"}`
			// The only routes that answer without a session.
			open := map[string]bool{"/_/health": true, "/api/v1/auth/state": true}
			for _, rt := range APIRoutes() {
				claims := rt.Path == "/api/v1/auth/register" || rt.Path == "/api/v1/auth/login" ||
					strings.HasPrefix(rt.Path, "/auth/") || strings.HasPrefix(rt.Path, "/oauth/") ||
					strings.HasPrefix(rt.Path, "/.well-known/") || strings.HasPrefix(rt.Path, "/api/v1/authserver/") || rt.Path == "/mcp"
				for _, path := range []string{strings.ReplaceAll(rt.Path, "{provider}", "google"), strings.ReplaceAll(rt.Path, "{provider}", "github")} {
					rec := c.do(rt.Method, path, account, app)
					switch {
					case claims && rec.Code != http.StatusNotFound:
						t.Errorf("%s %s = %d, want 404", rt.Method, path, rec.Code)
					case onConsole(rt) && !open[rt.Path] && rec.Code != http.StatusUnauthorized:
						t.Errorf("%s %s = %d without signing in, want 401", rt.Method, path, rec.Code)
					case !onConsole(rt) && rec.Code != http.StatusNotFound:
						t.Errorf("%s %s = %d, want 404", rt.Method, path, rec.Code)
					}
					if len(rec.Result().Cookies()) != 0 {
						t.Errorf("%s %s set a cookie", rt.Method, path)
					}
				}
			}
			if after := users(); after != before || after != 1 {
				t.Errorf("%d users, were %d, want 1", after, before)
			}
			var state struct {
				Data struct {
					Bootstrap           bool  `json:"bootstrap"`
					RegistrationEnabled bool  `json:"registration_enabled"`
					Providers           []any `json:"providers"`
					OAuthServer         bool  `json:"oauth_server"`
				} `json:"data"`
			}
			if err := json.Unmarshal(c.do("GET", "/api/v1/auth/state", "", nil).Body.Bytes(), &state); err != nil {
				t.Fatal(err)
			}
			if d := state.Data; d.Bootstrap || d.RegistrationEnabled || d.OAuthServer || len(d.Providers) != 0 {
				t.Errorf("auth state offers a way in: %+v", d)
			}
		})
	}
}

// The session cookie is the only credential.
func TestConsoleTakesOnlyTheCookie(t *testing.T) {
	c := newConsole(t, nil)
	const path = "/api/v1/server/get-servers"
	in := c.signedIn(t)
	if rec := c.do("GET", path, "", in); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), consoleServer) {
		t.Fatalf("with the cookie: %d %s", rec.Code, rec.Body)
	}
	_, raw, _ := strings.Cut(in.Get("Cookie"), "=")
	basic := httptest.NewRequest("GET", "/", nil)
	basic.SetBasicAuth("any", raw)
	for name, value := range map[string]string{"Bearer": "Bearer " + raw, "Basic": basic.Header.Get("Authorization")} {
		if rec := c.do("GET", path, "", http.Header{"Authorization": {value}}); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", name, rec.Code)
		}
	}
	noHeader := http.Header{"Cookie": in["Cookie"], "Authorization": {"Bearer " + raw}}
	if rec := c.do("POST", "/api/v1/auth/logout", "", noHeader); rec.Code != http.StatusForbidden {
		t.Errorf("a write without the app's header = %d, want 403", rec.Code)
	}
	if rec := c.do("POST", "/api/v1/auth/logout", "", in); rec.Code != http.StatusOK {
		t.Errorf("logout = %d", rec.Code)
	}
	if rec := c.do("GET", path, "", in); rec.Code != http.StatusUnauthorized {
		t.Errorf("after the logout = %d, want 401", rec.Code)
	}
}

func TestNoCrossOrigin(t *testing.T) {
	for _, allowed := range []string{"https://evil.example.com", "*"} {
		t.Run(allowed, func(t *testing.T) {
			t.Setenv("CORS_ALLOW_ORIGINS", allowed)
			c := newConsole(t, nil)
			in := c.signedIn(t)
			in.Set("Origin", "https://evil.example.com")
			preflight := http.Header{"Origin": {"https://evil.example.com"}, "Access-Control-Request-Method": {"POST"},
				"Access-Control-Request-Headers": {strings.ToLower(authn.CSRFHeader)}}
			for _, path := range []string{"/api/v1/server/get-servers", "/api/v1/auth/state", "/api/v1/app/save-app", "/oauth/token",
				"/.well-known/oauth-authorization-server", "/mcp", "/"} {
				for name, rec := range map[string]*httptest.ResponseRecorder{
					"preflight": c.do("OPTIONS", path, "", preflight),
					"GET":       c.do("GET", path, "", in),
					"POST":      c.do("POST", path, "{}", in),
				} {
					for header := range rec.Header() {
						if strings.HasPrefix(header, "Access-Control-") {
							t.Errorf("%s %s has %s: %s", name, path, header, rec.Header().Get(header))
						}
					}
				}
			}
		})
	}
}

// The certificate is gone, as after a broken disk: secrets still reach the
// agent, whose key opens them.
func TestSecretsWithoutCertificate(t *testing.T) {
	c := newConsole(t, func(dir string) {
		if _, _, err := cert.EnsureAgentIdentity(dir, consoleServer); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "agent.crt")); err != nil {
			t.Fatal(err)
		}
	})
	t.Setenv("AGENT_ID", consoleServer)
	if got := appagent.ConnectedServerID(c.cfg); got != consoleServer {
		t.Fatalf("server id %q", got)
	}
	in := c.signedIn(t)
	var key struct {
		Data struct {
			PublicKey string `json:"public_key"`
		} `json:"data"`
	}
	rec := c.do("GET", "/api/v1/server/get-public-key?server_id="+consoleServer, "", in)
	if err := json.Unmarshal(rec.Body.Bytes(), &key); err != nil {
		t.Fatal(err)
	}
	want, err := crypto.PublicKeyPointFromKeyPath(c.cfg.GetAgentKeyPath())
	if err != nil || key.Data.PublicKey != want {
		t.Fatalf("public key = %d %s, want %s (%v)", rec.Code, rec.Body, want, err)
	}

	sealed, err := crypto.Encrypt(key.Data.PublicKey, "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	const app = "22222222-2222-4222-8222-222222222222"
	body, _ := json.Marshal(map[string]any{
		"server_id": consoleServer, "new_app_id": app, "save_id": "save-0001",
		"app":       map[string]string{"name": "Notes", "icon": "box", "color": "#112233"},
		"config":    map[string]any{},
		"files":     []any{map[string]string{"name": "compose.yaml", "content": "services:\n  app:\n    image: alpine\n"}},
		"variables": []any{map[string]any{"name": "DB_PASS", "content": sealed, "encrypted": true}},
	})
	if rec := c.do("POST", "/api/v1/app/save-app", string(body), in); rec.Code != http.StatusAccepted {
		t.Fatalf("save-app = %d %s", rec.Code, rec.Body)
	}
	secrets := filepath.Join(c.cfg.GetAppsDataDir(), app, ".env.secrets")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if raw, _ := os.ReadFile(secrets); strings.Contains(string(raw), "hunter2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent did not open the secret")
		}
	}
}

func TestConsoleSharedVariables(t *testing.T) {
	c := newConsole(t, nil)
	in := c.signedIn(t)
	dir := filepath.Join(c.cfg.GetAgentDataDir(), "vars")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), []byte(`{"revision":7,"server_id":"x","org_id":"o",
		"org":[{"name":"SMTP_HOST","is_secret":false,"value":"mail.example.com"},{"name":"SMTP_PASS","is_secret":true,"ciphertext":"sealed-1"}],"server":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/org/list-shared-variables", "/api/v1/server/list-shared-variables?server_id=" + consoleServer} {
		rec := c.do("GET", path, "", in)
		body, _ := io.ReadAll(rec.Body)
		for _, want := range []string{"mail.example.com", "SMTP_PASS", `"revision":7`} {
			if rec.Code != http.StatusOK || !strings.Contains(string(body), want) {
				t.Errorf("%s = %d %s, want %s", path, rec.Code, body, want)
			}
		}
		if strings.Contains(string(body), "sealed-1") {
			t.Errorf("%s has the ciphertext", path)
		}
	}
}
