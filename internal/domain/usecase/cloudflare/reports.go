package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/guard"
)

// stateTimeout bounds the database work of one report: it runs on the
// goroutine every agent event passes through.
const stateTimeout = 10 * time.Second

// allPorts among a report's held ports stands for every port: the agent lost
// its state.
const allPorts = 0

// OnState takes an agent's tunnel.state. The work it finds is the worker's,
// but for two commands that need nothing of Cloudflare: removing a connector
// of a tunnel that is not the server's, and acknowledging held ports on a
// server with no tunnel. Those leave on a goroutine of their own.
func (u *UseCase) OnState(ctx context.Context, serverID string, st command.TunnelState) {
	process := ctx // what is sent outlives this call, not the process
	ctx, cancel := context.WithTimeout(ctx, stateTimeout)
	defer cancel()
	info, err := u.liveServer(ctx, serverID)
	if errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrServerDisconnected) {
		u.mu.Lock()
		delete(u.nudges, serverID)
		u.mu.Unlock()
		return // deleted, or left the cloud, meanwhile
	}
	if err != nil {
		u.d.Log.Error("cloudflare: a report's server", "error", err, "server_id", serverID)
		return
	}
	serverID = info.ServerID
	before, err := u.tunnel(ctx, serverID)
	if err != nil {
		u.d.Log.Error("cloudflare: read a server's tunnel", "error", err, "server_id", serverID)
		return
	}
	changed, err := u.d.Repo.ApplyReport(ctx, info.OrgID, serverID, st, u.now())
	if err != nil {
		u.d.Log.Error("cloudflare: store a report", "error", err, "server_id", serverID)
		return
	}
	if changed {
		u.changedServer(ctx, info.OrgID, serverID)
	} else if offline(before, u.now()) {
		u.notify(ctx, info.OrgID, serverID) // it is back
	}
	if err := u.answer(ctx, process, serverID, st); err != nil {
		u.d.Log.Error("cloudflare: answer a report", "error", err, "server_id", serverID)
	}
}

// answer does what a stored report asks for besides a pass. What it sends ends
// with process.
func (u *UseCase) answer(ctx, process context.Context, serverID string, st command.TunnelState) error {
	t, err := u.d.Repo.GetTunnel(ctx, serverID)
	stored := err == nil
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return err
	}
	at := command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}
	if stored && (command.TunnelAck{Epoch: t.Epoch, Seq: t.Seq}) != at {
		return nil // an old report, or one a newer has overtaken
	}
	if err := u.nudge(ctx, serverID, t, st); err != nil {
		return err
	}
	if waitsForAgent(t.Error) && t.WantRev == t.DoneRev {
		// The same report as before the silence changes nothing by itself.
		if err := u.d.Repo.Bump(ctx, serverID); err != nil {
			return err
		}
		u.wakeWorker()
	}
	var req command.TunnelSetRequest
	if st.TunnelID != "" && st.TunnelID != t.TunnelID {
		req.Remove = st.TunnelID
	} else if len(st.Held) > 0 {
		// Never beside a removal, which may fail: that connector can still
		// lead to the ports. The report after it is acknowledged.
		unused, err := u.unused(ctx, serverID, t, st.Held)
		if err != nil {
			return err
		}
		if unused {
			req.Ack = at
		}
	}
	if req != (command.TunnelSetRequest{}) {
		u.send(process, serverID, req)
	}
	return nil
}

// unused reports whether nothing can lead Cloudflare to the held ports: the
// server has no tunnel, no pass is under way that could make one from an older
// report, and no claim that a later pass would publish still has one of them
// (one in its grace keeps its port). t was read before the claims.
func (u *UseCase) unused(ctx context.Context, serverID string, t model.CloudflareTunnel, held []int) (bool, error) {
	if t.TunnelID != "" || t.CreateID != "" || t.LeaseOwner != "" {
		return false, nil
	}
	claims, err := u.d.Repo.ListServerHostnames(ctx, serverID)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(claims, func(h model.CloudflareHostname) bool {
		return !h.Removing && h.Port != 0 && (slices.Contains(held, h.Port) || slices.Contains(held, allPorts))
	}), nil
}

// nudge is the wait before a server that needs its tunnel's token again gets
// another pass.
type nudge struct {
	next time.Time
	wait time.Duration
}

