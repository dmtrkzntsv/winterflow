package caddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/appsfolder"
	"winterflow/internal/infra/ingress/domains"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"

	caddy "github.com/caddyserver/caddy/v2"
	// Curated module set (NOT modules/standard): http server + static_response,
	// reverse proxy, TLS/ACME, file_system cert storage.
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"
	_ "github.com/caddyserver/caddy/v2/modules/caddytls"
	_ "github.com/caddyserver/caddy/v2/modules/caddytls/standardstek"
	_ "github.com/caddyserver/caddy/v2/modules/filestorage"
)

// caddyMu serializes every caddy.Load/caddy.Stop in this package and guards
// caddyOwner. Caddy's run state is process-global while Managers are
// per-instance, so without this one Manager's stop can race another's load —
// caddy panics (close of closed channel) when its TLS app is stopped twice
// concurrently.
var caddyMu sync.Mutex

// caddyOwner is the Manager whose configuration Caddy runs; only it stops
// Caddy. Several exist in one process only in tests.
var caddyOwner *Manager

// The problems ingress reports, all under problemSource.
const (
	problemSource = "ingress"
	// problemRunning: ingress is on but not running.
	problemRunning = "ingress.running"
	// problemReload: the previous routing was kept, or the proxy started
	// without some of it.
	problemReload = "ingress.reload"
	// problemPorts: a port variable is not a port; stays while ingress is off.
	problemPorts = "ingress.ports"
	// problemTrust: trusted_proxies trusts every address.
	problemTrust = "ingress.trusted_proxies"
)

// busyText answers a Reload that gave up waiting; its work still runs.
const busyText = "The reverse proxy is busy; the change applies as soon as it is free."

// notWaitedText answers a Reload whose caller stopped waiting; its work
// still runs.
const notWaitedText = "The proxy reload was not waited for; the change still applies."

// defaultReloadWait bounds how long Reload waits for a busy worker.
const defaultReloadWait = 30 * time.Second

// portsClosedWait bounds the wait for the ports to close after a stop, and
// for the replaced configuration's listeners to close after a reload.
const portsClosedWait = 5 * time.Second

// Manager owns the embedded Caddy instance. One worker goroutine, started by
// Start for the agent's lifetime, is the only caller of caddy.Load and
// caddy.Stop: Apply (start, stop or reload with new settings) and Reload
// (the apps or domains changed) register their work and wake it, and it
// takes everything registered in one round, so several reloads become one
// and none is lost. Ingress failures degrade ingress only: they are reported
// to the board, never returned as an error.
type Manager struct {
	cfg     *config.ServerConfig
	log     *logger.Logger
	board   *agentsettings.Board
	domains *domains.Store

	// reloadWait bounds how long Reload waits for a busy worker.
	reloadWait time.Duration
	// load and stop reach Caddy. hook, when set, is called by the worker
	// with no lock held at the stages "round" (a round was taken) and
	// "load" (a configuration was built and is about to load).
	load func(cfg []byte, force bool) error
	stop func() error
	hook func(stage string)

	// wake holds at most one signal for the worker.
	wake chan struct{}
	// done is closed when the worker returns.
	done chan struct{}

	// mu guards the fields below. It is never held across a Caddy call, a
	// file read or a board call.
	mu      sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	// want is the settings asked for last; applyPending is set while an
	// Apply waits for a round, dirty while a reload does.
	want         command.IngressSettings
	applyPending bool
	dirty        bool
	waiters      []chan []string
	// applied is the settings the worker took last, running whether Caddy
	// runs this manager's configuration.
	applied command.IngressSettings
	running bool
	// hadApps: the loaded configuration has routing from apps-data.
	// loadedDomains names the registrations it was built with.
	hadApps       bool
	loadedDomains map[string]bool
	// certs is the certificates app of the loaded configuration; nil when
	// it has none.
	certs *certWatcher
	// certOK records the certificates that arrived, for every certificates
	// app this manager loads. It has its own lock.
	certOK certSuccesses
	// rounds counts the worker's rounds.
	rounds int
}

