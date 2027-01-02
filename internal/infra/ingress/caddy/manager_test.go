package caddy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/ingress/domains"
	"winterflow/internal/infra/ingress/domains/certtest"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"

	caddy "github.com/caddyserver/caddy/v2"
)

// Test ports come from a range below the ephemeral ports of Linux and macOS,
// so no connection or ":0" listener on the machine is given one between
// freePort and Caddy's listen. nextPort starts at a random place, as another
// run of these tests may go on beside this one.
const (
	testPortsLow  = 10000
	testPortCount = 20000
)

var nextPort atomic.Uint32

func init() { nextPort.Store(rand.Uint32N(testPortCount)) }

// freePort answers a port that is free on every address, as Caddy listens on
// all of them, for TCP and for HTTP/3's UDP; each call answers another one.
// ssl:false only — no ACME in tests.
func freePort(t *testing.T) int {
	t.Helper()
	for range testPortCount {
		port := testPortsLow + int(nextPort.Add(1)%testPortCount)
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue
		}
		l.Close()
		u, err := net.ListenPacket("udp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue
		}
		u.Close()
		return port
	}
	t.Fatal("no free port")
	return 0
}

// writeApp writes a minimal committed app dir the scanner reads.
func writeApp(t *testing.T, dataDir, appID, configJSON string) {
	t.Helper()
	dir := filepath.Join(dataDir, "apps-data", appID, ".winterflow")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

// registerDomain stores a registration the way domain.create does.
func registerDomain(t *testing.T, dataDir, name string, mode model.DomainTLS) {
	t.Helper()
	if _, err := domains.NewStore(filepath.Join(dataDir, "domains")).Put(name, mode, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func getVia(t *testing.T, port int, host, path string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	req.Host = host
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var resp *http.Response
	var err error
	for i := 0; i < 50; i++ { // caddy start is fast but async-ish; retry briefly
		resp, err = client.Do(req)
		if err == nil {
			return resp
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("request via caddy never succeeded: %v", err)
	return nil
}

// testEnv gives the test its own data dir and free proxy ports.
func testEnv(t *testing.T) (dataDir string, httpPort, httpsPort int) {
	t.Helper()
	dataDir = t.TempDir()
	httpPort, httpsPort = freePort(t), freePort(t)
	t.Setenv("AGENT_DATA_DIR", dataDir)
	t.Setenv("INGRESS_HTTP_PORT", fmt.Sprint(httpPort))
	t.Setenv("INGRESS_HTTPS_PORT", fmt.Sprint(httpsPort))
	t.Setenv("LOG_LEVEL", "error")
	return dataDir, httpPort, httpsPort
}

func testLog() *logger.Logger {
	return logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
}

// newTestManager returns a manager with its own board; Stop runs before the
// next test touches Caddy's global state.
func newTestManager(t *testing.T) (*Manager, *agentsettings.Board) {
	t.Helper()
	log := testLog()
	b := agentsettings.NewBoard(log)
	m := NewManager(config.NewServerConfig("standalone"), b, log)
	t.Cleanup(m.Stop)
	return m, b
}

func ingressOn() command.IngressSettings {
	s := command.DefaultIngressSettings()
	s.Enabled = true
	return s
}

func ingressOff() command.IngressSettings { return command.DefaultIngressSettings() }

func boardProblem(b *agentsettings.Board, id string) (command.Problem, bool) {
	for _, p := range b.List() {
		if p.ID == id {
			return p, true
		}
	}
	return command.Problem{}, false
}

// listening reports whether something accepts connections on the port.
func listening(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// getOnce makes one request without keep-alive; status 0 when it fails.
func getOnce(port int, host, path string) int {
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	req.Host = host
	client := &http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// serveApp writes app appID routing host to a fresh upstream, with its
// domain registered, and returns the upstream's port.
func serveApp(t *testing.T, dataDir, appID, host string) int {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "hello-from-"+appID)
	}))
	t.Cleanup(up.Close)
	port := up.Listener.Addr().(*net.TCPAddr).Port
	writeApp(t, dataDir, appID, appRouting(host, port))
	registerDomain(t, dataDir, host, model.DomainTLSOff)
	return port
}

func appRouting(host string, port int) string {
	return fmt.Sprintf(`{"name":"t","ingress":{"domains":[{"domain":%q,"upstream_port":%d,"ssl":false}]}}`, host, port)
}

// waitFor polls cond for up to 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// blocker blocks the worker at one stage of its rounds while armed.
type blocker struct {
	stage   string
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

// newBlocker returns a blocker that opens at the latest when the test ends,
// so a failed test never leaves the worker (and its Stop) waiting.
func newBlocker(t *testing.T, stage string) *blocker {
	b := &blocker{stage: stage, entered: make(chan struct{}, 100), release: make(chan struct{})}
	t.Cleanup(b.open)
	return b
}

func (b *blocker) hook(stage string) {
	if stage != b.stage || !b.armed.Load() {
		return
	}
	b.entered <- struct{}{}
	<-b.release
}

func (b *blocker) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-b.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker never reached the blocked stage")
	}
}

func (b *blocker) open() {
	b.armed.Store(false)
	b.once.Do(func() { close(b.release) })
}

// countLoads counts the manager's loads; they still reach Caddy.
func countLoads(m *Manager) *atomic.Int32 {
	var n atomic.Int32
	m.load = func(cfg []byte, force bool) error {
		n.Add(1)
		return caddy.Load(cfg, force)
	}
	return &n
}

func (m *Manager) waiting() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.waiters)
}

func (m *Manager) roundCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rounds
}

