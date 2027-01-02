package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/agentsettings"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/logger"
)

const testToken = "c2VjcmV0LXR1bm5lbC10b2tlbg=="

// fakeTunnelDocker stands in for the orchestrator.
type fakeTunnelDocker struct {
	mu         sync.Mutex
	apps       []command.TunnelApp
	incomplete bool
	reads      int
	onRead     func() // runs after the apps were read, before the answer
	gone       []string
	held       map[int]string

	label, state string // the container ("" state: none)
	unknown      bool   // the last docker ps failed
	foreign      bool
	startErr     error
	resumeErr    error
	gate         chan struct{} // while set, StartConnector blocks
	entered      chan struct{}
	starts       []dockercompose.ConnectorSpec
	tokens       []string // the token file at each start
	resumes      int
	removes      []string
}

func (f *fakeTunnelDocker) TunnelApps() ([]command.TunnelApp, bool) {
	f.mu.Lock()
	f.reads++
	apps, complete, hook := slices.Clone(f.apps), !f.incomplete, f.onRead
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return apps, complete
}

func (f *fakeTunnelDocker) AppGone(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.gone, id)
}

func (f *fakeTunnelDocker) AppName(id string) string { return "name of " + id }

func (f *fakeTunnelDocker) SetHeldPorts(p map[int]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = maps.Clone(p)
}

func (f *fakeTunnelDocker) heldPorts() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.held))
}

func (f *fakeTunnelDocker) ConnectorState() (string, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unknown {
		return "", "", false
	}
	if f.foreign {
		return "", "", true
	}
	return f.label, f.state, true
}

func (f *fakeTunnelDocker) StartConnector(ctx context.Context, s dockercompose.ConnectorSpec) error {
	f.mu.Lock()
	f.starts = append(f.starts, s)
	raw, _ := os.ReadFile(s.TokenFile)
	f.tokens = append(f.tokens, string(raw))
	gate, entered := f.gate, f.entered
	f.mu.Unlock()
	if gate != nil {
		entered <- struct{}{}
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.foreign {
		return dockercompose.ErrForeignContainer
	}
	if f.startErr != nil {
		return f.startErr
	}
	f.label, f.state = s.TunnelID, "running"
	return nil
}

func (f *fakeTunnelDocker) ResumeConnector(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumes++
	if f.resumeErr != nil {
		return f.resumeErr
	}
	f.state = "running"
	return nil
}

func (f *fakeTunnelDocker) RemoveConnector(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes = append(f.removes, id)
	if f.foreign {
		return dockercompose.ErrForeignContainer
	}
	if f.label == id {
		f.label, f.state = "", ""
	}
	return nil
}

func (f *fakeTunnelDocker) set(fn func(*fakeTunnelDocker)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// fakeMetrics is cloudflared's metrics address.
type fakeMetrics struct {
	mu            sync.Mutex
	ready, config string
	readyStatus   int
	port          int
}

func (m *fakeMetrics) set(ready, config string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ready, m.config = ready, config
}

func appliedJSON(version int, routes ...command.TunnelRoute) string {
	var rules []string
	for _, r := range routes {
		rules = append(rules, fmt.Sprintf(`{"hostname":%q,"path":null,"service":"http://127.0.0.1:%d","Handlers":null}`, r.Hostname, r.Port))
	}
	rules = append(rules, `{"hostname":"","service":"http_status:404"}`)
	return fmt.Sprintf(`{"version":%d,"config":{"ingress":[%s],"warp-routing":{"enabled":false},"originRequest":{}}}`, version, strings.Join(rules, ","))
}

func readyJSON(n int) string {
	return fmt.Sprintf(`{"status":200,"readyConnections":%d,"connectorId":"0b7e"}`, n)
}

func newMetrics(t *testing.T) *fakeMetrics {
	t.Helper()
	m := &fakeMetrics{ready: readyJSON(4), config: appliedJSON(1), readyStatus: 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch r.URL.Path {
		case "/ready":
			w.WriteHeader(m.readyStatus)
			_, _ = w.Write([]byte(m.ready))
		case "/config":
			_, _ = w.Write([]byte(m.config))
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	m.port, _ = strconv.Atoi(u.Port())
	return m
}

type tunnelFixture struct {
	t       *testing.T
	dir     string
	docker  *fakeTunnelDocker
	metrics *fakeMetrics
	board   *agentsettings.Board
	logs    *bytes.Buffer
	now     time.Time
	svc     *TunnelService
	events  []command.TunnelState
	raw     bytes.Buffer
	sinkErr error
	keyLost bool // no token can be decrypted
	keyAway bool // the key file can't be read
}

func newTunnelFixture(t *testing.T) *tunnelFixture {
	t.Helper()
	f := &tunnelFixture{t: t, dir: filepath.Join(t.TempDir(), "tunnel"), docker: &fakeTunnelDocker{},
		metrics: newMetrics(t), logs: &bytes.Buffer{}, now: time.UnixMilli(1_800_000_000_000)}
	f.restart()
	return f
}

// restart is an agent start on the same data folder.
func (f *tunnelFixture) restart() {
	log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	f.board = agentsettings.NewBoard(log)
	f.svc = NewTunnelService(TunnelDeps{
		Dir: f.dir, Docker: f.docker, Board: f.board, Log: log,
		Decrypt: func(s string) (string, error) {
			if f.keyAway {
				return "", fmt.Errorf("%w: open agent.key: input/output error", crypto.ErrPrivateKey)
			}
			if tok, ok := strings.CutPrefix(s, "enc:"); ok && !f.keyLost {
				return tok, nil
			}
			return "", errors.New("bad ciphertext " + s)
		},
		Now: func() time.Time { return f.now },
	})
	f.svc.freePort = func() (int, error) { return f.metrics.port, nil }
}

func (f *tunnelFixture) sink(kind bus.EventKind, payload []byte) error {
	if kind != bus.EventTunnelState {
		f.t.Errorf("event kind %s", kind)
	}
	f.raw.Write(payload)
	var st command.TunnelState
	if err := json.Unmarshal(payload, &st); err != nil {
		f.t.Fatal(err)
	}
	f.events = append(f.events, st)
	return f.sinkErr
}

// tick runs one round of the report loop, a repair it decided on included,
// and answers the last event sent.
func (f *tunnelFixture) tick(always bool) command.TunnelState {
	f.t.Helper()
	if fix := f.svc.pass(context.Background(), f.sink, always); fix != nil {
		fix()
	}
	if len(f.events) == 0 {
		return command.TunnelState{}
	}
	return f.events[len(f.events)-1]
}

func (f *tunnelFixture) set(in command.TunnelSetRequest) {
	f.t.Helper()
	if err := f.svc.Set(context.Background(), in); err != nil {
		f.t.Fatal(err)
	}
}

func (f *tunnelFixture) ack(st command.TunnelState) {
	f.t.Helper()
	f.set(command.TunnelSetRequest{Ack: command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}})
}

// publish sets the apps' routes and tells the service.
func (f *tunnelFixture) publish(apps ...command.TunnelApp) {
	f.docker.set(func(d *fakeTunnelDocker) { d.apps = apps })
	f.svc.Changed()
}

func (f *tunnelFixture) wantHeld(what string, reported []int, held ...int) {
	f.t.Helper()
	st := f.tick(true)
	if !slices.Equal(st.Held, reported) || !slices.Equal(f.docker.heldPorts(), held) {
		f.t.Fatalf("%s: reported held %v, ports kept %v; want %v and %v", what, st.Held, f.docker.heldPorts(), reported, held)
	}
}

func (f *tunnelFixture) problem(id string) string {
	for _, p := range f.board.List() {
		if p.ID == id {
			if p.Section != "tunnel" || p.Severity != command.SeverityError {
				f.t.Errorf("problem %+v", p)
			}
			return p.Message
		}
	}
	return ""
}

func appWith(id string, routes ...command.TunnelRoute) command.TunnelApp {
	return command.TunnelApp{AppID: id, Routes: routes}
}

var (
	blog   = command.TunnelRoute{Hostname: "blog.example.com", Port: 20013}
	other  = command.TunnelRoute{Hostname: "other.example.com", Port: 20020}
	run1   = command.TunnelSetRequest{TunnelID: "t-1", Token: "enc:" + testToken}
	noHeld = []int{}
)

func TestTunnelReport(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog), appWith("b"))
	st := f.tick(true)
	if len(st.Apps) != 2 || st.Apps[0].Routes[0] != blog || st.Container != command.TunnelContainerNone || st.Seq != 1 {
		t.Fatalf("state = %+v", st)
	}
	if !bytes.Contains(f.raw.Bytes(), []byte(`"held":[]`)) || !bytes.Contains(f.raw.Bytes(), []byte(`"serving":[]`)) {
		t.Fatalf("event = %s", f.raw.Bytes())
	}
	f.tick(false)
	if len(f.events) != 1 {
		t.Fatal("an unchanged state was sent again")
	}
	f.tick(true)
	if len(f.events) != 2 || f.events[1].Seq != 2 || f.docker.reads != 1 {
		t.Fatalf("events %d, apps read %d times", len(f.events), f.docker.reads)
	}
	f.set(run1)
	f.metrics.set(readyJSON(4), appliedJSON(3, blog))
	st = f.tick(false)
	if st.TunnelID != "t-1" || st.Container != command.TunnelContainerRunning || st.Connections != 4 ||
		!slices.Equal(st.Serving, []string{"blog.example.com"}) || st.Error != "" {
		t.Fatalf("state = %+v", st)
	}
	// Before the first configuration arrives nothing is served.
	for _, v := range []int{-1, 0} {
		f.metrics.set(readyJSON(0), appliedJSON(v))
		if st = f.tick(true); len(st.Serving) != 0 || st.Connections != 0 {
			t.Fatalf("version %d: %+v", v, st)
		}
	}
}

func TestTunnelReportIsSentAgainAfterAFailure(t *testing.T) {
	f := newTunnelFixture(t)
	f.sinkErr = errors.New("no stream")
	f.tick(true)
	f.sinkErr = nil
	if f.tick(false); len(f.events) != 1 {
		t.Fatal("repeated before the minute")
	}
	f.tick(true)
	if len(f.events) != 2 || f.events[1].Seq != 2 {
		t.Fatalf("events = %+v", f.events)
	}
}

// Apps left out are read again without a change, but not every minute.
func TestUnreadableAppsAreReadAgain(t *testing.T) {
	f := newTunnelFixture(t)
	f.docker.incomplete = true
	f.tick(true)
	f.docker.set(func(d *fakeTunnelDocker) { d.incomplete = false; d.apps = []command.TunnelApp{appWith("a", blog)} })
	f.now = f.now.Add(10*time.Minute - time.Second)
	if f.tick(true); f.docker.reads != 1 {
		t.Fatalf("read %d times", f.docker.reads)
	}
	f.now = f.now.Add(time.Second)
	if st := f.tick(true); len(st.Apps) != 1 {
		t.Fatalf("state = %+v", st)
	}
}

func TestEpochGrows(t *testing.T) {
	f := newTunnelFixture(t)
	first := f.tick(true).Epoch
	if first != f.now.UnixMilli() {
		t.Fatalf("epoch = %d", first)
	}
	f.now = f.now.Add(-time.Hour) // the clock is set back
	f.restart()
	if got := f.tick(true).Epoch; got != first+1 {
		t.Fatalf("epoch after a clock change = %d, want %d", got, first+1)
	}
	f.now = f.now.Add(2 * time.Hour)
	if err := os.Remove(filepath.Join(f.dir, tunnelFileName)); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if got := f.tick(true).Epoch; got != f.now.UnixMilli() {
		t.Fatalf("epoch after a lost file = %d", got)
	}
}

// Every reported port is on disk before its report goes out.
func TestPortsAreWrittenBeforeTheReport(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	seen := false
	f.svc.pass(context.Background(), func(bus.EventKind, []byte) error {
		raw, _ := os.ReadFile(filepath.Join(f.dir, tunnelFileName))
		seen = strings.Contains(string(raw), "20013")
		return nil
	}, true)
	if !seen || !slices.Equal(f.docker.heldPorts(), []int{20013}) {
		t.Fatalf("on disk %v, held %v", seen, f.docker.heldPorts())
	}
	if os.Getuid() == 0 {
		return // root writes anywhere
	}
	f = newTunnelFixture(t)
	f.publish(appWith("a", blog))
	if err := os.MkdirAll(f.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.dir, 0o700) })
	f.tick(true)
	if len(f.events) != 0 || f.problem("tunnel.start") == "" {
		t.Fatalf("events %+v, problem %q", f.events, f.problem("tunnel.start"))
	}
}

