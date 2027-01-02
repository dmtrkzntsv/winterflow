package cloudflare

import (
	"context"
	"errors"
	"sync"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/pkg/guard"
)

// maxOrgs bounds the organizations worked on at once, those that only wait for
// an agent aside; maxBusy bounds them all.
const (
	maxOrgs = 16
	maxBusy = 256
)

// Run makes the Cloudflare accounts match the claims until ctx is done: a
// look now, then one on every Wake, once a Tick (the idle cost: two indexed
// queries) and when a server's wait is over. Start it once commands can flow.
func (u *UseCase) Run(ctx context.Context) {
	w := newWorker(u)
	defer w.wait()
	tick := time.NewTicker(u.t.Tick)
	defer tick.Stop()
	w.sweep(ctx)
	for {
		w.look(ctx)
		var again <-chan time.Time
		var timer *time.Timer
		if at, ok := w.next(); ok {
			timer = time.NewTimer(at.Sub(u.now()))
			again = timer.C
		}
		select {
		case <-ctx.Done():
		case <-u.wake:
		case <-w.over:
		case <-again:
		case <-tick.C:
			w.sweep(ctx)
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Wake makes the worker look for work now. It never blocks.
func (u *UseCase) Wake() { u.wakeWorker() }

// worker hands the servers with work to passes: an organization's one after
// another, since they share a token and its rate limit, and the organizations
// beside each other, so one that waits for an agent or for Cloudflare holds
// up nobody else. What it remembers only makes it wait; a new process does
// without.
type worker struct {
	u  *UseCase
	wg sync.WaitGroup
	// over is signalled when an organization's turn ends.
	over chan struct{}

	mu   sync.Mutex
	busy map[string]bool
	// waiting counts the busy ones that wait for an agent, which can take
	// minutes and costs nothing.
	waiting int
	// paused are the organizations Cloudflare limits, or whose servers the
	// database did not let us take, until when. A change ends a server's own wait,
	// never this one.
	paused map[string]time.Time
	// again is when a server's wait is over.
	again map[string]time.Time
	// missed is when something with a create id was first looked for in vain.
	missed map[string]time.Time
	// failed counts the passes in a row that could not read back a published
	// hostname, by server and hostname.
	failed map[string]failures
	// ending: unused grants are being revoked.
	ending bool
}

type failures struct {
	n    int
	last time.Time
}

func newWorker(u *UseCase) *worker {
	return &worker{u: u, over: make(chan struct{}, 1), busy: map[string]bool{},
		paused: map[string]time.Time{}, again: map[string]time.Time{}, missed: map[string]time.Time{},
		failed: map[string]failures{}}
}

// sweep ends the disconnects whose last step nobody took: a process that
// ended right after its last pass. Beside that it has the unused grants
// revoked, which may wait for Cloudflare.
func (w *worker) sweep(ctx context.Context) {
	w.endGrants(ctx)
	orgs, err := w.u.d.Repo.DisconnectingOrgs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			w.u.d.Log.Warn("cloudflare: list the accounts being disconnected", "error", err)
		}
		return
	}
	for _, org := range orgs {
		w.u.endDisconnect(ctx, org)
	}
}

func (w *worker) endGrants(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ending {
		return
	}
	w.ending = true
	w.wg.Add(1)
	guard.Go(ctx, func() {
		defer w.wg.Done()
		w.u.endGrants(ctx)
		w.mu.Lock()
		w.ending = false
		w.mu.Unlock()
	})
}

// endDisconnect deletes the org's connection when it is being disconnected
// and nothing is left of it. Call it with no lease of the org in hand.
func (u *UseCase) endDisconnect(ctx context.Context, orgID string) {
	deleted, err := u.d.Repo.DeleteConnectionIfClean(ctx, orgID)
	if err != nil {
		if ctx.Err() == nil {
			u.d.Log.Warn("cloudflare: delete a disconnected account", "error", err, "org_id", orgID)
		}
		return
	}
	if deleted {
		u.notify(ctx, orgID, "")
	}
}

// look starts a turn for each organization that has a server with work and
// none under way. It does not wait for them.
func (w *worker) look(ctx context.Context) {
	w.prune()
	ids, err := w.u.d.Repo.ListDue(ctx, w.u.now())
	if err != nil {
		if ctx.Err() == nil {
			w.u.d.Log.Warn("cloudflare: list the servers with work", "error", err)
		}
		return
	}
	var orgs []string
	servers := map[string][]string{}
	for _, id := range ids {
		t, err := w.u.d.Repo.GetTunnel(ctx, id)
		if errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				w.u.d.Log.Warn("cloudflare: read a server with work", "error", err, "server_id", id)
			}
			continue
		}
		if servers[t.OrgID] == nil {
			orgs = append(orgs, t.OrgID)
		}
		servers[t.OrgID] = append(servers[t.OrgID], id)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, org := range orgs {
		if _, limited := w.paused[org]; limited || w.busy[org] || len(w.busy)-w.waiting >= maxOrgs || len(w.busy) >= maxBusy {
			continue // looked at again when the pause, its turn or another's ends
		}
		w.busy[org] = true
		w.wg.Add(1)
		guard.Go(ctx, func() { w.turn(ctx, org, servers[org]) })
	}
}

