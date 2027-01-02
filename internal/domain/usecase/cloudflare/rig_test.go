package cloudflare

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/pkg/crypto"
	"winterflow/pkg/crypto/cryptotest"
)

// agent is a server's agent as internal/app/agent's TunnelService behaves:
// what it reports, which ports it holds and when it lets go of them. It checks
// what every tunnel.set may do.
type agent struct {
	r        *rig
	serverID string
	keyDir   string

	mu         sync.Mutex
	offline    bool // commands fail and nothing is reported
	epoch, seq int64
	apps       map[string][]command.TunnelRoute
	unreadable map[string]bool
	ports      map[int]*heldPort
	// stored is the tunnel in tunnel.json, label the one its container has.
	stored, label string
	ack           command.TunnelAck
	sets          []command.TunnelSetRequest
	// block, when set, holds every command back until it is closed.
	block chan struct{}
}

// heldPort is freed at a report; zero while an app has it.
type heldPort struct {
	apps  []string
	freed command.TunnelAck
}

func (a *agent) set(req command.TunnelSetRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.r.t
	if a.offline {
		return errors.New("the agent is not connected")
	}
	a.sets = append(a.sets, req)
	acks := req.Ack != command.TunnelAck{}
	if acks && req.Remove != "" {
		t.Errorf("an acknowledgement beside a removal: %+v", req)
	}
	if (req.TunnelID == "") != (req.Token == "") {
		t.Errorf("a tunnel without its token: %+v", req)
	}
	if acks {
		a.r.note("ack")
		a.checkAck(req.Ack)
		if a.ack.Before(req.Ack) {
			a.ack = req.Ack
		}
		a.release()
	}
	if req.Remove != "" {
		a.r.note("remove connector")
		if a.stored == req.Remove {
			a.stored = ""
		}
		if a.label == req.Remove {
			a.label = ""
		}
	}
	if req.TunnelID != "" {
		a.r.note("run connector")
		plain, err := crypto.DecryptWithPrivateKey(a.keyDir+"/agent.key", req.Token)
		var token struct{ T string }
		raw, _ := base64.StdEncoding.DecodeString(plain)
		if err != nil || json.Unmarshal(raw, &token) != nil || token.T != req.TunnelID {
			t.Errorf("the token of %s is not its own: %v", req.TunnelID, err)
		}
		if a.r.cf.Config(req.TunnelID) == nil {
			t.Error("a connector was started before the routes were written")
		}
		a.stored, a.label = req.TunnelID, req.TunnelID
		a.r.cf.Connect(req.TunnelID)
	}
	return nil
}

func rulePorts(rules []cf.Rule) (ports []int) {
	for _, r := range rules {
		if p, err := strconv.Atoi(strings.TrimPrefix(r.Service, "http://127.0.0.1:")); err == nil {
			ports = append(ports, p)
		}
	}
	return ports
}

// checkAck: no port that the report and the acknowledgement alone would free
// may still be routed, neither by the tunnel the connector runs nor by the
// server's own.
func (a *agent) checkAck(ack command.TunnelAck) {
	tunnels := []string{a.label}
	if row, err := a.r.repo.GetTunnel(context.Background(), a.serverID); err == nil {
		tunnels = append(tunnels, row.TunnelID)
	}
	if (command.TunnelAck{Epoch: a.epoch, Seq: a.seq}).Before(ack) {
		a.r.t.Errorf("a report nobody sent is acknowledged: %+v", ack)
	}
	for p, h := range a.ports {
		if h.freed == (command.TunnelAck{}) || ack.Before(h.freed) {
			continue
		}
		for _, id := range tunnels {
			for _, routed := range rulePorts(a.r.cf.Config(id)) {
				if routed == p {
					a.r.t.Errorf("port %d is acknowledged as free while Cloudflare routes to it", p)
				}
				if p == allPorts && !a.used(routed) && a.stored == "" {
					a.r.t.Errorf("every port is let go while Cloudflare routes to %d and no connector would tell", routed)
				}
			}
		}
	}
}

func (a *agent) used(p int) bool {
	h := a.ports[p]
	return h != nil && h.freed == command.TunnelAck{}
}

// release lets go of what nothing can lead to any more.
func (a *agent) release() {
	var applied []int
	if a.label != "" {
		applied = rulePorts(a.r.cf.Config(a.label))
	}
	for p, h := range a.ports {
		if h.freed == (command.TunnelAck{}) || a.ack.Before(h.freed) || slices.Contains(applied, p) {
			continue
		}
		if a.label != "" && a.stored == "" {
			continue // the applied configuration is not known
		}
		delete(a.ports, p)
		if p == allPorts {
			for _, named := range applied {
				if a.ports[named] == nil {
					a.ports[named] = &heldPort{freed: command.TunnelAck{Epoch: a.epoch, Seq: a.seq + 1}}
				}
			}
		}
	}
}

