package cloudflare

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/pkg/crypto"
	"winterflow/pkg/guard"
	"winterflow/pkg/util"
)

var (
	// errLookAgain ends a pass that must not go on with what it read: the
	// connection changed under it, or the tunnel is gone.
	errLookAgain = errors.New("something changed during the pass")
	// errClaimGone: nothing may be made for the hostname any more.
	errClaimGone = errors.New("the claim is gone")
	// errTunnelGone: Cloudflare no longer lists the server's tunnel.
	errTunnelGone = errors.New("the tunnel is gone")
	// errZoneGone: the domain a record is in was removed from Cloudflare.
	errZoneGone = errors.New("the domain is gone")
	// errRecordsChanged: the records to replace are not those the user saw.
	errRecordsChanged = model.Rejected("The DNS records at this name changed while they were being replaced, so Winterflow left them alone. It looks at them again.")
	// errTunnelLost ends the pass that found the tunnel gone.
	errTunnelLost = model.Rejected("The server's tunnel was deleted at Cloudflare. Winterflow makes a new one.")

	// The two texts of a server that waits for its agent. Any report of it
	// makes the server due (see answer).
	errServerOffline = model.Rejected("The server is offline. Winterflow goes on when it is back.")
	errUpdateAgent   = model.Rejected("The server's agent does not know Cloudflare tunnels, so nothing is routed to it. Update the server's agent.")

	errNoServerKey = model.Rejected("The server's encryption key is not known yet, so its tunnel can't be started. Reconnect the server's agent.")
)

// shownAfter is how many passes in a row have to fail to read a published
// hostname back before the page says so: the site most likely still works. The
// waits between them add up to a quarter of an hour.
const shownAfter = 6

// waitsForAgent: text is one a report of the server's agent settles.
func waitsForAgent(text string) bool {
	return text == errServerOffline.Error() || text == errUpdateAgent.Error()
}

// abandoned ends a pass without a word: its lease is lost, its process ends or
// the database fails. The lease runs out, and the next pass reads Cloudflare.
type abandoned struct{ err error }

func (e abandoned) Error() string { return "abandoned: " + e.err.Error() }
func (e abandoned) Unwrap() error { return e.err }

// stored is the error of a database call.
func stored(err error) error {
	if err == nil {
		return nil
	}
	return abandoned{err}
}

// final is a failure like any other, but no later step may follow it.
type final struct{ error }

func (e final) Unwrap() error { return e.error }

// ends reports whether err ends the pass; any other holds up one hostname or
// one step.
func ends(err error) bool {
	var gone abandoned
	var limited cf.RateLimited
	var last final
	return errors.As(err, &gone) || errors.As(err, &last) || errors.As(err, &limited) || errors.Is(err, cf.ErrUnauthorized) ||
		errors.Is(err, errLookAgain) || errors.Is(err, errTunnelLost)
}

// pass is one look at a server: what its last report and the claims ask for
// is made at Cloudflare and told to the agent, in this order.
//
//  1. The DNS records of what goes.
//  2. The tunnel, and its routes as a whole.
//  3. The agent: the tunnel's token, then, on its own, the acknowledgement of
//     the held ports. Nothing Cloudflare still does can lead to them then.
//  4. The DNS records of what stays.
//  5. The claims that were removed; without one left, the tunnel and the row.
//
// Whatever is created gets a create id that is stored first and that
// Cloudflare shows (in the tunnel's name, the record's comment), so it is
// found again when its answer or this process is lost. Whatever is deleted is
// written down on its own, at once.
type pass struct {
	w *worker
	u *UseCase
	l port.Lease

	t      model.CloudflareTunnel
	st     command.TunnelState
	claims []model.CloudflareHostname
	conn   *model.CloudflareConnection
	// token is "" when Cloudflare can't be asked; gen is its generation (see
	// bearer).
	token string
	gen   int64
	// gone: the server was deleted. knows: its agent knows tunnels.
	gone, knows bool
	// verify: read back what the database says is there.
	verify bool

	created bool // the tunnel, by this pass
	acked   bool
	deleted bool // the row
	changed bool // the pages have something new to read
	// zones is every domain the token sees, once this pass read them.
	zones []cf.Zone
	// routeErr is why the tunnel or its routes are not as they should be.
	routeErr error
	// soon: look again shortly.
	soon bool
	// err is the first failure, text what the server's row says about it
	// (a hostname's failure is the hostname's).
	err  error
	text string
}

// pass takes the server's lease and does what is to be done for it. ok is
// false when the database did not answer: the server is due as before.
func (w *worker) pass(ctx context.Context, serverID string) (ok bool) {
	u := w.u
	now := u.now()
	l, takeover, held, err := u.d.Repo.Acquire(ctx, serverID, util.GenerateID(), now, now.Add(u.t.Lease))
	if err != nil {
		if ctx.Err() == nil {
			u.d.Log.Warn("cloudflare: take a server", "error", err, "server_id", serverID)
		}
		return false
	}
	if !held {
		return true
	}
	p := &pass{w: w, u: u, l: l, verify: takeover}
	// The renewals stop before end gives the lease back: one that finds it
	// gone cancels what is under way.
	p.end(ctx, p.underLease(ctx))
	return true
}

// underLease runs the pass while keep renews its lease.
func (p *pass) underLease(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	kept := make(chan struct{})
	guard.Go(ctx, func() {
		defer close(kept)
		p.keep(ctx, cancel)
	})
	defer func() {
		cancel()
		<-kept
	}()
	if err := p.load(ctx); err != nil {
		return err
	}
	return p.run(ctx)
}