func TestManagerServesReloadsAndIsolates(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "hello-from-app")
	}))
	defer upstream.Close()
	upstreamPort := upstream.Listener.Addr().(*net.TCPAddr).Port

	dataDir, httpPort, _ := testEnv(t)
	appCfg := func(port int) string {
		ing := map[string]any{
			"name": "t",
			"ingress": map[string]any{
				"domains": []map[string]any{{"domain": "app.test", "upstream_port": port, "ssl": false}},
				"redirects": []map[string]any{
					{"domain": "old.test", "to": "http://app.test/landed", "code": 301, "ssl": false},
					{"domain": "app.test", "path": "/legacy/*", "to": "http://app.test/new", "code": 302},
				},
			},
		}
		raw, _ := json.Marshal(ing)
		return string(raw)
	}
	writeApp(t, dataDir, "app-1", appCfg(upstreamPort))
	registerDomain(t, dataDir, "*.test", model.DomainTLSOff)
	// A second app with a broken config must not affect app-1.
	writeApp(t, dataDir, "app-2", `{"name":"broken","ingress":{"domains":[{"domain":"BAD HOST","upstream_port":1}]}}`)

	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if !m.Enabled() || !m.Status().Running {
		t.Fatal("manager not running after a successful start")
	}

	// Proxying.
	resp := getVia(t, httpPort, "app.test", "/")
	body := make([]byte, 32)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body[:n]), "hello-from-app") {
		t.Fatalf("proxy: status %d body %q", resp.StatusCode, body[:n])
	}

	// Domain-level redirect preserves the URI.
	resp = getVia(t, httpPort, "old.test", "/some/path")
	resp.Body.Close()
	if resp.StatusCode != 301 || resp.Header.Get("Location") != "http://app.test/landed/some/path" {
		t.Fatalf("domain redirect: %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Path rule redirects to the exact target and wins over the proxy route.
	resp = getVia(t, httpPort, "app.test", "/legacy/x")
	resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "http://app.test/new" {
		t.Fatalf("path rule: %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Hot reload: change the app's domain, Reload, old gone / new serving.
	newCfg := strings.ReplaceAll(appCfg(upstreamPort), "app.test", "app2.test")
	writeApp(t, dataDir, "app-1", newCfg)
	if warnings := m.Reload(ctx); len(warnings) != 1 { // app-2's bad fragment still warns
		t.Fatalf("reload warnings = %v, want exactly the app-2 exclusion", warnings)
	}
	if got := getOnce(httpPort, "app2.test", "/"); got != 200 {
		t.Fatalf("reloaded domain not serving: %d", got)
	}
}

func TestApplyPortTaken(t *testing.T) {
	// Occupy the HTTP port so caddy cannot bind it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	taken := l.Addr().(*net.TCPAddr).Port
	_, _, httpsPort := testEnv(t)
	t.Setenv("INGRESS_HTTP_PORT", fmt.Sprint(taken))

	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if m.Enabled() || m.Status().Running {
		t.Fatal("running despite the taken port")
	}
	if !m.Applied().Enabled {
		t.Fatal("the setting itself was not kept")
	}
	p, ok := boardProblem(b, "ingress.running")
	want := fmt.Sprintf("Ingress isn't running: port %d or %d is already taken by another program.", taken, httpsPort)
	if !ok || p.Severity != command.SeverityError || p.Section != "ingress" || p.Key != "enabled" || p.Message != want {
		t.Fatalf("problem = %+v (%v)", p, ok)
	}
	if st := m.Status(); st.HTTPPort != taken || st.HTTPSPort != httpsPort {
		t.Fatalf("status = %+v", st)
	}
	if w := m.Reload(ctx); w != nil {
		t.Fatalf("a reload of a proxy that isn't running = %v", w)
	}
	if m.Enabled() {
		t.Fatal("a reload started the proxy")
	}
}

func TestApplySameSettingsRetriesFailedStart(t *testing.T) {
	taken := freePort(t)
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", taken))
	if err != nil {
		t.Fatal(err)
	}
	dataDir, _, _ := testEnv(t)
	t.Setenv("INGRESS_HTTP_PORT", fmt.Sprint(taken))
	registerDomain(t, dataDir, "*.test", model.DomainTLSOff)

	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if _, ok := boardProblem(b, "ingress.running"); !ok || m.Enabled() {
		t.Fatal("the taken port was not reported")
	}
	l.Close()
	m.Apply(ingressOn())
	if !m.Enabled() {
		t.Fatal("the same settings did not retry the start")
	}
	if _, ok := boardProblem(b, "ingress.running"); ok {
		t.Fatal("the problem stayed")
	}
	if got := getOnce(taken, "x.test", "/"); got != http.StatusNotFound {
		t.Fatalf("catch-all = %d", got)
	}
}

func TestApplyOnOffOnManyTimes(t *testing.T) {
	dataDir, httpPort, httpsPort := testEnv(t)
	registerDomain(t, dataDir, "*.test", model.DomainTLSOff)
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOff())
	if m.Enabled() || listening(httpPort) {
		t.Fatal("started while off")
	}
	base := runtime.NumGoroutine()
	for i := range 10 {
		on := ingressOn()
		on.TrustedProxies = []string{"0.0.0.0/0"}
		m.Apply(on)
		if !m.Enabled() || !m.Applied().Enabled {
			t.Fatalf("round %d: not running", i)
		}
		if got := getOnce(httpPort, "x.test", "/"); got != http.StatusNotFound {
			t.Fatalf("round %d: catch-all = %d", i, got)
		}
		if p, ok := boardProblem(b, "ingress.trusted_proxies"); !ok || p.Severity != command.SeverityWarning || p.Key != "trusted_proxies" {
			t.Fatalf("round %d: trusting every address not reported: %+v", i, p)
		}
		m.Apply(ingressOff())
		if m.Enabled() || m.Applied().Enabled {
			t.Fatalf("round %d: still running", i)
		}
		if listening(httpPort) || listening(httpsPort) {
			t.Fatalf("round %d: a port still accepts after off", i)
		}
		if _, ok := boardProblem(b, "ingress.trusted_proxies"); ok {
			t.Fatalf("round %d: the warning stayed while off", i)
		}
	}
	var now int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if now = runtime.NumGoroutine(); now <= base+2 {
			return
		}
	}
	t.Fatalf("goroutines: %d before, %d after ten rounds", base, now)
}

func TestApplyChangesReachCaddy(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	registerDomain(t, dataDir, "*.tunnel.test", model.DomainTLSOff)
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := ingressOn()
	s.RateLimitRPS = 0 // no limit
	m.Start(ctx, s)
	status := func(cf string) int {
		t.Helper()
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", httpPort), nil)
		req.Host = "x.tunnel.test"
		req.Header.Set("CF-Connecting-IP", cf)
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request via caddy: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for range 5 {
		if got := status("198.51.100.1"); got != http.StatusNotFound {
			t.Fatalf("without a limit: %d", got)
		}
	}

	// A new limit applies at once.
	s.RateLimitRPS, s.RateLimitBurst = 0.01, 1 // one token per 100s: no refill mid-test
	m.Apply(s)
	if a, b := status("198.51.100.1"), status("198.51.100.2"); a != http.StatusNotFound || b != http.StatusTooManyRequests {
		t.Fatalf("with a limit, untrusted: %d, %d (want 404, 429)", a, b)
	}

	// A newly trusted proxy: the client address it forwards counts.
	s.TrustedProxies = []string{"127.0.0.0/8"}
	m.Apply(s)
	if a, b := status("198.51.100.1"), status("198.51.100.2"); a != http.StatusNotFound || b != http.StatusNotFound {
		t.Fatalf("distinct visitors behind the proxy: %d, %d", a, b)
	}
	if got := status("198.51.100.1"); got != http.StatusTooManyRequests {
		t.Fatalf("a visitor behind the proxy escaped its bucket: %d", got)
	}
	m.Stop()

	// The email reaches the loaded configuration. An automatic certificate
	// would ask a real certificate authority, so this manager's loads are
	// recorded instead of reaching Caddy.
	writeApp(t, dataDir, "app-1", `{"name":"t","ingress":{"domains":[{"domain":"auto.example.com","upstream_port":1,"ssl":true}]}}`)
	registerDomain(t, dataDir, "auto.example.com", model.DomainTLSAuto)
	m2, _ := newTestManager(t)
	var loaded []byte
	m2.load = func(cfg []byte, _ bool) error { loaded = cfg; return nil }
	m2.stop = func() error { return nil }
	m2.Start(ctx, ingressOn())
	s = ingressOn()
	s.ACMEEmail = "ops@example.com"
	m2.Apply(s)
	if !strings.Contains(string(loaded), `"email":"ops@example.com"`) {
		t.Fatalf("loaded = %s", loaded)
	}
}

func TestReloadKeepsRoutingWhenFoldersMissing(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "app.test")
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if got := getOnce(httpPort, "app.test", "/"); got != 200 {
		t.Fatalf("before: %d", got)
	}
	for folder, why := range map[string]string{
		"apps-data": "the apps folder is missing",
		"domains":   "the domain list is missing",
	} {
		dir := filepath.Join(dataDir, folder)
		if err := os.Rename(dir, dir+".away"); err != nil {
			t.Fatal(err)
		}
		want := "Ingress kept its previous routing because " + why + "."
		if w := m.Reload(ctx); len(w) != 1 || w[0] != want {
			t.Fatalf("%s missing: reload = %v", folder, w)
		}
		if p, ok := boardProblem(b, "ingress.reload"); !ok || p.Message != want || p.Severity != command.SeverityError {
			t.Fatalf("%s missing: problem = %+v", folder, p)
		}
		if got := getOnce(httpPort, "app.test", "/"); got != 200 {
			t.Fatalf("%s missing: the app lost its route: %d", folder, got)
		}
		if err := os.Rename(dir+".away", dir); err != nil {
			t.Fatal(err)
		}
		if w := m.Reload(ctx); len(w) != 0 {
			t.Fatalf("%s back: reload = %v", folder, w)
		}
		if _, ok := boardProblem(b, "ingress.reload"); ok {
			t.Fatalf("%s back: the problem stayed", folder)
		}
	}
}

func TestReloadKeepsRoutingWhenUnreadable(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "app.test")
	registerDomain(t, dataDir, "other.test", model.DomainTLSOff)
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if got := getOnce(httpPort, "app.test", "/"); got != 200 {
		t.Fatalf("before: %d", got)
	}
	// A file where the folder should be can't be read by anyone.
	breakDir := func(dir string) func() {
		if err := os.Rename(dir, dir+".away"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return func() {
			os.Remove(dir)
			if err := os.Rename(dir+".away", dir); err != nil {
				t.Fatal(err)
			}
		}
	}
	other := filepath.Join(dataDir, "domains", "other.test.json")
	good, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, why string
		breakIt   func() func()
	}{
		{"apps-data", "the apps folder can't be read", func() func() { return breakDir(filepath.Join(dataDir, "apps-data")) }},
		{"domains", "the domain list can't be read", func() func() { return breakDir(filepath.Join(dataDir, "domains")) }},
		{"one domain file", "the domain other.test can't be read. Add it again in Domains to replace it", func() func() {
			if err := os.WriteFile(other, []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.WriteFile(other, good, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		restore := c.breakIt()
		want := "Ingress kept its previous routing because " + c.why + "."
		if w := m.Reload(ctx); len(w) != 1 || w[0] != want {
			t.Fatalf("%s: reload = %v", c.name, w)
		}
		if p, ok := boardProblem(b, "ingress.reload"); !ok || p.Message != want {
			t.Fatalf("%s: problem = %+v", c.name, p)
		}
		if got := getOnce(httpPort, "app.test", "/"); got != 200 {
			t.Fatalf("%s: the app lost its route: %d", c.name, got)
		}
		restore()
		if w := m.Reload(ctx); len(w) != 0 {
			t.Fatalf("%s restored: reload = %v", c.name, w)
		}
	}
	// A file with another name is still ignored.
	if err := os.WriteFile(filepath.Join(dataDir, "domains", "notes.json.bak"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "domains", "Not A Name.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if w := m.Reload(ctx); len(w) != 0 {
		t.Fatalf("other files: reload = %v", w)
	}
}

func TestReloadStartsWithWhatCanBeRead(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "app.test")
	registerDomain(t, dataDir, "other.test", model.DomainTLSOff)
	if err := os.WriteFile(filepath.Join(dataDir, "domains", "other.test.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if !m.Enabled() || getOnce(httpPort, "app.test", "/") != 200 {
		t.Fatal("the proxy did not start with what it could read")
	}
	if p, ok := boardProblem(b, "ingress.reload"); !ok || p.Message != "Ingress runs without some routing because the domain other.test can't be read. Add it again in Domains to replace it." {
		t.Fatalf("problem = %+v", p)
	}
}

// TestReloadGoesOnWithoutAnUnloadedBadDomain: a damaged registration the
// running configuration never had keeps no route, so it doesn't stop other
// changes from being routed; the problem stays until it reads again.
func TestReloadGoesOnWithoutAnUnloadedBadDomain(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "app.test")
	registerDomain(t, dataDir, "other.test", model.DomainTLSOff)
	other := filepath.Join(dataDir, "domains", "other.test.json")
	good, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	const want = "Ingress runs without some routing because the domain other.test can't be read. Add it again in Domains to replace it."
	if p, ok := boardProblem(b, "ingress.reload"); !ok || p.Message != want {
		t.Fatalf("at the start: %+v", p)
	}

	serveApp(t, dataDir, "app-2", "new.test")
	w := m.Reload(ctx)
	if len(w) != 1 || w[0] != want {
		t.Fatalf("reload = %v", w)
	}
	if got := getOnce(httpPort, "new.test", "/"); got != 200 {
		t.Fatalf("the new app was not routed: %d", got)
	}
	if p, ok := boardProblem(b, "ingress.reload"); !ok || p.Message != want {
		t.Fatalf("after the reload: %+v", p)
	}

	if err := os.WriteFile(other, good, 0o644); err != nil {
		t.Fatal(err)
	}
	if w := m.Reload(ctx); len(w) != 0 {
		t.Fatalf("reload once it reads = %v", w)
	}
	if _, ok := boardProblem(b, "ingress.reload"); ok {
		t.Fatal("the problem stayed")
	}
}

func TestReloadOneBadAppStillLeftOut(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	port := serveApp(t, dataDir, "app-1", "app.test")
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	writeApp(t, dataDir, "app-2", `{"name":"Broken"`)
	writeApp(t, dataDir, "app-1", appRouting("app2.test", port))
	registerDomain(t, dataDir, "app2.test", model.DomainTLSOff)
	w := m.Reload(ctx)
	if len(w) != 1 || !strings.Contains(w[0], "app app-2: unreadable config") {
		t.Fatalf("reload = %v", w)
	}
	if _, ok := boardProblem(b, "ingress.reload"); ok {
		t.Fatal("one bad app refused the reload")
	}
	if got := getOnce(httpPort, "app2.test", "/"); got != 200 {
		t.Fatalf("the good app's new route: %d", got)
	}
}

func TestReloadBusyWaitsThenRuns(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	port := serveApp(t, dataDir, "app-1", "app.test")
	m, _ := newTestManager(t)
	blk := newBlocker(t, "load")
	m.hook = blk.hook
	m.reloadWait = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())

	blk.armed.Store(true)
	applied := make(chan struct{})
	go func() { m.Apply(ingressOn()); close(applied) }()
	blk.waitEntered(t)
	writeApp(t, dataDir, "app-1", appRouting("app2.test", port))
	registerDomain(t, dataDir, "app2.test", model.DomainTLSOff)
	began := time.Now()
	w := m.Reload(ctx)
	if len(w) != 1 || w[0] != "The reverse proxy is busy; the change applies as soon as it is free." {
		t.Fatalf("busy reload = %v", w)
	}
	if took := time.Since(began); took < 300*time.Millisecond || took > 5*time.Second {
		t.Fatalf("the reload waited %s", took)
	}
	if getOnce(httpPort, "app2.test", "/") == 200 {
		t.Fatal("served before the worker was free")
	}
	blk.open()
	<-applied
	waitFor(t, "the new route", func() bool { return getOnce(httpPort, "app2.test", "/") == 200 })
}

func TestReloadRegisteredDuringRoundRunsNext(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	port := serveApp(t, dataDir, "app-1", "app.test")
	m, _ := newTestManager(t)
	blk := newBlocker(t, "load")
	m.hook = blk.hook
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())

	blk.armed.Store(true)
	go m.Apply(ingressOn())
	blk.waitEntered(t) // this round read the disk before the change below
	writeApp(t, dataDir, "app-1", appRouting("app2.test", port))
	registerDomain(t, dataDir, "app2.test", model.DomainTLSOff)
	before := m.roundCount()
	got := make(chan []string, 1)
	go func() { got <- m.Reload(ctx) }()
	waitFor(t, "the reload to register", func() bool { return m.waiting() == 1 })
	blk.open()
	select {
	case w := <-got:
		if len(w) != 0 {
			t.Fatalf("reload = %v", w)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the reload never returned")
	}
	if n := m.roundCount(); n != before+1 {
		t.Fatalf("rounds: %d, then %d", before, n)
	}
	if got := getOnce(httpPort, "app2.test", "/"); got != 200 {
		t.Fatalf("the change registered during the round: %d", got)
	}
}

func TestReloadsCoalesce(t *testing.T) {
	dataDir, _, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "app.test")
	m, _ := newTestManager(t)
	blk := newBlocker(t, "load")
	m.hook = blk.hook
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())

	blk.armed.Store(true)
	go m.Apply(ingressOn())
	blk.waitEntered(t)
	before := m.roundCount()
	done := make(chan []string, 20)
	for range 20 {
		go func() { done <- m.Reload(ctx) }()
	}
	waitFor(t, "20 reloads to register", func() bool { return m.waiting() == 20 })
	blk.open()
	for range 20 {
		if w := <-done; len(w) != 0 {
			t.Fatalf("reload = %v", w)
		}
	}
	if n := m.roundCount(); n != before+1 {
		t.Fatalf("20 reloads took %d rounds, want 1", n-before)
	}
}

func TestReloadTimeoutsLeaveNoWaiters(t *testing.T) {
	dataDir, _, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "app.test")
	m, _ := newTestManager(t)
	blk := newBlocker(t, "load")
	m.hook = blk.hook
	m.reloadWait = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())

	blk.armed.Store(true)
	go m.Apply(ingressOn())
	blk.waitEntered(t)
	before := m.roundCount()
	for range 5 {
		if w := m.Reload(ctx); len(w) != 1 || w[0] != busyText {
			t.Fatalf("reload = %v", w)
		}
	}
	gone, stop := context.WithCancel(ctx)
	stop()
	if w := m.Reload(gone); len(w) != 1 || w[0] != "The proxy reload was not waited for; the change still applies." {
		t.Fatalf("reload with an ended context = %v", w)
	}
	if n := m.waiting(); n != 0 {
		t.Fatalf("%d waiters left", n)
	}
	blk.open()
	// The work they registered still runs, once.
	waitFor(t, "the registered reload", func() bool { return m.roundCount() == before+1 })
	time.Sleep(100 * time.Millisecond)
	if n := m.roundCount(); n != before+1 {
		t.Fatalf("rounds after: %d", n-before)
	}
}

