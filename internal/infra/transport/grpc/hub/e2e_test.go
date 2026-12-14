package hub_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/transport/bus"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/internal/infra/transport/grpc/hub"
	"winterflow/internal/infra/transport/grpc/proto"
	membus "winterflow/internal/infra/transport/mem/bus"
	hubsreg "winterflow/internal/infra/transport/redis/hubs"
	pkgcert "winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// issueHubCert makes HUB_CERT_DIR hold a CA and a hub certificate (with the
// winterflow-hub URI SAN agents require) for localhost and 127.0.0.1.
func issueHubCert(t *testing.T, cfg *config.ServerConfig) {
	t.Helper()
	if _, err := pkgcert.EnsureHubPKI(cfg.GetHubCertDir(), []string{"localhost", "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
}

// issueAgentCert writes a fresh agent key and a certificate with CN = cn,
// signed by the CA in HUB_CERT_DIR, where dialHub reads them.
func issueAgentCert(t *testing.T, cfg *config.ServerConfig, cn string) {
	t.Helper()
	if err := pkgcert.IssueAgentCert(cfg.GetHubCertDir(), cfg.GetHubCertDir(), cn); err != nil {
		t.Fatal(err)
	}
}

// freePort grabs an ephemeral port and releases it for the hub to bind.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprintf("%d", l.Addr().(*net.TCPAddr).Port)
}

func recvEvent(t *testing.T, ch <-chan bus.Message, wantKind bus.EventKind) bus.EventMessage {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case msg := <-ch:
			var ev bus.EventMessage
			if err := json.Unmarshal([]byte(msg.Payload), &ev); err != nil {
				t.Fatalf("bad event payload %q: %v", msg.Payload, err)
			}
			if ev.Kind == wantKind {
				return ev
			}
			// Skip interleaved kinds (e.g. server.online pulses).
		case <-deadline:
			t.Fatalf("timed out waiting for event kind %q", wantKind)
		}
	}
}

// allowAll is the e2e tests' authorizer when the API's answer is not what
// they exercise.
type allowAll struct{}

func (allowAll) Authorize(context.Context, string, string) (bus.AgentVerdict, string, error) {
	return bus.VerdictAllowed, "", nil
}

type e2eEnv struct {
	log *logger.Logger
	cfg *config.ServerConfig
	bus bus.Bus
	ctx context.Context
	hub *hub.Hub
}

// startHub generates a CA, a hub cert and an agent cert whose CN is agentCN,
// then runs a hub with mTLS over an in-process bus. auth nil means a
// BusAuthorizer over that bus with a short timeout.
func startHub(t *testing.T, agentCN string, auth hub.Authorizer) *e2eEnv {
	t.Helper()
	dir := t.TempDir()

	t.Setenv("HUB_CERT_DIR", filepath.Join(dir, "certs"))
	t.Setenv("HUB_HOST", "127.0.0.1")
	t.Setenv("HUB_PORT", freePort(t))
	t.Setenv("HUB_PUBLIC_ADDR", "hub-01.winterflow.dev:50051")
	t.Setenv("AGENT_DATA_DIR", filepath.Join(dir, "agent-data"))

	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "e2e"})
	cfg := config.NewServerConfig("distributed")

	issueHubCert(t, cfg)
	issueAgentCert(t, cfg, agentCN)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	b := membus.NewBus(log)
	if auth == nil {
		ba := hub.NewBusAuthorizer(b, cfg, cfg.GetHubID(), 300*time.Millisecond, log)
		if err := ba.Start(ctx); err != nil {
			t.Fatal(err)
		}
		auth = ba
	}
	h := hub.NewHub(log, cfg, b, auth)
	if err := h.StartBusBridge(ctx); err != nil {
		t.Fatal(err)
	}
	go func() { _ = h.ListenAndServe(ctx) }()
	t.Cleanup(func() {
		shutdownCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = h.Shutdown(shutdownCtx)
	})
	time.Sleep(100 * time.Millisecond) // let the listener bind
	return &e2eEnv{log: log, cfg: cfg, bus: b, ctx: ctx, hub: h}
}

