package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/service/status"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

type fakeStore struct{}

func (fakeStore) TouchLastSeen(context.Context, string) error { return nil }
func (fakeStore) SaveCapabilities(context.Context, string, map[string]string, map[string]bool) (bool, error) {
	return false, nil
}

// recorder captures fan-out publishes keyed by user.
type recorder struct {
	mu   sync.Mutex
	sent []model.Notification
	to   []string
}

func (r *recorder) publish(userID string, n model.Notification) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.to = append(r.to, userID)
	r.sent = append(r.sent, n)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent)
}

func newTestSink(rec *recorder, users []string) (*eventSink, *status.Cache) {
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	cache := status.NewCache(90 * time.Second)
	fan := &statusFanout{
		userIDs: func(context.Context, string) ([]string, error) { return users, nil },
		publish: rec.publish,
		log:     log,
	}
	return &eventSink{cache: cache, store: fakeStore{}, fan: fan, log: log}, cache
}

func TestServerOnlineTransitionFansOutOnce(t *testing.T) {
	rec := &recorder{}
	sink, _ := newTestSink(rec, []string{"alice", "bob"})
	ctx := context.Background()

	ev := bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerOnline}
	sink.handle(ctx, ev) // unknown -> online: fan out to both users
	sink.handle(ctx, ev) // still online: no fan-out

	if got := rec.count(); got != 2 {
		t.Fatalf("want 2 notifications (one per user, single transition), got %d", got)
	}
	n := rec.sent[0]
	if n.Type != model.NotificationServerStatus {
		t.Fatalf("type = %q", n.Type)
	}
	p, ok := n.Payload.(model.ServerStatusPayload)
	if !ok || p.ServerID != "srv-1" || p.Liveness != string(status.LivenessOnline) {
		t.Fatalf("payload = %#v", n.Payload)
	}
}

func TestAppsStatusEventFansOutAppsAndLiveness(t *testing.T) {
	rec := &recorder{}
	sink, _ := newTestSink(rec, []string{"alice"})
	ctx := context.Background()

	rev := int64(3)
	body, _ := json.Marshal(command.GetAppsStatusResponse{Apps: []command.AppStatus{
		{AppID: "app-1", StatusCode: command.ContainerStatusActive},
	}, VarsRevision: &rev})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventAppsStatus, Payload: body})
	// The cache keeps the report with its revision (the rollout worker
	// reads it).
	if rep, ok := sink.cache.LatestReport("srv-1", time.Now()); !ok || !rep.HasRevision || rep.VarsRevision != 3 || len(rep.Apps) != 1 {
		t.Fatalf("cached report = %+v, %v", rep, ok)
	}

	// First report is both an apps_status and a liveness transition.
	if got := rec.count(); got != 2 {
		t.Fatalf("want apps_status + server_status, got %d: %+v", got, rec.sent)
	}
	var kinds []model.NotificationType
	for _, n := range rec.sent {
		kinds = append(kinds, n.Type)
	}
	seen := map[model.NotificationType]bool{}
	for _, k := range kinds {
		seen[k] = true
	}
	if !seen[model.NotificationAppsStatus] || !seen[model.NotificationServerStatus] {
		t.Fatalf("kinds = %v", kinds)
	}

	for _, n := range rec.sent {
		if n.Type != model.NotificationAppsStatus {
			continue
		}
		p, ok := n.Payload.(command.AppsStatusPayload)
		if !ok || p.ServerID != "srv-1" || len(p.Apps) != 1 || p.Apps[0].AppID != "app-1" {
			t.Fatalf("apps payload = %#v", n.Payload)
		}
	}
}

func TestSweepFansOutUnknownTransition(t *testing.T) {
	rec := &recorder{}
	sink, cache := newTestSink(rec, []string{"alice"})
	ctx := context.Background()

	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerOnline})
	if rec.count() != 1 {
		t.Fatalf("setup: want 1 online notification, got %d", rec.count())
	}

	// Simulate the sweeper firing after the TTL.
	sink.sweep(ctx, cache, time.Now().Add(5*time.Minute))

	if got := rec.count(); got != 2 {
		t.Fatalf("want an unknown transition after sweep, got %d total", got)
	}
	last := rec.sent[len(rec.sent)-1]
	p, ok := last.Payload.(model.ServerStatusPayload)
	if !ok || p.Liveness != string(status.LivenessUnknown) {
		t.Fatalf("sweep payload = %#v", last.Payload)
	}
}

