package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/app/web/middleware/authn"
	"winterflow/internal/domain/model"
	authnuc "winterflow/internal/domain/usecase/authn"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	tokenrepo "winterflow/internal/infra/db/repository/accesstoken"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/db/sqlite"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/recoverykeys"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

const consoleServer = "11111111-1111-7111-8111-111111111111"

// console is the local UI of a connected server with an empty database.
type console struct {
	deps *bootstrap.Deps
	cfg  *config.ServerConfig
	http http.Handler
}

// makeKey is the command that the server says makes a key.
const makeKey = "sudo /opt/wf/winterflow-agent recovery-key"

// newConsole starts one. prepare, when given, runs before it with the
// certificate folder.
func newConsole(t *testing.T, prepare func(certs string)) *console {
	t.Helper()
	return newConsoleLogging(t, prepare, logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"}))
}

func newConsoleLogging(t *testing.T, prepare func(certs string), log *logger.Logger) *console {
	t.Helper()
	data, certs := t.TempDir(), t.TempDir()
	t.Setenv("AGENT_DATA_DIR", data)
	t.Setenv("HUB_CERT_DIR", certs)
	t.Setenv("DATABASE_URL", "")
	if prepare != nil {
		prepare(certs)
	}
	ctx, cancel := context.WithCancel(context.Background())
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
	keys := recoverykeys.New(data, recoverykeys.Of(consoleServer))
	agent := appagent.NewDispatcher(orchestrator, nil, log)
	agent.SetRecovery(appagent.NewRecoveryService(keys))
	if err := appagent.NewInProcessBridge(b, cfg, appagent.NewLocalRunner(agent), log).Start(ctx); err != nil {
		t.Fatal(err)
	}
	deps, err := bootstrap.BootstrapConsole(ctx, b, bootstrap.ConsoleInput{
		Cfg: cfg, ServerID: consoleServer, Keys: keys, Log: log,
		CloudState: func() model.CloudState { return model.CloudState{State: model.CloudConnected} },
		Command:    makeKey,
		Vars: func() (sharedvars.Snapshot, error) {
			in, err := orchestrator.SharedSnapshot()
			return sharedvars.SnapshotOf(consoleServer, in), err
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
	return c.doFrom("192.0.2.1:1234", method, path, body, header)
}

func (c *console) doFrom(addr, method, path, body string, header http.Header) *httptest.ResponseRecorder {
	// An event stream that should have been refused would not end.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.RemoteAddr = addr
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
	hash, _ := recoverykeys.Hash(c.key(t, util.GenerateID()))
	raw, _, err := c.deps.Console.Sessions.SignIn(context.Background(), hash, "test")
	if err != nil {
		t.Fatal(err)
	}
	return http.Header{"Cookie": {authn.CookieName + "=" + raw}, authn.CSRFHeader: {"1"}}
}

// served asks the handler for every route it has, without a session, and
// answers those that are not the cloud's. No route may be missing from the
// table, which the documentation and the other tests are made from.
func (c *console) served(t *testing.T) []string {
	t.Helper()
	table := map[string]bool{}
	for _, rt := range APIRoutes() {
		table[rt.Path] = true
	}
	var on []string
	err := chi.Walk(c.http.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !table[route] {
			t.Errorf("%s %s is not in the route table", method, route)
		}
		if rec := c.do(method, strings.ReplaceAll(route, "{provider}", "google"), "{}", nil); !cloudOnly(rec) {
			on = append(on, method+" "+route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(on)
	return on
}

func cloudOnly(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), `"This is managed in Winterflow cloud."`)
}

// TestConsoleRoutes: the golden file is the whole local API, as the handler
// serves it. Everything else says who has it, whatever the method.
func TestConsoleRoutes(t *testing.T) {
	c := newConsole(t, nil)
	on := c.served(t)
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
			t.Errorf("%s is allowed but not served", name)
		}
	}
	in := c.signedIn(t)
	paths := map[string]bool{}
	for _, name := range on {
		_, path, _ := strings.Cut(name, " ")
		paths[path] = true
	}
	for _, rt := range APIRoutes() {
		if slices.Contains(on, rt.Method+" "+rt.Path) {
			continue
		}
		methods := []string{rt.Method}
		if !paths[rt.Path] {
			methods = allMethods
		}
		path := strings.ReplaceAll(rt.Path, "{provider}", "google")
		for _, method := range methods {
			if rec := c.do(method, path, "{}", in); !cloudOnly(rec) {
				t.Errorf("%s %s = %d %s, want 404 and who manages it", method, path, rec.Code, rec.Body)
			}
		}
	}
}

var allMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
	http.MethodOptions, http.MethodTrace, http.MethodConnect}

// disguises are other ways to write a path.
func disguises(path string) []string {
	dir, last := path[:strings.LastIndex(path, "/")+1], path[strings.LastIndex(path, "/")+1:]
	return []string{
		path,
		path + "/",
		path + "//",
		"/" + path,
		dir + "/" + last,
		strings.ToUpper(path),
		dir + "./" + last,
		dir + "x/../" + last,
		"/api/v1/auth/state/../../../.." + path,
		"/_/health/.." + path,
		dir + "%2e/" + last,
		dir + "x/%2e%2e/" + last,
		strings.TrimSuffix(dir, "/") + "%2f" + last,
		dir + fmt.Sprintf("%%%02x", last[0]) + last[1:],
		path + "%00",
		dir + "%00" + last,
		path + "%20",
		path + ";x=1",
		path + "?x=/api/v1/auth/state",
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
	database := func() string { return filepath.Join(os.Getenv("AGENT_DATA_DIR"), config.DatabaseFile) }
	var old map[string]string // tokens of the database before, by name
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
		"damaged database": func(string) {
			if err := os.WriteFile(database(), []byte(strings.Repeat("not a database. ", 512)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"old tokens": func(string) { old = oldTokens(t) },
		// Somebody could sign in to it with the password tried below.
		"a former standalone's database": func(string) {
			old = formerStandalone(t, database())
			t.Setenv("DATABASE_URL", "sqlite://"+database()) // as connect writes it
		},
	} {
		t.Run(name, func(t *testing.T) {
			old = nil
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
			account := `{"name":"Eve","email":"eve@example.com","password":"correct horse battery"}`
			credentials := map[string]http.Header{"no token": {}}
			for name, raw := range old {
				credentials[name] = http.Header{"Cookie": {authn.CookieName + "=" + raw}}
				credentials[name+" as Bearer"] = http.Header{"Authorization": {"Bearer " + raw}}
			}
			accounts := 1
			switch name {
			case "old tokens":
				if len(old) != 3 {
					t.Fatalf("%d old tokens", len(old))
				}
			case "a former standalone's database":
				if accounts = 2; len(old) != 3 {
					t.Fatalf("%d old tokens", len(old))
				}
			}
			// The only routes that answer without a session.
			open := map[string]bool{"GET /_/health": true, "GET /api/v1/auth/state": true}
			for who, header := range credentials {
				header.Set(authn.CSRFHeader, "1")
				header.Set("Content-Type", "application/json")
				for _, rt := range APIRoutes() {
					for _, path := range []string{strings.ReplaceAll(rt.Path, "{provider}", "google"), strings.ReplaceAll(rt.Path, "{provider}", "github")} {
						for _, method := range allMethods {
							rec := c.do(method, path, account, header)
							route := method + " " + rt.Path
							want := http.StatusUnauthorized
							switch {
							case open[route]:
								want = http.StatusOK
							case rec.Code == http.StatusTooManyRequests && route == "POST "+recoverPath:
								want = rec.Code // tried more than ten times by now
							case consoleRoutes[route]:
							case rec.Code == http.StatusMethodNotAllowed: // the path has another method
								want = rec.Code
							default:
								want = http.StatusNotFound
							}
							if rec.Code != want {
								t.Errorf("%s: %s = %d, want %d", who, route, rec.Code, want)
							}
							if len(rec.Result().Cookies()) != 0 {
								t.Errorf("%s: %s set a cookie", who, route)
							}
						}
						if strings.HasSuffix(path, "/") || strings.Count(path, "/") < 2 {
							continue
						}
						for _, target := range disguises(path) {
							for _, method := range []string{http.MethodGet, http.MethodPost} {
								rec := c.do(method, target, account, header)
								// The pages are public, with their own paths.
								page := strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html")
								if rec.Code < 400 && !page && !open[method+" "+rt.Path] {
									t.Errorf("%s: %s %s = %d %.200s", who, method, target, rec.Code, rec.Body)
								}
								if len(rec.Result().Cookies()) != 0 {
									t.Errorf("%s: %s %s set a cookie", who, method, target)
								}
							}
						}
					}
				}
			}
			if after := users(); after != before || after != accounts {
				t.Errorf("%d users, were %d, want %d", after, before, accounts)
			}
			if code, waiting, err := c.deps.ServerRepository.PendingRegistrationCode(context.Background()); waiting || err != nil {
				t.Errorf("a server waits to be claimed: %q, %v", code, err)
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

// usedKey adds a recovery key and answers what its sessions are named.
func usedKey(t *testing.T, deps *bootstrap.Deps) string {
	t.Helper()
	keys := deps.Console.Keys
	if err := keys.Create(recoverykeys.Key{ID: "old", Hash: strings.Repeat("0", 64)}); err != nil {
		t.Fatal(err)
	}
	list, err := keys.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("keys = %v, %v", list, err)
	}
	return list[0].Gen
}

// oldTokens leaves a database in the data folder that holds tokens which must
// not work (any more), and answers them.
func oldTokens(t *testing.T) map[string]string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})
	cfg := config.NewServerConfig("connected")
	deps, err := bootstrap.BootstrapConsole(ctx, membus.NewBus(log), bootstrap.ConsoleInput{
		Cfg: cfg, ServerID: consoleServer, Keys: recoverykeys.New(cfg.GetAgentDataDir(), recoverykeys.Of(consoleServer)), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	user := deps.Console.UserID
	gen := usedKey(t, deps)
	session, err1 := deps.Authn.IssueNamedSession(ctx, user, gen, "test")
	err2 := deps.Authn.RevokeSessions(ctx, user)
	_, pat, err3 := deps.Authn.CreatePAT(ctx, user, gen, nil)
	oauth, err4 := deps.Authn.IssueOAuthAccess(ctx, user, "", time.Hour)
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		t.Fatal(err)
	}
	for raw, kind := range map[string]model.TokenKind{pat: model.TokenPAT, oauth: model.TokenOAuth} {
		if p, err := deps.Authn.Authenticate(ctx, raw); err != nil || p.Kind != kind {
			t.Fatalf("token of kind %s does not work, so it tests nothing: %v", kind, err)
		}
	}
	cancel()
	<-deps.Console.Closed
	return map[string]string{"revoked session": session, "PAT": pat, "OAuth token": oauth}
}

// formerStandalone leaves a standalone's database at path, with a server, its
// owner and credentials that worked there, and answers those.
func formerStandalone(t *testing.T, path string) map[string]string {
	t.Helper()
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})
	d, err := db.Open(log, sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := d.Shutdown(); err != nil {
			t.Fatal(err)
		}
	}()
	dbtest.SeedServer(t, d, dbtest.ID(1), dbtest.ID(11))
	users, err1 := userrepo.New(d.Tx, d.Driver, log)
	store, err2 := tokenrepo.New(d.Tx, d.Driver)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	owner, err := users.BootstrapLocalAdmin(t.Context(), "Eve", "eve@example.com", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	tokens := authnuc.New(store, time.Now)
	session, err1 := tokens.IssueSession(t.Context(), owner.ID, "test")
	_, pat, err2 := tokens.CreatePAT(t.Context(), owner.ID, "ci", nil)
	oauth, err3 := tokens.IssueOAuthAccess(t.Context(), owner.ID, "", time.Hour)
	if err := errors.Join(err1, err2, err3); err != nil {
		t.Fatal(err)
	}
	return map[string]string{"session": session, "PAT": pat, "OAuth token": oauth}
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
