package caddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/ingress/domains"

	caddy "github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyevents"
)

func init() {
	caddy.RegisterModule(&certTestApp{})
}

// certTestApp is a Caddy app for tests: while it is provisioned it emits
// certificate events through the events app (after the certificates app
// subscribed), and with Fail its start fails the whole load.
type certTestApp struct {
	Emit []certTestEvent `json:"emit,omitempty"`
	Fail bool            `json:"fail,omitempty"`
}

type certTestEvent struct {
	Name  string `json:"name"`
	Host  string `json:"host"`
	Error string `json:"error,omitempty"`
}

func (*certTestApp) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "winterflow_cert_test", New: func() caddy.Module { return new(certTestApp) }}
}

// certTestHook, when set, is called at the end of the test app's
// Provision with a function that emits through the new configuration's
// events app.
var certTestHook func(emit func(name string, data map[string]any))

func (a *certTestApp) Provision(ctx caddy.Context) error {
	if _, err := ctx.App(certsAppID); err != nil {
		return err
	}
	ev, err := ctx.App("events")
	if err != nil {
		return err
	}
	emit := func(name string, data map[string]any) { ev.(*caddyevents.App).Emit(ctx, name, data) }
	for _, e := range a.Emit {
		emit(e.Name, certData(e.Host, e.Error))
	}
	if certTestHook != nil {
		certTestHook(emit)
	}
	return nil
}

func (a *certTestApp) Start() error {
	if a.Fail {
		return errors.New("refused by the test")
	}
	return nil
}

func (a *certTestApp) Stop() error { return nil }

// certData is an event's data as CertMagic sends it; errText "" for a
// certificate obtained.
func certData(host, errText string) map[string]any {
	d := map[string]any{"identifier": host, "renewal": false}
	if errText != "" {
		d["error"] = errors.New(errText)
	}
	return d
}

const (
	autoHost  = "auto.example.com"
	autoHost2 = "auto2.example.com"
)

// autoApp routes the hosts with automatic certificates.
func autoApp(hosts ...string) string {
	var ds []string
	for _, h := range hosts {
		ds = append(ds, `{"domain":"`+h+`","upstream_port":1,"ssl":true}`)
	}
	return `{"name":"t","ingress":{"domains":[` + strings.Join(ds, ",") + `]}}`
}

// certEnv serves an app on autoHost and autoHost2, hosts that get their
// certificates automatically, and returns the manager. Its loads manage no
// certificate and name a certificate authority nobody listens at, so none
// is ever asked; extra, when it answers a value, is added to the
// configuration as the test app.
func certEnv(t *testing.T) (*Manager, *agentsettings.Board, string, *func() map[string]any) {
	t.Helper()
	dataDir, _, _ := testEnv(t)
	writeApp(t, dataDir, "app-1", autoApp(autoHost, autoHost2))
	registerDomain(t, dataDir, autoHost, model.DomainTLSAuto)
	registerDomain(t, dataDir, autoHost2, model.DomainTLSAuto)
	m, b := newTestManager(t)
	extra := func() map[string]any { return nil }
	certTestLoads(m, &extra)
	t.Cleanup(func() {
		// No certificate was managed: CertMagic made no account, certificate
		// or issue lock (only its storage cleaner's lock).
		for _, dir := range []string{"acme", "certificates"} {
			if _, err := os.Stat(filepath.Join(dataDir, "caddy", dir)); err == nil {
				t.Errorf("certificate storage has %s", dir)
			}
		}
		locks, _ := os.ReadDir(filepath.Join(dataDir, "caddy", "locks"))
		for _, l := range locks {
			if !strings.HasPrefix(l.Name(), "storage_clean") {
				t.Errorf("certificate storage has the lock %s", l.Name())
			}
		}
	})
	return m, b, dataDir, &extra
}