func TestStopClosesConnections(t *testing.T) {
	dataDir, httpPort, httpsPort := testEnv(t)
	slowStarted := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			rw.Flush()
			io.Copy(conn, rw) // echo until either side closes
			return
		}
		close(slowStarted)
		time.Sleep(time.Second)
		fmt.Fprint(w, "done")
	}))
	defer up.Close()
	upPort := up.Listener.Addr().(*net.TCPAddr).Port
	writeApp(t, dataDir, "app-1", appRouting("app.test", upPort))
	registerDomain(t, dataDir, "app.test", model.DomainTLSOff)
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())

	ws, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", httpPort))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	fmt.Fprint(ws, "GET /ws HTTP/1.1\r\nHost: app.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	br := bufio.NewReader(ws)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	fmt.Fprint(ws, "ping")
	echo := make([]byte, 4)
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(br, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("echo: %q %v", echo, err)
	}

	slow := make(chan string, 1)
	go func() {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/slow", httpPort), nil)
		req.Host = "app.test"
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err != nil {
			slow <- "error: " + err.Error()
			return
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		slow <- string(body)
	}()
	<-slowStarted

	m.Apply(ingressOff())
	if listening(httpPort) || listening(httpsPort) {
		t.Fatal("a port still accepts after off")
	}
	// Caddy may send a close frame first; then the connection ends.
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, br); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("the WebSocket stayed open")
	}
	select {
	case got := <-slow:
		if got != "done" {
			t.Fatalf("the response in progress: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the response in progress never finished")
	}
}