// keep renews the lease while the pass waits for an agent or Cloudflare, and
// cancels the pass when it can't.
func (p *pass) keep(ctx context.Context, cancel context.CancelFunc) {
	tick := time.NewTicker(p.u.t.Renew)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := p.renew(ctx); err != nil {
				cancel()
				return
			}
		}
	}
}

// renew takes a whole lease again. It fails when that took so long that a
// request might outlive it.
func (p *pass) renew(ctx context.Context) error {
	until := p.u.now().Add(p.u.t.Lease)
	if err := p.u.d.Repo.Renew(ctx, p.l, until); err != nil {
		return stored(err)
	}
	if until.Sub(p.u.now()) < p.u.t.MinLeft {
		return abandoned{port.ErrLeaseLost}
	}
	return nil
}

// write is a change at Cloudflare: it is made only with the lease in hand.
func (p *pass) write(ctx context.Context, perm string, call func() error) error {
	if err := p.renew(ctx); err != nil {
		return err
	}
	return p.ask(ctx, perm, call)
}

// ask is a call to Cloudflare that takes the permission perm. When Cloudflare
// refuses it, the zones, which every token reads, tell a token that is no good
// from one that may not do this: the codes alone don't. The access of a grant
// ends after a while, maybe during this pass: call is made again when it was
// renewed, so it has to read p.token itself.
func (p *pass) ask(ctx context.Context, perm string, call func() error) error {
	err := call()
	if err != nil && ctx.Err() != nil {
		return abandoned{ctx.Err()}
	}
	if !errors.Is(err, cf.ErrForbidden) && !errors.Is(err, cf.ErrUnauthorized) {
		return err
	}
	gen := p.gen
	if gen != 0 {
		p.zones = nil // what the token before could read says nothing about this one
	}
	if err := p.readZones(ctx); err != nil {
		return err
	}
	if p.gen != gen {
		if err := p.renew(ctx); err != nil {
			return err
		}
		err := call()
		if err != nil && ctx.Err() != nil {
			return abandoned{ctx.Err()}
		}
		if !errors.Is(err, cf.ErrForbidden) && !errors.Is(err, cf.ErrUnauthorized) {
			return err
		}
	}
	return missing(p.gen != 0, perm)
}

// readZones reads the domains anew, once in a pass, and stores them when they
// changed. ErrUnauthorized: the token does not even read those.
func (p *pass) readZones(ctx context.Context) error {
	if p.zones != nil {
		return nil
	}
	refused := func(err error) bool { return errors.Is(err, cf.ErrUnauthorized) || errors.Is(err, cf.ErrForbidden) }
	zones, err := p.u.d.API.Zones(ctx, p.token)
	if p.gen != 0 && refused(err) && ctx.Err() == nil {
		token, gen, berr := p.u.bearer(ctx, *p.conn, p.gen)
		if berr != nil {
			if ctx.Err() != nil {
				return abandoned{ctx.Err()}
			}
			return berr
		}
		p.token, p.gen = token, gen
		zones, err = p.u.d.API.Zones(ctx, p.token)
	}
	switch {
	case ctx.Err() != nil:
		return abandoned{ctx.Err()}
	case refused(err) && p.gen != 0:
		return errAccessEnded
	case refused(err):
		return cf.ErrUnauthorized
	case err != nil:
		return err
	}
	mine := zonesOf(zones, p.conn.AccountID)
	if len(mine) == 0 {
		// The token may have lost sight of them: that says nothing about any.
		return lostSight(p.conn)
	}
	if !slices.Equal(mine, p.conn.Zones) {
		applied, err := p.u.d.Repo.SetZones(ctx, p.t.OrgID, p.conn.TokenEncrypted, mine, p.u.now())
		if err != nil {
			return stored(err)
		}
		if !applied {
			return errLookAgain
		}
		p.conn.Zones = mine
		// The organization's other servers may have records to move too.
		if err := p.u.changedOrg(ctx, p.t.OrgID); err != nil {
			return stored(err)
		}
	}
	p.zones = zones
	return nil
}

// load reads what the pass works on, with the lease in hand: a disconnect
// either is seen here or sees the lease and leaves the connection to the pass.
// The row comes first: a report or a change that comes later makes the server
// due again, and the acknowledgement names the report read here.
func (p *pass) load(ctx context.Context) error {
	d := p.u.d
	var err error
	if p.t, err = d.Repo.GetTunnel(ctx, p.l.ServerID); err != nil {
		return stored(err)
	}
	p.st = lastReport(p.t)
	if p.claims, err = d.Repo.ListServerHostnames(ctx, p.t.ServerID); err != nil {
		return stored(err)
	}
	if p.conn, err = p.u.connection(ctx, p.t.OrgID); err != nil {
		return stored(err)
	}
	if _, err = p.u.liveServer(ctx, p.t.ServerID); errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrServerDisconnected) {
		p.gone = true
	} else if err != nil {
		return stored(err)
	} else if p.knows, err = d.Features.ServerHasFeature(ctx, p.t.ServerID, command.FeatureTunnel); err != nil {
		return stored(err)
	}
	if p.t.TunnelID != "" && (p.t.VerifiedAt == nil || p.u.now().Sub(*p.t.VerifiedAt) >= p.u.t.Verify) {
		p.verify = true
	}
	if p.conn != nil && p.conn.State != model.CloudflareConnUnauthorized {
		p.token, p.gen, err = p.u.bearer(ctx, *p.conn, 0)
		if err != nil && ctx.Err() != nil {
			return abandoned{ctx.Err()}
		}
		if ends(err) {
			return err
		}
		if err != nil {
			p.fail(ctx, err)
		}
	}
	return nil
}

