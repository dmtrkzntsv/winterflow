package caddy

import (
	"context"
	"fmt"
	"regexp"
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

// certSuccesses records, per host, when a certificate last arrived for any
// configuration of one manager, as a sequence number. Its lock is a leaf;
// it holds only hosts the loaded configuration gets certificates for.
type certSuccesses struct {
	mu   sync.Mutex
	seq  uint64
	last map[string]uint64
}

// now answers the current sequence number.
func (c *certSuccesses) now() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq
}

// obtained records a certificate for host.
func (c *certSuccesses) obtained(host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	if c.last == nil {
		c.last = map[string]uint64{}
	}
	c.last[host] = c.seq
}

// since answers whether a certificate for host arrived after seq.
func (c *certSuccesses) since(host string, seq uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last[host] > seq
}

// retain forgets the hosts not in hosts; nil forgets all.
func (c *certSuccesses) retain(hosts []string) {
	keep := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		keep[h] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for h := range c.last {
		if !keep[h] {
			delete(c.last, h)
		}
	}
}

// certFailure is a failure a candidate remembers: the reason, whether it
// was a renewal, and the sequence number of successes when it happened.
type certFailure struct {
	reason  string
	renewal bool
	seq     uint64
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
// one host in order. The old and the new configuration may each run an
// attempt for one host, so a success is also recorded for the manager, and
// a candidate's remembered failure that a success followed is dropped when
// it is activated. Handlers run on CertMagic's goroutines and take only the
// instance's lock, the manager's success record and the board's lock.
//
// After a load Caddy refused, renewals report nothing until the next
// successful load: CertMagic's certificate cache is process-wide, and the
// refused configuration's TLS app, when provisioned, made it take the
// configuration for every renewal from that app, whose events end with it.
type certWatcher struct {
	ctx    caddy.Context
	events *caddyevents.App

	mu     sync.Mutex
	state  int
	loader *Manager
	board  *agentsettings.Board
	oks    *certSuccesses
	// failed holds a candidate's last failure per host.
	failed map[string]certFailure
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
		w.board, w.oks = loader.board, &loader.certOK
	}
	w.failed = map[string]certFailure{}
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

// activate writes what a candidate remembered, but a failure a certificate
// for its host followed, and makes it write from now on. It does nothing to
// an instance no longer a candidate.
func (w *certWatcher) activate() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state != watcherCandidate {
		return
	}
	w.state = watcherActive
	for host, f := range w.failed {
		if w.oks != nil && w.oks.since(host, f.seq) {
			continue
		}
		w.setFailedLocked(host, f)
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
		if w.oks != nil {
			w.oks.obtained(host)
		}
		if w.board != nil {
			w.board.Clear(certSource, certProblemPrefix+host)
		}
	case "cert_failed":
		var f certFailure
		switch v := e.Data["error"].(type) {
		case error:
			f.reason = v.Error()
		case nil:
		default:
			f.reason = fmt.Sprint(v)
		}
		f.renewal, _ = e.Data["renewal"].(bool)
		switch w.state {
		case watcherCandidate:
			if w.oks != nil {
				f.seq = w.oks.now()
			}
			w.failed[host] = f
		case watcherActive:
			w.setFailedLocked(host, f)
		}
	}
	return nil
}

// setFailedLocked reports f. A failed renewal says so: the old certificate
// still serves.
func (w *certWatcher) setFailedLocked(host string, f certFailure) {
	if w.board == nil {
		return
	}
	text := certFailureText(host, f.reason)
	if text == "" {
		text = "the certificate authority gave no reason."
	}
	msg := "No certificate for " + host + ": " + text
	if f.renewal {
		msg = "The certificate for " + host + " could not be renewed: " + text
	}
	w.board.Set(certSource, command.Problem{
		ID: certProblemPrefix + host, Section: "ingress", Severity: command.SeverityError,
		Message: msg,
	})
}

var (
	// certAttempt is CertMagic's retry counter, "attempt 3: ".
	certAttempt = regexp.MustCompile(`\battempt \d+:\s*`)
	// certURLNote is the "(ca=<directory URL>)" CertMagic ends with and
	// the "(order=<order URL>)" acmez adds.
	certURLNote = regexp.MustCompile(`\s*\((?:ca|order)=[^)]*\)?`)
)

// certFailureText is a failure's reason as a sentence, without what the
// problem already says or what changes on each retry: the leading
// "[<host>]", the attempt counter and the CA's and order's URLs. It goes through
// command.ExternalText; "" when nothing is left.
func certFailureText(host, reason string) string {
	reason = strings.TrimSpace(reason)
	reason = strings.TrimSpace(strings.TrimPrefix(reason, "["+host+"]"))
	reason = certAttempt.ReplaceAllString(reason, "")
	reason = certURLNote.ReplaceAllString(reason, "")
	return sentence(command.ExternalText(reason))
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