// fakeSync records the sink's calls into the per-server index sync.
type fakeSync struct{ started, beats []string }

func (f *fakeSync) online(serverID string)    { f.started = append(f.started, serverID) }
func (f *fakeSync) heartbeat(serverID string) { f.beats = append(f.beats, serverID) }

// TestOnlineSyncRunsWhenAServerComesOnline: the per-server index sync starts
// on an unknown->online transition (whichever event causes it) and on every
// capabilities event (the agent registered); a steady heartbeat only nudges
// it (re-fires it while still pending).
func TestOnlineSyncRunsWhenAServerComesOnline(t *testing.T) {
	sink, cache := newTestSink(&recorder{}, nil)
	synced := &fakeSync{}
	sink.sync = synced
	ctx := context.Background()
	beat := bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerOnline}

	sink.handle(ctx, beat) // transition
	sink.handle(ctx, beat) // steady
	caps, _ := json.Marshal(capabilitiesEvent{Capabilities: map[string]string{"os": "linux"}})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventCapabilities, Payload: caps}) // re-registered
	status, _ := json.Marshal(command.GetAppsStatusResponse{})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-2", Kind: bus.EventAppsStatus, Payload: status})        // transition
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-2", Kind: bus.EventAppsStatus, Payload: status})        // steady
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-3", Kind: bus.EventCapabilities, Payload: []byte("{")}) // undecodable: no sync

	if want := []string{"srv-1", "srv-1", "srv-2"}; strings.Join(synced.started, ",") != strings.Join(want, ",") {
		t.Fatalf("online = %v, want %v", synced.started, want)
	}
	if want := []string{"srv-1"}; strings.Join(synced.beats, ",") != strings.Join(want, ",") {
		t.Fatalf("heartbeats = %v, want %v", synced.beats, want)
	}

	// After the server went quiet, its next heartbeat starts a sync again.
	sink.sweep(ctx, cache, time.Now().Add(5*time.Minute))
	sink.handle(ctx, beat)
	if len(synced.started) != 4 {
		t.Fatalf("online = %v, want a sync after coming back", synced.started)
	}
}

// fakeVars records the shared-variable hooks and, as the store, the
// capability saves, so their order is visible.
type fakeVars struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeVars) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}
func (f *fakeVars) online(id string)    { f.add("online:" + id) }
func (f *fakeVars) heartbeat(id string) { f.add("beat:" + id) }
func (f *fakeVars) capabilities(_ context.Context, id string, caps map[string]string) {
	f.add("key:" + id + ":" + caps["public_key"])
}
func (f *fakeVars) revision(_ context.Context, id string, rev int64) {
	f.add(fmt.Sprintf("rev:%s:%d", id, rev))
}
func (f *fakeVars) reloaded(_ context.Context, id string, payload []byte) {
	f.add("reloaded:" + id + ":" + string(payload))
}
func (f *fakeVars) TouchLastSeen(context.Context, string) error { return nil }
func (f *fakeVars) SaveCapabilities(_ context.Context, id string, _ map[string]string, _ map[string]bool) (bool, error) {
	f.add("save:" + id)
	return false, nil
}

func TestEventSinkDrivesSharedVariables(t *testing.T) {
	rec := &recorder{}
	sink, _ := newTestSink(rec, []string{"alice"})
	fv := &fakeVars{}
	sink.store = fv
	sink.vars = fv
	sink.sync = fanSync{fv}
	ctx := context.Background()

	caps, _ := json.Marshal(capabilitiesEvent{Capabilities: map[string]string{"public_key": "K2"}})
	sink.handle(ctx, bus.EventMessage{ServerID: "s1", Kind: bus.EventCapabilities, Payload: caps})

	// An old agent: apps.status without vars_revision never drives drift.
	old, _ := json.Marshal(command.GetAppsStatusResponse{Apps: []command.AppStatus{}})
	sink.handle(ctx, bus.EventMessage{ServerID: "s1", Kind: bus.EventAppsStatus, Payload: old})
	rev := int64(3)
	cur, _ := json.Marshal(command.GetAppsStatusResponse{Apps: []command.AppStatus{}, VarsRevision: &rev})
	sink.handle(ctx, bus.EventMessage{ServerID: "s1", Kind: bus.EventAppsStatus, Payload: cur})

	before := rec.count()
	sink.handle(ctx, bus.EventMessage{ServerID: "s2", Kind: bus.EventVarsReloaded, Payload: []byte(`{"app_id":"a"}`)})
	if rec.count() != before {
		t.Fatal("a reload outcome was treated as a status change")
	}

	want := []string{"key:s1:K2", "save:s1", "online:s1", "rev:s1:3", `reloaded:s2:{"app_id":"a"}`}
	if fmt.Sprint(fv.calls) != fmt.Sprint(want) {
		t.Fatalf("calls = %v\nwant    %v", fv.calls, want)
	}
}

