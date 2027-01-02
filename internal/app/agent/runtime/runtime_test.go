package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/logger"
)

// sentEvents is a sink that keeps the kinds it was given.
type sentEvents struct {
	mu    sync.Mutex
	kinds map[bus.EventKind]int
}

func (s *sentEvents) sink(kind bus.EventKind, _ []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kinds == nil {
		s.kinds = map[bus.EventKind]int{}
	}
	s.kinds[kind]++
	return nil
}

func (s *sentEvents) count(kind bus.EventKind) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kinds[kind]
}

// waitFor waits until an event of the kind was sent.
func (s *sentEvents) waitFor(t *testing.T, kind bus.EventKind) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); s.count(kind) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s event", kind)
		}
	}
}

// removeAtEnd removes dir, a folder the agent writes in, after the test. The
// agent's goroutines end by themselves shortly after the test's stop, and
// one may still write, or make the folder again, while it is removed: it is
// removed until it stays away for 50 ms. Call it after the last t.Setenv, so
// that the real environment is back only once they have ended.
func removeAtEnd(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		for gone, tries := 0, 0; gone < 5; tries++ {
			if tries == 200 {
				t.Errorf("%s can't be removed", dir)
				return
			}
			if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
				gone++
			} else {
				gone = 0
				_ = os.RemoveAll(dir)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// newTestRuntime is a runtime on an empty data folder, with a docker that
// always fails and a Docker socket that does not exist.
func newTestRuntime(t *testing.T) (*Runtime, *config.ServerConfig, *sentEvents, context.Context) {
	t.Helper()
	return newTestRuntimeIn(t, "standalone")
}

func newTestRuntimeIn(t *testing.T, mode string) (*Runtime, *config.ServerConfig, *sentEvents, context.Context) {
	t.Helper()
	bin, certs := t.TempDir(), t.TempDir()
	data, err := os.MkdirTemp("", "winterflow-test-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(bin, "none.sock"))
	t.Setenv("AGENT_DATA_DIR", data)
	t.Setenv("HUB_CERT_DIR", certs)
	// Tests wait for a metrics sample, whatever the environment says.
	t.Setenv("METRICS_ENABLED", "true")
	t.Setenv("INGRESS_ENABLED", "")
	_ = os.Unsetenv("INGRESS_ENABLED")
	removeAtEnd(t, data)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := config.NewServerConfig(mode)
	sent := &sentEvents{}
	return New(ctx, cfg, sent.sink, logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})), cfg, sent, ctx
}

func dispatch(ctx context.Context, rt *Runtime, typ command.Type, payload string) *proto.ResponseEnvelope {
	return rt.Dispatcher.Dispatch(ctx, &proto.RequestEnvelope{
		Base: &proto.BaseMessage{AgentId: "srv-1"}, Type: string(typ), Payload: []byte(payload),
	})
}

// Commands are served as soon as New returns, before Run.
func TestNewServesSettings(t *testing.T) {
	rt, _, _, ctx := newTestRuntime(t)
	resp := dispatch(ctx, rt, command.TypeSettingsGet, `{}`)
	if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		t.Fatalf("settings.get = %v %s", resp.Base.ResponseCode, resp.Base.Detail)
	}
	var got command.SettingsResponse
	if err := json.Unmarshal(resp.Payload, &got); err != nil {
		t.Fatal(err)
	}
	if got.Rev == "" || got.Ingress == nil || got.Ingress.Running {
		t.Fatalf("settings = %+v", got)
	}
}

// Each part the dispatcher takes separately is wired: without one its
// commands answer "... not available on this agent", or for app commands
// that they "cannot run on this server".
func TestNewWiresEveryCommand(t *testing.T) {
	rt, _, _, ctx := newTestRuntime(t)
	for typ, payload := range map[command.Type]string{
		command.TypeVarsReload:   `{}`,
		command.TypeProcessList:  `{}`,
		command.TypeBackupRun:    `{"app_id":"app-1","backup":"db"}`,
		command.TypeExecList:     `{"app_id":"app-1"}`,
		command.TypeTunnelSet:    `{}`,
		command.TypeDomainCreate: `{"name":"a.example.com","tls":"auto"}`,
	} {
		if typ == command.TypeTunnelSet && !appagent.TunnelSupported(goruntime.GOARCH) {
			continue
		}
		d := dispatch(ctx, rt, typ, payload).Base.Detail
		for _, unwired := range []string{"not available on this", "cannot run on this server", "unsupported command"} {
			if strings.Contains(d, unwired) {
				t.Errorf("%s = %q", typ, d)
			}
		}
	}
}