// TestHubAgentRoundTripOverMTLS runs the real distributed path in-process:
// cert generation → hub with mTLS → agent connect/register/stream → command
// dispatch over the bus through the stream and back → agent-initiated event.
func TestHubAgentRoundTripOverMTLS(t *testing.T) {
	env := startHub(t, "agent-e2e", allowAll{})
	log, cfg, b, ctx := env.log, env.cfg, env.bus, env.ctx

	events, cancelEvents, err := b.Subscribe(ctx, cfg.GetBusEventsQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelEvents()
	responses, cancelResponses, err := b.Subscribe(ctx, cfg.GetBusResponseQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelResponses()

	// Agent side: real mTLS client, real dispatcher over a temp data dir.
	agent := grpcagent.NewAgent(log, cfg, "agent-e2e")
	agent.SetCapabilities(map[string]string{"os": "linux", "version": "test"})
	agent.SetFeatures(map[string]bool{"can_install": true})
	agent.SetDispatcher(appagent.NewDispatcher(dockercompose.NewRepository(cfg, log), nil, log))

	if err := agent.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := agent.Register(ctx); err != nil {
		t.Fatal(err)
	}
	if err := agent.StartStream(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = agent.Stop(stopCtx)
	})

	// 1. Registration published the agent's capabilities.
	capsEv := recvEvent(t, events, bus.EventCapabilities)
	if capsEv.ServerID != "agent-e2e" {
		t.Fatalf("capabilities event from %q", capsEv.ServerID)
	}
	var caps struct {
		Capabilities map[string]string `json:"capabilities"`
	}
	if err := json.Unmarshal(capsEv.Payload, &caps); err != nil || caps.Capabilities["os"] != "linux" {
		t.Fatalf("capabilities payload = %s (%v)", capsEv.Payload, err)
	}

	// 2. The immediate first heartbeat produced a liveness pulse (and marked
	// the stream active, so commands can be dispatched right away).
	if ev := recvEvent(t, events, bus.EventServerOnline); ev.ServerID != "agent-e2e" {
		t.Fatalf("online event from %q", ev.ServerID)
	}

	// 3. Full command round-trip: request queue → stream → dispatcher →
	// response queue, correlated by request id.
	if err := b.Publish(ctx, cfg.HubRequestQueue(cfg.GetHubID()), bus.CommandMessage{
		AgentID:   "agent-e2e",
		RequestID: "req-e2e-1",
		Type:      string(command.TypeAppsList),
		Payload:   []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-responses:
		var ntf model.Notification
		if err := json.Unmarshal([]byte(msg.Payload), &ntf); err != nil {
			t.Fatal(err)
		}
		if ntf.Ref != "req-e2e-1" || ntf.Status != model.NotificationStatusSuccess {
			t.Fatalf("notification = %+v", ntf)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no command result on the response queue")
	}

	// 4. Agent-initiated event rides the stream to the events queue.
	statusPayload, _ := json.Marshal(command.GetAppsStatusResponse{
		Apps: []command.AppStatus{{AppID: "a1", StatusCode: command.ContainerStatusActive}},
	})
	if err := agent.SendEvent(string(bus.EventAppsStatus), statusPayload); err != nil {
		t.Fatal(err)
	}
	appsEv := recvEvent(t, events, bus.EventAppsStatus)
	if appsEv.ServerID != "agent-e2e" {
		t.Fatalf("apps status event from %q", appsEv.ServerID)
	}
	var body command.GetAppsStatusResponse
	if err := json.Unmarshal(appsEv.Payload, &body); err != nil || len(body.Apps) != 1 || body.Apps[0].AppID != "a1" {
		t.Fatalf("apps status payload = %s (%v)", appsEv.Payload, err)
	}
}

// dialHub opens a raw mTLS client with the agent certificate, so a test can
// send what a real agent never would.
func dialHub(t *testing.T, cfg *config.ServerConfig) proto.AgentServiceClient {
	t.Helper()
	caPEM, err := os.ReadFile(cfg.GetAgentCACertPath())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	pair, err := tls.LoadX509KeyPair(cfg.GetAgentCertPath(), cfg.GetAgentKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	creds := credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: pool, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}})
	conn, err := grpc.NewClient(cfg.GetHubHost()+":"+cfg.GetHubPort(), grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return proto.NewAgentServiceClient(conn)
}

func register(ctx context.Context, c proto.AgentServiceClient, agentID string) error {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := c.RegisterAgent(cctx, &proto.RegisterAgentRequest{Base: &proto.BaseMessage{MessageId: "r", AgentId: agentID}})
	return err
}

// answerVerify plays the API's agent-auth responder with a fixed verdict.
func answerVerify(t *testing.T, env *e2eEnv, verdict bus.AgentVerdict, reason string) {
	t.Helper()
	bus.SubscribeJSON(env.ctx, env.bus, env.cfg.GetHubRequestsChannel(), env.log, func(req bus.HubRequest) {
		_ = env.bus.Publish(env.ctx, config.HubResponsesChannel(req.HubID), bus.HubResponse{RequestID: req.RequestID, Verdict: verdict, Reason: reason})
	})
}

func TestRegisterRejectsMismatchedAgentID(t *testing.T) {
	env := startHub(t, "srv-cert", allowAll{})
	err := register(env.ctx, dialHub(t, env.cfg), "srv-other")
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
}

func TestRegisterDeniedForUnknownServer(t *testing.T) {
	env := startHub(t, "srv-1", nil)
	answerVerify(t, env, bus.VerdictUnknown, "server not found")
	err := register(env.ctx, dialHub(t, env.cfg), "srv-1")
	if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "server not found") {
		t.Fatalf("err = %v, want PermissionDenied with the reason", err)
	}
}

// A server assigned to another hub is not a denial: the agent gets
// FailedPrecondition with the reason (it asks the API where to go), and the
// hub records no registration.
func TestRegisterMovedIsFailedPrecondition(t *testing.T) {
	env := startHub(t, "srv-1", nil)
	answerVerify(t, env, bus.VerdictMoved, "server belongs to another hub")
	client := dialHub(t, env.cfg)
	err := register(env.ctx, client, "srv-1")
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "server belongs to another hub") {
		t.Fatalf("err = %v, want FailedPrecondition with the reason", err)
	}
	sctx, cancel := context.WithTimeout(env.ctx, 5*time.Second)
	defer cancel()
	stream, err := client.AgentStream(sctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(&proto.AgentMessage{Message: &proto.AgentMessage_Event{Event: &proto.AgentEvent{
		Base: &proto.BaseMessage{AgentId: "srv-1"},
		Kind: string(bus.EventAppsStatus),
	}}})
	if _, err := stream.Recv(); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("stream err = %v, want Unauthenticated (no registration)", err)
	}
}