func (p *pass) run(ctx context.Context) error {
	if p.token != "" {
		if err := p.withdraw(ctx); err != nil {
			return err
		}
		p.routeErr = p.route(ctx)
		if err := p.step(ctx, p.routeErr); err != nil {
			return err
		}
	}
	if err := p.step(ctx, p.tellAgent(ctx)); err != nil {
		return err
	}
	if p.token != "" {
		if err := p.publish(ctx); err != nil {
			return err
		}
	}
	return p.step(ctx, p.tidy(ctx))
}

// step notes a step's failure; the steps after it that need it check what is
// there. An error that ends the pass is answered.
func (p *pass) step(ctx context.Context, err error) error {
	if err != nil && !ends(err) {
		p.fail(ctx, err)
		return nil
	}
	return err
}

// fail notes a failure of the server.
func (p *pass) fail(ctx context.Context, err error) {
	p.err = cmp.Or(p.err, err)
	p.text = cmp.Or(p.text, reads(ctx, err))
}

// triesAgain ends the text of a failure that waits for nobody.
const triesAgain = " Winterflow tries again."

// reads is err as the user reads it on a page, some time after it happened.
func reads(ctx context.Context, err error) string {
	if errors.Is(err, model.ErrRejected) {
		return err.Error()
	}
	if ctx.Err() != nil {
		return ctx.Err().Error()
	}
	var limited cf.RateLimited
	switch {
	case errors.Is(err, cf.ErrUnauthorized):
		return errStoredRefused.Error()
	case errors.As(err, &limited):
		return "Cloudflare is limiting requests. Winterflow tries again in " + inWords(limited.RetryAfter) + "."
	}
	return failure(err) + triesAgain
}

func (p *pass) disconnecting() bool {
	return p.conn != nil && p.conn.State == model.CloudflareConnDisconnecting
}

// goes: what was made for the claim is to be removed.
func (p *pass) goes(h model.CloudflareHostname) bool { return h.Removing || p.disconnecting() }

// stays: a hostname is to stay published on the server's tunnel.
func (p *pass) stays() bool {
	return slices.ContainsFunc(p.claims, func(h model.CloudflareHostname) bool { return !p.goes(h) })
}

// routes: Cloudflare is to lead the hostname to its port. A report that names
// the app without the hostname means the agent let go of the port; one without
// the app says nothing about it. An agent that does not know tunnels holds no
// ports, so nothing is routed there.
func (p *pass) routes(h model.CloudflareHostname) bool {
	if p.conn == nil || !p.knows || p.goes(h) || h.Port == 0 {
		return false
	}
	if _, reason := model.ZoneFor(p.conn.Zones, h.Hostname); reason != "" && !madeRecord(h) {
		return false
	}
	_, reported := reportedApp(p.st, h.AppID)
	return !reported || routed(p.st, h.AppID, h.Hostname)
}

func (p *pass) rules() []cf.Rule {
	rules := []cf.Rule{}
	for _, h := range p.claims { // by hostname
		if p.routes(h) {
			rules = append(rules, cf.Rule{Hostname: h.Hostname, Service: fmt.Sprintf("http://127.0.0.1:%d", h.Port)})
		}
	}
	return rules
}

func (p *pass) hash(rules []cf.Rule) string {
	raw, _ := json.Marshal(rules) // strings only
	sum := sha256.Sum256(append([]byte(p.t.TunnelID+"\n"), raw...))
	return hex.EncodeToString(sum[:])
}

// configured: Cloudflare has the routes this pass wants, or no tunnel that
// could have any.
func (p *pass) configured() bool {
	return p.t.TunnelID == "" || p.t.ConfigHash == p.hash(p.rules())
}

// connected ends the pass when the connection it works with was replaced or
// is being disconnected. Asked right before anything is created.
func (p *pass) connected(ctx context.Context) error {
	c, err := p.u.connection(ctx, p.t.OrgID)
	if err != nil {
		return stored(err)
	}
	if c == nil || c.State != model.CloudflareConnActive || c.TokenEncrypted != p.conn.TokenEncrypted {
		return errLookAgain
	}
	return nil
}

func newCreateID() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}

func tunnelName(createID string) string { return "winterflow-" + createID }

// The tunnel.

// route makes the tunnel, when something is to be published, and writes its
// routes.
func (p *pass) route(ctx context.Context) error {
	if p.t.TunnelID == "" && len(p.rules()) > 0 {
		if err := p.createTunnel(ctx); err != nil {
			return err
		}
	}
	if p.t.TunnelID == "" {
		return nil
	}
	err := p.configure(ctx)
	if errors.Is(err, errTunnelGone) {
		return p.lost(ctx)
	}
	return err
}

func (p *pass) findTunnel(ctx context.Context) (id string, err error) {
	err = p.ask(ctx, permTunnelEdit, func() (err error) {
		id, err = p.u.d.API.FindTunnel(ctx, p.token, p.conn.AccountID, tunnelName(p.t.CreateID))
		return err
	})
	return id, err
}

// askTunnel is ask for the server's tunnel, and write its writes. A 404 may
// mean the tunnel, something of it, or nothing at all, and what follows from
// a tunnel that is gone can't be taken back: errTunnelGone is answered only
// when Cloudflare does not list it either.
func (p *pass) askTunnel(ctx context.Context, do func(context.Context, string, func() error) error, call func() error) error {
	err := do(ctx, permTunnelEdit, call)
	if !errors.Is(err, cf.ErrNotFound) {
		return err
	}
	switch _, ferr := p.findTunnel(ctx); {
	case errors.Is(ferr, cf.ErrNotFound):
		return errTunnelGone
	case ferr != nil:
		return ferr
	}
	return err
}

// lease is the pass's lease for a write that may store a new create id: only
// for the connection this pass works with. (p.l itself is shared with keep.)
func (p *pass) lease() port.Lease {
	l := p.l
	if p.conn != nil {
		l.ConnToken = p.conn.TokenEncrypted
	}
	return l
}