// NewManager returns a manager that reports to board. Nothing runs until
// Start.
func NewManager(cfg *config.ServerConfig, board *agentsettings.Board, log *logger.Logger) *Manager {
	return &Manager{
		cfg:        cfg,
		log:        log,
		board:      board,
		domains:    domains.NewStore(filepath.Join(cfg.GetAgentDataDir(), "domains")),
		reloadWait: defaultReloadWait,
		load:       caddy.Load,
		stop:       caddy.Stop,
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
}

func (m *Manager) options(s command.IngressSettings) Options {
	return Options{
		HTTPPort:       m.cfg.GetIngressHTTPPort(),
		HTTPSPort:      m.cfg.GetIngressHTTPSPort(),
		ACMEEmail:      s.ACMEEmail,
		StorageDir:     filepath.Join(m.cfg.GetAgentDataDir(), "caddy"),
		LogLevel:       m.cfg.GetLogLevel(),
		RateLimitRPS:   s.RateLimitRPS,
		RateLimitBurst: s.RateLimitBurst,
		TrustedProxies: s.TrustedProxies,
	}
}

// readApps reads every committed config.json under apps-data and returns
// the parsed ingress fragments. An app that can't be read is left out with
// a warning — one broken app must not stop the scan. missing is true when
// apps-data does not exist or is not the apps folder (see appsLost); err is
// set when it can't be read.
func (m *Manager) readApps() (apps []AppIngress, warnings []string, missing bool, err error) {
	folder, err := appsfolder.Read(m.cfg)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, appsfolder.ErrMissing) {
			return nil, nil, true, nil
		}
		return nil, nil, false, err
	}
	for _, e := range folder.Apps {
		appID := e.Name()
		raw, err := os.ReadFile(filepath.Join(m.cfg.GetAppsDataDir(), appID, ".winterflow", "config.json"))
		if os.IsNotExist(err) {
			continue // app without a committed config yet
		}
		var ing *model.Ingress
		if err == nil {
			ing, err = model.ParseIngress(raw)
		}
		if err != nil {
			warnings = append(warnings, "app "+appID+": unreadable config, ingress skipped: "+err.Error())
			continue
		}
		if ing == nil {
			continue
		}
		var meta struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(raw, &meta) // ParseIngress already proved it is JSON
		ports, _, err := model.ParsePorts(raw)
		if err != nil {
			warnings = append(warnings, "app "+appID+": unreadable ports, its expose targets are skipped: "+err.Error())
		}
		apps = append(apps, AppIngress{AppID: appID, Name: meta.Name, Ingress: *ing, Ports: model.HTTPPorts(ports)})
	}
	return apps, warnings, false, nil
}

// appsLost reports whether there are apps whose folder is not there (a disk
// that is not mounted), so finding none says nothing. The proxy still starts
// then, without their routes; the reload once the folder is back adds them.
func (m *Manager) appsLost() bool {
	_, err := appsfolder.Read(m.cfg)
	return errors.Is(err, appsfolder.ErrMissing)
}

// disk is one read of apps-data and the domain list.
type disk struct {
	apps     []AppIngress
	regs     []domains.Registration
	warnings []string
	// folder says why a folder can't be used: it can't be read, or it is
	// missing although the loaded configuration has routing from it.
	folder string
	// badLoaded and badOther name the registrations whose file gives none,
	// split by whether the loaded configuration has them.
	badLoaded, badOther []string
}

// refusal says why a reload must keep the previous routing: a folder, or a
// registration the loaded configuration has that no longer reads. "" when
// none.
func (d disk) refusal() string {
	if d.folder != "" {
		return d.folder + "."
	}
	return unreadableDomains(d.badLoaded)
}

// partial names the registrations left out that the loaded configuration
// doesn't have; "" when none.
func (d disk) partial() string { return unreadableDomains(d.badOther) }

// blocksChange answers whether a change of the registration name must wait:
// a folder can't be used, or name reads while a registration the loaded
// configuration has doesn't. A name that doesn't read may always be
// replaced or removed: that writes only its own files, a reload stays
// refused while another loaded one doesn't read, and with those left out
// a delete's check can only refuse more.
func (d disk) blocksChange(name string) bool {
	if d.folder != "" {
		return true
	}
	return !d.unreadable(name) && len(d.badLoaded) > 0
}

