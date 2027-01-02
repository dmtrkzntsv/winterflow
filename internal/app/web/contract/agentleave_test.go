package contract_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"winterflow/internal/app/web/handler/agenthub"
	"winterflow/internal/app/web/handler/agentleave"
	"winterflow/internal/app/web/handler/monitoring"
	"winterflow/internal/app/web/handler/server"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/service/status"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/agentsig"
)

// disconnect asks for serverID to leave the cloud, signed by key.
func disconnect(t *testing.T, c *client, key *ecdsa.PrivateKey, serverID string, ts int64) *response {
	t.Helper()
	sig, err := agentsig.SignDisconnect(key, serverID, ts, "n")
	if err != nil {
		t.Fatal(err)
	}
	return disconnectSigned(t, c, sig, serverID, ts)
}

func disconnectSigned(t *testing.T, c *client, sig, serverID string, ts int64) *response {
	t.Helper()
	return c.do(t, call{Method: http.MethodPost, Path: "/api/v1/agent/disconnect",
		Body:   agentleave.LeaveRequest{ServerID: serverID, Timestamp: ts, Nonce: "n"},
		Header: http.Header{agentsig.Header: {sig}}})
}

// listedServer is the caller's server as get-servers answers it.
func listedServer(t *testing.T, c *client, id string) model.Server {
	t.Helper()
	var out server.GetServersResponse
	c.get(t, "/api/v1/server/get-servers", nil).expect(t, http.StatusOK).data(t, &out)
	for _, s := range out.Servers {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("server %s is not listed", id)
	return model.Server{}
}

func TestAgentDisconnectRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	agent, owner := e.anon(), e.claim(t)
	sid, key := e.enrolled(t, agent, owner)
	now := time.Now().Unix()

	stranger, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	foreign := disconnect(t, agent, stranger, sid, now).expect(t, http.StatusUnauthorized)
	unknown := disconnect(t, agent, key, "00000000-0000-0000-0000-0000000000ff", now).expect(t, http.StatusUnauthorized)
	if string(foreign.Body) != string(unknown.Body) {
		t.Fatalf("a stranger tells a server from none: %s, %s", foreign.Body, unknown.Body)
	}
	disconnect(t, agent, key, sid, now-3600).expect(t, http.StatusBadRequest)

	// A signature for the hub's address takes no server out, nor the reverse.
	sig, err := agentsig.Sign(key, agentsig.Payload(sid, now, "n"))
	if err != nil {
		t.Fatal(err)
	}
	disconnectSigned(t, agent, sig, sid, now).expect(t, http.StatusUnauthorized)
	if sig, err = agentsig.SignDisconnect(key, sid, now, "n"); err != nil {
		t.Fatal(err)
	}
	agent.do(t, call{Method: http.MethodPost, Path: "/api/v1/agent/hub",
		Body:   agenthub.WhereRequest{ServerID: sid, Timestamp: now, Nonce: "n"},
		Header: http.Header{agentsig.Header: {sig}}}).expect(t, http.StatusUnauthorized)

	if s := listedServer(t, owner, sid); s.DisconnectedAt != nil || len(e.revoked.list()) != 0 {
		t.Fatalf("server = %+v, revoked %v", s, e.revoked.list())
	}
}

func TestDisconnectRevokesAndKeepsHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	agent, owner := e.anon(), e.claim(t)
	sid, key := e.enrolled(t, agent, owner)
	e.publishEvent(t, bus.EventMessage{ServerID: sid, Kind: bus.EventServerMetrics, Payload: metricsSample(t, 37.5)})
	series := func() monitoring.ServerSeriesResponse {
		var out monitoring.ServerSeriesResponse
		owner.get(t, "/api/v1/metrics/server", url.Values{"server_id": {sid}, "range": {"1h"}}).expect(t, http.StatusOK).data(t, &out)
		return out
	}
	eventually(t, func() bool { return len(series().Points) == 1 })
	before, err := e.deps.ServerRepository.ActiveServerCertificate(e.dbCtx(t), sid)
	if err != nil || before == "" {
		t.Fatalf("no active certificate before: %v", err)
	}

	disconnect(t, agent, key, sid, time.Now().Unix()).expect(t, http.StatusOK)
	at := listedServer(t, owner, sid).DisconnectedAt
	if at == nil || time.Since(*at) > time.Minute {
		t.Fatalf("disconnected_at = %v", at)
	}
	if _, err := e.deps.ServerRepository.ActiveServerCertificate(e.dbCtx(t), sid); err == nil {
		t.Fatal("the certificate is still active")
	}
	if got := e.revoked.list(); !slices.Equal(got, []string{sid}) {
		t.Fatalf("revoked %v", got)
	}
	if got := series(); len(got.Points) != 1 {
		t.Fatalf("its charts went: %+v", got)
	}

	// A last report the agent had under way doesn't bring it back.
	e.publishEvent(t, bus.EventMessage{ServerID: sid, Kind: bus.EventServerOnline})
	time.Sleep(50 * time.Millisecond)
	var live server.GetServersStatusResponse
	owner.get(t, "/api/v1/server/get-servers-status", nil).expect(t, http.StatusOK).data(t, &live)
	for _, s := range live.Servers {
		if s.ServerID == sid && s.Liveness != status.LivenessUnknown {
			t.Fatalf("a disconnected server reads %s", s.Liveness)
		}
	}

	// The same again: the agent didn't get the answer.
	disconnect(t, agent, key, sid, time.Now().Unix()).expect(t, http.StatusOK)
	if again := listedServer(t, owner, sid).DisconnectedAt; again == nil || !again.Equal(*at) {
		t.Fatalf("disconnected_at moved from %v to %v", at, again)
	}

	// Its owner removes it; then it is as unknown as any.
	owner.post(t, "/api/v1/server/delete-server", server.DeleteServerRequest{ServerID: sid}).expect(t, http.StatusOK)
	disconnect(t, agent, key, sid, time.Now().Unix()).expect(t, http.StatusUnauthorized)
}

// refusesLeft are the routes, beside the Accepted ones, that do something with
// the server they name.
var refusesLeft = map[string]bool{
	"POST /api/v1/server/save-shared-variable": true,
	"POST /api/v1/shared-variables/resync":     true,
	"POST /api/v1/shared-variables/reload":     true,
	"GET /api/v1/cloudflare/check-hostname":    true,
	"POST /api/v1/cloudflare/replace-records":  true,
	"POST /api/v1/instance/update-instance":    true,
	"POST /api/v1/instance/upgrade-instance":   true,
	"POST /api/v1/cloudflare/publish-hostname": true,
	"POST /api/v1/cloudflare/retry":            true,
}

// Every route that sends its server a command says that the server left;
// what only reads the database goes on answering.
func TestDisconnectedServerGetsNoCommand(t *testing.T) {
	t.Parallel()
	hubs := &hubList{hubs: []model.Hub{{ID: "hub-01.test", PublicAddr: "hub-01.test:443", Capacity: 10, Accepting: true}}}
	e := newEnv(t, bootstrap.WithHubRegistry(hubs)) // the cloud's routing
	agent, owner := e.anon(), e.claim(t)
	sid, key := e.enrolled(t, agent, owner)
	if _, err := e.deps.ServerRepository.SaveCapabilities(e.dbCtx(t), sid, nil,
		map[string]bool{command.FeatureExec: true, command.FeatureSettings: true, command.FeatureRecoveryKeys: true}); err != nil {
		t.Fatal(err)
	}
	disconnect(t, agent, key, sid, time.Now().Unix()).expect(t, http.StatusOK)

	for _, rt := range table {
		name := rt.Method + " " + rt.Path
		p := probes[name]
		if p.valid == nil || p.consumesServer || p.console {
			continue
		}
		t.Run(name, func(t *testing.T) {
			r := owner.do(t, p.valid(sid))
			switch {
			case rt.Tag == "instances" && rt.Method == http.MethodPost && !refusesLeft[name]:
				r.expect(t, http.StatusNotFound) // the probes' template and instance are nowhere
			case rt.Accepted || refusesLeft[name]:
				if got := r.expect(t, http.StatusConflict).data(t, nil); got.Message != model.ErrServerDisconnected.Error() {
					t.Fatalf("message = %q", got.Message)
				}
			case r.Status >= http.StatusInternalServerError || r.Status == http.StatusConflict:
				t.Fatalf("status = %d: %s", r.Status, r.Body)
			}
		})
	}
	if n := e.agent.count(); n != 0 {
		t.Fatalf("%d command(s) reached the agent", n)
	}
}