// certTestLoads makes m's loads manage no certificate and name a
// certificate authority nobody listens at; *extra, when it answers a value,
// is added to the configuration as the test app.
func certTestLoads(m *Manager, extra *func() map[string]any) {
	m.load = func(cfg []byte, force bool) error {
		var c map[string]any
		if err := json.Unmarshal(cfg, &c); err != nil {
			return err
		}
		apps := c["apps"].(map[string]any)
		srv := apps["http"].(map[string]any)["servers"].(map[string]any)["https"].(map[string]any)
		srv["automatic_https"] = map[string]any{"disable_certificates": true}
		if tlsApp, ok := apps["tls"].(map[string]any); ok {
			if auto, ok := tlsApp["automation"].(map[string]any); ok {
				for _, p := range auto["policies"].([]any) {
					for _, is := range p.(map[string]any)["issuers"].([]any) {
						is.(map[string]any)["ca"] = "https://127.0.0.1:1/directory"
					}
				}
			}
		}
		if app := (*extra)(); app != nil {
			apps["winterflow_cert_test"] = app
		}
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		return caddy.Load(raw, force)
	}
}

// activeWatcher is the certificates app of the running configuration.
func activeWatcher(t *testing.T, m *Manager) *certWatcher {
	t.Helper()
	m.mu.Lock()
	w := m.certs
	m.mu.Unlock()
	if w == nil || w.loader != m {
		t.Fatal("no certificates app was started by this manager")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state != watcherActive {
		t.Fatalf("the certificates app is in state %d", w.state)
	}
	return w
}

// handle calls the watcher's handler directly. Caddy stops calling an
// instance once its configuration's context is cancelled; a call after that
// only checks the handler's own rules for a closed instance.
func handle(t *testing.T, w *certWatcher, name, host, errText string) {
	t.Helper()
	if err := handleErr(w, name, host, errText); err != nil {
		t.Fatal(err)
	}
}

func handleErr(w *certWatcher, name, host, errText string) error {
	e, err := caddy.NewEvent(caddy.Context{Context: context.Background()}, name, certData(host, errText))
	if err != nil {
		return err
	}
	if err := w.Handle(context.Background(), e); err != nil {
		return fmt.Errorf("handler answered %v", err)
	}
	return nil
}

func certProblem(b *agentsettings.Board, host string) (command.Problem, bool) {
	return boardProblem(b, "ingress.cert."+host)
}

func TestCertEventsReachBoard(t *testing.T) {
	m, b, _, _ := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	if !m.Enabled() {
		t.Fatal("ingress not running")
	}
	w := activeWatcher(t, m)
	w.events.Emit(w.ctx, "cert_failed", certData(autoHost, "urn:ietf:params:acme:error:invalidContact: contact email has a forbidden domain\nsee https://letsencrypt.org/docs/"))
	p, ok := certProblem(b, autoHost)
	want := command.Problem{
		ID: "ingress.cert." + autoHost, Section: "ingress", Severity: command.SeverityError,
		Message: "No certificate for " + autoHost + ": urn:ietf:params:acme:error:invalidContact: contact email has a forbidden domain see.",
	}
	if !ok || p != want {
		t.Fatalf("problem = %+v, %v; want %+v", p, ok, want)
	}
	w.events.Emit(w.ctx, "cert_obtained", certData(autoHost, ""))
	if _, ok := certProblem(b, autoHost); ok {
		t.Fatal("the certificate arrived but the problem stayed")
	}

	// A renewal that failed: the old certificate still serves.
	renewal := certData(autoHost, "rate limited")
	renewal["renewal"] = true
	w.events.Emit(w.ctx, "cert_failed", renewal)
	p, ok = certProblem(b, autoHost)
	want.Message = "The certificate for " + autoHost + " could not be renewed: rate limited."
	if !ok || p != want {
		t.Fatalf("problem = %+v, %v; want %+v", p, ok, want)
	}
}

func TestCandidateFailureDroppedAfterOthersSuccess(t *testing.T) {
	m, b, _, extra := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	running := activeWatcher(t, m)

	// While the new configuration loads, its attempt for autoHost fails and
	// then the running one obtains it; for autoHost2 the running one obtains
	// it first and the new one's attempt fails after.
	certTestHook = func(emit func(string, map[string]any)) {
		emit("cert_failed", certData(autoHost, "refused"))
		handle(t, running, "cert_obtained", autoHost, "")
		handle(t, running, "cert_obtained", autoHost2, "")
		emit("cert_failed", certData(autoHost2, "refused"))
	}
	t.Cleanup(func() { certTestHook = nil })
	*extra = func() map[string]any { return map[string]any{} }
	s := ingressOn()
	s.RateLimitRPS = 7
	m.Apply(s)
	certTestHook = nil
	if activeWatcher(t, m) == running {
		t.Fatal("the configuration was not replaced")
	}
	if p, ok := certProblem(b, autoHost); ok {
		t.Fatalf("a failure before the certificate arrived = %+v", p)
	}
	if _, ok := certProblem(b, autoHost2); !ok {
		t.Fatal("a failure after the certificate arrived was dropped")
	}
}

func TestCertProblemDropsWithHost(t *testing.T) {
	m, b, dataDir, _ := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	handle(t, activeWatcher(t, m), "cert_failed", autoHost, "refused")
	if _, ok := certProblem(b, autoHost); !ok {
		t.Fatal("no problem for the failure")
	}
	// The app now serves its host without an automatic certificate.
	writeApp(t, dataDir, "app-1", `{"name":"t","ingress":{"domains":[{"domain":"other.test","upstream_port":1,"ssl":false}]}}`)
	registerDomain(t, dataDir, "other.test", model.DomainTLSOff)
	if w := m.Reload(ctx); len(w) != 0 {
		t.Fatalf("reload = %v", w)
	}
	if _, ok := certProblem(b, autoHost); ok {
		t.Fatal("the problem stayed after its host stopped getting a certificate")
	}
}

func TestCertProblemsClearWhenOff(t *testing.T) {
	m, b, _, _ := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	w := activeWatcher(t, m)
	handle(t, w, "cert_failed", autoHost, "refused")
	m.Apply(ingressOff())
	if _, ok := certProblem(b, autoHost); ok {
		t.Fatal("the problem stayed after ingress was turned off")
	}
	handle(t, w, "cert_failed", autoHost, "refused")
	if _, ok := certProblem(b, autoHost); ok {
		t.Fatal("a configuration that was turned off reported a failure")
	}
}

func TestCertProblemsStayWithTheirManager(t *testing.T) {
	first, b1, _, extra := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first.Start(ctx, ingressOn())
	w1 := activeWatcher(t, first)
	handle(t, w1, "cert_failed", autoHost, "refused")

	t.Setenv("INGRESS_HTTP_PORT", fmt.Sprint(freePort(t)))
	t.Setenv("INGRESS_HTTPS_PORT", fmt.Sprint(freePort(t)))
	second, b2 := newTestManager(t)
	certTestLoads(second, extra)
	second.Start(ctx, ingressOn())
	w2 := activeWatcher(t, second)
	handle(t, w2, "cert_failed", autoHost2, "refused")
	if _, ok := certProblem(b2, autoHost2); !ok {
		t.Fatal("the running manager's failure was dropped")
	}
	if _, ok := certProblem(b1, autoHost2); ok {
		t.Fatal("the replaced manager got the running one's failure")
	}
	if _, ok := certProblem(b2, autoHost); ok {
		t.Fatal("the running manager got the replaced one's problem")
	}

	// The replaced manager's configuration reports nothing more.
	handle(t, w1, "cert_failed", autoHost2, "refused")
	if _, ok := certProblem(b1, autoHost2); ok {
		t.Fatal("a replaced configuration reported a failure")
	}
	first.Stop()
	if _, ok := certProblem(b1, autoHost); ok {
		t.Fatal("the stopped manager kept its problem")
	}
	if _, ok := certProblem(b2, autoHost2); !ok || !second.Enabled() {
		t.Fatal("the stopped manager cleared the running one's problem")
	}
}

func TestOldCertHandlerCannotReopen(t *testing.T) {
	m, b, dataDir, extra := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	old := activeWatcher(t, m)

	// Its host goes: the configuration has no certificates app any more.
	writeApp(t, dataDir, "app-1", `{"name":"t","ingress":{"domains":[{"domain":"other.test","upstream_port":1,"ssl":false}]}}`)
	registerDomain(t, dataDir, "other.test", model.DomainTLSOff)
	m.Reload(ctx)
	handle(t, old, "cert_failed", autoHost, "refused")
	if _, ok := certProblem(b, autoHost); ok {
		t.Fatal("a configuration without the host reported its failure")
	}

	// Off, then on again with the host: a new configuration replaced it.
	m.Apply(ingressOff())
	writeApp(t, dataDir, "app-1", autoApp(autoHost))
	m.Apply(ingressOn())
	running := activeWatcher(t, m)
	if running == old {
		t.Fatal("the configuration was not replaced")
	}
	handle(t, old, "cert_failed", autoHost, "refused")
	if _, ok := certProblem(b, autoHost); ok {
		t.Fatal("a replaced configuration reported a failure")
	}

	// A reload that fails leaves the running configuration, which still
	// counts.
	*extra = func() map[string]any { return map[string]any{"fail": true} }
	s := ingressOn()
	s.RateLimitRPS = 7
	m.Apply(s)
	if _, ok := boardProblem(b, problemReload); !ok {
		t.Fatal("the reload did not fail")
	}
	handle(t, running, "cert_failed", autoHost, "refused")
	if _, ok := certProblem(b, autoHost); !ok {
		t.Fatal("the running configuration's failure was dropped")
	}
	handle(t, old, "cert_obtained", autoHost, "")
	if _, ok := certProblem(b, autoHost); ok {
		t.Fatal("a certificate obtained did not count")
	}
}

func TestLateCertSuccessClears(t *testing.T) {
	m, b, _, _ := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	old := activeWatcher(t, m)
	handle(t, old, "cert_failed", autoHost, "refused")
	s := ingressOn()
	s.RateLimitRPS = 7
	m.Apply(s)
	if activeWatcher(t, m) == old {
		t.Fatal("the configuration was not replaced")
	}
	if _, ok := certProblem(b, autoHost); !ok {
		t.Fatal("the problem went with the configuration although the host stayed")
	}
	// Caddy no longer calls the replaced instance; this checks that its
	// handler counts a success whatever its state.
	handle(t, old, "cert_obtained", autoHost, "")
	if _, ok := certProblem(b, autoHost); ok {
		t.Fatal("a closed instance's success did not clear the problem")
	}
}

func TestFailedCandidateStaysUnheard(t *testing.T) {
	m, b, _, extra := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	*extra = func() map[string]any {
		return map[string]any{"fail": true, "emit": []certTestEvent{{Name: "cert_failed", Host: autoHost, Error: "refused"}}}
	}
	s := ingressOn()
	s.RateLimitRPS = 7
	m.Apply(s)
	if _, ok := boardProblem(b, problemReload); !ok {
		t.Fatal("the reload did not fail")
	}
	if p, ok := certProblem(b, autoHost); ok {
		t.Fatalf("a configuration that never ran reported %+v", p)
	}
	running := activeWatcher(t, m)

	// The running settings again: Caddy skips the unchanged configuration,
	// which stays the one that reports.
	*extra = func() map[string]any { return nil }
	m.Apply(ingressOn())
	if p, ok := certProblem(b, autoHost); ok {
		t.Fatalf("a configuration that never ran reported %+v", p)
	}
	if activeWatcher(t, m) != running {
		t.Fatal("the running configuration was replaced")
	}
	handle(t, running, "cert_failed", autoHost, "refused")
	if _, ok := certProblem(b, autoHost); !ok {
		t.Fatal("the running configuration's failure was dropped")
	}

	// Nor later, once a new load succeeds.
	s.RateLimitRPS = 8
	*extra = func() map[string]any {
		return map[string]any{"emit": []certTestEvent{{Name: "cert_obtained", Host: autoHost}}}
	}
	m.Apply(s)
	if p, ok := certProblem(b, autoHost); ok {
		t.Fatalf("problem = %+v", p)
	}
}

func TestCandidateEventsCountOnceActive(t *testing.T) {
	m, b, _, extra := certEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	*extra = func() map[string]any {
		return map[string]any{"emit": []certTestEvent{
			{Name: "cert_failed", Host: autoHost, Error: "first"},
			{Name: "cert_failed", Host: autoHost, Error: "second"},
			{Name: "cert_failed", Host: autoHost2, Error: "refused"},
			{Name: "cert_obtained", Host: autoHost2},
		}}
	}
	m.Start(ctx, ingressOn())
	p, ok := certProblem(b, autoHost)
	if !ok || p.Message != "No certificate for "+autoHost+": second." {
		t.Fatalf("problem = %+v, %v", p, ok)
	}
	if p, ok := certProblem(b, autoHost2); ok {
		t.Fatalf("a failure its success followed = %+v", p)
	}
}

func TestCertHandlerTakesNoManagerLock(t *testing.T) {
	m, b, _, _ := certEnv(t)
	blk := newBlocker(t, "load")
	m.hook = blk.hook
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx, ingressOn())
	w := activeWatcher(t, m)

	blk.armed.Store(true)
	go m.Apply(ingressOn())
	blk.waitEntered(t)
	m.mu.Lock()
	caddyMu.Lock()
	done := make(chan struct{})
	var herr error
	go func() {
		herr = handleErr(w, "cert_failed", autoHost, "refused")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("the handler waited for the manager")
	}
	caddyMu.Unlock()
	m.mu.Unlock()
	blk.open()
	<-done
	if herr != nil {
		t.Fatal(herr)
	}
	if _, ok := certProblem(b, autoHost); !ok {
		t.Fatal("no problem for the failure")
	}
}