func TestUnclaimedHostnameHoldIsReleased(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.tick(true)
	f.publish(appWith("a"))
	f.wantHeld("freed", []int{20013}, 20013)
	f.wantHeld("no ack yet", []int{20013}, 20013)
	f.ack(f.events[1])
	f.wantHeld("acknowledged", noHeld)
}

func TestLateAckReleasesNothing(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	with := f.tick(true)
	f.publish(appWith("a"))
	without := f.tick(true)
	f.ack(with)
	f.wantHeld("ack of a report with it", []int{20013}, 20013)
	// Acks of reports this agent has not made count for nothing.
	f.ack(command.TunnelState{Epoch: without.Epoch, Seq: without.Seq + 100})
	f.ack(command.TunnelState{Epoch: without.Epoch + 1, Seq: 1})
	f.wantHeld("ack of no report", []int{20013}, 20013)
	// Published again and freed again: the old report's ack is too old.
	f.publish(appWith("a", blog))
	f.tick(true)
	f.publish(appWith("a"))
	f.tick(true)
	f.ack(without)
	f.wantHeld("ack from before", []int{20013}, 20013)
	f.ack(f.events[len(f.events)-1])
	f.ack(with) // a late one changes nothing
	f.wantHeld("acknowledged", noHeld)
}

// An app missing from a report still has its hostname at Cloudflare.
func TestAbsentAppKeepsItsPort(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.tick(true)
	f.docker.incomplete = true
	f.publish() // apps-data unmounted
	f.wantHeld("unread", noHeld, 20013)
	f.ack(f.tick(true))
	f.wantHeld("unread, acknowledged", noHeld, 20013)

	// Read without it, then unreadable again: that ack is not about it.
	f.publish(appWith("a"))
	f.wantHeld("read", []int{20013}, 20013)
	f.publish()
	f.ack(f.tick(true))
	f.wantHeld("unread again", noHeld, 20013)
	f.publish(appWith("a"))
	st := f.tick(true)
	f.wantHeld("read again", []int{20013}, 20013)
	f.ack(st)
	f.wantHeld("acknowledged", noHeld)
}

// A deleted app is gone for certain, unlike one that is only missing.
func TestDeletedAppsPortIsReleased(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.tick(true)
	f.docker.set(func(d *fakeTunnelDocker) { d.apps = nil })
	f.svc.Forget("a")
	f.restart() // it is on disk
	f.wantHeld("deleted", []int{20013}, 20013)
	f.ack(f.tick(true))
	f.wantHeld("acknowledged", noHeld)
}