// turn takes the organization's servers one after another.
func (w *worker) turn(ctx context.Context, org string, servers []string) {
	defer func() {
		w.mu.Lock()
		delete(w.busy, org)
		w.mu.Unlock()
		select {
		case w.over <- struct{}{}:
		default:
		}
		w.wg.Done()
	}()
	for _, id := range servers {
		w.mu.Lock()
		_, limited := w.paused[org]
		w.mu.Unlock()
		if limited || ctx.Err() != nil {
			return
		}
		if !w.pass(ctx, id) {
			// Its servers are still due: without a wait they would be
			// tried again at once, over and over.
			w.pause(org, w.u.now().Add(w.u.t.RetryMin))
			return
		}
	}
}

// awaiting runs call, which waits for an agent, without its organization's
// slot. Afterwards there may be more than maxOrgs for a moment.
func (w *worker) awaiting(call func() error) error {
	w.mu.Lock()
	w.waiting++
	w.mu.Unlock()
	select {
	case w.over <- struct{}{}:
	default:
	}
	defer func() {
		w.mu.Lock()
		w.waiting--
		w.mu.Unlock()
	}()
	return call()
}

// wait returns once no turn is under way.
func (w *worker) wait() { w.wg.Wait() }

// prune forgets the waits that are over, and lost creates nobody asked about
// for a day.
func (w *worker) prune() {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.u.now()
	for _, waits := range []map[string]time.Time{w.paused, w.again} {
		for id, until := range waits {
			if !now.Before(until) {
				delete(waits, id)
			}
		}
	}
	for id, first := range w.missed {
		if now.Sub(first) > 24*time.Hour {
			delete(w.missed, id)
		}
	}
	for key, f := range w.failed {
		if now.Sub(f.last) > 24*time.Hour {
			delete(w.failed, key)
		}
	}
}

// failedAgain counts another pass that could not read the hostname back;
// readBack ends the count.
func (w *worker) failedAgain(h model.CloudflareHostname) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := h.ServerID + " " + h.Hostname
	n := w.failed[key].n + 1
	w.failed[key] = failures{n, w.u.now()}
	return n
}

func (w *worker) readBack(h model.CloudflareHostname) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.failed, h.ServerID+" "+h.Hostname)
}

// next is when the first wait ends.
func (w *worker) next() (at time.Time, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, waits := range []map[string]time.Time{w.paused, w.again} {
		for _, until := range waits {
			if !ok || until.Before(at) {
				at, ok = until, true
			}
		}
	}
	return at, ok
}

func (w *worker) pause(org string, until time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.paused[org] = until
}

func (w *worker) lookAgain(serverID string, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.again[serverID] = at
}

// secondLook notes that what createID names was not found, and reports
// whether it was already missing LookAgain ago: a create whose answer was
// lost may show up late.
func (w *worker) secondLook(createID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.u.now()
	first, ok := w.missed[createID]
	if !ok {
		w.missed[createID] = now
		return false
	}
	if now.Sub(first) < w.u.t.LookAgain {
		return false
	}
	delete(w.missed, createID)
	return true
}
