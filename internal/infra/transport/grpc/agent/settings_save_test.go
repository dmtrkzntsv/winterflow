package agent

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/agentsettings"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// blockingIngress holds Apply until released and records that it ended.
type blockingIngress struct {
	release, entered chan struct{}

	mu      sync.Mutex
	applied command.IngressSettings
	ended   int
}

func (b *blockingIngress) Apply(s command.IngressSettings) {
	b.mu.Lock()
	b.applied = s
	b.mu.Unlock()
	b.entered <- struct{}{}
	<-b.release
	b.mu.Lock()
	b.ended++
	b.mu.Unlock()
}

func (b *blockingIngress) Applied() command.IngressSettings {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.applied
}

func (b *blockingIngress) Status() command.IngressStatus { return command.IngressStatus{} }

type stillMonitor struct{ want command.MonitoringSettings }

func (m stillMonitor) Apply(command.MonitoringSettings)       {}
func (m stillMonitor) Applied() command.MonitoringSettings    { return m.want }
func (m stillMonitor) Running() (metrics bool, diskScan bool) { return m.want.Enabled, false }

// A settings.save whose stream ends while the proxy applies it is not cut
// short: the apply ends and the answer goes out on the next stream.
func TestSaveOutlivesRequest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_DATA_DIR", dir)
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	cfg := config.NewServerConfig("standalone")
	orch := dockercompose.NewRepository(cfg, log)
	store := orch.Settings()
	store.Init(func(string) (string, bool) { return "", false })
	board := agentsettings.NewBoard(log)
	vals := store.Load().Values
	ing := &blockingIngress{release: make(chan struct{}), entered: make(chan struct{}, 1), applied: vals.Ingress}
	svc := appagent.NewSettingsService(store, ing, stillMonitor{want: vals.Monitoring}, board, log)
	d := appagent.NewDispatcher(orch, nil, log)
	d.SetSettings(svc)

	a := NewAgent(log, cfg, "agent-1")
	life, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a.lifeCtx, a.detachedWait = life, time.Minute
	a.SetDispatcher(d)

	on := command.DefaultIngressSettings()
	on.Enabled = true
	in := command.IngressSettingsInput(on)
	payload, err := json.Marshal(command.SettingsSaveRequest{Ingress: &in, Bases: svc.Get().Bases})
	if err != nil {
		t.Fatal(err)
	}

	s1, s2 := newFakeStream(), newFakeStream()
	a.testStreamUp(s1)
	streamCtx, cancelStream := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.handleRequest(streamCtx, s1, &proto.RequestEnvelope{RequestId: "save-1", Type: string(command.TypeSettingsSave), Payload: payload})
		close(done)
	}()
	await(t, ing.entered, "the apply")

	// The hub drains: the stream ends while the proxy applies.
	cancelStream()
	a.testStreamDown()
	a.testStreamUp(s2)
	close(ing.release)
	await(t, done, "the answer")

	ing.mu.Lock()
	ended := ing.ended
	ing.mu.Unlock()
	if ended != 1 {
		t.Fatalf("applies ended = %d", ended)
	}
	if len(s1.sent) != 0 || len(s2.sent) != 1 {
		t.Fatalf("s1 = %d messages, s2 = %d", len(s1.sent), len(s2.sent))
	}
	resp := s2.sent[0].GetResponse()
	if resp.GetRequestId() != "save-1" || resp.GetBase().GetResponseCode() != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		t.Fatalf("answer = %+v", resp)
	}
	var got command.SettingsResponse
	if err := json.Unmarshal(resp.GetPayload(), &got); err != nil || !got.Settings.Ingress.Enabled {
		t.Fatalf("answer payload = %s, %v", resp.GetPayload(), err)
	}
	if !store.Load().Values.Ingress.Enabled {
		t.Fatal("the save was not written")
	}
}