// state is the next report.
func (a *agent) state() command.TunnelState {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.release()
	a.seq++
	at := command.TunnelAck{Epoch: a.epoch, Seq: a.seq}
	st := command.TunnelState{Epoch: a.epoch, Seq: a.seq, Held: []int{}, Serving: []string{}, Container: command.TunnelContainerNone}
	users := map[int][]string{}
	for id, routes := range a.apps {
		if a.unreadable[id] {
			continue
		}
		st.Apps = append(st.Apps, command.TunnelApp{AppID: id, Routes: slices.Clone(routes)})
		for _, rt := range routes {
			users[rt.Port] = append(users[rt.Port], id)
		}
	}
	for p, by := range users {
		if a.ports[p] == nil {
			a.ports[p] = &heldPort{}
		}
		a.ports[p].apps = by
	}
	for p, h := range a.ports {
		switch {
		case len(users[p]) > 0, slices.ContainsFunc(h.apps, func(id string) bool { return a.unreadable[id] }):
			h.freed = command.TunnelAck{}
		case h.freed == command.TunnelAck{}:
			h.freed = at
		}
		if h.freed != (command.TunnelAck{}) {
			st.Held = append(st.Held, p)
		}
	}
	switch {
	case a.stored != "":
		st.TunnelID, st.Container = a.stored, command.TunnelContainerRunning
		if slices.ContainsFunc(a.r.cf.Tunnels(), func(t cftest.Tunnel) bool { return t.ID == a.stored }) {
			st.Connections = 4
			for _, rule := range a.r.cf.Config(a.stored) {
				if rule.Hostname != "" {
					st.Serving = append(st.Serving, rule.Hostname)
				}
			}
		}
	case a.label != "":
		st.TunnelID, st.Container = a.label, command.TunnelContainerUnmanaged
	}
	return st
}

// lose is a restart that finds no tunnel.json; without its container the
// connector is not even named.
func (a *agent) lose(container bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.epoch, a.seq, a.stored, a.ack = a.epoch+1, 0, "", command.TunnelAck{}
	if !container {
		a.label = ""
	}
	a.ports = map[int]*heldPort{allPorts: {}}
}

func (a *agent) setOffline(off bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.offline = off
}

func (a *agent) setUnreadable(appID string, un bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unreadable[appID] = un
}

func (a *agent) holds() (ports []int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for p := range a.ports {
		ports = append(ports, p)
	}
	slices.Sort(ports)
	return ports
}

func (a *agent) connector() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.label
}

func (a *agent) seen() []command.TunnelSetRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sets)
}

// rig is env with a worker, agents that act on tunnel.set and a log of what
// changed at Cloudflare and on the agents.
type rig struct {
	*env
	w      *worker
	agents map[string]*agent
	api    *cf.Client

	logMu    sync.Mutex
	log      []string
	requests int
	// hook runs before each request to Cloudflare.
	hook func(method, path string)
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{env: newEnv(t), agents: map[string]*agent{}}
	for _, id := range []string{srv1, srv2, srv3} {
		a := &agent{r: r, serverID: id, keyDir: t.TempDir(), epoch: 1, apps: map[string][]command.TunnelRoute{},
			unreadable: map[string]bool{}, ports: map[int]*heldPort{}}
		pub := cryptotest.AgentKey(t, a.keyDir)
		point, err := pub.Bytes()
		r.must(err)
		dbtest.Exec(t, r.d, `INSERT INTO server_capabilities (server_id, name, value, updated_at) VALUES (?, 'public_key', ?, '2026-12-23 00:00:00')`,
			id, base64.StdEncoding.EncodeToString(point))
		r.agents[id] = a
	}
	r.agents[srv1].apps[appA] = nil
	r.agents[srv3].apps[appB] = nil
	r.agents[srv2].apps[appC] = nil
	r.api = r.deps.API.(*cf.Client)
	r.deps.Dispatcher = r
	r.start(r.deps)
	r.cf.OnRequest(func(method, path string) {
		r.logMu.Lock()
		r.requests++
		hook := r.hook
		r.logMu.Unlock()
		if hook != nil {
			hook(method, path)
		}
		if method != "GET" {
			r.note(map[string]string{"POST": "create ", "PUT": "write ", "DELETE": "delete "}[method] + whatOf(path))
		}
	})
	return r
}