// TestOldAgentIsNeverDriftPushed: without vars_revision in apps.status the
// drift hook never runs, however often the agent reports.
func TestOldAgentIsNeverDriftPushed(t *testing.T) {
	sink, _ := newTestSink(&recorder{}, nil)
	fv := &fakeVars{}
	sink.vars = fv
	old, _ := json.Marshal(command.GetAppsStatusResponse{Apps: []command.AppStatus{}})
	for i := 0; i < 3; i++ {
		sink.handle(context.Background(), bus.EventMessage{ServerID: "s1", Kind: bus.EventAppsStatus, Payload: old})
	}
	for _, c := range fv.calls {
		if strings.HasPrefix(c, "rev:") {
			t.Fatalf("drift hook ran for an old agent: %v", fv.calls)
		}
	}
}

// TestFanSyncDrivesEverySync: online and heartbeat reach each sync.
func TestFanSyncDrivesEverySync(t *testing.T) {
	a, b := &fakeVars{}, &fakeVars{}
	f := fanSync{a, b}
	f.online("s1")
	f.heartbeat("s1")
	for _, fv := range []*fakeVars{a, b} {
		if fmt.Sprint(fv.calls) != "[online:s1 beat:s1]" {
			t.Fatalf("calls = %v", fv.calls)
		}
	}
}

type idLookup struct {
	known map[string]bool
	calls map[string]int
}

func (l *idLookup) ServerHub(_ context.Context, id string) (string, error) {
	l.calls[id]++
	if !l.known[id] {
		return "", model.ErrNotFound
	}
	return "", nil
}

func TestEventsFromUnknownServerDropped(t *testing.T) {
	rec := &recorder{}
	sink, cache := newTestSink(rec, []string{"alice"})
	l := &idLookup{known: map[string]bool{"srv-1": true}, calls: map[string]int{}}
	now := time.Now()
	k := newKnownServers(l)
	k.now = func() time.Time { return now }
	sink.known = k
	ctx := context.Background()

	for range 3 {
		sink.handle(ctx, bus.EventMessage{ServerID: "ghost", Kind: bus.EventServerOnline})
		sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerOnline})
	}
	if cache.ServerLiveness("ghost", now) == status.LivenessOnline {
		t.Fatal("event from unknown server was processed")
	}
	if rec.count() != 1 {
		t.Fatalf("want 1 notification (srv-1 only), got %d", rec.count())
	}
	// Only "no" is remembered: a "yes" would outlive a disconnect.
	if l.calls["ghost"] != 1 || l.calls["srv-1"] != 3 {
		t.Fatalf("lookups = %v", l.calls)
	}
	// After the TTL the lookup runs again (a server created since is seen).
	l.known["ghost"] = true
	now = now.Add(2 * time.Minute)
	if !k.known(ctx, "ghost") || l.calls["ghost"] != 2 {
		t.Fatalf("negative entry did not expire: %v", l.calls)
	}
}

func TestKnownServersCacheBounded(t *testing.T) {
	l := &idLookup{known: map[string]bool{}, calls: map[string]int{}}
	k := newKnownServers(l)
	for i := range knownServersMax * 2 {
		k.known(context.Background(), fmt.Sprintf("id-%d", i))
	}
	if len(k.absent) > knownServersMax {
		t.Fatalf("cache grew to %d", len(k.absent))
	}
}

// orderStore records the capabilities saves into a shared log.
type orderStore struct {
	fakeStore
	log  *[]string
	fail bool
	// removed is what the save reports of the server's problems.
	removed bool
}