func (p *pass) setTunnel(ctx context.Context, createID, id string) error {
	err := p.u.d.Repo.SetTunnelIDs(ctx, p.lease(), createID, id)
	if errors.Is(err, port.ErrNotConnected) {
		return errLookAgain
	}
	if err != nil {
		return stored(err)
	}
	p.t.CreateID, p.t.TunnelID, p.changed = createID, id, true
	return nil
}

func (p *pass) createTunnel(ctx context.Context) error {
	fresh := p.t.CreateID == ""
	if fresh {
		if err := p.setTunnel(ctx, newCreateID(), ""); err != nil {
			return err
		}
	} else if id, err := p.findTunnel(ctx); err == nil {
		return p.setTunnel(ctx, p.t.CreateID, id)
	} else if !errors.Is(err, cf.ErrNotFound) {
		return err
	}
	// never takes back a create id nothing was made with, so nobody has to
	// look for it.
	never := func(err error) error {
		var gone abandoned
		if !fresh || errors.As(err, &gone) {
			return err
		}
		return cmp.Or(p.setTunnel(ctx, "", ""), err)
	}
	if err := p.connected(ctx); err != nil {
		return never(err)
	}
	var id string
	err := p.write(ctx, permTunnelEdit, func() (err error) {
		id, err = p.u.d.API.CreateTunnel(ctx, p.token, p.conn.AccountID, tunnelName(p.t.CreateID))
		return err
	})
	if err != nil {
		var unsure cf.Uncertain
		if ends(err) || (fresh && !errors.As(err, &unsure)) {
			return never(err)
		}
		// It may be there: by this request, or by one before it.
		found, ferr := p.findTunnel(ctx)
		if ends(ferr) {
			return ferr
		}
		if ferr != nil {
			return err
		}
		id = found
	}
	p.created = true
	return p.setTunnel(ctx, p.t.CreateID, id)
}

// getConfig reads the tunnel's routes; written is false when it never had any.
func (p *pass) getConfig(ctx context.Context) (rules []cf.Rule, written bool, err error) {
	err = p.askTunnel(ctx, p.ask, func() (err error) {
		rules, err = p.u.d.API.GetConfig(ctx, p.token, p.conn.AccountID, p.t.TunnelID)
		return err
	})
	if errors.Is(err, cf.ErrNotFound) {
		return nil, false, nil // the tunnel is there
	}
	return rules, err == nil, err
}

func (p *pass) setHash(ctx context.Context, hash string) error {
	if err := p.u.d.Repo.SetConfigHash(ctx, p.l, hash); err != nil {
		return stored(err)
	}
	p.t.ConfigHash = hash
	return nil
}

// configure writes the routes when they are other than the ones last written,
// or, on a read-back, than the ones Cloudflare has. No hash is stored while a
// write is under way, so one that is cut off is made again.
func (p *pass) configure(ctx context.Context) error {
	rules := p.rules()
	hash := p.hash(rules)
	if p.t.ConfigHash == hash {
		if !p.verify {
			return nil
		}
		p.t.ConfigHash = "" // not trusted until it is read
		have, written, err := p.getConfig(ctx)
		if err != nil {
			return err
		}
		if written && slices.Equal(have, rules) {
			p.t.ConfigHash = hash
			return nil
		}
	}
	if err := p.setHash(ctx, ""); err != nil {
		return err
	}
	p.changed = true
	err := p.askTunnel(ctx, p.write, func() error {
		return p.u.d.API.PutConfig(ctx, p.token, p.conn.AccountID, p.t.TunnelID, rules)
	})
	var unsure cf.Uncertain
	if !ends(err) && errors.As(err, &unsure) {
		have, written, gerr := p.getConfig(ctx)
		if ends(gerr) || errors.Is(gerr, errTunnelGone) {
			return gerr
		}
		if written && slices.Equal(have, rules) {
			err = nil
		}
	}
	if err != nil {
		return err
	}
	return p.setHash(ctx, hash)
}

// lost forgets a tunnel Cloudflare no longer lists, once no record of ours
// leads to it. It is deleted all the same: one that is there after all would
// be nobody's. The claims keep their ports, as before a first tunnel, and the
// next pass makes another after the wait of a failure.
func (p *pass) lost(ctx context.Context) error {
	// Should this be cut short, no later pass takes the routes as written and
	// publishes on the dead tunnel.
	if err := p.setHash(ctx, ""); err != nil {
		return err
	}
	for i := range p.claims {
		h := &p.claims[i]
		if !madeRecord(*h) {
			continue
		}
		if err := p.unrecord(ctx, h); err != nil {
			return err
		}
		if madeRecord(*h) {
			return errLookAgain // it is looked for once more
		}
	}
	if err := p.deleteTunnel(ctx); err != nil {
		return err
	}
	if !p.stays() {
		return p.forgetTunnel(ctx)
	}
	if err := p.setTunnel(ctx, "", ""); err != nil {
		return err
	}
	return errTunnelLost
}

// deleteTunnel deletes the tunnel; one that is gone already is deleted.
func (p *pass) deleteTunnel(ctx context.Context) error {
	return p.write(ctx, permTunnelEdit, func() error {
		return p.u.d.API.DeleteTunnel(ctx, p.token, p.conn.AccountID, p.t.TunnelID)
	})
}

func (p *pass) forgetTunnel(ctx context.Context) error {
	if err := p.u.d.Repo.ClearTunnel(ctx, p.l, p.t.TunnelID); err != nil {
		return stored(err)
	}
	p.t.TunnelID, p.t.CreateID, p.t.ConfigHash, p.t.VerifiedAt, p.changed = "", "", "", nil, true
	for i := range p.claims {
		p.claims[i].Port = 0
	}
	return nil
}