func TestRunSendsSettingsEvent(t *testing.T) {
	rt, _, sent, ctx := newTestRuntime(t)
	// The monitor runs from New on: once its sample is here, an
	// agent.settings event sent by New would be too.
	sent.waitFor(t, bus.EventServerMetrics)
	if n := sent.count(bus.EventAgentSettings); n != 0 {
		t.Fatalf("%d agent.settings events before Run", n)
	}
	rt.Run(ctx)
	sent.waitFor(t, bus.EventAgentSettings)
}

func TestCapabilitiesPublicKey(t *testing.T) {
	rt, cfg, _, _ := newTestRuntime(t)
	if point, ok := rt.Capabilities()["public_key"]; ok {
		t.Fatalf("public_key = %q without an identity", point)
	}
	// A new standalone makes its identity only after the runtime.
	if _, _, err := cert.EnsureAgentIdentity(cfg.GetHubCertDir(), "srv-1"); err != nil {
		t.Fatal(err)
	}
	want, err := crypto.PublicKeyPointFromCertPath(cfg.GetAgentCertPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := rt.Capabilities()["public_key"]; got != want {
		t.Fatalf("public_key = %q, want the certificate's %q", got, want)
	}

	if err := os.Remove(cfg.GetAgentCertPath()); err != nil {
		t.Fatal(err)
	}
	caps := rt.Capabilities()
	if caps["public_key"] != want {
		t.Fatalf("public_key without the certificate = %q, want %q", caps["public_key"], want)
	}
	if caps["go_version"] != goruntime.Version() || caps["os"] != goruntime.GOOS {
		t.Fatalf("capabilities = %v", caps)
	}
	sealed, err := crypto.Encrypt(caps["public_key"], "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := crypto.DecryptWithPrivateKey(cfg.GetAgentKeyPath(), sealed); err != nil || got != "hunter2" {
		t.Fatalf("decrypted = %q, %v", got, err)
	}
}

func TestFeatures(t *testing.T) {
	rt, _, _, _ := newTestRuntime(t)
	f := rt.Features()
	if f["ingress"] || !f[command.FeatureExec] || !f[command.FeatureSettingsServer] {
		t.Fatalf("features = %v", f)
	}
}

// The organization's alert rules are kept by a connected server alone, and what
// it reports of them names their revision.
func TestAlertRules(t *testing.T) {
	for mode, connected := range map[string]bool{"standalone": false, "connected": true, "disconnected": false} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("AGENT_ID", "srv-1")
			rt, cfg, _, ctx := newTestRuntimeIn(t, mode)
			if got := rt.Features()[command.FeatureAlertsSync]; got != connected {
				t.Errorf("feature = %v", got)
			}
			if got := rt.AlertRules != nil; got != connected {
				t.Errorf("store = %v", got)
			}
			resp := dispatch(ctx, rt, command.TypeAlertsSync, `{"revision":4,"server_id":"srv-1","rules":[],"overrides":[]}`)
			if ok := resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS; ok != connected {
				t.Fatalf("alerts.sync: %+v", resp.Base)
			}
			_, err := os.Stat(filepath.Join(cfg.GetAgentDataDir(), "alerts", "snapshot.json"))
			if (err == nil) != connected {
				t.Errorf("snapshot file: %v", err)
			}
			// Put in place by a rename: the runtime may be running the old one,
			// and a program that runs can't be written to.
			docker := filepath.Join(os.Getenv("PATH"), "docker")
			if err := os.WriteFile(docker+".new", []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(docker+".new", docker); err != nil {
				t.Fatal(err)
			}
			report, err := rt.status.StatusReport(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if rev := report.AlertsRevision; (rev != nil) != connected || connected && *rev != 4 {
				t.Errorf("alerts_revision = %v", rev)
			}
		})
	}
}

// Recovery keys are a connected server's alone.
func TestRecoveryKeys(t *testing.T) {
	for mode, connected := range map[string]bool{"standalone": false, "connected": true, "disconnected": false} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("AGENT_ID", "srv-1")
			rt, cfg, _, ctx := newTestRuntimeIn(t, mode)
			for _, name := range []string{command.FeatureRecoveryKeys, command.FeatureHistory} {
				if got := rt.Features()[name]; got != connected {
					t.Errorf("feature %s = %v", name, got)
				}
			}
			rt.SetConsole(func() command.ConsoleInfo { return command.ConsoleInfo{Enabled: true} })
			resp := dispatch(ctx, rt, command.TypeRecoveryCreate,
				`{"id":"0d6f3c2e","label":"","hash":"`+strings.Repeat("0a", 32)+`","made_by":"a@example.test"}`)
			if ok := resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS; ok != connected {
				t.Fatalf("recovery.create: %+v", resp.Base)
			}
			_, err := os.Stat(filepath.Join(cfg.GetAgentDataDir(), "recovery-keys.json"))
			if (err == nil) != connected {
				t.Errorf("key file: %v", err)
			}
			if !connected {
				return
			}
			var list command.RecoveryListResponse
			if err := json.Unmarshal(dispatch(ctx, rt, command.TypeRecoveryList, `{}`).Payload, &list); err != nil || len(list.Keys) != 1 || !list.Console.Enabled {
				t.Errorf("recovery.list = %+v, %v", list, err)
			}
		})
	}
}