func whatOf(path string) string {
	switch {
	case strings.HasSuffix(path, "/batch"):
		return "batch"
	case strings.Contains(path, "dns_records"):
		return "record"
	case strings.HasSuffix(path, "/configurations"):
		return "config"
	}
	return "tunnel"
}

// start is a new process on the same database.
func (r *rig) start(d Deps) {
	r.uc = New(d)
	r.w = newWorker(r.uc)
}

func (r *rig) note(what string) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	r.log = append(r.log, what)
}

// take is the log since the last take.
func (r *rig) take() []string {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	out := r.log
	r.log = nil
	return out
}

func (r *rig) asked() int {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	return r.requests
}

func (r *rig) onCloudflare(f func(method, path string)) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	r.hook = f
}

func (r *rig) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	req, ok := in.Payload.(command.TunnelSetRequest)
	if in.Type != command.TypeTunnelSet || !ok {
		return "", errors.New("not a tunnel.set")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	a := r.agents[in.AgentID]
	a.mu.Lock()
	block := a.block
	a.mu.Unlock()
	if block != nil {
		go func() {
			<-block
			in.OnResult(port.CommandResult{Error: "too late"})
		}()
		return "req", nil
	}
	if err := a.set(req); err != nil {
		in.OnResult(port.CommandResult{Error: err.Error()})
	} else {
		in.OnResult(port.CommandResult{Success: true, Payload: []byte("{}")})
	}
	return "req", nil
}

// save is a user's save of the app: the claims, then the agent has it, and its
// answer ends the grace of the others.
func (r *rig) save(serverID, appID string, routes ...command.TunnelRoute) {
	r.t.Helper()
	var names []string
	for _, rt := range routes {
		names = append(names, rt.Hostname)
	}
	r.must(r.uc.ClaimTunnel(r.ctx(), serverID, appID, names))
	r.edit(serverID, appID, routes...)
	r.must(r.uc.EndGraceTunnel(r.ctx(), serverID, appID, names, time.Time{}))
}

// edit changes the app on the server only.
func (r *rig) edit(serverID, appID string, routes ...command.TunnelRoute) {
	a := r.agents[serverID]
	a.mu.Lock()
	defer a.mu.Unlock()
	a.apps[appID] = routes
}

// report has every agent that is online report.
func (r *rig) report() {
	r.t.Helper()
	for _, id := range []string{srv1, srv2, srv3} {
		a := r.agents[id]
		a.mu.Lock()
		off := a.offline
		a.mu.Unlock()
		if !off {
			r.uc.OnState(context.Background(), id, a.state())
			r.idle()
		}
	}
}

// look runs what is due, once, as Run does at a tick.
func (r *rig) look() {
	r.w.sweep(context.Background())
	r.w.look(context.Background())
	r.w.wait()
}

// round is a minute: the agents report and the worker runs.
func (r *rig) round() {
	r.report()
	r.look()
	r.pass(time.Minute)
}

// removeServer deletes the server as the servers page does; its agent goes
// silent.
func (r *rig) removeServer(id string) {
	r.t.Helper()
	r.agents[id].setOffline(true)
	r.must(r.d.Tx.WithTx(r.ctx(), func(ctx context.Context) error {
		if _, err := r.d.Tx.Querier(ctx).ExecContext(ctx, `DELETE FROM servers WHERE server_id = '`+id+`'`); err != nil {
			return err
		}
		return r.repo.RemoveForServer(ctx, id)
	}))
}

// disconnectServer has the server leave the cloud, as its repository does.
func (r *rig) disconnectServer(id string) {
	r.t.Helper()
	r.agents[id].setOffline(true)
	r.must(r.d.Tx.WithTx(r.ctx(), func(ctx context.Context) error {
		if _, err := r.d.Tx.Querier(ctx).ExecContext(ctx, `UPDATE servers SET disconnected_at = '2027-01-01 00:00:00' WHERE server_id = '`+id+`'`); err != nil {
			return err
		}
		return r.repo.RemoveForServer(ctx, id)
	}))
}

// busy: a server has work, waits for another try, a pass that ended early, or held ports.
func (r *rig) busy() bool {
	for _, id := range []string{srv1, srv2, srv3} {
		row, err := r.repo.GetTunnel(context.Background(), id)
		if errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			r.t.Fatal(err)
		}
		if row.WantRev > row.DoneRev || row.LeaseOwner != "" || len(lastReport(row).Held) > 0 ||
			r.due(id) || (row.NextAt != nil && row.NextAt.Sub(r.clock()) <= r.uc.t.RetryMax) {
			return true
		}
	}
	return false
}