// nudge has the worker send the server's own tunnel anew when the agent lost
// its token: the connector is unmanaged, or the report names no tunnel though
// hostnames are published. Such a report repeats unchanged, so it asks for a
// pass itself, with a growing wait between two; one that is due already (a
// failed one waiting for its retry included) is left alone.
func (u *UseCase) nudge(ctx context.Context, serverID string, t model.CloudflareTunnel, st command.TunnelState) error {
	unmanaged := st.Container == command.TunnelContainerUnmanaged && st.TunnelID == t.TunnelID
	u.mu.Lock()
	if t.TunnelID == "" || (!unmanaged && st.TunnelID != "") {
		delete(u.nudges, serverID)
		u.mu.Unlock()
		return nil
	}
	n, now := u.nudges[serverID], u.now()
	u.mu.Unlock()
	if now.Before(n.next) || t.WantRev > t.DoneRev {
		return nil
	}
	if !unmanaged {
		if ok, err := u.published(ctx, t); err != nil || !ok {
			return err
		}
	}
	n.wait = min(max(2*n.wait, u.t.RetryMin), u.t.RetryMax)
	n.next = now.Add(n.wait)
	u.mu.Lock()
	u.nudges[serverID] = n
	u.mu.Unlock()
	if err := u.d.Repo.Bump(ctx, serverID); err != nil {
		return err
	}
	u.wakeWorker()
	return nil
}

// published reports whether the server's tunnel is to run: its connection is
// in use, and a hostname that stays has a port there.
func (u *UseCase) published(ctx context.Context, t model.CloudflareTunnel) (bool, error) {
	conn, err := u.connection(ctx, t.OrgID)
	if err != nil || conn == nil || conn.State != model.CloudflareConnActive {
		return false, err
	}
	claims, err := u.d.Repo.ListServerHostnames(ctx, t.ServerID)
	return slices.ContainsFunc(claims, func(h model.CloudflareHostname) bool { return !h.Removing && h.Port != 0 }), err
}

// send sends one tunnel.set off the caller's goroutine, which ends with ctx.
// One at a time per server: a report that comes meanwhile is repeated within a
// minute.
func (u *UseCase) send(ctx context.Context, serverID string, req command.TunnelSetRequest) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.sending[serverID] {
		return
	}
	u.sending[serverID] = true
	guard.Go(ctx, func() {
		defer func() {
			u.mu.Lock()
			delete(u.sending, serverID)
			u.mu.Unlock()
		}()
		if err := u.tunnelSet(ctx, serverID, req); err != nil {
			u.d.Log.Warn("cloudflare: tunnel.set", "error", err, "server_id", serverID)
		}
	})
}

// tunnelSet sends tunnel.set and waits for its outcome, at most
// command.TunnelSetWait. Its error is a sentence.
func (u *UseCase) tunnelSet(ctx context.Context, serverID string, req command.TunnelSetRequest) error {
	ctx, cancel := context.WithTimeout(ctx, command.TunnelSetWait)
	defer cancel()
	results, onResult := port.NewResultChan()
	if _, err := u.d.Dispatcher.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID, Type: command.TypeTunnelSet, Payload: req, OnResult: onResult, Wait: command.TunnelSetWait,
	}); err != nil {
		return errors.New(command.ExternalSentence("The server's agent could not be reached", err.Error()))
	}
	res, ok := port.AwaitResult(ctx, results, command.TunnelSetWait)
	if !ok {
		return errors.New("The server's agent did not answer in time.")
	}
	return agentError(res)
}

// agentError is a failed result as one sentence: the agent's own when it
// answered one (see TunnelService.outcome), else what it says after ours.
func agentError(res port.CommandResult) error {
	err := res.Err()
	if err == nil {
		return nil
	}
	text := err.Error()
	if text == bus.ErrDeliveryFailed {
		return errors.New("The server's agent could not be reached.")
	}
	lead := "The server's agent could not set up the tunnel"
	if r, _ := utf8.DecodeRuneInString(text); unicode.IsUpper(r) {
		lead = ""
	}
	return errors.New(command.ExternalSentence(lead, text))
}

// lastReport is the server's last report, an empty one when there is none.
func lastReport(t model.CloudflareTunnel) command.TunnelState {
	var st command.TunnelState
	if len(t.Report) > 0 && json.Unmarshal(t.Report, &st) != nil {
		return command.TunnelState{}
	}
	return st
}

// reportedApp is the app in the report; false when the report does not name it.
func reportedApp(st command.TunnelState, appID string) (command.TunnelApp, bool) {
	i := slices.IndexFunc(st.Apps, func(a command.TunnelApp) bool { return a.AppID == appID })
	if i < 0 {
		return command.TunnelApp{}, false
	}
	return st.Apps[i], true
}