func TestMergeNudges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b := make(chan struct{}, 1), make(chan struct{}, 1)
	out := mergeNudges(ctx, a, b)
	for name, ch := range map[string]chan struct{}{"a": a, "b": b} {
		ch <- struct{}{}
		select {
		case <-out:
		case <-time.After(5 * time.Second):
			t.Fatalf("no nudge from %s", name)
		}
	}
}

// dockerSucceeds replaces newTestRuntime's docker by one that succeeds. The
// runtime may be running it, and a file that is being executed can't be
// written: the new one is renamed over it.
func dockerSucceeds(t *testing.T) {
	t.Helper()
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docker+".new", []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(docker+".new", docker); err != nil {
		t.Fatal(err)
	}
}

// A change of the lists is reported at once, not with the next interval.
func TestIndexChangeSendsAStatusReport(t *testing.T) {
	rt, _, sent, ctx := newTestRuntime(t)
	dockerSucceeds(t)
	rt.Run(ctx)
	sent.waitFor(t, bus.EventAppsStatus)
	before := sent.count(bus.EventAppsStatus)
	// The backup scheduler's first nudge may be counted too, so several.
	for i := 1; i <= 3; i++ {
		rt.Orchestrator.IndexChanged()
		for deadline := time.Now().Add(5 * time.Second); sent.count(bus.EventAppsStatus) < before+i; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d reports after %d changes", sent.count(bus.EventAppsStatus)-before, i)
			}
		}
	}
}

// A receiver that refused the reports, such as a cloud connection without a
// stream, gets all of them as soon as it is announced, not with the next
// interval.
func TestAnnounceSendsTheStateAgain(t *testing.T) {
	rt, _, _, ctx := newTestRuntime(t)
	dockerSucceeds(t)
	kinds := []bus.EventKind{bus.EventAppsStatus, bus.EventAgentSettings}
	if appagent.TunnelSupported(goruntime.GOARCH) {
		kinds = append(kinds, bus.EventTunnelState)
	}
	var up atomic.Bool
	refused, cloud, local := &sentEvents{}, &sentEvents{}, &sentEvents{}
	fan := appagent.NewFanout(rt.log, func(kind bus.EventKind, payload []byte) error {
		if !up.Load() {
			_ = refused.sink(kind, payload)
			return errors.New("no active stream")
		}
		return cloud.sink(kind, payload)
	}, local.sink)
	go fan.Run(ctx)
	rt.sink = fan.Send
	rt.Run(ctx)
	for _, kind := range kinds {
		refused.waitFor(t, kind)
		local.waitFor(t, kind)
	}
	time.Sleep(300 * time.Millisecond) // what the start itself changes
	up.Store(true)
	rt.Announce()
	for _, kind := range kinds {
		cloud.waitFor(t, kind)
	}
}

// A start drops the keys of earlier server ids, when the certificate says which
// one this is now. AGENT_ID alone may be a leftover. Nor does a file that can't
// be read stop anything.
func TestStartDropsKeysOfEarlierServerIDs(t *testing.T) {
	for name, tt := range map[string]struct {
		withCert, damaged bool
		left              int
	}{"certificate": {true, false, 0}, "AGENT_ID alone": {false, false, 1}, "damaged file": {true, true, 0}} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AGENT_ID", "srv-2")
			_, cfg, _, ctx := newTestRuntimeIn(t, "connected")
			dir := cfg.GetAgentDataDir()
			before, now := recoverykeys.New(dir, recoverykeys.Of("srv-1")), recoverykeys.New(dir, recoverykeys.Of("srv-2"))
			for i, s := range []*recoverykeys.Store{before, now} {
				if err := s.Create(recoverykeys.Key{ID: "k", Hash: strings.Repeat(string(rune('a'+i)), 64)}); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(dir, "recovery-keys.json")
			if tt.damaged {
				if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.withCert {
				if _, _, err := cert.EnsureAgentIdentity(cfg.GetHubCertDir(), "srv-2"); err != nil {
					t.Fatal(err)
				}
			}
			New(ctx, cfg, (&sentEvents{}).sink, logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"}))
			if tt.damaged {
				if raw, err := os.ReadFile(file); err != nil || string(raw) != "{" {
					t.Errorf("the damaged file = %q, %v", raw, err)
				}
				return
			}
			if keys, err := before.List(); err != nil || len(keys) != tt.left {
				t.Errorf("%d keys of the earlier id, %v, want %d", len(keys), err, tt.left)
			}
			if keys, err := now.List(); err != nil || len(keys) != 1 {
				t.Errorf("%d keys of this id, %v, want 1", len(keys), err)
			}
		})
	}
}