func TestReleaseNeedsAppliedConfig(t *testing.T) {
	f := newTunnelFixture(t)
	f.tick(true) // there was no connector before
	f.publish(appWith("a", blog))
	f.set(run1)
	f.metrics.set(readyJSON(4), appliedJSON(3, blog))
	f.tick(true)
	f.publish(appWith("a"))
	f.ack(f.tick(true))
	for name, config := range map[string]string{
		"still routed":          appliedJSON(3, blog),
		"routed to another way": appliedJSON(3, command.TunnelRoute{Hostname: "x.example.com", Port: 20013}),
		"nothing applied":       appliedJSON(0),
		"not applied yet":       appliedJSON(-1),
		"no version":            `{"config":{"ingress":[{"service":"http_status:404"}]}}`,
		"no rules":              `{"version":4,"config":{}}`,
		"HTML":                  `<html>`,
		"unknown service":       `{"version":4,"config":{"ingress":[{"hostname":"x.example.com","service":"bastion"},{"service":"http_status:404"}]}}`,
	} {
		f.metrics.set(readyJSON(4), config)
		f.wantHeld(name, []int{20013}, 20013)
	}
	f.metrics.set(readyJSON(4), appliedJSON(4))
	f.docker.set(func(d *fakeTunnelDocker) { d.unknown = true })
	f.wantHeld("docker ps failed", []int{20013}, 20013)
	f.docker.set(func(d *fakeTunnelDocker) { d.unknown, d.label = false, "t-0" })
	f.svc.pass(context.Background(), f.sink, true) // another tunnel's connector
	if !slices.Equal(f.docker.heldPorts(), []int{20013}) {
		t.Fatal("another tunnel's configuration released the port")
	}
	f.docker.set(func(d *fakeTunnelDocker) { d.label = "t-1" })
	f = f.again()
	f.wantHeld("applied", noHeld)
}

// again drops a repair the last pass decided on.
func (f *tunnelFixture) again() *tunnelFixture {
	f.t.Helper()
	last := f.events[len(f.events)-1]
	f.restart()
	st := f.tick(true)
	if st.Epoch <= last.Epoch {
		f.t.Fatal("epoch did not grow")
	}
	f.ack(st)
	return f
}

func TestReleaseWithoutAContainer(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.set(run1)
	f.metrics.set(readyJSON(4), appliedJSON(3, blog))
	f.tick(true)
	f.publish(appWith("a"))
	f.ack(f.tick(true))
	f.set(command.TunnelSetRequest{Remove: "t-1"})
	f.wantHeld("connector removed", noHeld)
}

func TestHeldPortsSurviveRestart(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.tick(true)
	f.docker.held = nil
	f.restart()
	if got := f.docker.held; !reflect.DeepEqual(got, map[int]string{20013: "name of a"}) {
		t.Fatalf("held before the first report: %v", got)
	}
	f.publish(appWith("a"))
	st := f.tick(true)
	f.restart()
	f.wantHeld("restarted", []int{20013}, 20013)
	f.ack(st) // made by the previous run, after the app dropped it
	f.wantHeld("acknowledged", noHeld)
}

// spoilState are the ways to lose the stored tunnel.
var spoilState = map[string]func(dir string) error{
	"broken":                  func(dir string) error { return os.WriteFile(filepath.Join(dir, tunnelFileName), []byte("{"), 0o600) },
	"emptied":                 func(dir string) error { return os.WriteFile(filepath.Join(dir, tunnelFileName), []byte("{}"), 0o600) },
	"lost, with a token left": func(dir string) error { return os.Remove(filepath.Join(dir, tunnelFileName)) },
	"folder lost":             os.RemoveAll,
}

// lostState is an agent that lost its state beside its running connector. b
// published on 20020 and can't be read any more.
func lostState(t *testing.T, spoil func(dir string) error) *tunnelFixture {
	t.Helper()
	f := newTunnelFixture(t)
	f.set(run1)
	f.publish(appWith("a", blog), appWith("b", other))
	f.metrics.set(readyJSON(4), appliedJSON(3, blog, other))
	f.tick(true)
	if err := spoil(f.dir); err != nil {
		t.Fatal(err)
	}
	f.docker.held = nil
	f.docker.apps, f.docker.incomplete = []command.TunnelApp{appWith("a", blog)}, true
	f.restart()
	if held := f.docker.heldPorts(); !slices.Contains(held, dockercompose.AllPorts) && !slices.Contains(held, dockercompose.AwaitDocker) {
		t.Fatalf("held at start = %v", f.docker.heldPorts())
	}
	return f
}

// The API answers an unmanaged connector of the server's tunnel with its
// token: the connector is made again, and once its configuration was read
// only the ports that names stay held.
func TestLostStateBesideARunningConnector(t *testing.T) {
	for name, spoil := range spoilState {
		t.Run(name, func(t *testing.T) {
			f := lostState(t, spoil)
			st := f.tick(true)
			if st.Container != command.TunnelContainerUnmanaged || st.TunnelID != "t-1" || len(f.docker.starts) != 1 {
				t.Fatalf("state = %+v, %d starts", st, len(f.docker.starts))
			}
			f.wantHeld("lost", []int{0}, 0, 20013)
			f.docker.set(func(d *fakeTunnelDocker) { d.unknown = true })
			if st := f.tick(true); st.Container != command.TunnelContainerUnmanaged || st.TunnelID != "t-1" {
				t.Fatalf("docker ps failed: %+v", st)
			}
			f.docker.set(func(d *fakeTunnelDocker) { d.unknown = false })
			f.ack(f.tick(true))
			f.wantHeld("acknowledged only", []int{0}, 0, 20013)
			f.restart() // it is written down
			f.wantHeld("restarted", []int{0}, 0, 20013)

			f.metrics.set(readyJSON(0), appliedJSON(0))
			answer := run1
			st = f.tick(true)
			answer.Ack = command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}
			f.set(answer)
			if len(f.docker.starts) != 2 {
				t.Fatal("not made again")
			}
			f.wantHeld("no configuration yet", []int{0}, 0, 20013)
			f.metrics.set(readyJSON(4), appliedJSON(3, blog, other))
			st = f.tick(true)
			if st.Container != command.TunnelContainerRunning || st.TunnelID != "t-1" {
				t.Fatalf("state = %+v", st)
			}
			f.wantHeld("settled", []int{20020}, 20013, 20020)
			f.ack(f.tick(true))
			f.wantHeld("b is unread and still routed", []int{20020}, 20013, 20020)
			f.metrics.set(readyJSON(4), appliedJSON(4, blog))
			f.wantHeld("b's route is gone", noHeld, 20013)
		})
	}
}

// Without an acknowledgement since the loss, the applied configuration alone
// settles nothing.
func TestLostStateNeedsAnAck(t *testing.T) {
	f := lostState(t, os.RemoveAll)
	f.set(run1)
	f.wantHeld("not acknowledged", []int{0}, 0, 20013)
}

// The API answers an unmanaged connector of any other tunnel with remove.
func TestLostStateOfAnotherTunnel(t *testing.T) {
	for name, spoil := range spoilState {
		t.Run(name, func(t *testing.T) {
			f := lostState(t, spoil)
			st := f.tick(true)
			f.set(command.TunnelSetRequest{Remove: "t-1", Ack: command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}})
			st = f.tick(true)
			if st.Container != command.TunnelContainerNone || st.TunnelID != "" || f.docker.state != "" {
				t.Fatalf("state = %+v", st)
			}
			f.wantHeld("removed", noHeld, 20013)
		})
	}
}