// The agent.

// tellAgent gives the agent the tunnel when it does not run it, and then
// acknowledges the ports it holds.
func (p *pass) tellAgent(ctx context.Context) error {
	needs := p.t.TunnelID != "" && p.stays() && !runs(p.t, p.st)
	switch {
	case p.gone:
		return nil
	case !p.knows:
		if p.stays() {
			p.text = cmp.Or(p.text, errUpdateAgent.Error())
		}
		return nil
	case !needs && len(p.st.Held) == 0:
		return nil
	case offline(p.t, p.u.now()):
		p.text = cmp.Or(p.text, errServerOffline.Error())
		return nil
	}
	// The connector takes its routes from Cloudflare, and the agent takes those
	// as the truth about its ports: they are written first.
	given := false
	if needs && p.token != "" && p.configured() {
		err := p.giveTunnel(ctx)
		if errors.Is(err, errTunnelGone) {
			// The stored routes still read as written: publish would make
			// the records again, for the dead tunnel.
			if err := p.lost(ctx); err != nil {
				return final{err}
			}
			return nil
		}
		if err != nil {
			return err
		}
		given = true
	}
	if !p.mayAck(given) {
		return nil
	}
	if err := p.command(ctx, command.TunnelSetRequest{Ack: command.TunnelAck{Epoch: p.t.Epoch, Seq: p.t.Seq}}); err != nil {
		return err
	}
	p.acked = true
	return nil
}

func (p *pass) giveTunnel(ctx context.Context) error {
	keys, err := p.u.d.Servers.OrgServerKeys(ctx, p.t.OrgID)
	if err != nil {
		return stored(err)
	}
	i := slices.IndexFunc(keys, func(k model.ServerKey) bool { return k.ServerID == p.t.ServerID })
	if i < 0 || keys[i].PublicKey == "" {
		return errNoServerKey
	}
	var token string
	if err := p.askTunnel(ctx, p.ask, func() (err error) {
		token, err = p.u.d.API.TunnelToken(ctx, p.token, p.conn.AccountID, p.t.TunnelID)
		return err
	}); err != nil {
		return err
	}
	sealed, err := crypto.Encrypt(keys[i].PublicKey, token)
	if err != nil {
		return errNoServerKey
	}
	return p.command(ctx, command.TunnelSetRequest{TunnelID: p.t.TunnelID, Token: sealed})
}

// mayAck: nothing Cloudflare or a later pass does can lead to a port the
// report says is free. given: the agent just got the tunnel.
func (p *pass) mayAck(given bool) bool {
	if len(p.st.Held) == 0 || !p.configured() {
		return false
	}
	if p.st.TunnelID != "" && p.st.TunnelID != p.t.TunnelID && !given {
		return false // another tunnel's connector still runs (see answer)
	}
	// An agent that lost its state holds every port until it reads, from the
	// connector, which ones Cloudflare leads to.
	every := slices.Contains(p.st.Held, allPorts)
	if every && p.t.TunnelID != "" && !given && !runs(p.t, p.st) {
		return false
	}
	for _, h := range p.claims {
		if h.Removing || h.Port == 0 || routed(p.st, h.AppID, h.Hostname) {
			continue
		}
		// The claim keeps a port that the report does not give it.
		if slices.Contains(p.st.Held, h.Port) {
			return false
		}
		if !every {
			continue
		}
		if _, reported := reportedApp(p.st, h.AppID); reported || p.t.TunnelID == "" {
			return false
		}
		if !runs(p.t, p.st) {
			p.soon = true // the next report says that it runs
			return false
		}
	}
	return true
}

// command sends the agent one tunnel.set and waits for its answer.
func (p *pass) command(ctx context.Context, req command.TunnelSetRequest) error {
	if err := p.renew(ctx); err != nil {
		return err
	}
	err := p.w.awaiting(func() error { return p.u.tunnelSet(ctx, p.t.ServerID, req) })
	if err != nil && ctx.Err() != nil {
		return abandoned{ctx.Err()}
	}
	if err != nil {
		return model.Rejected(err.Error() + triesAgain)
	}
	return nil
}

// The DNS records.

func (p *pass) target() string { return p.t.TunnelID + ".cfargotunnel.com" }

func isCNAME(r model.DNSRecord, target string) bool {
	return r.Type == "CNAME" && strings.EqualFold(r.Content, target)
}

func recordComment(createID string) string { return "Managed by Winterflow (" + createID + ")" }

// isOurs: the record is the one made for the claim. Any other, wherever it
// points, is the user's.
func isOurs(h model.CloudflareHostname, r model.DNSRecord) bool {
	return (h.RecordID != "" && r.ID == h.RecordID) || (h.CreateID != "" && strings.Contains(r.Comment, recordComment(h.CreateID)))
}

// records are the ones at the hostname. errZoneGone: the claim's domain is not
// among those read just now; no other error says anything about a record.
func (p *pass) records(ctx context.Context, h *model.CloudflareHostname) (list []model.DNSRecord, err error) {
	err = p.ask(ctx, permDNSEdit, func() (err error) {
		list, err = p.u.d.API.Records(ctx, p.token, h.ZoneID, h.Hostname)
		return err
	})
	if !errors.Is(err, cf.ErrNotFound) && !errors.Is(err, ErrTokenPermissions) {
		return list, err
	}
	if zerr := p.readZones(ctx); zerr != nil {
		return nil, zerr
	}
	if !slices.ContainsFunc(p.zones, func(z cf.Zone) bool { return z.ID == h.ZoneID }) {
		return nil, errZoneGone
	}
	return nil, err
}