func TestNothingStartsAfterShutdown(t *testing.T) {
	t.Run("apply queued before the cancel", func(t *testing.T) {
		_, httpPort, _ := testEnv(t)
		m, _ := newTestManager(t)
		loads := countLoads(m)
		blk := newBlocker(t, "round")
		m.hook = blk.hook
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m.Start(ctx, ingressOff())

		blk.armed.Store(true)
		first := make(chan struct{})
		go func() { m.Apply(ingressOff()); close(first) }()
		blk.waitEntered(t)
		rounds := m.roundCount()
		queued := make(chan struct{})
		go func() { m.Apply(ingressOn()); close(queued) }()
		waitFor(t, "the apply to register", func() bool { return m.waiting() == 1 })
		cancel()
		blk.open()
		for _, ch := range []chan struct{}{first, queued} {
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Fatal("an apply never returned")
			}
		}
		m.Stop()
		if loads.Load() != 0 || m.Enabled() || listening(httpPort) {
			t.Fatal("the proxy started after the shutdown")
		}
		if n := m.roundCount(); n != rounds {
			t.Fatalf("a round was taken after the shutdown: %d, then %d", rounds, n)
		}
		began := time.Now()
		m.Apply(ingressOn())
		if m.Reload(context.Background()) != nil || time.Since(began) > time.Second {
			t.Fatal("a closed manager did not return at once")
		}
	})
	t.Run("cancel while a configuration is built", func(t *testing.T) {
		_, httpPort, _ := testEnv(t)
		m, _ := newTestManager(t)
		loads := countLoads(m)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m.hook = func(stage string) {
			if stage == "load" {
				cancel()
			}
		}
		m.Start(ctx, ingressOff())
		m.Apply(ingressOn())
		m.Stop()
		if loads.Load() != 0 || m.Enabled() || listening(httpPort) {
			t.Fatal("the proxy started after the shutdown")
		}
	})
}