// An agent that never had a tunnel holds nothing, once Docker said that
// there is no connector.
func TestFirstStart(t *testing.T) {
	f := newTunnelFixture(t)
	f.docker.unknown = true
	f.restart()
	f.wantHeld("not known", noHeld, dockercompose.AwaitDocker)
	f.restart()
	f.wantHeld("not known, restarted", noHeld, dockercompose.AwaitDocker)
	if f.problem("tunnel.ports") != "" {
		t.Fatal("a first start is no lost state")
	}
	if got := f.svc.nextLook(time.Minute); got > time.Second {
		t.Fatalf("looks again after %s", got)
	}
	f.docker.unknown = false
	f.wantHeld("no connector", noHeld)
	if got := f.svc.nextLook(time.Minute); got != time.Minute {
		t.Fatalf("looks again after %s", got)
	}
}

// An unwritable folder holds no port on a server that never had a tunnel.
func TestFirstStartWithAnUnwritableFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	f := newTunnelFixture(t)
	if err := os.MkdirAll(f.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.dir, 0o700) })
	f.restart()
	f.tick(true)
	if held := f.docker.heldPorts(); len(held) != 0 {
		t.Fatalf("held = %v", held)
	}
	if len(f.events) != 0 || !strings.Contains(f.problem("tunnel.start"), "can't be saved") {
		t.Fatalf("events %+v, problem %q", f.events, f.problem("tunnel.start"))
	}
	// The same text each time, or the problem is reported as a new one.
	if got := f.problem("tunnel.start"); !strings.HasSuffix(got, filepath.Join(f.dir, "tunnel.json")+": permission denied.") {
		t.Fatalf("problem %q", got)
	}
	if err := os.Chmod(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if f.tick(false); len(f.events) != 1 || f.problem("tunnel.start") != "" {
		t.Fatalf("events %+v, problem %q", f.events, f.problem("tunnel.start"))
	}
}

// An acknowledgement that comes with a tunnel counts only once that tunnel
// is stored: before, there is neither a tunnel nor a connector, which would
// end the hold on every port.
func TestAckComesAfterItsTunnel(t *testing.T) {
	for name, set := range map[string]func(f *tunnelFixture, in command.TunnelSetRequest) error{
		"a token that can't be read": func(f *tunnelFixture, in command.TunnelSetRequest) error {
			in.Token = "spoiled"
			return f.svc.Set(context.Background(), in)
		},
		"still waiting": func(f *tunnelFixture, in command.TunnelSetRequest) error {
			f.svc.ops <- struct{}{}
			defer func() { <-f.svc.ops }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			return f.svc.Set(ctx, in)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := lostState(t, spoilState["broken"])
			f.docker.label, f.docker.state = "", ""
			st := f.tick(true)
			in := run1
			in.Ack = command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}
			if set(f, in) == nil {
				t.Fatal("no error")
			}
			f.wantHeld("not taken", []int{0}, 0, 20013)
			f.metrics.set(readyJSON(4), appliedJSON(3, blog, other))
			f.set(in)
			f.tick(true)
			f.wantHeld("taken", []int{20020}, 20013, 20020)
		})
	}
}

// What only a lost state holds outlives the connector's container: one made
// anew applies the same configuration, and no acknowledged report was about
// the app behind it.
func TestLostStateHoldsOutliveTheContainer(t *testing.T) {
	vanish := func(d *fakeTunnelDocker) { d.label, d.state, d.startErr = "", "", errors.New("no") }
	for _, keyLost := range []bool{false, true} {
		f := lostState(t, spoilState["broken"])
		st := f.tick(true)
		in := run1
		in.Ack = command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}
		f.metrics.set(readyJSON(4), appliedJSON(0))
		f.set(in) // nothing applied yet: every port is held
		f.keyLost = keyLost
		f.docker.set(vanish)
		f.tick(true)
		f.wantHeld("all", []int{0}, 0, 20013)

		f.keyLost = false
		f.docker.set(func(d *fakeTunnelDocker) { d.startErr = nil })
		f.metrics.set(readyJSON(4), appliedJSON(3, blog, other))
		st = f.tick(true)
		in.Token, in.Ack = "enc:bmV3", command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}
		f.set(in)
		f.tick(true)
		f.ack(f.tick(true))
		f.wantHeld("named", []int{20020}, 20013, 20020)
		f.keyLost = keyLost
		f.docker.set(vanish)
		f.tick(true)
		f.wantHeld("named, without a container", []int{20020}, 20013, 20020)
		st = f.tick(true)
		f.set(command.TunnelSetRequest{Remove: "t-1", Ack: command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}})
		f.wantHeld("removed", noHeld, 20013)
	}
}

// As long as a lost state holds every port, the board says what to do.
func TestLostStateIsAProblem(t *testing.T) {
	f := lostState(t, spoilState["broken"])
	if !strings.Contains(f.problem("tunnel.ports"), "Cloudflare connection in Settings") {
		t.Fatalf("at start: %q", f.problem("tunnel.ports"))
	}
	st := f.tick(true)
	if f.problem("tunnel.ports") == "" {
		t.Fatal("gone after a report")
	}
	in := run1
	in.Ack = command.TunnelAck{Epoch: st.Epoch, Seq: st.Seq}
	f.set(in)
	f.tick(true)
	if p := f.problem("tunnel.ports"); p != "" {
		t.Fatalf("settled: %q", p)
	}
	f = lostState(t, os.RemoveAll) // known only once Docker answered
	if f.problem("tunnel.ports") != "" {
		t.Fatal("before Docker answered")
	}
	if f.tick(true); f.problem("tunnel.ports") == "" {
		t.Fatal("no problem")
	}
}

// A stored token this server can't decrypt any more is none: the agent
// reports what makes the API send another.
func TestUndecryptableStoredToken(t *testing.T) {
	want := func(t *testing.T, st command.TunnelState, id, container string) {
		t.Helper()
		if st.TunnelID != id || st.Container != container {
			t.Fatalf("state = %+v", st)
		}
	}
	taken := func(t *testing.T, f *tunnelFixture) {
		t.Helper()
		f.keyLost = false
		f.set(run1)
		want(t, f.tick(true), "t-1", command.TunnelContainerRunning)
	}
	t.Run("beside its connector", func(t *testing.T) {
		f := newTunnelFixture(t)
		f.set(run1)
		f.tick(true)
		f.keyLost = true
		f.restart()
		want(t, f.tick(true), "t-1", command.TunnelContainerUnmanaged)
		taken(t, f)
		if len(f.docker.starts) != 2 {
			t.Fatalf("%d starts", len(f.docker.starts))
		}
	})
	t.Run("without a connector", func(t *testing.T) {
		f := newTunnelFixture(t)
		f.set(run1)
		f.tick(true)
		f.keyLost = true
		f.docker.label, f.docker.state = "", ""
		f.restart()
		want(t, f.tick(true), "", command.TunnelContainerNone)
		taken(t, f)
	})
	t.Run("while the agent runs", func(t *testing.T) {
		f := newTunnelFixture(t)
		f.set(run1)
		f.tick(true)
		f.keyLost = true
		f.docker.state = "exited"
		f.tick(true) // the repair finds out
		st := f.tick(true)
		want(t, st, "t-1", command.TunnelContainerUnmanaged)
		if st.Error != "" || strings.Contains(f.logs.String(), testToken) {
			t.Fatalf("state %+v", st)
		}
		taken(t, f)
	})
}