// set stores what was done for the claim.
func (p *pass) set(ctx context.Context, h *model.CloudflareHostname) error {
	err := p.u.d.Repo.SetHostname(ctx, p.lease(), *h)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return errClaimGone
	case errors.Is(err, port.ErrNotConnected):
		return errLookAgain
	}
	p.changed = true
	return stored(err)
}

// clearRecord writes down that the claim's record is gone.
func (p *pass) clearRecord(ctx context.Context, h *model.CloudflareHostname) error {
	if err := p.u.d.Repo.ClearRecord(ctx, p.l, h.Hostname, h.RecordID); err != nil {
		return stored(err)
	}
	h.CreateID, h.RecordID, p.changed = "", "", true
	if h.State == model.HostnameActive {
		h.State = model.HostnamePending
	}
	if h.Error == "" {
		return nil
	}
	// What held it up is over.
	h.State, h.Error = model.HostnamePending, ""
	if err := p.set(ctx, h); !errors.Is(err, errClaimGone) {
		return err
	}
	return nil
}

// withdraw deletes the records of what goes, each on its own.
func (p *pass) withdraw(ctx context.Context) error {
	for i := range p.claims {
		h := &p.claims[i]
		if !p.goes(*h) || !madeRecord(*h) {
			continue
		}
		err := p.unrecord(ctx, h)
		if err != nil && !ends(err) {
			err = p.failHostname(ctx, h, err)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// failHostname notes the failure of one hostname: the others go on. One that
// is published stays so for the first failures, and one the user is asked
// about stays so.
func (p *pass) failHostname(ctx context.Context, h *model.CloudflareHostname, err error) error {
	p.err = cmp.Or(p.err, err)
	was, text := h.State, reads(ctx, err)
	switch {
	case p.goes(*h):
	case h.State == model.HostnameActive:
		if p.w.failedAgain(*h) < shownAfter {
			return nil
		}
		h.State = model.HostnameError
	case h.State == model.HostnamePending:
		h.State = model.HostnameError
	}
	if h.State == was && h.Error == text {
		return nil
	}
	h.Error = text
	if err := p.set(ctx, h); !errors.Is(err, errClaimGone) {
		return err
	}
	return nil
}

// unrecord deletes the claim's record while it still is what Winterflow made,
// a CNAME to the server's tunnel, and forgets it. The claim keeps its create
// id when the record was not found but may still show up: soon is set then.
func (p *pass) unrecord(ctx context.Context, h *model.CloudflareHostname) error {
	list, err := p.records(ctx, h)
	if errors.Is(err, errZoneGone) {
		// With the whole domain, or the token no longer sees it: then the
		// record stays, and only this line names it.
		p.u.d.Log.Warn("cloudflare: a record is given up, its domain is not among the token's any more",
			"hostname", h.Hostname, "zone_id", h.ZoneID)
		return p.clearRecord(ctx, h)
	}
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(r model.DNSRecord) bool { return isOurs(*h, r) })
	if i < 0 {
		if h.RecordID == "" && !p.w.secondLook(h.CreateID) {
			p.soon = true
			return nil
		}
		return p.clearRecord(ctx, h)
	}
	if h.RecordID != list[i].ID {
		h.RecordID = list[i].ID
		if err := p.set(ctx, h); err != nil && !errors.Is(err, errClaimGone) {
			return err
		}
	}
	if isCNAME(list[i], p.target()) {
		if err := p.write(ctx, permDNSEdit, func() error {
			return p.u.d.API.DeleteRecord(ctx, p.token, h.ZoneID, h.RecordID)
		}); err != nil {
			return err
		}
	} // else the user made it something else, and keeps it
	return p.clearRecord(ctx, h)
}

// publish makes the records of what stays.
func (p *pass) publish(ctx context.Context) error {
	for i := range p.claims {
		h := &p.claims[i]
		if p.goes(*h) {
			continue
		}
		err := p.publishOne(ctx, h)
		if err != nil && !ends(err) && !errors.Is(err, errClaimGone) {
			err = p.failHostname(ctx, h, err)
		} else if err == nil {
			p.w.readBack(*h)
		}
		if err != nil && !errors.Is(err, errClaimGone) {
			return err
		}
	}
	return nil
}

func (p *pass) publishOne(ctx context.Context, h *model.CloudflareHostname) error {
	for range 2 {
		zone, reason := model.ZoneFor(p.conn.Zones, h.Hostname)
		if reason != "" {
			if h.State == model.HostnameError && h.Error == reason {
				return nil
			}
			// No failure: it waits for the domain, not for another try.
			h.State, h.Error = model.HostnameError, reason
			return p.set(ctx, h)
		}
		if p.routeErr != nil && (h.State == model.HostnameActive || h.State == model.HostnameError) {
			return p.routeErr // it can't be read back without its route
		}
		if p.t.TunnelID == "" || !p.configured() || !p.routes(*h) {
			return nil
		}
		if madeRecord(*h) && h.ZoneID != "" && h.ZoneID != zone.ID {
			// The domain was removed and added again, or a closer one was added.
			if err := p.unrecord(ctx, h); err != nil || madeRecord(*h) {
				return err
			}
		}
		if !madeRecord(*h) || h.ZoneID == "" {
			h.ZoneID = zone.ID
		}
		if err := p.record(ctx, h); !errors.Is(err, errZoneGone) {
			return err
		}
		// The domains were read anew, without this one: once more with them.
	}
	return errLookAgain
}

// record gets the hostname its record: exactly one, ours, to the server's
// tunnel. Anything else at that name is the user's, and is replaced only when
// it is what the user agreed to replace.
func (p *pass) record(ctx context.Context, h *model.CloudflareHostname) error {
	if h.State == model.HostnameActive && h.RecordID != "" && !p.verify && len(h.Replace) == 0 {
		return nil
	}
	// tried is a create that was refused, or that nobody answered: what is
	// there now decides, and nothing is created again.
	var tried error
	for {
		list, err := p.records(ctx, h)
		if err != nil {
			return err
		}
		ours := slices.IndexFunc(list, func(r model.DNSRecord) bool { return isOurs(*h, r) })
		if len(list) == 1 && ours == 0 && isCNAME(list[0], p.target()) && list[0].Proxied {
			return p.recorded(ctx, h, list[0])
		}
		if ours < 0 && h.RecordID != "" { // deleted by hand
			if err := p.clearRecord(ctx, h); err != nil {
				return err
			}
		}
		agreed := len(list) > 0 && sameRecords(h.Replace, list)
		switch {
		case tried != nil && (len(list) == 0 || agreed):
			return tried
		case len(list) == 0 || agreed:
			tried = p.create(ctx, h, list)
		default:
			return p.conflict(ctx, h, list)
		}
		var unsure cf.Uncertain
		if ends(tried) || (!errors.As(tried, &unsure) && !errors.Is(tried, cf.ErrConflict) && !errors.Is(tried, errRecordsChanged)) {
			return tried
		}
	}
}

// sameRecords: list is what the user was shown.
func sameRecords(shown, list []model.DNSRecord) bool {
	return len(shown) == len(list) && !slices.ContainsFunc(list, func(r model.DNSRecord) bool {
		return !slices.ContainsFunc(shown, func(s model.DNSRecord) bool { return s.Same(r) })
	})
}

// create makes the record in place of old.
func (p *pass) create(ctx context.Context, h *model.CloudflareHostname, old []model.DNSRecord) error {
	fresh := h.CreateID == ""
	if fresh {
		h.CreateID = newCreateID()
		if err := p.set(ctx, h); err != nil {
			return err
		}
	}
	// never takes back a create id nothing was made with.
	never := func(err error) error {
		var gone abandoned
		if !fresh || errors.As(err, &gone) {
			return err
		}
		h.CreateID = ""
		return cmp.Or(p.set(ctx, h), err)
	}
	if err := p.connected(ctx); err != nil {
		return never(err)
	}
	rec := model.DNSRecord{Type: "CNAME", Name: h.Hostname, Content: p.target(), Proxied: true, Comment: recordComment(h.CreateID)}
	var made model.DNSRecord
	err := p.write(ctx, permDNSEdit, func() (err error) {
		if len(old) == 0 {
			made, err = p.u.d.API.CreateRecord(ctx, p.token, h.ZoneID, rec)
			return err
		}
		// The records are the user's: read once more, after everything that
		// takes time, they still have to be what was agreed on.
		now, err := p.u.d.API.Records(ctx, p.token, h.ZoneID, h.Hostname)
		if err != nil {
			return err
		}
		if !sameRecords(old, now) {
			return errRecordsChanged
		}
		ids := make([]string, len(old))
		for i, r := range old {
			ids[i] = r.ID
		}
		made, err = p.u.d.API.ReplaceRecords(ctx, p.token, h.ZoneID, ids, rec)
		return err
	})
	var unsure cf.Uncertain
	if errors.As(err, &unsure) {
		return err
	}
	if err != nil {
		return never(err)
	}
	err = p.recorded(ctx, h, made)
	if errors.Is(err, errClaimGone) {
		// Nobody would ever remove it.
		return p.write(ctx, permDNSEdit, func() error { return p.u.d.API.DeleteRecord(ctx, p.token, h.ZoneID, made.ID) })
	}
	return err
}

// recorded: r is the hostname's record.
func (p *pass) recorded(ctx context.Context, h *model.CloudflareHostname, r model.DNSRecord) error {
	if err := p.dropConsent(ctx, h); err != nil {
		return err
	}
	if h.State == model.HostnameActive && h.RecordID == r.ID && h.Error == "" {
		return nil
	}
	h.RecordID, h.State, h.Conflict, h.Error = r.ID, model.HostnameActive, nil, ""
	return p.set(ctx, h)
}

// conflict shows the user what is in the way.
func (p *pass) conflict(ctx context.Context, h *model.CloudflareHostname, list []model.DNSRecord) error {
	if err := p.dropConsent(ctx, h); err != nil {
		return err
	}
	if h.State == model.HostnameConflict && h.Error == "" && slices.Equal(h.Conflict, list) {
		return nil
	}
	h.State, h.Conflict, h.Error = model.HostnameConflict, list, ""
	return p.set(ctx, h)
}

// dropConsent ends the consent this pass read; one given since stays.
func (p *pass) dropConsent(ctx context.Context, h *model.CloudflareHostname) error {
	if len(h.Replace) == 0 {
		return nil
	}
	if _, err := p.u.d.Repo.ClearReplace(ctx, p.l, h.Hostname, h.Replace); err != nil {
		return stored(err)
	}
	h.Replace = nil
	return nil
}

// What is over.

// tidy deletes the claims that were removed and, when none is left or the
// account is being disconnected, the tunnel; then the row, unless the server's
// agent still has something to tell.
func (p *pass) tidy(ctx context.Context) error {
	for _, h := range p.claims {
		// Without a token the routes can't be written; the stored hash keeps
		// saying so.
		if !h.Removing || madeRecord(h) || (p.token != "" && !p.configured()) {
			continue
		}
		deleted, err := p.u.d.Repo.DeleteHostname(ctx, p.l, h.Hostname, p.t.WantRev)
		if err != nil {
			return stored(err)
		}
		p.changed = p.changed || deleted
	}
	written := p.configured()
	var err error
	if p.claims, err = p.u.d.Repo.ListServerHostnames(ctx, p.t.ServerID); err != nil {
		return stored(err)
	}
	made := func() bool { return p.t.TunnelID != "" || p.t.CreateID != "" }
	if made() && p.token != "" && written && (len(p.claims) == 0 || p.disconnecting()) && !slices.ContainsFunc(p.claims, madeRecord) {
		if err := p.removeTunnel(ctx); err != nil {
			return err
		}
	}
	quiet := p.gone || ((len(p.st.Held) == 0 || p.acked) &&
		!slices.ContainsFunc(p.st.Apps, func(a command.TunnelApp) bool { return len(a.Routes) > 0 }))
	if made() || len(p.claims) > 0 || !quiet {
		return nil
	}
	p.deleted, err = p.u.d.Repo.DeleteTunnel(ctx, p.l, p.t.WantRev)
	return stored(err)
}

func (p *pass) removeTunnel(ctx context.Context) error {
	if p.t.TunnelID == "" {
		id, err := p.findTunnel(ctx)
		if errors.Is(err, cf.ErrNotFound) {
			if !p.w.secondLook(p.t.CreateID) {
				p.soon = true
				return nil
			}
			return p.forgetTunnel(ctx)
		}
		if err != nil {
			return err
		}
		if err := p.setTunnel(ctx, p.t.CreateID, id); err != nil {
			return err
		}
	}
	if !p.gone && p.knows && !offline(p.t, p.u.now()) {
		err := p.command(ctx, command.TunnelSetRequest{Remove: p.t.TunnelID})
		if ends(err) {
			return err
		}
		if err != nil {
			// Its next report has it removed (see answer).
			p.u.d.Log.Warn("cloudflare: stop a server's connector", "error", err, "server_id", p.t.ServerID)
		}
	}
	if err := p.deleteTunnel(ctx); err != nil {
		return err
	}
	return p.forgetTunnel(ctx)
}

// end writes down how the pass ended and frees the lease. err is what ended
// it early.
func (p *pass) end(ctx context.Context, err error) {
	log, org, server := p.u.d.Log, p.t.OrgID, p.l.ServerID
	var gone abandoned
	if errors.As(err, &gone) {
		if !errors.Is(err, context.Canceled) {
			log.Warn("cloudflare: a pass was abandoned", "error", err, "server_id", server)
		}
		return
	}
	if p.deleted {
		// A disconnect that began meanwhile finds no server with work.
		p.u.endDisconnect(ctx, org)
		p.u.notify(ctx, org, server)
		return
	}
	var limited cf.RateLimited
	if err != nil && !errors.Is(err, errLookAgain) {
		p.fail(ctx, err)
	}
	now, done, attempts, verified := p.u.now(), p.t.DoneRev, p.t.Attempts, false
	var wait time.Duration // 0: none
	switch {
	case errors.As(err, &limited):
		wait = limited.RetryAfter
		p.w.pause(org, now.Add(wait))
	case errors.Is(err, errLookAgain):
		wait = p.u.t.LookAgain
	case errors.Is(err, cf.ErrUnauthorized) && !p.disconnecting():
		// Nothing is done until the user connects again, which raises
		// want_rev; it is raised already when the token was replaced meanwhile.
		applied, serr := p.u.d.Repo.SetConnectionState(ctx, org, p.conn.TokenEncrypted, model.CloudflareConnUnauthorized, refusedText(p.conn).Error())
		if serr != nil {
			log.Warn("cloudflare: note a refused token", "error", serr, "org_id", org)
			return // the next pass finds out again
		}
		if applied {
			p.u.notify(ctx, org, "")
		}
		done, attempts, p.text = p.t.WantRev, 0, ""
	case p.err != nil:
		wait = backoff(p.u.t, attempts)
		attempts++
	case p.soon:
		wait = max(p.u.t.LookAgain, backoff(p.u.t, attempts))
		attempts++
	default:
		done, attempts = p.t.WantRev, 0
		verified = p.t.TunnelID != "" && p.token != "" && (p.verify || p.created)
	}
	if wait == 0 && !verified && p.t.VerifiedAt != nil && now.Sub(*p.t.VerifiedAt) >= p.u.t.Verify {
		wait = p.u.t.Verify // it can't be read back now
	}
	if p.err != nil {
		text := reads(ctx, p.err)
		log.Warn("cloudflare: a server is not done", "error", text, "server_id", server)
		if p.disconnecting() && text != p.conn.Error {
			if _, err := p.u.d.Repo.SetConnectionState(ctx, org, p.conn.TokenEncrypted, model.CloudflareConnDisconnecting, text); err != nil {
				log.Warn("cloudflare: note a failed disconnect", "error", err, "org_id", org)
			}
			p.changed = true
		}
	}
	var next *time.Time
	if wait > 0 {
		at := now.Add(wait)
		next = &at
		p.w.lookAgain(server, at)
	}
	if err := p.u.d.Repo.Finish(ctx, p.l, done, next, attempts, p.text, verified); err != nil {
		if ctx.Err() == nil {
			log.Warn("cloudflare: finish a pass", "error", err, "server_id", server)
		}
		return
	}
	// The connection as it is now decides, not the one this pass read: a
	// disconnect that found the lease left its end to this.
	p.u.endDisconnect(ctx, org)
	if p.changed || p.text != p.t.Error {
		p.u.notify(ctx, org, server)
	}
}

// backoff is the wait after attempts others in a row.
func backoff(t Timing, attempts int64) time.Duration {
	wait := t.RetryMin
	for ; attempts > 0 && wait < t.RetryMax; attempts-- {
		wait *= 2
	}
	return min(wait, t.RetryMax)
}