func TestApplyOffWaitsForThePortsToClose(t *testing.T) {
	_, httpPort, _ := testEnv(t)
	m, _ := newTestManager(t)
	// Caddy's stop returns before its listeners are closed; this one's
	// listener closes 300 ms after the stop.
	var l net.Listener
	m.load = func([]byte, bool) error {
		var err error
		l, err = net.Listen("tcp", fmt.Sprintf(":%d", httpPort))
		return err
	}
	m.stop = func() error {
		go func(l net.Listener) {
			time.Sleep(300 * time.Millisecond)
			l.Close()
		}(l)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if !m.Enabled() || !listening(httpPort) {
		t.Fatal("not running")
	}
	m.Apply(ingressOff())
	if listening(httpPort) {
		t.Fatal("the port still accepts once ingress is off")
	}
}

func TestLifetimeEndStopsTheProxy(t *testing.T) {
	dataDir, httpPort, httpsPort := testEnv(t)
	registerDomain(t, dataDir, "*.test", model.DomainTLSOff)
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx, ingressOn())
	if !m.Enabled() {
		t.Fatal("not running")
	}
	cancel()
	m.Stop()
	if m.Enabled() || listening(httpPort) || listening(httpsPort) {
		t.Fatal("the proxy outlived the agent's lifetime")
	}
}