func TestRegisterAllowedByResponder(t *testing.T) {
	env := startHub(t, "srv-1", nil)
	answerVerify(t, env, bus.VerdictAllowed, "")
	if err := register(env.ctx, dialHub(t, env.cfg), "srv-1"); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterUnavailableWithoutResponder(t *testing.T) {
	env := startHub(t, "srv-1", nil)
	err := register(env.ctx, dialHub(t, env.cfg), "srv-1")
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want Unavailable", err)
	}
}

func TestStreamRejectsForeignAgentID(t *testing.T) {
	env := startHub(t, "srv-1", allowAll{})
	events, cancelEvents, err := env.bus.Subscribe(env.ctx, env.cfg.GetBusEventsQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelEvents()

	c := dialHub(t, env.cfg)
	if err := register(env.ctx, c, "srv-1"); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithTimeout(env.ctx, 5*time.Second)
	defer cancel()
	stream, err := c.AgentStream(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&proto.AgentMessage{Message: &proto.AgentMessage_Event{Event: &proto.AgentEvent{
		Base: &proto.BaseMessage{AgentId: "srv-victim"},
		Kind: string(bus.EventAppsStatus),
	}}}); err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
	// Registration published capabilities; the foreign event must not follow.
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case msg := <-events:
			var ev bus.EventMessage
			_ = json.Unmarshal([]byte(msg.Payload), &ev)
			if ev.Kind == bus.EventAppsStatus {
				t.Fatalf("foreign event published: %+v", ev)
			}
		case <-deadline:
			return
		}
	}
}