// settle runs rounds until nothing is left to do.
func (r *rig) settle() {
	r.t.Helper()
	r.settleWhile(func() bool { return true })
	if r.busy() {
		row, _ := r.repo.GetTunnel(context.Background(), srv1)
		r.t.Errorf("not settled: %+v, report %s", row, row.Report)
	}
}

func (r *rig) settleWhile(alive func() bool) {
	quiet := 0
	for range 60 {
		r.round()
		if !alive() {
			return
		}
		if quiet++; r.busy() {
			quiet = 0
		}
		if quiet == 2 {
			return
		}
	}
}

func (r *rig) tunnelRow(serverID string) model.CloudflareTunnel {
	r.t.Helper()
	t, err := r.uc.tunnel(r.ctx(), serverID)
	r.must(err)
	return t
}

func (r *rig) publication(serverID, hostname string) Publication {
	r.t.Helper()
	v, err := r.uc.Publications(r.ctx(), org1, serverID, "")
	r.must(err)
	for _, p := range v.Publications {
		if p.Hostname == hostname {
			return p
		}
	}
	return Publication{}
}

func (r *rig) wantStatus(serverID, hostname string, want PublicationStatus) Publication {
	r.t.Helper()
	p := r.publication(serverID, hostname)
	if p.Status != want {
		r.t.Errorf("%s is %q (%s), want %q", hostname, p.Status, p.Error, want)
	}
	return p
}

// named are the zone's records of that name.
func (r *rig) named(hostname string) []model.DNSRecord {
	return slices.DeleteFunc(r.cf.Records("example.com"), func(rec model.DNSRecord) bool { return rec.Name != hostname || rec.Type == "TXT" })
}

// wantLive checks one of org1's hostnames everywhere.
func (r *rig) wantLive(serverID, hostname string, hostPort int) {
	r.t.Helper()
	r.wantStatus(serverID, hostname, StatusLive)
	id := r.tunnelRow(serverID).TunnelID
	recs := r.named(hostname)
	if len(recs) != 1 || recs[0].Type != "CNAME" || recs[0].Content != id+".cfargotunnel.com" || !recs[0].Proxied ||
		!strings.HasPrefix(recs[0].Comment, "Managed by Winterflow (") {
		r.t.Errorf("%s: records %+v", hostname, recs)
	}
	if !slices.Contains(r.cf.Config(id), cf.Rule{Hostname: hostname, Service: fmt.Sprintf("http://127.0.0.1:%d", hostPort)}) {
		r.t.Errorf("%s: config %+v", hostname, r.cf.Config(id))
	}
}

// ours are the tunnels Winterflow made.
func (r *rig) ours() []cftest.Tunnel {
	return slices.DeleteFunc(r.cf.Tunnels(), func(t cftest.Tunnel) bool { return !strings.HasPrefix(t.Name, "winterflow-") })
}

// foreign puts a tunnel and records of the user's into the account; the
// answer checks that they are as they were.
func (r *rig) foreign() (check func()) {
	r.t.Helper()
	_, err := r.api.CreateTunnel(r.ctx(), r.cf.Token, r.cf.AccountID, "by-hand")
	r.must(err)
	recs := []model.DNSRecord{
		r.cf.AddRecord("example.com", model.DNSRecord{Type: "A", Name: "www.example.com", Content: "203.0.113.7"}),
		r.cf.AddRecord("example.com", model.DNSRecord{Type: "CNAME", Name: "old.example.com", Content: "example.org", Comment: "Managed by Winterflow"}),
	}
	r.take()
	return func() {
		r.t.Helper()
		if !slices.ContainsFunc(r.cf.Tunnels(), func(t cftest.Tunnel) bool { return t.Name == "by-hand" }) {
			r.t.Error("the user's tunnel is gone")
		}
		for _, rec := range recs {
			if !slices.Contains(r.cf.Records("example.com"), rec) {
				r.t.Errorf("the user's record changed: %+v", rec)
			}
		}
	}
}

// wantNothing: nothing of Winterflow's is left at Cloudflare.
func (r *rig) wantNothing() {
	r.t.Helper()
	if got := r.ours(); len(got) != 0 {
		r.t.Errorf("tunnels left: %+v", got)
	}
	for _, rec := range r.cf.Records("example.com") {
		if strings.Contains(rec.Comment, "Winterflow (") {
			r.t.Errorf("a record left: %+v", rec)
		}
	}
}