func TestReloadWhileOffTakesNoRound(t *testing.T) {
	testEnv(t)
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOff())
	before := m.roundCount()
	for range 5 {
		if w := m.Reload(ctx); w != nil {
			t.Fatalf("reload while off = %v", w)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := m.roundCount(); n != before || m.waiting() != 0 {
		t.Fatalf("rounds %d then %d, waiters %d", before, n, m.waiting())
	}
}

func TestOldManagerStopLeavesNewOneRunning(t *testing.T) {
	dataDir, _, _ := testEnv(t)
	registerDomain(t, dataDir, "*.test", model.DomainTLSOff)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old, _ := newTestManager(t)
	old.Start(ctx, ingressOn())
	if !old.Enabled() {
		t.Fatal("the old manager did not start")
	}
	httpPort := freePort(t)
	t.Setenv("INGRESS_HTTP_PORT", fmt.Sprint(httpPort))
	t.Setenv("INGRESS_HTTPS_PORT", fmt.Sprint(freePort(t)))
	fresh, _ := newTestManager(t)
	fresh.Start(ctx, ingressOn())
	if !fresh.Enabled() {
		t.Fatal("the new manager did not start")
	}
	old.Stop()
	if got := getOnce(httpPort, "x.test", "/"); got != http.StatusNotFound || !fresh.Enabled() {
		t.Fatalf("the old manager's stop stopped the new one: %d", got)
	}
}

func TestManagerRespectsDisableSwitch(t *testing.T) {
	// A free port proves the switch, not a bind failure, is what stops caddy:
	// were it ignored, the manager would come up enabled here.
	_, httpPort, _ := testEnv(t)
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOff())
	if m.Enabled() || listening(httpPort) {
		t.Fatal("ingress off but the manager runs")
	}
}

func TestManagerReportsInvalidPortVariables(t *testing.T) {
	testEnv(t)
	t.Setenv("INGRESS_HTTPS_PORT", "70000")
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOff())
	p, ok := boardProblem(b, "ingress.ports")
	if !ok || p.Severity != command.SeverityWarning || p.Message != "INGRESS_HTTPS_PORT isn't a port from 1 to 65535, so ingress uses port 443." {
		t.Fatalf("problem = %+v", p)
	}
	if st := m.Status(); st.HTTPSPort != 443 {
		t.Fatalf("status = %+v", st)
	}
}

func TestManagerRefusesPortCollisionWithAPI(t *testing.T) {
	_, httpPort, _ := testEnv(t)
	unsetWebPort(t)
	t.Setenv("WEB_PORT", fmt.Sprint(httpPort))
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if m.Enabled() {
		t.Fatal("ingress started on the API's port")
	}
	p, ok := boardProblem(b, "ingress.running")
	want := fmt.Sprintf("Ingress isn't running: INGRESS_HTTP_PORT (%d) is also the API's port (WEB_PORT); the proxy and the API need different ports.", httpPort)
	if !ok || p.Message != want {
		t.Fatalf("problem = %+v", p)
	}

	// With the web UI off there is no port to share.
	t.Setenv("WEB_PORT", "0")
	m.Apply(ingressOn())
	if !m.Enabled() {
		t.Fatal("ingress refused to start with the web port off")
	}
	if _, ok := boardProblem(b, "ingress.running"); ok {
		t.Fatal("the problem stayed")
	}
}

func TestPortClash(t *testing.T) {
	for _, tt := range []struct {
		name, mode, webPort, httpPort string
		clash                         bool
	}{
		{name: "default web port", mode: "standalone", httpPort: "8080", clash: true},
		{name: "web UI off", mode: "standalone", webPort: "0", httpPort: "8080"},
		{name: "distributed", mode: "distributed", httpPort: "8080"},
		// A connected server's local UI has a default of its own.
		{name: "connected, a standalone's web port", mode: "connected", httpPort: "8080"},
		{name: "connected, default web port", mode: "connected", httpPort: "7443", clash: true},
		{name: "connected, web UI off", mode: "connected", webPort: "0", httpPort: "7443"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unsetWebPort(t)
			if tt.webPort != "" {
				t.Setenv("WEB_PORT", tt.webPort)
			}
			t.Setenv("INGRESS_HTTP_PORT", tt.httpPort)
			t.Setenv("INGRESS_HTTPS_PORT", "8443")
			m := NewManager(config.NewServerConfig(tt.mode), agentsettings.NewBoard(testLog()), testLog())
			if got := m.portClash(); (got != "") != tt.clash {
				t.Fatalf("portClash() = %q, want a clash: %v", got, tt.clash)
			}
		})
	}
}