func TestConfigHasCertsAppOnlyWithACME(t *testing.T) {
	has := func(apps []AppIngress, regs []domains.Registration) bool {
		t.Helper()
		raw, _, err := BuildConfig(apps, regs, Options{})
		if err != nil {
			t.Fatal(err)
		}
		var c struct {
			Apps map[string]json.RawMessage `json:"apps"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		_, ok := c.Apps["winterflow_certs"]
		return ok
	}
	app := func(host string, ssl bool) []AppIngress {
		return []AppIngress{{AppID: "a", Ingress: model.Ingress{Domains: []model.IngressDomain{{Domain: host, UpstreamPort: 8080, SSL: ssl}}}}}
	}
	if !has(app("a.example.com", true), []domains.Registration{{Name: "a.example.com", TLS: model.DomainTLSAuto}}) {
		t.Fatal("an automatic certificate without the certificates app")
	}
	if has(app("a.example.com", false), []domains.Registration{{Name: "a.example.com", TLS: model.DomainTLSOff}}) {
		t.Fatal("the certificates app without an automatic certificate")
	}
	if has(nil, []domains.Registration{{Name: "*.example.com", TLS: model.DomainTLSAuto}}) {
		t.Fatal("the certificates app for a registration no app uses")
	}
}

func TestCertFailureText(t *testing.T) {
	const host = "wfcheck.example.com"
	for _, tc := range []struct{ name, reason, want string }{
		{
			name: "live text",
			reason: "[wfcheck.example.com] creating new order: attempt 1: HTTP 400 urn:ietf:params:acme:error:rejectedIdentifier - " +
				`Error creating new order :: Cannot issue for "wfcheck.example.com": The ACME server refuses to issue a certificate ` +
				"for this domain name, because it is forbidden by policy (ca=https://acme-v02.api.letsencrypt.org/directory)",
			want: "creating new order: HTTP 400 urn:ietf:params:acme:error:rejectedIdentifier - " +
				`Error creating new order :: Cannot issue for "wfcheck.example.com": The ACME server refuses to issue a certificate ` +
				"for this domain name, because it is forbidden by policy.",
		},
		{
			name:   "none of the parts",
			reason: "contact email has a forbidden domain [see docs]: attempts exhausted (rate limited)",
			want:   "contact email has a forbidden domain [see docs]: attempts exhausted (rate limited).",
		},
		{
			name: "order and CA",
			reason: "[wfcheck.example.com] solving challenges: wfcheck.example.com: no solvers available " +
				"(order=https://acme-v02.api.letsencrypt.org/acme/order/1/2) (ca=https://acme-v02.api.letsencrypt.org/directory)",
			want: "solving challenges: wfcheck.example.com: no solvers available.",
		},
		{
			name:   "another attempt",
			reason: "[wfcheck.example.com] creating new order: attempt 12: rate limited (ca=https://acme-staging-v02.api.letsencrypt.org/directory)",
			want:   "creating new order: rate limited.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := certFailureText(host, tc.reason); got != tc.want {
				t.Fatalf("text = %q\nwant %q", got, tc.want)
			}
		})
	}
}
