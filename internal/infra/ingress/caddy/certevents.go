package caddy

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/agentsettings"

	caddy "github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyevents"
)

func init() {
	caddy.RegisterModule(&certWatcher{})
}

// certsAppID is the Caddy app that reports certificates.
const certsAppID = "winterflow_certs"

// certSource owns the certificate problems on the board; each is
// certProblemPrefix plus the hostname.
const (
	certSource        = "certs"
	certProblemPrefix = "ingress.cert."
)

// certLoads ties the certificates app of a load to the manager that loads it.
// Loads are serial (caddyMu): before one, the manager names itself as the
// loader and clears pending; the app provisioned by that load binds to the
// loader's board and registers in Start, and after a successful load the
// manager takes it. Its lock is a leaf.
var certLoads struct {
	sync.Mutex
	loader  *Manager
	pending *certWatcher
}

// beginCertLoad names m as the loader of the next load.
func beginCertLoad(m *Manager) {
	certLoads.Lock()
	defer certLoads.Unlock()
	certLoads.loader, certLoads.pending = m, nil
}

// endCertLoad ends m's load and answers the certificates app it started;
// nil when the load made none (Caddy skipped an unchanged configuration, or
// it has no automatic certificates).
func endCertLoad(m *Manager) *certWatcher {
	certLoads.Lock()
	defer certLoads.Unlock()
	w := certLoads.pending
	certLoads.loader, certLoads.pending = nil, nil
	if w == nil || w.loader != m {
		return nil
	}
	return w
}

// The states of a certWatcher.
const (
	// watcherCandidate: its configuration may still fail to load; it only
	// remembers the last failure per host.
	watcherCandidate = iota
	// watcherActive: its configuration runs; failures go to the board.
	watcherActive
	// watcherClosed: its configuration ended or never ran; failures are
	// dropped.
	watcherClosed
)

// certWatcher is the Caddy app winterflow_certs. It listens to CertMagic's
// cert_failed and cert_obtained events and reports a certificate that could
// not be issued as a problem. Caddy starts a new configuration before it
// stops the old one, and the new one may still fail, so an instance starts
// as a candidate and writes failures only once its manager activated it. A
// certificate obtained clears its problem in every state: it exists
// whoever obtained it, and CertMagic's storage lock keeps the attempts for
// one host in order. Handlers run on CertMagic's goroutines and take only
// the instance's lock and the board's.
type certWatcher struct {
	ctx    caddy.Context
	events *caddyevents.App

	mu     sync.Mutex
	state  int
	loader *Manager
	board  *agentsettings.Board
	// failed holds a candidate's last failure per host.
	failed map[string]string
}

func (*certWatcher) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: certsAppID, New: func() caddy.Module { return new(certWatcher) }}
}

// Provision subscribes to the certificate events; the events app takes no
// subscriptions once it started, and it starts with the other apps.
func (w *certWatcher) Provision(ctx caddy.Context) error {
	ev, err := ctx.App("events")
	if err != nil {
		return fmt.Errorf("getting events app: %v", err)
	}
	w.ctx, w.events = ctx, ev.(*caddyevents.App)
	certLoads.Lock()
	loader := certLoads.loader
	certLoads.Unlock()
	w.mu.Lock()
	w.loader = loader
	if loader != nil {
		w.board = loader.board
	}
	w.failed = map[string]string{}
	w.mu.Unlock()
	for _, name := range []string{"cert_failed", "cert_obtained"} {
		if err := w.events.On(name, w); err != nil {
			return err
		}
	}
	return nil
}

// Start registers the instance as its load's certificates app.
func (w *certWatcher) Start() error {
	certLoads.Lock()
	defer certLoads.Unlock()
	if certLoads.loader != nil && certLoads.loader == w.loader {
		certLoads.pending = w
	}
	return nil
}

// Stop closes the instance.
func (w *certWatcher) Stop() error {
	w.close()
	return nil
}

// Cleanup closes the instance; it is the only call for one whose
// configuration never started.
func (w *certWatcher) Cleanup() error {
	w.close()
	return nil
}

func (w *certWatcher) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state = watcherClosed
	w.failed = nil
}

// activate writes what a candidate remembered and makes it write from now
// on. It does nothing to an instance no longer a candidate.
func (w *certWatcher) activate() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state != watcherCandidate {
		return
	}
	w.state = watcherActive
	for host, reason := range w.failed {
		w.setFailedLocked(host, reason)
	}
	w.failed = nil
}

// Handle takes one certificate event. It always answers nil: an error
// would only be logged, and aborting an event would stop CertMagic's work.
func (w *certWatcher) Handle(_ context.Context, e caddy.Event) error {
	host, _ := e.Data["identifier"].(string)
	if host == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch e.Name() {
	case "cert_obtained":
		delete(w.failed, host)
		if w.board != nil {
			w.board.Clear(certSource, certProblemPrefix+host)
		}
	case "cert_failed":
		reason := ""
		switch v := e.Data["error"].(type) {
		case error:
			reason = v.Error()
		case nil:
		default:
			reason = fmt.Sprint(v)
		}
		switch w.state {
		case watcherCandidate:
			w.failed[host] = reason
		case watcherActive:
			w.setFailedLocked(host, reason)
		}
	}
	return nil
}

func (w *certWatcher) setFailedLocked(host, reason string) {
	if w.board == nil {
		return
	}
	text := sentence(command.ExternalText(reason))
	if text == "" {
		text = "the certificate authority gave no reason."
	}
	w.board.Set(certSource, command.Problem{
		ID: certProblemPrefix + host, Section: "ingress", Severity: command.SeverityError,
		Message: "No certificate for " + host + ": " + text,
	})
}

// retainCertProblems keeps the certificate problems of hosts only; nil
// clears them all.
func retainCertProblems(b *agentsettings.Board, hosts []string) {
	keep := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		keep[h] = true
	}
	b.Retain(certSource, func(id string) bool {
		host, ok := strings.CutPrefix(id, certProblemPrefix)
		return ok && keep[host]
	})
}

var (
	_ caddy.App           = (*certWatcher)(nil)
	_ caddy.Provisioner   = (*certWatcher)(nil)
	_ caddy.CleanerUpper  = (*certWatcher)(nil)
	_ caddyevents.Handler = (*certWatcher)(nil)
)