// TestManagerServesUploadedCertificateAndCatchAll runs real Caddy with a
// certificate-mode wildcard and an off-mode wildcard: HTTPS for any host
// under the wildcard presents the uploaded certificate (no ACME involved),
// and hosts no app claims answer the catch-all 404 on both servers.
func TestManagerServesUploadedCertificateAndCatchAll(t *testing.T) {
	dataDir, httpPort, httpsPort := testEnv(t)

	cert, key := certtest.Issue(t, time.Now().Add(90*24*time.Hour), "*.cert.test")
	store := domains.NewStore(filepath.Join(dataDir, "domains"))
	if _, err := store.Put("*.cert.test", model.DomainTLSCertificate, cert, key); err != nil {
		t.Fatal(err)
	}
	registerDomain(t, dataDir, "*.tunnel.test", model.DomainTLSOff)

	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if m.Start(ctx, ingressOn()); !m.Enabled() {
		t.Fatal("not running")
	}

	// Off mode: plain HTTP, unknown host under the wildcard is a clean 404.
	resp := getVia(t, httpPort, "nope.tunnel.test", "/")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "no app is served on this hostname") {
		t.Fatalf("off catch-all: %d %q", resp.StatusCode, body)
	}

	// Certificate mode: the TLS handshake presents the uploaded leaf.
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		ServerName:         "nope.cert.test",
		InsecureSkipVerify: true, // the test CA is not in the system pool; the leaf is checked below
	}}}
	req, _ := http.NewRequest("GET", fmt.Sprintf("https://127.0.0.1:%d/", httpsPort), nil)
	req.Host = "nope.cert.test"
	var tlsResp *http.Response
	var err error
	for i := 0; i < 50; i++ {
		if tlsResp, err = client.Do(req); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("https via caddy: %v", err)
	}
	defer tlsResp.Body.Close()
	leaf := tlsResp.TLS.PeerCertificates[0]
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != "*.cert.test" || leaf.Issuer.CommonName != certtest.Issuer {
		t.Fatalf("served certificate = %v issued by %q", leaf.DNSNames, leaf.Issuer.CommonName)
	}
	if tlsResp.StatusCode != http.StatusNotFound {
		t.Fatalf("certificate catch-all: %d", tlsResp.StatusCode)
	}
}

// TestManagerSurvivesADamagedCertificate runs real Caddy with one
// certificate registration whose key was truncated (a power cut mid-write):
// that registration is skipped, while an off-mode host and another
// certificate registration keep serving — Caddy refuses its whole TLS app
// when one loaded pair is damaged, which took the ingress down.
func TestManagerSurvivesADamagedCertificate(t *testing.T) {
	dataDir, httpPort, httpsPort := testEnv(t)

	store := domains.NewStore(filepath.Join(dataDir, "domains"))
	future := time.Now().Add(90 * 24 * time.Hour)
	for _, name := range []string{"*.good.test", "*.broken.test"} {
		cert, key := certtest.Issue(t, future, name)
		reg, err := store.Put(name, model.DomainTLSCertificate, cert, key)
		if err != nil {
			t.Fatal(err)
		}
		if name == "*.broken.test" {
			if err := os.Truncate(reg.KeyFile, 17); err != nil {
				t.Fatal(err)
			}
		}
	}
	registerDomain(t, dataDir, "*.tunnel.test", model.DomainTLSOff)

	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if m.Start(ctx, ingressOn()); !m.Enabled() {
		t.Fatal("not running")
	}

	resp := getVia(t, httpPort, "x.tunnel.test", "/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("off host: %d", resp.StatusCode)
	}

	handshake := func(serverName string) (*tls.ConnectionState, error) {
		var conn *tls.Conn
		var err error
		for i := 0; i < 50; i++ {
			conn, err = tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", fmt.Sprintf("127.0.0.1:%d", httpsPort), &tls.Config{
				ServerName:         serverName,
				InsecureSkipVerify: true, // the test CA is not in the system pool; the leaf is checked below
			})
			if err == nil {
				defer conn.Close()
				st := conn.ConnectionState()
				return &st, nil
			}
			var opErr *net.OpError
			if !errors.As(err, &opErr) || opErr.Op != "dial" {
				return nil, err // the server answered: a TLS failure, not a startup race
			}
			time.Sleep(100 * time.Millisecond)
		}
		return nil, err
	}
	st, err := handshake("x.good.test")
	if err != nil {
		t.Fatalf("good certificate not served: %v", err)
	}
	if leaf := st.PeerCertificates[0]; len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != "*.good.test" {
		t.Fatalf("served %v for x.good.test", leaf.DNSNames)
	}
	if st, err := handshake("x.broken.test"); err == nil {
		t.Fatalf("the damaged registration still served %v", st.PeerCertificates[0].DNSNames)
	}
	if p, ok := boardProblem(b, "ingress.reload"); !ok || p.Message != "Ingress runs without some routing because the domain *.broken.test can't be read. Add it again in Domains to replace it." {
		t.Fatalf("problem = %+v", p)
	}
	// It blocks no later reload.
	if w := m.Reload(ctx); len(w) != 1 {
		t.Fatalf("reload = %v", w)
	}
}

// unsetWebPort removes the web port under both its names for the test's
// duration (t.Setenv registers the restore, then Unsetenv makes it genuinely
// absent rather than empty).
func unsetWebPort(t *testing.T) {
	t.Helper()
	for _, name := range []string{"WEB_PORT", "API_PORT"} {
		t.Setenv(name, "")
		_ = os.Unsetenv(name)
	}
}