func TestRevokeClosesStream(t *testing.T) {
	env := startHub(t, "srv-1", allowAll{})
	responses, cancelResponses, err := env.bus.Subscribe(env.ctx, env.cfg.GetBusResponseQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelResponses()
	events, cancelEvents, err := env.bus.Subscribe(env.ctx, env.cfg.GetBusEventsQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelEvents()

	agent := grpcagent.NewAgent(env.log, env.cfg, "srv-1")
	agent.SetDispatcher(appagent.NewDispatcher(dockercompose.NewRepository(env.cfg, env.log), nil, env.log))
	if err := agent.Connect(env.ctx); err != nil {
		t.Fatal(err)
	}
	if err := agent.Register(env.ctx); err != nil {
		t.Fatal(err)
	}
	if err := agent.StartStream(env.ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = agent.Stop(stopCtx)
	})
	recvEvent(t, events, bus.EventServerOnline) // the stream is bound and heartbeating

	// A broadcast for another server changes nothing.
	if err := env.bus.Publish(env.ctx, env.cfg.GetHubBroadcastChannel(), bus.HubBroadcast{Type: bus.HubBroadcastRevoked, ServerID: "srv-2"}); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(200 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if !agent.IsStreamActive() {
			t.Fatal("stream closed by another server's revocation")
		}
	}

	if err := env.bus.Publish(env.ctx, env.cfg.GetHubBroadcastChannel(), bus.HubBroadcast{Type: bus.HubBroadcastRevoked, ServerID: "srv-1"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for agent.IsStreamActive() {
		if time.Now().After(deadline) {
			t.Fatal("stream still active after revocation")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The registration is gone: a command bounces as not connected.
	if err := env.bus.Publish(env.ctx, env.cfg.HubRequestQueue(env.cfg.GetHubID()), bus.CommandMessage{
		AgentID: "srv-1", RequestID: "req-after-revoke", Type: string(command.TypeAppsList), Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-responses:
		var ntf model.Notification
		if err := json.Unmarshal([]byte(msg.Payload), &ntf); err != nil {
			t.Fatal(err)
		}
		if ntf.Ref != "req-after-revoke" || ntf.Error != bus.ErrAgentNotConnected {
			t.Fatalf("notification = %+v", ntf)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result for the command")
	}
}

// openStream opens a raw stream and waits for the hub to acknowledge a
// heartbeat, so the stream is bound when it returns.
func openStream(t *testing.T, ctx context.Context, c proto.AgentServiceClient, agentID string) proto.AgentService_AgentStreamClient {
	t.Helper()
	stream, err := c.AgentStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&proto.AgentMessage{Message: &proto.AgentMessage_Heartbeat{Heartbeat: &proto.AgentHeartbeat{
		Base: &proto.BaseMessage{AgentId: agentID},
	}}}); err != nil {
		t.Fatal(err)
	}
	cmd, err := stream.Recv()
	if err != nil || cmd.GetHeartbeatResponse() == nil {
		t.Fatalf("heartbeat ack = %v, %v", cmd, err)
	}
	return stream
}

func TestStreamRequiresRegistration(t *testing.T) {
	env := startHub(t, "srv-1", allowAll{})
	events, cancelEvents, err := env.bus.Subscribe(env.ctx, env.cfg.GetBusEventsQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelEvents()
	responses, cancelResponses, err := env.bus.Subscribe(env.ctx, env.cfg.GetBusResponseQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelResponses()

	sctx, cancel := context.WithTimeout(env.ctx, 5*time.Second)
	defer cancel()
	stream, err := dialHub(t, env.cfg).AgentStream(sctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(&proto.AgentMessage{Message: &proto.AgentMessage_Event{Event: &proto.AgentEvent{
		Base: &proto.BaseMessage{AgentId: "srv-1"},
		Kind: string(bus.EventAppsStatus),
	}}})
	_ = stream.Send(&proto.AgentMessage{Message: &proto.AgentMessage_Response{Response: &proto.ResponseEnvelope{
		Base:      &proto.BaseResponse{AgentId: "srv-1"},
		RequestId: "forged",
	}}})
	if _, err := stream.Recv(); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("err = %v, want Unauthenticated", err)
	}
	select {
	case msg := <-events:
		t.Fatalf("event published for an unregistered agent: %s", msg.Payload)
	case msg := <-responses:
		t.Fatalf("response published for an unregistered agent: %s", msg.Payload)
	case <-time.After(300 * time.Millisecond):
	}
}

// A second stream of the same agent replaces the first; the first one's
// cleanup must not drop the second's registration, and a revocation reaches
// the live stream.
func TestSecondStreamReplacesFirst(t *testing.T) {
	env := startHub(t, "srv-1", allowAll{})
	c := dialHub(t, env.cfg)
	if err := register(env.ctx, c, "srv-1"); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
	defer cancel()
	first := openStream(t, sctx, c, "srv-1")
	second := openStream(t, sctx, c, "srv-1")

	if _, err := first.Recv(); status.Code(err) != codes.Aborted {
		t.Fatalf("first stream err = %v, want Aborted", err)
	}

	// The first handler has returned (its status arrived after its cleanup
	// ran); a command still reaches the second stream.
	if err := env.bus.Publish(env.ctx, env.cfg.HubRequestQueue(env.cfg.GetHubID()), bus.CommandMessage{
		AgentID: "srv-1", RequestID: "req-second", Type: string(command.TypeAppsList), Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	cmd, err := second.Recv()
	if err != nil || cmd.GetRequest().GetRequestId() != "req-second" {
		t.Fatalf("second stream got %v, %v", cmd, err)
	}

	if err := env.bus.Publish(env.ctx, env.cfg.GetHubBroadcastChannel(), bus.HubBroadcast{Type: bus.HubBroadcastRevoked, ServerID: "srv-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("second stream err after revoke = %v, want PermissionDenied", err)
	}
}

// reissueAgentCert signs a new agent certificate with the same CN (a
// different, CA-valid certificate) over the files dialHub reads.
func reissueAgentCert(t *testing.T, env *e2eEnv, cn string) {
	t.Helper()
	issueAgentCert(t, env.cfg, cn)
}

func TestStreamRejectsOtherCertWithSameCN(t *testing.T) {
	env := startHub(t, "srv-1", allowAll{})
	if err := register(env.ctx, dialHub(t, env.cfg), "srv-1"); err != nil {
		t.Fatal(err)
	}
	reissueAgentCert(t, env, "srv-1")

	sctx, cancel := context.WithTimeout(env.ctx, 5*time.Second)
	defer cancel()
	stream, err := dialHub(t, env.cfg).AgentStream(sctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(&proto.AgentMessage{Message: &proto.AgentMessage_Heartbeat{Heartbeat: &proto.AgentHeartbeat{
		Base: &proto.BaseMessage{AgentId: "srv-1"},
	}}})
	if _, err := stream.Recv(); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("err = %v, want Unauthenticated", err)
	}
}

// Registering again with a newly authorized certificate closes the stream of
// the old one and keeps the registration for the new one.
func TestReregisterWithNewCertClosesOldStream(t *testing.T) {
	env := startHub(t, "srv-1", allowAll{})
	oldClient := dialHub(t, env.cfg)
	if err := register(env.ctx, oldClient, "srv-1"); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
	defer cancel()
	oldStream := openStream(t, sctx, oldClient, "srv-1")

	reissueAgentCert(t, env, "srv-1")
	newClient := dialHub(t, env.cfg)
	if err := register(env.ctx, newClient, "srv-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := oldStream.Recv(); status.Code(err) != codes.Aborted {
		t.Fatalf("old stream err = %v, want Aborted", err)
	}

	newStream := openStream(t, sctx, newClient, "srv-1")
	if err := env.bus.Publish(env.ctx, env.cfg.HubRequestQueue(env.cfg.GetHubID()), bus.CommandMessage{
		AgentID: "srv-1", RequestID: "req-new-cert", Type: string(command.TypeAppsList), Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	cmd, err := newStream.Recv()
	if err != nil || cmd.GetRequest().GetRequestId() != "req-new-cert" {
		t.Fatalf("new stream got %v, %v", cmd, err)
	}
}

// dialAddr is dialHub against an explicit hub address.
func dialAddr(t *testing.T, cfg *config.ServerConfig, addr string) proto.AgentServiceClient {
	t.Helper()
	caPEM, err := os.ReadFile(cfg.GetAgentCACertPath())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	pair, err := tls.LoadX509KeyPair(cfg.GetAgentCertPath(), cfg.GetAgentKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	creds := credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: pool, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}})
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return proto.NewAgentServiceClient(conn)
}

// serveHub runs a hub for the HUB_PUBLIC_ADDR currently set, on its own
// loopback listener, and returns its address.
func serveHub(t *testing.T, ctx context.Context, log *logger.Logger, cfg *config.ServerConfig, b bus.Bus) (*hub.Hub, string) {
	t.Helper()
	h := hub.NewHub(log, cfg, b, allowAll{})
	if err := h.StartBusBridge(ctx); err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = h.Serve(lis) }()
	t.Cleanup(func() {
		shutdownCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = h.Shutdown(shutdownCtx)
	})
	return h, lis.Addr().String()
}

// Draining hub A (its Redis flag) moves its agent to hub B: A tells the
// agent to move and refuses it from then on, the agent (here a test client
// whose "ask the API" answers hub B) registers on B, and a command routed
// to B reaches it.
func TestDrainMovesAgentToAnotherHub(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HUB_CERT_DIR", filepath.Join(dir, "certs"))
	t.Setenv("AGENT_DATA_DIR", filepath.Join(dir, "agent-data"))
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "e2e"})
	cfg := config.NewServerConfig("distributed")
	issueHubCert(t, cfg)
	const agentID = "srv-move"
	issueAgentCert(t, cfg, agentID)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b := membus.NewBus(log)
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	reg := hubsreg.NewRegistry(rc)

	// The hub reads HUB_PUBLIC_ADDR when its bridge and drain watch start.
	t.Setenv("HUB_PUBLIC_ADDR", "hub-a.test:50051")
	hubA, addrA := serveHub(t, ctx, log, cfg, b)
	hub.SetDrainCheckEvery(hubA, 50*time.Millisecond)
	watched := hubA.StartDrainWatch(ctx, reg)
	t.Cleanup(func() { cancel(); <-watched })
	t.Setenv("HUB_PUBLIC_ADDR", "hub-b.test:50051")
	_, addrB := serveHub(t, ctx, log, cfg, b)
	where := func() string { return addrB } // the API's answer to "where to"

	responses, cancelResponses, err := b.Subscribe(ctx, cfg.GetBusResponseQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelResponses()

	// The agent streams on hub A.
	clientA := dialAddr(t, cfg, addrA)
	if err := register(ctx, clientA, agentID); err != nil {
		t.Fatal(err)
	}
	sctxA, cancelA := context.WithTimeout(ctx, 10*time.Second)
	defer cancelA()
	streamA := openStream(t, sctxA, clientA, agentID)

	if err := reg.SetDraining(ctx, "hub-a.test", true); err != nil {
		t.Fatal(err)
	}
	cmd, err := streamA.Recv()
	if err != nil || cmd.GetRequest().GetType() != string(command.HubMove) {
		t.Fatalf("hub A sent %v, %v; want hub.move", cmd, err)
	}
	cancelA() // the agent leaves hub A

	if err := register(ctx, clientA, agentID); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("draining hub A: register err = %v, want FailedPrecondition", err)
	}

	clientB := dialAddr(t, cfg, where())
	if err := register(ctx, clientB, agentID); err != nil {
		t.Fatal(err)
	}
	sctxB, cancelB := context.WithTimeout(ctx, 10*time.Second)
	defer cancelB()
	streamB := openStream(t, sctxB, clientB, agentID)

	if err := b.Publish(ctx, cfg.HubRequestQueue("hub-b.test"), bus.CommandMessage{
		AgentID: agentID, RequestID: "req-after-move", Type: string(command.TypeAppsList), Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	got, err := streamB.Recv()
	if err != nil || got.GetRequest().GetRequestId() != "req-after-move" {
		t.Fatalf("hub B sent %v, %v", got, err)
	}
	if err := streamB.Send(&proto.AgentMessage{Message: &proto.AgentMessage_Response{Response: &proto.ResponseEnvelope{
		Base:      &proto.BaseResponse{AgentId: agentID, ResponseCode: proto.ResponseCode_RESPONSE_CODE_SUCCESS},
		RequestId: "req-after-move",
		Type:      string(command.TypeAppsList),
		Payload:   []byte(`{}`),
	}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-responses:
		var ntf model.Notification
		if err := json.Unmarshal([]byte(msg.Payload), &ntf); err != nil {
			t.Fatal(err)
		}
		if ntf.Ref != "req-after-move" || ntf.Status != model.NotificationStatusSuccess {
			t.Fatalf("notification = %+v", ntf)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result for the command on hub B")
	}
}

// noPeers is a hub list without another hub: a stopping hub has nowhere to
// move its agents.
type noPeers struct{}

func (noPeers) Announce(context.Context, model.Hub, time.Duration) error { return nil }
func (noPeers) Withdraw(context.Context, string) error                   { return nil }
func (noPeers) List(context.Context) ([]model.Hub, error)                { return nil, nil }

// startAlone starts a hub that lists no other hub, so a stop moves nobody.
func startAlone(t *testing.T) *e2eEnv {
	t.Helper()
	env := startHub(t, "srv-1", allowAll{})
	ctx, cancel := context.WithCancel(env.ctx)
	announced := env.hub.StartAnnouncer(ctx, noPeers{})
	t.Cleanup(func() {
		cancel()
		<-announced
	})
	return env
}

// boundStream registers srv-1 and opens its stream; the heartbeat's answer
// proves the hub bound it.
func boundStream(t *testing.T, env *e2eEnv) proto.AgentService_AgentStreamClient {
	t.Helper()
	c := dialHub(t, env.cfg)
	if err := register(env.ctx, c, "srv-1"); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithTimeout(env.ctx, 30*time.Second)
	t.Cleanup(cancel)
	stream, err := c.AgentStream(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(heartbeat("srv-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	return stream
}

// sendCommand publishes a command for srv-1 and returns once the stream
// carried it.
func sendCommand(t *testing.T, env *e2eEnv, stream proto.AgentService_AgentStreamClient, requestID string) {
	t.Helper()
	if err := env.bus.Publish(env.ctx, env.cfg.HubRequestQueue(env.cfg.GetHubID()), bus.CommandMessage{
		AgentID: "srv-1", RequestID: requestID, Type: string(command.TypeAppsList), Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if req := msg.GetRequest(); req != nil && req.RequestId == requestID {
			return
		}
	}
}

func heartbeat(agentID string) *proto.AgentMessage {
	return &proto.AgentMessage{Message: &proto.AgentMessage_Heartbeat{Heartbeat: &proto.AgentHeartbeat{
		Base: &proto.BaseMessage{MessageId: "hb", AgentId: agentID},
	}}}
}

// A stopping hub ends its agents' streams once the drain is over instead of
// waiting out its deadline: GracefulStop alone waits for every stream, and
// an agent's stream never ends by itself.
func TestShutdownEndsAgentStreams(t *testing.T) {
	env := startAlone(t)
	stream := boundStream(t, env)

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	start := time.Now()
	if err := env.hub.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("shutdown took %v", took)
	}
	// Unavailable: the agent reconnects with its backoff (PermissionDenied
	// would count toward giving up).
	if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("stream ended with %v, want Unavailable", err)
	}
}

// The API answers a server's capabilities event with commands (apps.list,
// vars.sync, ...), so the hub must publish it only once the agent's stream
// can carry them: a command sent between registration and the stream would
// be dropped as "agent not connected".
func TestCapabilitiesWaitForTheStream(t *testing.T) {
	env := startHub(t, "srv-1", allowAll{})
	events, cancelEvents, err := env.bus.Subscribe(env.ctx, env.cfg.GetBusEventsQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelEvents()

	c := dialHub(t, env.cfg)
	if err := register(env.ctx, c, "srv-1"); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithTimeout(env.ctx, 5*time.Second)
	defer cancel()
	// The agent opens its stream a moment after registering.
	streams := make(chan proto.AgentService_AgentStreamClient, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		s, err := c.AgentStream(sctx)
		if err != nil {
			t.Errorf("open stream: %v", err)
			close(streams)
			return
		}
		if err := s.Send(heartbeat("srv-1")); err != nil {
			t.Errorf("heartbeat: %v", err)
		}
		streams <- s
	}()

	// Act as the API: send a command as soon as the server is announced.
	recvEvent(t, events, bus.EventCapabilities)
	if err := env.bus.Publish(env.ctx, env.cfg.HubRequestQueue(env.cfg.GetHubID()), bus.CommandMessage{
		AgentID:   "srv-1",
		RequestID: "req-on-connect",
		Type:      string(command.TypeAppsList),
		Payload:   []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}

	stream, ok := <-streams
	if !ok {
		return
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatalf("the on-connect command never reached the stream: %v", err)
		}
		if req := msg.GetRequest(); req != nil {
			if req.RequestId != "req-on-connect" {
				t.Fatalf("request %q, want req-on-connect", req.RequestId)
			}
			return
		}
	}
}

// A stopping hub lets a command already on an agent finish before it ends
// the stream: the reply has no other way back to the API.
func TestShutdownWaitsForCommandsInFlight(t *testing.T) {
	env := startAlone(t)
	responses, cancelResponses, err := env.bus.Subscribe(env.ctx, env.cfg.GetBusResponseQueue())
	if err != nil {
		t.Fatal(err)
	}
	defer cancelResponses()
	stream := boundStream(t, env)
	sendCommand(t, env, stream, "req-in-flight")

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done <- env.hub.Shutdown(ctx)
	}()
	// The command finishes while the hub is stopping.
	time.Sleep(500 * time.Millisecond)
	if err := stream.Send(&proto.AgentMessage{Message: &proto.AgentMessage_Response{Response: &proto.ResponseEnvelope{
		Base:      &proto.BaseResponse{MessageId: "r", AgentId: "srv-1", ResponseCode: proto.ResponseCode_RESPONSE_CODE_SUCCESS},
		RequestId: "req-in-flight",
		Type:      string(command.TypeAppsList),
		Payload:   []byte(`{}`),
	}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-responses:
		var ntf model.Notification
		if err := json.Unmarshal([]byte(msg.Payload), &ntf); err != nil {
			t.Fatal(err)
		}
		if ntf.Ref != "req-in-flight" || ntf.Status != model.NotificationStatusSuccess {
			t.Fatalf("notification = %+v", ntf)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reply of the command in flight never reached the API")
	}
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("shutdown took %v after the last reply", took)
	}
}

// A command that does not finish within the grace does not hold the stop.
func TestShutdownGraceForCommandsInFlightIsBounded(t *testing.T) {
	env := startAlone(t)
	hub.SetInflightGrace(env.hub, 500*time.Millisecond)
	stream := boundStream(t, env)
	sendCommand(t, env, stream, "req-never-answered")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	if err := env.hub.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if took := time.Since(start); took < 400*time.Millisecond || took > 3*time.Second {
		t.Fatalf("shutdown took %v, want about the grace", took)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("stream ended with %v, want Unavailable", err)
	}
}