func (d disk) unreadable(name string) bool {
	return slices.Contains(d.badLoaded, name) || slices.Contains(d.badOther, name)
}

// maxNamedDomains bounds the unreadable domains a problem names.
const maxNamedDomains = 5

// unreadableDomains is the clause and what to do about them; "" for none.
func unreadableDomains(names []string) string {
	switch {
	case len(names) == 0:
		return ""
	case len(names) == 1:
		return "the domain " + names[0] + " can't be read. Add it again in Domains to replace it."
	case len(names) > maxNamedDomains:
		return "the domains " + strings.Join(names[:maxNamedDomains], ", ") + " and others can't be read. Add them again in Domains to replace them."
	default:
		return "the domains " + strings.Join(names, ", ") + " can't be read. Add them again in Domains to replace them."
	}
}

// readDisk reads the apps and the domain list. A folder that can't be read
// or is missing although the loaded configuration has routing from it, and
// a registration file that gives no registration, are reported in it; one
// app's unreadable config is only a warning.
func (m *Manager) readDisk() disk {
	var d disk
	apps, warnings, appsMissing, appsErr := m.readApps()
	regs, unreadable, domainsMissing, domainsErr := m.domains.Read()
	d.apps, d.regs, d.warnings = apps, regs, warnings
	m.mu.Lock()
	hadApps, loaded := m.hadApps, m.loadedDomains
	m.mu.Unlock()
	switch {
	case appsErr != nil:
		m.log.Warn("ingress: read apps-data", "error", appsErr)
		d.folder = "the apps folder can't be read"
	case domainsErr != nil:
		m.log.Warn("ingress: read the domain list", "error", domainsErr)
		d.folder = "the domain list can't be read"
	case appsMissing && hadApps:
		d.folder = "the apps folder is missing"
	case domainsMissing && len(loaded) > 0:
		d.folder = "the domain list is missing"
	}
	for _, n := range unreadable {
		if loaded[n] {
			d.badLoaded = append(d.badLoaded, n)
		} else {
			d.badOther = append(d.badOther, n)
		}
	}
	return d
}

// Start seeds the domain list on a first start, reports invalid port
// variables, starts the worker for ctx's lifetime and applies s. It runs
// once; later calls do nothing. It never fails: a proxy that can't start
// is reported.
func (m *Manager) Start(ctx context.Context, s command.IngressSettings) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	life, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.mu.Unlock()

	// Before the first round: an install that turns ingress on later
	// still finds its old hostnames registered.
	m.seedDomains()
	m.reportPorts()
	go m.run(life)
	m.Apply(s)
}

// Stop ends the manager's lifetime and waits for the worker, which stops
// Caddy if it runs this manager's configuration. Idempotent; nothing to do
// on a manager never started.
func (m *Manager) Stop() {
	m.mu.Lock()
	started, cancel := m.started, m.cancel
	m.mu.Unlock()
	if !started {
		return
	}
	cancel()
	<-m.done
}

// Apply makes s the ingress settings: it starts, stops or reloads the proxy
// and waits for the outcome, which goes to the board. Applying the settings
// already applied retries a start that failed. Before Start and after the
// lifetime ended it returns at once.
func (m *Manager) Apply(s command.IngressSettings) {
	s.TrustedProxies = slices.Clone(s.TrustedProxies)
	w, ok := m.register(func() bool {
		m.want = s
		m.applyPending = true
		return true
	})
	if ok {
		<-w
	}
}

// Reload rebuilds the configuration from the apps and domains on disk and
// loads it. Returned strings are warnings for the triggering command's
// response; a refused or failed reload keeps the previous routing. A busy
// proxy is waited for at most reloadWait: then it answers busyText, or
// notWaitedText when ctx ended first, and the reload runs once the proxy is
// free. With ingress off it does nothing.
func (m *Manager) Reload(ctx context.Context) []string {
	w, ok := m.register(func() bool {
		if !m.want.Enabled {
			return false
		}
		m.dirty = true
		return true
	})
	if !ok {
		return nil
	}
	t := time.NewTimer(m.reloadWait)
	defer t.Stop()
	answer := busyText
	select {
	case ws := <-w:
		return ws
	case <-t.C:
	case <-ctx.Done():
		answer = notWaitedText
	}
	m.dropWaiter(w)
	select {
	case ws := <-w: // answered meanwhile
		return ws
	default:
	}
	return []string{answer}
}