// damage makes a registration's file give none.
func damage(t *testing.T, dataDir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dataDir, "domains", name+".json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestSeveralDamagedDomainsRepairOneByOne: two loaded registrations damaged
// don't block each other's repair; the routing is kept until both read.
func TestSeveralDamagedDomainsRepairOneByOne(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "a.test")
	serveApp(t, dataDir, "app-2", "b.test")
	m, b := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	damage(t, dataDir, "a.test")
	damage(t, dataDir, "b.test")
	m.Reload(ctx)
	if p, _ := boardProblem(b, "ingress.reload"); p.Message != "Ingress kept its previous routing because the domains a.test, b.test can't be read. Add them again in Domains to replace them." {
		t.Fatalf("problem = %+v", p)
	}
	off := command.CreateDomainRequest{TLS: model.DomainTLSOff}
	off.Name = "c.test"
	if _, err := m.CreateDomain(ctx, off); !errors.Is(err, ErrDomainListUnreadable) {
		t.Fatalf("a healthy name beside damaged loaded ones = %v", err)
	}

	off.Name = "a.test"
	if _, err := m.CreateDomain(ctx, off); err != nil {
		t.Fatalf("repair a.test = %v", err)
	}
	m.Reload(ctx)
	if p, _ := boardProblem(b, "ingress.reload"); p.Message != "Ingress kept its previous routing because the domain b.test can't be read. Add it again in Domains to replace it." {
		t.Fatalf("after the first repair: %+v", p)
	}
	for _, h := range []string{"a.test", "b.test"} {
		if got := getOnce(httpPort, h, "/"); got != 200 {
			t.Fatalf("after the first repair %s: %d", h, got)
		}
	}

	off.Name = "b.test"
	if _, err := m.CreateDomain(ctx, off); err != nil {
		t.Fatalf("repair b.test = %v", err)
	}
	if w := m.Reload(ctx); len(w) != 0 {
		t.Fatalf("reload after both = %v", w)
	}
	if _, ok := boardProblem(b, "ingress.reload"); ok {
		t.Fatal("the problem stayed")
	}
	for _, h := range []string{"a.test", "b.test"} {
		if got := getOnce(httpPort, h, "/"); got != 200 {
			t.Fatalf("after both repairs %s: %d", h, got)
		}
	}
}

// TestDamagedUnloadedDomainRepairBesideLoadedOne: a damaged registration the
// running configuration doesn't have can be replaced or deleted while a
// loaded one is damaged too; a healthy name still waits.
func TestDamagedUnloadedDomainRepairBesideLoadedOne(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "a.test")
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	registerDomain(t, dataDir, "x.test", model.DomainTLSOff)
	registerDomain(t, dataDir, "y.test", model.DomainTLSOff)
	damage(t, dataDir, "x.test")
	damage(t, dataDir, "y.test")
	damage(t, dataDir, "a.test")

	if _, err := m.CreateDomain(ctx, command.CreateDomainRequest{Name: "c.test", TLS: model.DomainTLSOff}); !errors.Is(err, ErrDomainListUnreadable) {
		t.Fatalf("a healthy name = %v", err)
	}
	if err := m.DeleteDomain(ctx, "c.test"); !errors.Is(err, ErrDomainListUnreadable) {
		t.Fatalf("delete a healthy name = %v", err)
	}
	if _, err := m.CreateDomain(ctx, command.CreateDomainRequest{Name: "x.test", TLS: model.DomainTLSOff}); err != nil {
		t.Fatalf("replace the unloaded damaged one = %v", err)
	}
	if err := m.DeleteDomain(ctx, "y.test"); err != nil {
		t.Fatalf("delete the unloaded damaged one = %v", err)
	}
	m.Reload(ctx)
	if got := getOnce(httpPort, "a.test", "/"); got != 200 {
		t.Fatalf("the loaded damaged one lost its route: %d", got)
	}
}

// unmountApps makes dataDir's apps folder an empty mount point, with the
// first mark saying that there are apps; the returned func brings it back.
func unmountApps(t *testing.T, dataDir string) (mount func()) {
	t.Helper()
	certs := t.TempDir()
	t.Setenv("HUB_CERT_DIR", certs)
	if err := os.WriteFile(filepath.Join(certs, "apps-folder.mark"), []byte("id"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(dataDir, "apps-data")
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".away", dir); err != nil {
			t.Fatal(err)
		}
	}
}

// An apps folder that reads as empty because its disk is not mounted keeps
// the sites, like a missing one.
func TestReloadKeepsRoutingWithTheAppsDiskGone(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "app.test")
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	mount := unmountApps(t, dataDir)
	if w := m.Reload(ctx); len(w) != 1 || !strings.Contains(w[0], "the apps folder is missing") {
		t.Fatalf("reload = %v", w)
	}
	if got := getOnce(httpPort, "app.test", "/"); got != 200 {
		t.Fatalf("the app lost its route: %d", got)
	}
	mount()
	if w := m.Reload(ctx); len(w) != 0 {
		t.Fatalf("reload with the disk back = %v", w)
	}
}

// A start without the apps' disk serves no app, seeds no domain list for good
// and removes no domain; a reload with the disk back serves the apps.
func TestStartWithTheAppsDiskGone(t *testing.T) {
	dataDir, httpPort, _ := testEnv(t)
	serveApp(t, dataDir, "app-1", "app.test")
	list := filepath.Join(dataDir, "domains")
	if err := os.Rename(list, list+".away"); err != nil {
		t.Fatal(err)
	}
	mount := unmountApps(t, dataDir)
	m, _ := newTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if _, err := os.Stat(list); !os.IsNotExist(err) {
		t.Fatalf("a domain list was seeded from no apps: %v", err)
	}
	if err := os.Rename(list+".away", list); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteDomain(ctx, "app.test"); !errors.Is(err, ErrDomainListUnreadable) {
		t.Fatalf("delete domain: %v", err)
	}
	mount()
	if w := m.Reload(ctx); len(w) != 0 {
		t.Fatalf("reload = %v", w)
	}
	if got := getOnce(httpPort, "app.test", "/"); got != 200 {
		t.Fatalf("the app is not served: %d", got)
	}
}