func (s orderStore) SaveCapabilities(context.Context, string, map[string]string, map[string]bool) (bool, error) {
	*s.log = append(*s.log, "save")
	if s.fail {
		return false, fmt.Errorf("database is busy")
	}
	return s.removed, nil
}

// settingsHooks records what the settings watch was told.
type settingsHooks struct {
	log    *[]string
	events []command.AgentSettingsEvent
}

func (h *settingsHooks) event(_ context.Context, _ string, ev command.AgentSettingsEvent) {
	h.events = append(h.events, ev)
}

func (h *settingsHooks) connected(_ context.Context, _ string, features map[string]bool, removed bool) {
	*h.log = append(*h.log, fmt.Sprintf("connected settings_server=%v removed=%v", features[command.FeatureSettingsServer], removed))
}

// A registration tells the settings watch the features once they are
// stored, and not when storing them failed.
func TestCapabilitiesReachTheSettingsWatchAfterTheSave(t *testing.T) {
	for _, fail := range []bool{false, true} {
		var log []string
		sink, _ := newTestSink(&recorder{}, nil)
		sink.store = orderStore{log: &log, fail: fail}
		sink.settings = &settingsHooks{log: &log}
		sink.handle(context.Background(), bus.EventMessage{ServerID: "srv-1", Kind: bus.EventCapabilities,
			Payload: []byte(`{"capabilities":{},"features":{"settings_server":true}}`)})
		want := "[save connected settings_server=true removed=false]"
		if fail {
			want = "[save]"
		}
		if got := fmt.Sprint(log); got != want {
			t.Errorf("failed save %v: %s, want %s", fail, got, want)
		}
	}
}

// A save that removed the server's problems says so to the settings watch.
func TestCapabilitiesTellTheWatchProblemsWent(t *testing.T) {
	var log []string
	sink, _ := newTestSink(&recorder{}, nil)
	sink.store = orderStore{log: &log, removed: true}
	sink.settings = &settingsHooks{log: &log}
	sink.handle(context.Background(), bus.EventMessage{ServerID: "srv-1", Kind: bus.EventCapabilities,
		Payload: []byte(`{"capabilities":{},"features":{"settings":true}}`)})
	if got, want := fmt.Sprint(log), "[save connected settings_server=false removed=true]"; got != want {
		t.Fatalf("%s, want %s", got, want)
	}
}

// agent.settings reaches the watch decoded, and is no status signal.
func TestAgentSettingsEventReachesTheWatch(t *testing.T) {
	rec := &recorder{}
	sink, cache := newTestSink(rec, []string{"alice"})
	var log []string
	hooks := &settingsHooks{log: &log}
	sink.settings = hooks
	ctx := context.Background()
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventAgentSettings, Payload: []byte(`{"rev":"r1","metrics":true}`)})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventAgentSettings, Payload: []byte(`{"rev":`)})
	if len(hooks.events) != 1 || hooks.events[0] != (command.AgentSettingsEvent{Rev: "r1", Metrics: true}) {
		t.Fatalf("events = %+v", hooks.events)
	}
	if rec.count() != 0 {
		t.Fatalf("%d notifications", rec.count())
	}
	if got := cache.ServerLiveness("srv-1", time.Now()); got == status.LivenessOnline {
		t.Fatalf("liveness = %v", got)
	}
}

type tunnelHook struct{ states []command.TunnelState }

func (h *tunnelHook) OnState(_ context.Context, _ string, st command.TunnelState) {
	h.states = append(h.states, st)
}

// tunnel.state reaches the Cloudflare usecase decoded, and is no status
// signal.
func TestTunnelStateEventIsNoLivenessSignal(t *testing.T) {
	rec := &recorder{}
	sink, cache := newTestSink(rec, []string{"alice"})
	hook := &tunnelHook{}
	sink.tunnels = hook
	ctx := context.Background()
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventTunnelState, Payload: []byte(`{"epoch":1,"seq":2,"held":[20001]}`)})
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventTunnelState, Payload: []byte(`{"epoch":`)})
	if len(hook.states) != 1 || hook.states[0].Seq != 2 || len(hook.states[0].Held) != 1 {
		t.Fatalf("states = %+v", hook.states)
	}
	if got := cache.ServerLiveness("srv-1", time.Now()); rec.count() != 0 || got == status.LivenessOnline {
		t.Fatalf("%d notifications, liveness %v", rec.count(), got)
	}
}