// register runs set under mu and, when it answers true, adds a waiter and
// wakes the worker. ok is false when set declined, before Start and once
// the lifetime ended.
func (m *Manager) register(set func() bool) (chan []string, bool) {
	m.mu.Lock()
	if !m.started || m.closed || !set() {
		m.mu.Unlock()
		return nil, false
	}
	w := make(chan []string, 1)
	m.waiters = append(m.waiters, w)
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return w, true
}

// dropWaiter removes w if the worker has not taken it; its work stays
// registered.
func (m *Manager) dropWaiter(w chan []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waiters = slices.DeleteFunc(m.waiters, func(x chan []string) bool { return x == w })
}

// Status answers what the ingress runs now.
func (m *Manager) Status() command.IngressStatus {
	m.mu.Lock()
	running := m.running
	m.mu.Unlock()
	return command.IngressStatus{Running: running, HTTPPort: m.cfg.GetIngressHTTPPort(), HTTPSPort: m.cfg.GetIngressHTTPSPort()}
}

// Applied answers the settings the worker took last, whether or not the
// proxy could start with them.
func (m *Manager) Applied() command.IngressSettings {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.applied
	s.TrustedProxies = slices.Clone(s.TrustedProxies)
	return s
}

// Enabled reports whether the proxy runs.
func (m *Manager) Enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// round is the work the worker takes in one step.
type round struct {
	settings command.IngressSettings
	apply    bool
	reload   bool
	waiters  []chan []string
}

// run is the worker: it owns Caddy for the manager's lifetime.
func (m *Manager) run(ctx context.Context) {
	defer close(m.done)
	for {
		select {
		case <-ctx.Done():
		case <-m.wake:
		}
		// Both may be ready, and select picks either: a wake queued before
		// the end never starts anything.
		if ctx.Err() != nil {
			m.shutdown()
			return
		}
		m.mu.Lock()
		r := round{settings: m.want, apply: m.applyPending, reload: m.dirty, waiters: m.waiters}
		m.applyPending, m.dirty, m.waiters = false, false, nil
		if !r.apply && !r.reload && len(r.waiters) == 0 {
			m.mu.Unlock()
			continue // its work was taken by the round before
		}
		m.rounds++
		m.mu.Unlock()
		m.callHook("round")
		warnings := m.do(ctx, r)
		for _, w := range r.waiters {
			w <- warnings
		}
	}
}

func (m *Manager) callHook(stage string) {
	if m.hook != nil {
		m.hook(stage)
	}
}

// shutdown ends the lifetime: nothing registers any more, Caddy stops if it
// runs this manager's configuration, and every waiter is answered.
func (m *Manager) shutdown() {
	m.mu.Lock()
	m.closed = true
	waiters := m.waiters
	m.waiters = nil
	m.mu.Unlock()
	m.stopCaddy()
	for _, w := range waiters {
		w <- nil
	}
}