// A key that can't be read for a moment says nothing about the token: it is
// kept, and the start is tried again.
func TestKeyThatCanNotBeReadKeepsTheToken(t *testing.T) {
	stored := func(f *tunnelFixture) bool {
		raw, _ := os.ReadFile(filepath.Join(f.dir, tunnelFileName))
		return strings.Contains(string(raw), run1.Token)
	}
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			f := newTunnelFixture(t)
			f.set(run1)
			f.tick(true)
			f.keyAway = true
			f.docker.label, f.docker.state = "", ""
			if restart {
				f.restart()
			}
			for range 3 {
				f.tick(true)
				f.now = f.now.Add(tunnelRetryMax)
			}
			if st := f.tick(true); st.TunnelID != "t-1" || !stored(f) || len(f.docker.starts) != 1 {
				t.Fatalf("state = %+v, %d starts, stored %v", st, len(f.docker.starts), stored(f))
			}
			if p := f.problem("tunnel.start"); !strings.Contains(p, "key") || strings.Contains(p, "agent.key") {
				t.Errorf("problem %q", p)
			}
			if err := f.svc.Set(context.Background(), run1); err == nil || !stored(f) {
				t.Errorf("tunnel.set: %v", err)
			}
			f.keyAway = false
			f.now = f.now.Add(tunnelRetryMax)
			f.tick(true)
			if st := f.tick(true); st.Container != command.TunnelContainerRunning || len(f.docker.starts) != 2 || f.problem("tunnel.start") != "" {
				t.Errorf("state = %+v, %d starts, problem %q", st, len(f.docker.starts), f.problem("tunnel.start"))
			}
			if strings.Contains(f.logs.String(), testToken) {
				t.Error("the log has the token")
			}
		})
	}
}

// A stop at each point of a delete.
func TestStopDuringADelete(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for name, tc := range map[string]struct {
		stop func(t *testing.T, r *dockercompose.Repository, s *TunnelService, dir string)
		gone bool
	}{
		"before the folder goes": {func(_ *testing.T, _ *dockercompose.Repository, s *TunnelService, _ string) { s.Deleting("app-1") }, false},
		"with half of it left": {func(t *testing.T, _ *dockercompose.Repository, s *TunnelService, dir string) {
			s.Deleting("app-1")
			if err := os.RemoveAll(filepath.Join(dir, ".winterflow")); err != nil {
				t.Fatal(err)
			}
		}, true},
		"after the folder went": {func(t *testing.T, r *dockercompose.Repository, _ *TunnelService, _ string) {
			if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil {
				t.Fatal(err)
			}
		}, true},
		"after Forget": {func(t *testing.T, r *dockercompose.Repository, s *TunnelService, _ string) {
			if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil {
				t.Fatal(err)
			}
			s.Forget("app-1")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			d := newTestDispatcher(t)
			orch := d.orch
			dir := t.TempDir()
			var last command.TunnelState
			start := func() *TunnelService {
				s := NewTunnelService(TunnelDeps{Dir: dir, Docker: orch, Log: d.log, Board: agentsettings.NewBoard(d.log)})
				orch.OnAppDelete(s.Deleting)
				return s
			}
			tick := func(s *TunnelService) {
				t.Helper()
				if _, err := orch.StatusReport(context.Background()); err != nil {
					t.Fatal(err)
				}
				s.pass(context.Background(), func(_ bus.EventKind, p []byte) error { return json.Unmarshal(p, &last) }, true)
			}
			if _, _, err := orch.SaveAppResult(context.Background(), command.AppPayload{AppID: "app-1",
				Config: []byte(`{"name":"x","ingress":{"domains":[{"domain":"a.example.com","upstream_port":9090,"ssl":false,"via":"cloudflare"}],"redirects":[]}}`)}, true); err != nil {
				t.Fatal(err)
			}
			s := start()
			tick(s)
			if len(s.file.Ports) != 1 {
				t.Fatalf("ports %+v", s.file.Ports)
			}
			tc.stop(t, orch, s, filepath.Join(os.Getenv("AGENT_DATA_DIR"), "apps-data", "app-1"))
			s = start()
			tick(s)
			if err := s.Set(context.Background(), command.TunnelSetRequest{Ack: command.TunnelAck{Epoch: last.Epoch, Seq: last.Seq}}); err != nil {
				t.Fatal(err)
			}
			tick(s)
			if held := len(s.file.Ports) != 0; held == tc.gone {
				t.Fatalf("ports %+v, reported held %v", s.file.Ports, last.Held)
			}
			if raw, _ := os.ReadFile(filepath.Join(dir, tunnelFileName)); strings.Contains(string(raw), "app-1") == tc.gone || strings.Contains(string(raw), "deleting") {
				t.Fatalf("tunnel.json: %s", raw)
			}
		})
	}
}

// A delete that runs while the apps are being read: the list still has the
// app, and must not bring it back.
func TestDeleteWhileTheAppsAreRead(t *testing.T) {
	for name, during := range map[string]func(f *tunnelFixture){
		"all of it": func(f *tunnelFixture) { f.svc.Deleting("a"); f.docker.gone = []string{"a"}; f.svc.Forget("a") },
		"its start": func(f *tunnelFixture) { f.svc.Deleting("a"); f.docker.gone = []string{"a"} },
		"its end":   func(f *tunnelFixture) { f.svc.Forget("a") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTunnelFixture(t)
			f.publish(appWith("a", blog))
			f.tick(true)
			f.docker.onRead = func() {
				f.docker.onRead = nil
				f.docker.apps = nil
				during(f)
			}
			f.svc.Changed()
			f.tick(true)
			f.ack(f.tick(true))
			f.wantHeld("deleted", noHeld)
		})
	}
}

// Without a word about its deletion a missing app keeps its port, a marked
// one whose folder is still there too.
func TestMarkedAppThatStays(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.tick(true)
	f.svc.Deleting("a")
	f.docker.incomplete = true
	f.publish() // there, but unreadable
	f.ack(f.tick(true))
	f.wantHeld("unread", noHeld, 20013)
	f.publish(appWith("a", blog))
	f.tick(true)
	f.docker.gone = []string{"a"}
	f.publish()
	f.ack(f.tick(true))
	f.wantHeld("the mark went when it was read", noHeld, 20013)
}

// The fast phase ends two minutes after what began it, whatever fails.
func TestFastPhaseEnds(t *testing.T) {
	f := newTunnelFixture(t)
	f.tick(true)
	f.sinkErr = errors.New("no stream")
	f.set(run1)
	f.docker.startErr = errors.New("no")
	for i := range 24 {
		if got := f.svc.nextLook(time.Minute); got != tunnelFastInterval {
			t.Fatalf("round %d: next look after %s", i, got)
		}
		f.metrics.set(readyJSON(i%3), appliedJSON(3)) // it comes and goes
		f.tick(i%12 == 0)
		f.now = f.now.Add(tunnelFastInterval)
	}
	f.docker.set(func(d *fakeTunnelDocker) { d.label, d.state = "", "" })
	f.tick(true) // a repair is no reason either
	if got := f.svc.nextLook(time.Minute); got <= tunnelFastInterval {
		t.Fatalf("next look after %s", got)
	}
	if len(f.docker.starts) != 2 {
		t.Fatal("no repair")
	}
}

// A docker ps that failed says nothing about the connector.
func TestFailedPSKeepsTheConnection(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.set(run1)
	f.metrics.set(readyJSON(4), appliedJSON(3))
	f.tick(true)
	f.metrics.set(readyJSON(4), appliedJSON(3, blog))
	f.tick(true)
	f.docker.set(func(d *fakeTunnelDocker) { d.unknown = true })
	if st := f.tick(true); st.Connections != 4 || !slices.Equal(st.Serving, []string{"blog.example.com"}) || st.Container != command.TunnelContainerRunning {
		t.Fatalf("state = %+v", st)
	}
	f.docker.set(func(d *fakeTunnelDocker) { d.unknown, d.state = false, "exited" })
	f.docker.resumeErr = errors.New("no")
	f.tick(true)
	f.docker.set(func(d *fakeTunnelDocker) { d.unknown = true })
	if st := f.tick(true); st.Connections != 0 || len(st.Serving) != 0 {
		t.Fatalf("a stopped one: %+v", st)
	}
}