// What a server that left the cloud still sends is dropped like a deleted
// one's, and nothing goes on asking it.
func TestDisconnectedServerIsNotKnown(t *testing.T) {
	l := leftLookup{}
	if newKnownServers(l).known(context.Background(), "srv-1") {
		t.Error("its events are taken")
	}
	if ok, err := serverExists(l)(context.Background(), "srv-1"); ok || err != nil {
		t.Errorf("exists = %v, %v", ok, err)
	}
}

type leftLookup struct{}

func (leftLookup) ServerHub(context.Context, string) (string, error) {
	return "", model.ErrServerDisconnected
}

// A server that left the cloud through another API process is dropped with
// its next event, however recently this one asked about it.
func TestEventsAfterADisconnectElsewhereDropped(t *testing.T) {
	sink, cache := newTestSink(&recorder{}, nil)
	l := &idLookup{known: map[string]bool{"srv-1": true}, calls: map[string]int{}}
	sink.known = newKnownServers(l)
	ms := &fakeMetricsStore{}
	sink.metrics, sink.latest = ms, metrics.NewLatestStore()
	obs := &fakeObserver{}
	ctx := context.Background()
	sink.handle(ctx, bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerOnline})
	l.known["srv-1"] = false
	cache.Forget("srv-1")
	sink.alerts = obs
	for _, ev := range []bus.EventMessage{
		{Kind: bus.EventServerOnline}, {Kind: bus.EventAppsStatus, Payload: []byte(`{"apps":[{"app_id":"a"}]}`)},
		{Kind: bus.EventServerMetrics, Payload: []byte(`{"server":{"cpu":5}}`)},
	} {
		ev.ServerID = "srv-1"
		sink.handle(ctx, ev)
	}
	if _, ok := sink.latest.Get("srv-1"); ok || len(obs.calls) != 0 || cache.ServerLiveness("srv-1", time.Now()) == status.LivenessOnline {
		t.Fatalf("sample kept %v, alerts %v", ok, obs.calls)
	}
}

// leavingStore is the store of a server that leaves the cloud while its
// event is being handled.
type leavingStore struct {
	fakeStore
	leave func()
}

func (s leavingStore) TouchLastSeen(context.Context, string) error { s.leave(); return nil }

// An event that was being handled when this process took the server out
// leaves no status behind.
func TestEventInFlightAtTheDisconnect(t *testing.T) {
	sink, cache := newTestSink(&recorder{}, nil)
	k := newKnownServers(&idLookup{known: map[string]bool{"srv-1": true}, calls: map[string]int{}})
	sink.known = k
	sink.store = leavingStore{leave: func() {
		k.Forget("srv-1")
		cache.Forget("srv-1")
		cache.MarkOnline("srv-1", time.Now()) // the rest of the event, after the leave
	}}
	sink.handle(context.Background(), bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerOnline})
	if got := cache.ServerLiveness("srv-1", time.Now()); got == status.LivenessOnline {
		t.Fatal("the server reads online again")
	}
	if k.known(context.Background(), "srv-1") {
		t.Fatal("its next event is taken")
	}
}

// refusingMetrics is the store once the server left.
type refusingMetrics struct{}

func (refusingMetrics) InsertSample(context.Context, string, time.Time, metrics.Values, map[string]metrics.Values) ([]string, error) {
	return nil, model.ErrNotFound
}

// A sample the store refuses because its server left is neither the newest
// one nor judged.
func TestSampleOfAServerThatLeft(t *testing.T) {
	sink, _ := newTestSink(&recorder{}, nil)
	obs := &fakeObserver{}
	sink.alerts, sink.metrics, sink.latest = obs, refusingMetrics{}, metrics.NewLatestStore()
	sink.handle(context.Background(), bus.EventMessage{ServerID: "srv-1", Kind: bus.EventServerMetrics, Payload: []byte(`{"server":{"cpu":5}}`)})
	if _, ok := sink.latest.Get("srv-1"); ok || len(obs.calls) != 0 {
		t.Fatalf("kept %v, alerts %v", ok, obs.calls)
	}
}