// do runs one round and answers its warnings.
func (m *Manager) do(ctx context.Context, r round) []string {
	s := r.settings
	if !s.Enabled {
		m.mu.Lock()
		m.applied = s
		m.mu.Unlock()
		m.stopCaddy()
		m.board.Retain(problemSource, func(id string) bool { return id == problemPorts })
		return nil
	}
	m.reportTrust(s)
	caddyMu.Lock()
	owned := caddyOwner == m
	caddyMu.Unlock()
	m.mu.Lock()
	m.applied = s
	if !owned {
		m.running = false // another manager's load replaced this one's
	}
	running := m.running
	m.mu.Unlock()
	if !running && !r.apply {
		return nil // only Apply starts the proxy
	}
	if !running {
		if clash := m.portClash(); clash != "" {
			m.setProblem(problemRunning, "enabled", command.SeverityError, clash)
			return nil
		}
	}

	d := m.readDisk()
	if running && d.refusal() != "" {
		msg := "Ingress kept its previous routing because " + d.refusal()
		m.setProblem(problemReload, "", command.SeverityError, msg)
		return []string{msg}
	}
	b, err := build(d.apps, d.regs, m.options(s))
	warnings := append(d.warnings, b.Warnings...)
	if err != nil {
		// Marshal failure of our own structs: effectively impossible.
		return append(warnings, "ingress: build config: "+err.Error())
	}
	if !running || r.apply {
		for _, w := range warnings {
			m.log.Warn("ingress", "warning", w)
		}
	}

	m.callHook("load")
	caddyMu.Lock()
	if ctx.Err() != nil {
		caddyMu.Unlock()
		return warnings
	}
	// A start forces the load: Caddy skips a configuration equal to the
	// last one it loaded, also after a stop.
	beginCertLoad(m)
	err = m.load(b.JSON, !running)
	opened := takeOpenedListeners() // a refused load's too, or the next would take them for its own
	certs := endCertLoad(m)
	var replaced []*watchedListener
	if err == nil {
		caddyOwner = m
		replaced = replaceListeners(opened)
	}
	caddyMu.Unlock()

	if err != nil {
		if !running {
			m.log.Warn("ingress could not start", "error", err)
			m.setProblem(problemRunning, "enabled", command.SeverityError, m.startFailure(err))
			return warnings
		}
		m.log.Error("ingress: reload failed, previous config keeps serving", "error", err)
		msg := "Ingress kept its previous routing because the proxy refused the new configuration: " + sentence(command.ExternalText(err.Error()))
		m.setProblem(problemReload, "", command.SeverityError, msg)
		return append(warnings, msg)
	}
	m.loaded(d, b, certs)
	// The outcome is that the new configuration serves, and the replaced one
	// takes connections until its listeners closed.
	if !waitListenersClosed(replaced, portsClosedWait) {
		m.log.Warn("ingress: the replaced configuration still accepts connections")
	}
	if !running {
		m.log.Info("ingress started", "http_port", m.cfg.GetIngressHTTPPort(), "https_port", m.cfg.GetIngressHTTPSPort())
	}
	m.board.Clear(problemSource, problemRunning)
	// At a start there is nothing to keep, so it runs with what was read;
	// a registration the previous configuration didn't have keeps nothing
	// either.
	why := d.refusal()
	if why == "" {
		why = d.partial()
	}
	if why != "" {
		msg := "Ingress runs without some routing because " + why
		m.setProblem(problemReload, "", command.SeverityError, msg)
		return append(warnings, msg)
	}
	m.board.Clear(problemSource, problemReload)
	return warnings
}

// loaded records a configuration Caddy accepted. b.ACMEHosts are the
// hostnames it now gets certificates for; certs is the certificates app the
// load started, nil when Caddy kept the running configuration or it has
// none. Caddy has returned, so the configuration it replaced is closed:
// certs reports from now on, and only problems of b.ACMEHosts stay.
func (m *Manager) loaded(d disk, b built, certs *certWatcher) {
	m.mu.Lock()
	m.running = true
	m.hadApps = len(d.apps) > 0
	m.loadedDomains = make(map[string]bool, len(d.regs))
	for _, r := range d.regs {
		m.loadedDomains[r.Name] = true
	}
	switch {
	case len(b.ACMEHosts) == 0:
		m.certs = nil
	case certs != nil:
		m.certs = certs
	}
	m.mu.Unlock()
	if certs != nil {
		certs.activate()
	}
	retainCertProblems(m.board, b.ACMEHosts)
	m.certOK.retain(b.ACMEHosts)
}

// stopCaddy stops Caddy if it runs this manager's configuration and clears
// the certificate problems, then waits until the ports no longer accept:
// caddy.Stop returns before its listeners are necessarily closed, and a
// quick start after it would trip over them.
func (m *Manager) stopCaddy() {
	caddyMu.Lock()
	owned := caddyOwner == m
	if owned {
		if err := m.stop(); err != nil {
			m.log.Warn("ingress: caddy stop", "error", err)
		}
		caddyOwner, servingListeners = nil, nil
	}
	caddyMu.Unlock()
	m.mu.Lock()
	wasRunning := m.running
	m.running = false
	m.hadApps, m.loadedDomains, m.certs = false, nil, nil
	m.mu.Unlock()
	// Its certificates app closed with the configuration.
	retainCertProblems(m.board, nil)
	m.certOK.retain(nil)
	if owned {
		m.waitPortsClosed()
	}
	if wasRunning {
		m.log.Info("ingress stopped")
	}
}