func TestSetRunsTheTunnel(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	if len(f.docker.starts) != 1 {
		t.Fatal("not started")
	}
	want := dockercompose.ConnectorSpec{TunnelID: "t-1", TokenFile: filepath.Join(f.dir, "token"),
		UID: os.Getuid(), GID: os.Getgid(), MetricsPort: f.metrics.port}
	if os.Getuid() != 0 && f.docker.starts[0] != want {
		t.Fatalf("spec = %+v", f.docker.starts[0])
	}
	if f.docker.tokens[0] != testToken {
		t.Fatalf("token file = %q", f.docker.tokens[0])
	}
	for _, name := range []string{"token", tunnelFileName} {
		info, err := os.Stat(filepath.Join(f.dir, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", name, info, err)
		}
	}
	if info, _ := os.Stat(f.dir); info.Mode().Perm() != 0o700 {
		t.Fatalf("folder mode %v", info.Mode())
	}
	f.tick(true)
	f.set(run1) // a repeat of what runs well
	if len(f.docker.starts) != 1 {
		t.Fatal("a healthy connector was restarted")
	}
	f.set(command.TunnelSetRequest{TunnelID: "t-1", Token: "enc:bmV3"})
	if len(f.docker.starts) != 2 || f.docker.tokens[1] != "bmV3" {
		t.Fatalf("a new token: %d starts, %q", len(f.docker.starts), f.docker.tokens)
	}
}

func TestSetRefusesBadInput(t *testing.T) {
	f := newTunnelFixture(t)
	for name, in := range map[string]command.TunnelSetRequest{
		"no token":     {TunnelID: "t-1"},
		"no id":        {Token: "enc:" + testToken},
		"bad id":       {TunnelID: "a,b", Token: "enc:" + testToken},
		"bad remove":   {Remove: "../x"},
		"plain token":  {TunnelID: "t-1", Token: testToken},
		"empty token":  {TunnelID: "t-1", Token: "enc:"},
		"broken token": {TunnelID: "t-1", Token: "enc:a\nb"},
	} {
		if err := f.svc.Set(context.Background(), in); err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), testToken) {
			t.Errorf("%s: the error has the token: %v", name, err)
		}
	}
	if len(f.docker.starts) != 0 {
		t.Fatal("started")
	}
}

// The token is in its file only.
func TestTokenStaysInItsFile(t *testing.T) {
	f := newTunnelFixture(t)
	f.docker.startErr = errors.New("exit status 125: docker: no space left on device")
	err := f.svc.Set(context.Background(), run1)
	if err == nil {
		t.Fatal("no error")
	}
	f.tick(true)
	state, _ := os.ReadFile(filepath.Join(f.dir, tunnelFileName))
	for name, text := range map[string]string{
		"error": err.Error(), "event": f.raw.String(), "log": f.logs.String(), "problem": f.problem("tunnel.start"),
		"spec": fmt.Sprintf("%+v", f.docker.starts),
	} {
		if text == "" || strings.Contains(text, testToken) {
			t.Errorf("%s: %q", name, text)
		}
	}
	if !strings.Contains(string(state), "enc:"+testToken) || strings.Count(string(state), testToken) != 1 {
		t.Errorf("tunnel.json: %s", state)
	}
}

func TestRemoveOnlyItsTunnel(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	f.set(command.TunnelSetRequest{Remove: "t-0"}) // a late removal
	if f.docker.state != "running" {
		t.Fatal("a newer tunnel was stopped")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "token")); err != nil {
		t.Fatal(err)
	}
	if st := f.tick(true); st.TunnelID != "t-1" {
		t.Fatalf("state = %+v", st)
	}
}

func TestRemoveDeletesTheTunnel(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	epoch := f.tick(true).Epoch
	f.set(command.TunnelSetRequest{Remove: "t-1"})
	if _, err := os.Stat(filepath.Join(f.dir, "token")); !os.IsNotExist(err) {
		t.Errorf("the token is still there: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(f.dir, tunnelFileName))
	if err != nil || strings.Contains(string(raw), "t-1") || strings.Contains(string(raw), testToken) {
		t.Errorf("tunnel.json: %s %v", raw, err)
	}
	if st := f.tick(true); st.TunnelID != "" || st.Container != command.TunnelContainerNone || f.docker.state != "" {
		t.Fatalf("state = %+v", st)
	}
	f.now = f.now.Add(time.Hour)
	f.tick(true)
	if len(f.docker.starts) != 1 {
		t.Fatal("the removed connector was started again")
	}
	f.now = f.now.Add(-2 * time.Hour) // the epoch survives the removal
	f.restart()
	if got := f.tick(true).Epoch; got != epoch+1 {
		t.Fatalf("epoch %d after %d", got, epoch)
	}
}

// While ports are held, tunnel.json stays, without the tunnel.
func TestRemoveKeepsHeldPorts(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.set(run1)
	f.tick(true)
	f.set(command.TunnelSetRequest{Remove: "t-1"})
	raw, err := os.ReadFile(filepath.Join(f.dir, tunnelFileName))
	if err != nil || strings.Contains(string(raw), "t-1") || strings.Contains(string(raw), testToken) || !strings.Contains(string(raw), "20013") {
		t.Fatalf("tunnel.json: %s %v", raw, err)
	}
}

// A connector whose files are gone is named, so the API can have it removed.
func TestStrayConnectorIsNamedAndRemoved(t *testing.T) {
	f := newTunnelFixture(t)
	f.docker.label, f.docker.state = "t-9", "running"
	if st := f.tick(true); st.TunnelID != "t-9" || st.Container != command.TunnelContainerUnmanaged {
		t.Fatalf("state = %+v", st)
	}
	if len(f.docker.starts) != 0 || f.docker.resumes != 0 {
		t.Fatal("touched")
	}
	f.set(command.TunnelSetRequest{Remove: "t-9"})
	if f.docker.state != "" {
		t.Fatal("not removed")
	}
}

// A report made across a removal must not name the removed connector as
// unmanaged: the API would send its token again.
func TestRemoveDuringAPassIsNotUnmanaged(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	f.tick(true)
	f.docker.onRead = func() {
		f.docker.onRead = nil
		f.set(command.TunnelSetRequest{Remove: "t-1"})
	}
	f.svc.Changed()
	if st := f.tick(true); st.Container != command.TunnelContainerStarting {
		t.Fatalf("state = %+v", st)
	}
	if st := f.tick(true); st.Container != command.TunnelContainerNone || st.TunnelID != "" {
		t.Fatalf("state = %+v", st)
	}
}

// A foreign container doesn't block a removal: there is nothing of ours.
func TestRemoveBesideAForeignContainer(t *testing.T) {
	f := newTunnelFixture(t)
	f.docker.foreign = true
	if err := f.svc.Set(context.Background(), run1); err == nil || !strings.Contains(f.problem("tunnel.start"), "did not create") {
		t.Fatalf("err %v, problem %q", err, f.problem("tunnel.start"))
	}
	f.set(command.TunnelSetRequest{Remove: "t-1"})
	if f.problem("tunnel.start") != "" {
		t.Fatal("the problem stayed")
	}
}

func TestStoppedContainerIsStarted(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	f.tick(true)
	f.docker.state = "exited"
	f.docker.resumeErr = errors.New("mount failed")
	f.tick(true)
	if f.docker.resumes != 1 || len(f.docker.starts) != 1 {
		t.Fatalf("resumed %d, started %d", f.docker.resumes, len(f.docker.starts))
	}
	// One that can't be started is made again, after a while.
	f.now = f.now.Add(29 * time.Second)
	f.tick(true)
	if len(f.docker.starts) != 1 {
		t.Fatal("too early")
	}
	f.now = f.now.Add(time.Second)
	f.tick(true)
	if f.docker.resumes != 1 || len(f.docker.starts) != 2 {
		t.Fatalf("resumed %d, started %d", f.docker.resumes, len(f.docker.starts))
	}
	f.tick(true)
	if f.problem("tunnel.start") != "" {
		t.Fatal("the problem stayed")
	}
	f.docker.set(func(d *fakeTunnelDocker) { d.label, d.state = "", "" })
	f.tick(true)
	if len(f.docker.starts) != 3 {
		t.Fatal("a missing container was not made")
	}
	f.docker.set(func(d *fakeTunnelDocker) { d.unknown, d.label, d.state = true, "", "" })
	f.now = f.now.Add(time.Hour)
	f.tick(true)
	if len(f.docker.starts) != 3 {
		t.Fatal("started without knowing whether it runs")
	}
}

func TestFailedStartBacksOff(t *testing.T) {
	f := newTunnelFixture(t)
	f.docker.startErr = errors.New("pull failed: https://registry.example.com/x")
	if err := f.svc.Set(context.Background(), run1); err == nil || err.Error() != "The Cloudflare Tunnel connector could not be started: pull failed." {
		t.Fatalf("err = %v", err)
	}
	st := f.tick(true)
	if st.Container != command.TunnelContainerFailed || !strings.Contains(st.Error, "pull failed") ||
		strings.Contains(st.Error, "https") || f.problem("tunnel.start") != st.Error {
		t.Fatalf("state = %+v, problem %q", st, f.problem("tunnel.start"))
	}
	waits := func(want ...time.Duration) {
		t.Helper()
		for _, w := range want {
			n := len(f.docker.starts)
			f.now = f.now.Add(w - time.Second)
			f.tick(true)
			if len(f.docker.starts) != n {
				t.Fatalf("retried before %s", w)
			}
			f.now = f.now.Add(time.Second)
			f.tick(true)
			if len(f.docker.starts) != n+1 {
				t.Fatalf("not retried after %s", w)
			}
		}
	}
	waits(30*time.Second, time.Minute, 2*time.Minute, 4*time.Minute, 8*time.Minute, 10*time.Minute, 10*time.Minute)
	n := len(f.docker.starts)
	_ = f.svc.Set(context.Background(), run1)
	if len(f.docker.starts) != n+1 {
		t.Fatal("Set waited")
	}
	waits(30 * time.Second)
}

// A container that keeps restarting backs off too, though each docker run
// succeeds.
func TestCrashLoopBacksOff(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	f.metrics.set("", "")
	f.docker.state = "restarting"
	f.tick(true)
	if len(f.docker.starts) != 1 {
		t.Fatal("too early")
	}
	for i, w := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute} {
		f.now = f.now.Add(w)
		f.tick(true)
		f.docker.state = "restarting"
		f.tick(true)
		if len(f.docker.starts) != i+2 || !strings.Contains(f.problem("tunnel.start"), "keeps stopping") {
			t.Fatalf("after %s: %d starts, problem %q", w, len(f.docker.starts), f.problem("tunnel.start"))
		}
	}
}

func TestNewImagePinReplacesContainer(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	f.tick(true)
	path := filepath.Join(f.dir, tunnelFileName)
	raw, _ := os.ReadFile(path)
	old := strings.Replace(string(raw), dockercompose.ConnectorImage, "cloudflare/cloudflared:2020.1.1@sha256:00", 1)
	if old == string(raw) {
		t.Fatalf("no image in %s", raw)
	}
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	f.restart()
	f.docker.startErr = errors.New("no route to host") // the old one runs on
	f.tick(true)
	if len(f.docker.starts) != 2 {
		t.Fatal("not replaced")
	}
	if st := f.tick(true); st.Connections != 4 {
		t.Fatalf("the old connector is not read any more: %+v", st)
	}
	f.docker.startErr = nil
	f.now = f.now.Add(30 * time.Second)
	f.tick(true)
	f.now = f.now.Add(time.Hour)
	f.tick(true)
	if len(f.docker.starts) != 3 {
		t.Fatalf("%d starts", len(f.docker.starts))
	}
}

func TestNoConnectionProblemAfterTwoMinutes(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	f.metrics.mu.Lock()
	f.metrics.readyStatus = 503
	f.metrics.mu.Unlock()
	f.metrics.set(readyJSON(0), appliedJSON(-1))
	f.tick(true)
	f.now = f.now.Add(2*time.Minute - time.Second)
	if st := f.tick(true); f.problem("tunnel.connection") != "" || st.Error != "" {
		t.Fatal("too early")
	}
	f.now = f.now.Add(time.Second)
	st := f.tick(true)
	if p := f.problem("tunnel.connection"); !strings.Contains(p, "port 7844 (TCP and UDP)") || st.Error != p || st.Container != command.TunnelContainerRunning {
		t.Fatalf("problem %q, state %+v", p, st)
	}
	f.metrics.set(readyJSON(1), appliedJSON(1))
	if st := f.tick(true); f.problem("tunnel.connection") != "" || st.Error != "" || st.Connections != 1 {
		t.Fatalf("state %+v", st)
	}
}

func TestMetricsAnswerIsNotTrusted(t *testing.T) {
	f := newTunnelFixture(t)
	f.set(run1)
	for name, body := range map[string]string{
		"HTML":     "<html>503</html>",
		"2 MiB":    `{"readyConnections":4,"version":2,"config":{"ingress":[{"service":"http_status:404"}]},"x":"` + strings.Repeat("a", 2<<20) + `"}`,
		"negative": `{"status":200,"readyConnections":-4}`,
		"null":     `null`,
		"a list":   `[]`,
		"empty":    ``,
	} {
		f.metrics.set(body, body)
		if st := f.tick(true); st.Connections != 0 || len(st.Serving) != 0 {
			t.Errorf("%s: %+v", name, st)
		}
	}
	// A listener that never answers.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	f.metrics.port = l.Addr().(*net.TCPAddr).Port
	f.set(command.TunnelSetRequest{TunnelID: "t-1", Token: "enc:bmV3"})
	f.svc.probeWait = 50 * time.Millisecond
	start := time.Now()
	if st := f.tick(true); st.Connections != 0 || time.Since(start) > 2*time.Second {
		t.Fatalf("%+v after %s", st, time.Since(start))
	}
}

// A long pull holds up neither the reports nor a deploy's Changed, and a
// report made meanwhile releases nothing.
func TestSetDoesNotBlockReports(t *testing.T) {
	f := newTunnelFixture(t)
	f.publish(appWith("a", blog))
	f.tick(true)
	f.docker.gate, f.docker.entered = make(chan struct{}), make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() { done <- f.svc.Set(context.Background(), run1) }()
	<-f.docker.entered
	f.publish(appWith("a"))
	st := f.tick(true)
	if st.Container != command.TunnelContainerStarting || !slices.Equal(st.Held, []int{20013}) {
		t.Fatalf("state = %+v", st)
	}
	f.ack(st)
	f.wantHeld("a container is being started", []int{20013}, 20013)
	// A second Set waits for the first, no longer than its context.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := f.svc.Set(ctx, run1); err == nil {
		t.Fatal("two at once")
	}
	close(f.docker.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTunnelRun(t *testing.T) {
	f := newTunnelFixture(t)
	f.svc.now = time.Now
	got := make(chan command.TunnelState, 16)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		f.svc.Run(ctx, func(_ bus.EventKind, p []byte) error {
			var st command.TunnelState
			_ = json.Unmarshal(p, &st)
			got <- st
			return nil
		})
		close(ended)
	}()
	next := func() command.TunnelState {
		t.Helper()
		select {
		case st := <-got:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
			return command.TunnelState{}
		}
	}
	next()
	f.publish(appWith("a", blog))
	if st := next(); len(st.Apps) != 1 {
		t.Fatalf("state = %+v", st)
	}
	// Announced, the same state is sent again, without waiting for the minute.
	for range 2 {
		f.svc.Announce()
		if st := next(); len(st.Apps) != 1 {
			t.Fatalf("announced state = %+v", st)
		}
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not end")
	}
}

func TestFeatureByArch(t *testing.T) {
	for arch, want := range map[string]bool{"amd64": true, "arm64": true, "arm": false, "386": false, "": false} {
		if TunnelSupported(arch) != want || featuresOn(arch, false)[command.FeatureTunnel] != want {
			t.Errorf("%s: %v", arch, !want)
		}
	}
}

func TestDispatchTunnelSet(t *testing.T) {
	d := newTestDispatcher(t)
	resp := dispatchJSON(t, d, command.TypeTunnelSet, command.TunnelSetRequest{})
	if !strings.Contains(resp.Base.Detail, errNoTunnel.Error()) {
		t.Fatalf("without a service: %+v", resp.Base)
	}
	f := newTunnelFixture(t)
	d.SetTunnel(f.svc)
	if resp := dispatchJSON(t, d, command.TypeTunnelSet, run1); string(resp.Payload) != "{}" || len(f.docker.starts) != 1 {
		t.Fatalf("tunnel.set: %+v %s", resp.Base, resp.Payload)
	}
}

// Whatever a command changed on disk is reported, its failure included.
func TestCommandsReportTunnelChanges(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no docker: every deploy fails
	d := newTestDispatcher(t)
	f := newTunnelFixture(t)
	d.SetTunnel(f.svc)
	for typ, req := range map[command.Type]any{
		command.TypeAppSave:      command.SaveAppRequest{App: command.AppPayload{AppID: "app-1", Config: []byte(`{"name":"x"}`)}},
		command.TypeAppControl:   command.ControlAppRequest{AppID: "app-1", Action: command.ControlUpdate},
		command.TypeAppRename:    command.RenameAppRequest{AppID: "app-1", Name: "y"},
		command.TypeAppRollback:  command.RollbackAppRequest{AppID: "app-1", Hash: "0123456789012345678901234567890123456789"},
		command.TypeAppDelete:    command.DeleteAppRequest{AppID: "app-1"},
		command.TypeDomainDelete: command.DeleteDomainRequest{Name: "example.com"},
	} {
		if typ == command.TypeDomainDelete {
			d.ingress = &fakeIngress{}
		}
		f.tick(false)
		reads := f.docker.reads
		dispatchJSON(t, d, typ, req)
		f.tick(false)
		if f.docker.reads != reads+1 {
			t.Errorf("%s: apps read %d times", typ, f.docker.reads-reads)
		}
	}
}

// A deploy may pull images for longer than the API keeps a claim nobody
// reports: the hostname is reported while compose up still runs.
func TestHostnameIsReportedDuringTheDeploy(t *testing.T) {
	if !TunnelSupported(runtime.GOARCH) {
		t.Skip("no connector here")
	}
	bin := t.TempDir()
	started, release := filepath.Join(bin, "started"), filepath.Join(bin, "release")
	script := `#!/bin/sh
case " $* " in *" up "*)
	[ -e ` + bin + `/block ] || exit 0
	: > ` + started + `
	while [ ! -e ` + release + ` ]; do sleep 0.02; done;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	d := newTestDispatcher(t)
	d.ingress = &fakeIngress{}
	board := agentsettings.NewBoard(d.log)
	svc := WireTunnel(config.NewServerConfig("standalone"), d.orch, d, board, d.log)

	events := make(chan command.TunnelState, 100)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		svc.Run(ctx, func(_ bus.EventKind, p []byte) error {
			var st command.TunnelState
			if err := json.Unmarshal(p, &st); err != nil {
				return err
			}
			events <- st
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	next := func(hostname string) {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case st := <-events:
				for _, a := range st.Apps {
					if len(a.Routes) == 1 && a.Routes[0].Hostname == hostname && a.Routes[0].Port != 0 {
						return
					}
				}
			case <-timeout:
				t.Fatalf("%s is not reported", hostname)
			}
		}
	}
	if _, err := d.orch.StatusReport(ctx); err != nil { // the first docker ps
		t.Fatal(err)
	}
	for svc.unsure() {
		time.Sleep(10 * time.Millisecond)
	}

	save := func(hostname string) command.SaveAppRequest {
		return command.SaveAppRequest{App: command.AppPayload{AppID: "app-1",
			Config: []byte(`{"name":"x","files":[{"filename":"compose.yml","is_encrypted":false}],"variables":[],
				"ingress":{"domains":[{"domain":"` + hostname + `","expose":"web:8080","ssl":false,"via":"cloudflare"}],"redirects":[]}}`),
			Files: []command.ContentItem{{Name: "compose.yml", Content: []byte("services:\n  web:\n    image: nginx\nx-winterflow:\n  expose:\n    - { container: web, port: 8080 }\n")}}}}
	}
	// during runs a command whose compose up blocks, and wants the hostname
	// reported before that ended.
	during := func(typ command.Type, req any, hostname string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "block"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		done := make(chan *proto.ResponseEnvelope, 1)
		go func() { done <- dispatchJSON(t, d, typ, req) }()
		defer func() {
			_ = os.WriteFile(release, nil, 0o644)
			if resp := <-done; resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
				t.Errorf("%s: %+v", typ, resp.Base)
			}
			for _, p := range []string{release, started} {
				_ = os.Remove(p)
			}
		}()
		for i := 0; ; i++ {
			if _, err := os.Stat(started); err == nil {
				break
			}
			if i > 1000 {
				t.Fatal("compose up did not start")
			}
			time.Sleep(10 * time.Millisecond)
		}
		next(hostname)
		select {
		case resp := <-done:
			t.Error("the deploy had ended")
			done <- resp
		default:
		}
		if ps := board.List(); len(ps) != 0 {
			t.Errorf("problems %+v", ps)
		}
	}
	during(command.TypeAppSave, save("blog.example.com"), "blog.example.com")
	revs, _, err := d.orch.Revisions(ctx, "app-1")
	if err != nil {
		t.Fatal(err)
	}
	during(command.TypeAppSave, save("shop.example.com"), "shop.example.com")
	during(command.TypeAppRollback, command.RollbackAppRequest{AppID: "app-1", Hash: revs[0].Hash}, "blog.example.com")
}

// unsure reports whether the service still waits for the first docker ps.
func (s *TunnelService) unsure() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.file.Unsure
}

// A start that can't write says so in the same words at every try: a new text
// would be a new problem.
func TestStartThatCanNotWriteKeepsItsText(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	for name, file := range map[string]string{"the state": tunnelFileName, "the token": tunnelTokenName} {
		t.Run(name, func(t *testing.T) {
			f := newTunnelFixture(t)
			f.tick(true)
			if file == tunnelFileName {
				// Only the token's write goes through.
				f.svc.freePort = func() (int, error) { return f.metrics.port, os.Chmod(f.dir, 0o500) }
			} else if err := os.Chmod(f.dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(f.dir, 0o700) })
			want := "The Cloudflare Tunnel connector could not be started: write " + filepath.Join(f.dir, file) + ": permission denied."
			for range 2 {
				if err := f.svc.Set(context.Background(), run1); err == nil || err.Error() != want || f.problem("tunnel.start") != want {
					t.Fatalf("err %v, problem %q\nwant %q", err, f.problem("tunnel.start"), want)
				}
				if err := os.Chmod(f.dir, map[bool]os.FileMode{true: 0o700, false: 0o500}[file == tunnelFileName]); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