func (m *Manager) waitPortsClosed() {
	ports := []int{m.cfg.GetIngressHTTPPort(), m.cfg.GetIngressHTTPSPort()}
	for deadline := time.Now().Add(portsClosedWait); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		open := false
		for _, p := range ports {
			c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)), 100*time.Millisecond)
			if err == nil {
				c.Close()
				open = true
			}
		}
		if !open {
			return
		}
	}
	m.log.Warn("ingress: its ports still accept connections after the stop")
}

func (m *Manager) setProblem(id, key string, sev command.Severity, msg string) {
	m.board.Set(problemSource, command.Problem{ID: id, Section: "ingress", Key: key, Severity: sev, Message: msg})
}

// reportPorts reports port variables that are not ports. Env does not change
// while the agent runs, so this is read once.
func (m *Manager) reportPorts() {
	var parts []string
	for _, name := range m.cfg.IngressPortIssues() {
		def := 80
		if name == "INGRESS_HTTPS_PORT" {
			def = 443
		}
		parts = append(parts, fmt.Sprintf("%s isn't a port from 1 to 65535, so ingress uses port %d.", name, def))
	}
	if len(parts) == 0 {
		m.board.Clear(problemSource, problemPorts)
		return
	}
	m.setProblem(problemPorts, "", command.SeverityWarning, strings.Join(parts, " "))
}

// reportTrust warns when trusted_proxies trusts every address: then any
// visitor can name the client address the request limit counts.
func (m *Manager) reportTrust(s command.IngressSettings) {
	valid, _ := trustedRanges(s.TrustedProxies)
	for _, r := range valid {
		if r == "0.0.0.0/0" || r == "::/0" {
			m.setProblem(problemTrust, "trusted_proxies", command.SeverityWarning,
				"Ingress trusts every address as a proxy, so any visitor can choose the client address its request limit counts.")
			return
		}
	}
	m.board.Clear(problemSource, problemTrust)
}

// sentence ends s with a full stop unless it already ends a sentence.
func sentence(s string) string {
	if s == "" || strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}

// portClash refuses a config where the proxy would fight the
// winterflow API for a port. In standalone both listen in ONE process, so an
// overlap is not a race to lose but a guaranteed silent half-start: caddy
// takes whichever it binds first and the failure surfaces as a confusing
// address-in-use much later. A connected server serves no web UI yet, so
// nothing there holds the web port. It answers the problem's text, "" when
// the ports differ.
func (m *Manager) portClash() string {
	webPort := m.cfg.GetWebPort().Port
	if !m.cfg.IsStandalone() || m.cfg.IsConnected() || webPort == 0 {
		return ""
	}
	for _, p := range []struct {
		name string
		port int
	}{
		{"INGRESS_HTTP_PORT", m.cfg.GetIngressHTTPPort()},
		{"INGRESS_HTTPS_PORT", m.cfg.GetIngressHTTPSPort()},
	} {
		if p.port == webPort {
			return fmt.Sprintf("Ingress isn't running: %s (%d) is also the API's port (WEB_PORT); the proxy and the API need different ports.", p.name, p.port)
		}
	}
	return ""
}

// startFailure turns caddy's load error into the diagnosis an operator can
// act on. A taken port and a missing capability both surface as a listen
// error, but the fixes are opposite — blaming capabilities for an occupied
// port sends people down the wrong path.
func (m *Manager) startFailure(err error) string {
	httpPort, httpsPort := m.cfg.GetIngressHTTPPort(), m.cfg.GetIngressHTTPSPort()
	if strings.Contains(err.Error(), "address already in use") {
		return fmt.Sprintf("Ingress isn't running: port %d or %d is already taken by another program.", httpPort, httpsPort)
	}
	if errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "permission denied") {
		return fmt.Sprintf("Ingress isn't running: it has no permission to use ports %d and %d; ports below 1024 need CAP_NET_BIND_SERVICE, which the systemd unit grants.", httpPort, httpsPort)
	}
	return "Ingress isn't running: the proxy refused to start: " + sentence(command.ExternalText(err.Error()))
}
