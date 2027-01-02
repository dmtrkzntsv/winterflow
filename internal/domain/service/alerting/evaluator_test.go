package alerting

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
)

func cpuRule(s *fakeStore, threshold float64, minutes int) alert.Rule {
	return s.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: threshold, DurationMinutes: minutes})
}

func TestThresholdFiresAndResolves(t *testing.T) {
	store := newStore()
	rule := cpuRule(store, 90, 10)
	h := newHarness(store)
	for i := 0; i < 7; i++ {
		h.sample(95, nil)
	}
	if len(store.events) != 0 {
		t.Fatalf("fired on 7 of 10 samples: %v", store.eventKinds())
	}
	h.sample(95, nil) // 8 of 10: enough coverage
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:cpu:"}) {
		t.Fatalf("events = %v", got)
	}
	ev := store.events[0]
	if ev.Title != "🔥 prod-1 · CPU 95% > 90% for 10m" || ev.ServerName != "prod-1" || ev.Threshold != 90 ||
		!strings.Contains(ev.Message, "https://wf.example/server/srv-1/monitoring") {
		t.Fatalf("event = %+v", ev)
	}
	for i := 0; i < 3; i++ { // keeps firing, no repeats
		h.sample(95, nil)
	}
	h.sample(50, nil) // last 10: 9×95 + 50 → 90.5, still above
	if len(store.events) != 1 {
		t.Fatalf("events = %v", store.eventKinds())
	}
	h.sample(50, nil) // 8×95 + 2×50 → 86
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:cpu:", "resolved:cpu:"}) {
		t.Fatalf("events = %v", got)
	}
	if h.queue.len() != 2 || len(h.notices) != 2 || h.notices[1].Kind != alert.EventResolved || h.notices[1].RuleID != rule.ID {
		t.Fatalf("jobs=%d notices=%+v", h.queue.len(), h.notices)
	}
	if h.queue.jobs[0].ChannelIDs != nil || h.queue.jobs[0].OrgID != org {
		t.Fatalf("job = %+v", h.queue.jobs[0])
	}
}

func TestThresholdKeepsStateWithoutCoverage(t *testing.T) {
	store := newStore()
	cpuRule(store, 90, 5)
	h := newHarness(store)
	for i := 0; i < 5; i++ {
		h.sample(99, nil)
	}
	if len(store.events) != 1 {
		t.Fatalf("events = %v", store.eventKinds())
	}
	// The server goes quiet for 20 minutes, then one low sample: one point
	// in a 5-minute window is not a decision either way.
	h.clock.t = h.clock.t.Add(20 * time.Minute)
	h.sample(10, nil)
	if len(store.events) != 1 {
		t.Fatalf("decided on a sparse window: %v", store.eventKinds())
	}
	// A sample without the metric (first one after a restart has no CPU)
	// does not count either.
	h.ev.ObserveMetrics(context.Background(), srv, h.clock.t, metrics.Values{"mem_used": 1}, nil)
	if len(store.events) != 1 {
		t.Fatalf("events = %v", store.eventKinds())
	}
}

func TestOverrideChangesThresholdAndDisables(t *testing.T) {
	store := newStore()
	rule := cpuRule(store, 90, 2)
	high := 99.0
	store.overrides = []alert.Override{{RuleID: rule.ID, ServerID: srv, Threshold: &high, ChannelIDs: []string{"ch-9"}}}
	h := newHarness(store)
	h.sample(95, nil)
	h.sample(95, nil)
	if len(store.events) != 0 {
		t.Fatalf("override threshold ignored: %v", store.eventKinds())
	}
	h.sample(100, nil)
	h.sample(100, nil)
	if len(store.events) != 1 || store.events[0].Threshold != 99 || h.queue.jobs[0].ChannelIDs[0] != "ch-9" {
		t.Fatalf("events=%v jobs=%+v", store.eventKinds(), h.queue.jobs)
	}
	// Disabling while firing clears the state silently.
	store.overrides[0].Disabled = true
	h.sample(100, nil)
	if len(store.events) != 1 || len(store.cleared) != 1 || h.queue.len() != 1 {
		t.Fatalf("events=%v cleared=%v jobs=%d", store.eventKinds(), store.cleared, h.queue.len())
	}
}

func TestAppMetricsUseHostMemoryAndNames(t *testing.T) {
	store := newStore()
	store.addRule(alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricMemory, Threshold: 50, DurationMinutes: 1})
	h := newHarness(store)
	// No limit: 6 GB of the host's 8 GB = 75 %. The unknown app is ignored.
	h.sample(10, map[string]metrics.Values{app: {"mem_used": 6e9}, "ghost": {"mem_used": 8e9}})
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:memory:app-1"}) {
		t.Fatalf("events = %v", got)
	}
	if ev := store.events[0]; ev.AppName != "nextcloud" || !strings.HasPrefix(ev.Title, "🔥 prod-1 / nextcloud · Memory 75%") ||
		!strings.Contains(ev.Message, "/server/srv-1/app/app-1?tab=metrics") {
		t.Fatalf("event = %+v", ev)
	}
}

func TestDownFiresAfterGraceAndResolvesOnEvent(t *testing.T) {
	store := newStore()
	store.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricDown, DurationMinutes: 5})
	h := newHarness(store)
	ctx := context.Background()
	h.ev.ObserveHeartbeat(ctx, srv)
	h.clock.t = t0.Add(4*time.Minute + 59*time.Second)
	h.ev.Sweep(ctx)
	if len(store.events) != 0 {
		t.Fatalf("fired early: %v", store.eventKinds())
	}
	h.clock.t = t0.Add(5 * time.Minute)
	h.ev.Sweep(ctx)
	h.ev.Sweep(ctx) // no repeat
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:down:"}) || store.events[0].Title != "🔥 prod-1 is down for 5m" {
		t.Fatalf("events = %v (%q)", got, store.events[0].Title)
	}
	h.ev.ObserveAppStatus(ctx, srv, map[string]bool{app: false})
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:down:", "resolved:down:"}) {
		t.Fatalf("events = %v", got)
	}
}

func TestDownWaitsForGraceOnShortRules(t *testing.T) {
	store := newStore()
	store.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricDown, DurationMinutes: 1})
	h := newHarness(store)
	h.ev.ObserveHeartbeat(context.Background(), srv)
	h.clock.t = t0.Add(80 * time.Second) // past 1 min, inside the 90 s grace
	h.ev.Sweep(context.Background())
	if len(store.events) != 0 {
		t.Fatalf("fired inside the liveness grace: %v", store.eventKinds())
	}
	h.clock.t = t0.Add(90 * time.Second)
	h.ev.Sweep(context.Background())
	if len(store.events) != 1 {
		t.Fatalf("events = %v", store.eventKinds())
	}
}

func TestDownCountsFromStartWhenNeverHeard(t *testing.T) {
	store := newStore()
	store.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricDown, DurationMinutes: 5})
	h := newHarness(store)
	h.clock.t = t0.Add(10 * time.Minute)
	if err := h.ev.Load(context.Background()); err != nil { // the API starts at t0+10m
		t.Fatal(err)
	}
	h.clock.t = t0.Add(14 * time.Minute)
	h.ev.Sweep(context.Background())
	if len(store.events) != 0 {
		t.Fatalf("fired from before the start: %v", store.eventKinds())
	}
	h.clock.t = t0.Add(15 * time.Minute)
	h.ev.Sweep(context.Background())
	if len(store.events) != 1 {
		t.Fatalf("events = %v", store.eventKinds())
	}
}

func TestAppDownFiresAfterDuration(t *testing.T) {
	store := newStore()
	store.addRule(alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricDown, DurationMinutes: 5})
	h := newHarness(store)
	ctx := context.Background()
	h.ev.ObserveAppStatus(ctx, srv, map[string]bool{app: true})
	h.clock.t = t0.Add(3 * time.Minute)
	h.ev.ObserveAppStatus(ctx, srv, map[string]bool{app: true})
	if len(store.events) != 0 {
		t.Fatalf("fired early: %v", store.eventKinds())
	}
	h.clock.t = t0.Add(5 * time.Minute)
	h.ev.ObserveAppStatus(ctx, srv, map[string]bool{app: true})
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:down:app-1"}) {
		t.Fatalf("events = %v", got)
	}
	// Stopped (not problematic) resolves; a fresh problem restarts the clock.
	h.clock.t = t0.Add(6 * time.Minute)
	h.ev.ObserveAppStatus(ctx, srv, map[string]bool{app: false})
	h.clock.t = t0.Add(7 * time.Minute)
	h.ev.ObserveAppStatus(ctx, srv, map[string]bool{app: true})
	h.clock.t = t0.Add(11 * time.Minute)
	h.ev.ObserveAppStatus(ctx, srv, map[string]bool{app: true})
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:down:app-1", "resolved:down:app-1"}) {
		t.Fatalf("events = %v", got)
	}
}

func TestTwoEvaluatorsOneEvent(t *testing.T) {
	store := newStore()
	cpuRule(store, 90, 1)
	a, b := newHarness(store), newHarness(store)
	a.sample(95, nil)
	b.sample(95, nil)
	if len(store.events) != 1 || a.queue.len()+b.queue.len() != 1 {
		t.Fatalf("events=%d jobs=%d+%d", len(store.events), a.queue.len(), b.queue.len())
	}
	// Each replica tells its own browsers.
	if len(a.notices) != 1 || len(b.notices) != 1 {
		t.Fatalf("notices = %d, %d", len(a.notices), len(b.notices))
	}
}

func TestLoadRestoresFiringAndBuffers(t *testing.T) {
	store := newStore()
	rule := cpuRule(store, 90, 10)
	store.states[alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv}}] = alert.StateFiring
	var hist fakeHistory
	for i := 0; i < 9; i++ {
		at := t0.Add(time.Duration(i-9) * time.Minute)
		hist = append(hist,
			metrics.TargetBucket{ServerID: srv, Bucket: metrics.Bucket{Start: at, Samples: 1, Data: metrics.Values{"cpu": 95, "mem_total": 8e9}}},
			metrics.TargetBucket{ServerID: srv, AppID: app, Bucket: metrics.Bucket{Start: at, Samples: 1, Data: metrics.Values{"mem_used": 6e9}}},
		)
	}
	h := newHarness(store)
	h.ev.cfg.History = hist
	if err := h.ev.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.sample(95, nil) // already firing: no repeat
	if len(store.events) != 0 {
		t.Fatalf("re-fired after restart: %v", store.eventKinds())
	}
	if got := h.ev.buffers[alert.Target{ServerID: srv, AppID: app}]; got == nil || got.Len() != 9 {
		t.Fatalf("app buffer not refilled: %+v", got)
	}
	avg, ok := h.ev.buffers[alert.Target{ServerID: srv, AppID: app}].Average(alert.MetricMemory, 5*time.Minute)
	if !ok || avg != 75 {
		t.Fatalf("app memory from host total = %v, %v", avg, ok)
	}
	for i := 0; i < 8; i++ {
		h.sample(10, nil)
	}
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"resolved:cpu:"}) {
		t.Fatalf("events = %v", got)
	}
}

func TestStoreErrorRetriesNextSample(t *testing.T) {
	store := newStore()
	cpuRule(store, 90, 1)
	h := newHarness(store)
	// Fire error: first sample fails, local state unchanged, next sample retries
	store.failTransitions = errStore
	h.sample(95, nil)
	if len(store.events) != 0 || h.queue.len() != 0 || len(h.ev.firing) != 0 {
		t.Fatalf("fire error should leave state unchanged: events=%d jobs=%d firing=%d", len(store.events), h.queue.len(), len(h.ev.firing))
	}
	store.failTransitions = nil
	h.sample(95, nil)
	if len(store.events) != 1 {
		t.Fatalf("after retry: events = %v", store.eventKinds())
	}
}

func TestStoreResolveErrorRetriesNextSample(t *testing.T) {
	store := newStore()
	cpuRule(store, 90, 1)
	h := newHarness(store)
	// Fire the rule
	h.sample(95, nil)
	if len(store.events) != 1 {
		t.Fatalf("should have fired: %v", store.eventKinds())
	}
	// Drop below threshold and try to resolve, but fail
	store.failTransitions = errStore
	h.sample(10, nil) // would resolve, but fails
	if len(store.events) != 1 || len(h.ev.firing) != 1 {
		t.Fatalf("resolve error should keep firing: events=%d firing=%d", len(store.events), len(h.ev.firing))
	}
	store.failTransitions = nil
	h.sample(10, nil) // try again, should succeed
	if len(store.events) != 2 || len(h.ev.firing) != 0 {
		t.Fatalf("after resolve retry: events=%v firing=%d", store.eventKinds(), len(h.ev.firing))
	}
}

func TestUnknownTargetsAreIgnoredAndPruned(t *testing.T) {
	store := newStore()
	cpuRule(store, 90, 1)
	h := newHarness(store)
	h.ev.ObserveMetrics(context.Background(), "srv-ghost", t0, metrics.Values{"cpu": 99}, nil)
	if len(store.events) != 0 || h.ev.buffers[alert.Target{ServerID: "srv-ghost"}] != nil {
		t.Fatal("an unknown server was evaluated")
	}
	h.sample(10, map[string]metrics.Values{app: {"cpu": 1}})
	if h.ev.buffers[alert.Target{ServerID: srv, AppID: app}] == nil {
		t.Fatal("known app not buffered")
	}
	// The app is deleted; the next directory reload drops its buffer.
	store.mu.Lock()
	store.dir.Apps = map[string]alert.AppRef{}
	store.mu.Unlock()
	h.clock.t = h.clock.t.Add(directoryTTL)
	h.sample(10, nil)
	if h.ev.buffers[alert.Target{ServerID: srv, AppID: app}] != nil {
		t.Fatal("deleted app's buffer kept")
	}
}

func TestDeletedRulesAreForget(t *testing.T) {
	store := newStore()
	rule := cpuRule(store, 90, 1)
	h := newHarness(store)
	// Fire the rule
	h.sample(95, nil)
	if len(store.events) != 1 {
		t.Fatalf("rule should have fired: %v", store.eventKinds())
	}
	if _, firing := h.ev.firing[alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv}}]; !firing {
		t.Fatal("rule not in firing")
	}
	// Delete the rule from the store
	store.mu.Lock()
	store.rules = []alert.Rule{}
	store.mu.Unlock()
	// Next sample should remove it from firing
	h.sample(95, nil)
	if _, firing := h.ev.firing[alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv}}]; firing {
		t.Fatal("deleted rule still in firing")
	}
	// No additional event or job should be produced
	if len(store.events) != 1 {
		t.Fatalf("deleted rule produced event: %v", store.eventKinds())
	}
	if h.queue.len() != 1 {
		t.Fatalf("deleted rule produced job: %d", h.queue.len())
	}
}

func TestDownRuleDisabledDoesNotResolve(t *testing.T) {
	store := newStore()
	store.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricDown, DurationMinutes: 5})
	h := newHarness(store)
	ctx := context.Background()
	// Mark server as heard and then let it go silent
	h.ev.ObserveHeartbeat(ctx, srv)
	h.clock.t = t0.Add(5 * time.Minute)
	h.ev.Sweep(ctx)
	if len(store.events) != 1 {
		t.Fatalf("down rule should have fired: %v", store.eventKinds())
	}
	// Disable the rule in the store
	store.mu.Lock()
	store.rules[0].Enabled = false
	store.mu.Unlock()
	// ObserveHeartbeat should clear the state silently, not send resolved
	h.ev.ObserveHeartbeat(ctx, srv)
	if len(store.events) != 1 {
		t.Fatalf("disabled rule should not resolve: events=%v", store.eventKinds())
	}
	if len(store.cleared) != 1 {
		t.Fatalf("disabled rule should be cleared: cleared=%v", store.cleared)
	}
}

// A warm start that cannot read the firing states must not strand them:
// Sweep retries until it succeeds, and the alert then resolves once.
func TestSweepRetriesFiringStatesAfterFailedLoad(t *testing.T) {
	store := newStore()
	rule := cpuRule(store, 90, 10)
	k := alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: srv}}
	store.states[k] = alert.StateFiring
	store.failFiring = errStore
	h := newHarness(store)
	if err := h.ev.Load(context.Background()); !errors.Is(err, errStore) {
		t.Fatalf("Load = %v", err)
	}
	h.ev.Sweep(context.Background()) // still failing: retried later
	store.mu.Lock()
	store.failFiring = nil
	store.mu.Unlock()
	h.ev.Sweep(context.Background())
	for i := 0; i < 10; i++ {
		h.sample(10, nil)
	}
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"resolved:cpu:"}) {
		t.Fatalf("events = %v", got)
	}
	if store.states[k] != alert.StateOK {
		t.Fatalf("state = %v", store.states[k])
	}
}

// Load's reads have independent deadlines: time the firing-states read
// spent (a connection held by another writer) is not taken from the
// history read.
func TestLoadReadsHaveIndependentDeadlines(t *testing.T) {
	store := newStore()
	store.firingDelay = 300 * time.Millisecond
	var left time.Duration
	h := newHarness(store)
	h.ev.cfg.History = deadlineHistory{left: &left}
	if err := h.ev.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if left < storeTimeout-100*time.Millisecond {
		t.Fatalf("the history read had %v of its %v", left, storeTimeout)
	}
}

// key is rule's key for the server (app "") or one of its apps.
func key(r alert.Rule, appID string) alert.Key {
	return alert.Key{RuleID: r.ID, Target: alert.Target{ServerID: srv, AppID: appID}}
}

// snapshot is what an evaluator has published, queued and recorded.
func snapshot(h *harness) (events, notices, jobs int) {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	return len(h.store.events), len(h.notices), h.queue.len()
}

// monitoring sends an agent.settings event's flags.
func (h *harness) monitoring(metricsOn, diskScanOn bool) {
	h.ev.ObserveMonitoring(context.Background(), srv, metricsOn, diskScanOn)
}

// hostDisk feeds one minute with the host's disk at pct and the app's
// values, then advances the clock a minute.
func (h *harness) hostDisk(pct float64, appVals metrics.Values) {
	h.ev.ObserveMetrics(context.Background(), srv, h.clock.t,
		metrics.Values{"cpu": 10, "mem_used": 1e9, "mem_total": 8e9, "disk_pct": pct}, map[string]metrics.Values{app: appVals})
	h.clock.t = h.clock.t.Add(time.Minute)
}

func TestMonitoringOffClearsSilently(t *testing.T) {
	store := newStore()
	cpu := cpuRule(store, 90, 2)
	disk := store.addRule(alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricDisk, Threshold: 1, DurationMinutes: 1})
	h := newHarness(store)
	h.sample(95, map[string]metrics.Values{app: {"disk": 5e9}})
	h.sample(95, map[string]metrics.Values{app: {"disk": 5e9}})
	if !store.firing(key(cpu, "")) || !store.firing(key(disk, app)) {
		t.Fatalf("not firing: %v", store.eventKinds())
	}
	events, notices, jobs := snapshot(h)

	h.monitoring(false, false)
	if store.firing(key(cpu, "")) || store.firing(key(disk, app)) {
		t.Fatal("the stored states are still firing")
	}
	if len(h.ev.firing) != 0 {
		t.Fatalf("firing kept: %v", h.ev.firing)
	}
	if len(h.ev.buffers) != 0 {
		t.Fatalf("%d buffers kept", len(h.ev.buffers))
	}
	// A sample that comes late is not evaluated.
	h.sample(95, map[string]metrics.Values{app: {"disk": 5e9}})
	h.sample(95, map[string]metrics.Values{app: {"disk": 5e9}})
	if e, n, j := snapshot(h); e != events || n != notices || j != jobs {
		t.Fatalf("events %d->%d, notices %d->%d, jobs %d->%d", events, e, notices, n, jobs, j)
	}
	if len(h.ev.buffers) != 0 {
		t.Fatalf("a late sample filled %d buffers", len(h.ev.buffers))
	}
}

func TestMonitoringOnAgainStartsFresh(t *testing.T) {
	store := newStore()
	cpu := cpuRule(store, 90, 5)
	h := newHarness(store)
	for i := 0; i < 5; i++ {
		h.sample(95, nil)
	}
	h.monitoring(false, false)
	h.monitoring(true, true)
	// The window starts empty: three of five minutes are no decision.
	for i := 0; i < 3; i++ {
		h.sample(95, nil)
	}
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:cpu:"}) {
		t.Fatalf("decided on the samples from before: %v", got)
	}
	h.sample(95, nil)
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:cpu:", "fired:cpu:"}) || !store.firing(key(cpu, "")) {
		t.Fatalf("events = %v", got)
	}
}

func TestDiskScanOffClearsAppDiskOnly(t *testing.T) {
	store := newStore()
	hostDisk := store.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricDisk, Threshold: 80, DurationMinutes: 1})
	appDisk := store.addRule(alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricDisk, Threshold: 1, DurationMinutes: 1})
	appCPU := store.addRule(alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricCPU, Threshold: 50, DurationMinutes: 4})
	h := newHarness(store)
	vals := metrics.Values{"cpu": 90, "disk": 5e9}
	h.hostDisk(95, vals)
	h.hostDisk(95, vals)
	if !store.firing(key(hostDisk, "")) || !store.firing(key(appDisk, app)) || store.firing(key(appCPU, app)) {
		t.Fatalf("events = %v", store.eventKinds())
	}
	events, notices, _ := snapshot(h)

	h.monitoring(true, false)
	if store.firing(key(appDisk, app)) || !store.firing(key(hostDisk, "")) {
		t.Fatal("cleared the wrong states")
	}
	if _, ok := h.ev.firing[key(appDisk, app)]; ok {
		t.Fatal("the app's disk alert is still firing here")
	}
	if _, ok := h.ev.buffers[alert.Target{ServerID: srv, AppID: app}].Average(alert.MetricDisk, time.Minute); ok {
		t.Fatal("the app's disk values are kept")
	}
	// The CPU window, half full before, fills on time; an app disk value
	// that still comes is not evaluated.
	h.hostDisk(95, vals)
	if e, n, _ := snapshot(h); e != events || n != notices {
		t.Fatalf("events = %v", store.eventKinds())
	}
	h.hostDisk(95, vals)
	if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:disk:", "fired:disk:app-1", "fired:cpu:app-1"}) {
		t.Fatalf("events = %v", got)
	}
}

// firingAfterRestart is an evaluator loaded from a store in which a CPU
// alert, the server's down alert and the app's down alert fire.
func firingAfterRestart(t *testing.T) (h *harness, cpu, down, appDown alert.Rule) {
	t.Helper()
	store := newStore()
	cpu = cpuRule(store, 90, 1)
	down = store.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricDown, DurationMinutes: 5})
	appDown = store.addRule(alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricDown, DurationMinutes: 5})
	for _, k := range []alert.Key{key(cpu, ""), key(down, ""), key(appDown, app)} {
		store.states[k] = alert.StateFiring
	}
	h = newHarness(store)
	if err := h.ev.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h, cpu, down, appDown
}

func TestMonitoringOffKeepsDownAlerts(t *testing.T) {
	h, cpu, down, appDown := firingAfterRestart(t)
	h.monitoring(false, false)
	if h.store.firing(key(cpu, "")) || !h.store.firing(key(down, "")) || !h.store.firing(key(appDown, app)) {
		t.Fatal("cleared the wrong states")
	}
	if _, ok := h.ev.firing[key(down, "")]; !ok {
		t.Fatal("the server's down alert was dropped here")
	}
	if _, ok := h.ev.firing[key(appDown, app)]; !ok {
		t.Fatal("the app's down alert was dropped here")
	}
	if e, n, j := snapshot(h); e+n+j != 0 {
		t.Fatalf("events %d, notices %d, jobs %d", e, n, j)
	}
}

func TestMonitoringOffAfterRestart(t *testing.T) {
	h, cpu, _, _ := firingAfterRestart(t)
	h.monitoring(false, false)
	if h.store.firing(key(cpu, "")) {
		t.Fatal("the loaded CPU alert still fires")
	}
	if _, ok := h.ev.firing[key(cpu, "")]; ok {
		t.Fatal("the loaded CPU alert is still firing here")
	}
	h.monitoring(true, true)
	h.sample(10, nil)
	// Heard again, the server's down alert resolves; the CPU alert is gone
	// without a word.
	if got := h.store.eventKinds(); !reflect.DeepEqual(got, []string{"resolved:down:"}) {
		t.Fatalf("events = %v", got)
	}
	for _, n := range h.notices {
		if n.Metric != alert.MetricDown {
			t.Fatalf("notice %+v", n)
		}
	}
}

func TestMonitoringOffTwoEvaluators(t *testing.T) {
	store := newStore()
	cpu := cpuRule(store, 90, 1)
	a, b := newHarness(store), newHarness(store)
	a.sample(95, nil)
	if !store.firing(key(cpu, "")) {
		t.Fatal("not firing")
	}
	b.monitoring(false, false)
	if store.firing(key(cpu, "")) {
		t.Fatal("the evaluator that never saw the alert left it firing")
	}
	if len(b.notices) != 0 || b.queue.len() != 0 || len(store.events) != 1 {
		t.Fatalf("notices %d, jobs %d, events %v", len(b.notices), b.queue.len(), store.eventKinds())
	}
}

func TestMonitoringOffClearRetried(t *testing.T) {
	for _, next := range []string{"off", "on"} {
		t.Run("then "+next, func(t *testing.T) {
			store := newStore()
			cpu := cpuRule(store, 90, 1)
			h := newHarness(store)
			h.sample(95, nil)
			store.failClear = errStore
			h.monitoring(false, false)
			if !store.firing(key(cpu, "")) {
				t.Fatal("the failing store cleared")
			}
			if next == "on" {
				// Still failing: the scope stays off, a sample is not
				// evaluated against the stale state.
				h.monitoring(true, true)
				h.sample(95, nil)
				if len(h.notices) != 1 || len(store.events) != 1 {
					t.Fatalf("notices %d, events %v", len(h.notices), store.eventKinds())
				}
			}
			store.mu.Lock()
			store.failClear = nil
			store.mu.Unlock()
			h.monitoring(next == "on", next == "on")
			if store.firing(key(cpu, "")) {
				t.Fatal("not cleared on the next event")
			}
			if next == "on" {
				h.sample(95, nil)
				if got := store.eventKinds(); !reflect.DeepEqual(got, []string{"fired:cpu:", "fired:cpu:"}) {
					t.Fatalf("events = %v", got)
				}
			}
		})
	}
}

// A failed clear of the apps' disk alerts is retried with the next event,
// also one that turns the disk scan on again; the host's alerts stay.
func TestDiskScanOffClearRetried(t *testing.T) {
	store := newStore()
	hostDisk := store.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricDisk, Threshold: 80, DurationMinutes: 1})
	appDisk := store.addRule(alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricDisk, Threshold: 1, DurationMinutes: 1})
	h := newHarness(store)
	vals := metrics.Values{"disk": 5e9}
	h.hostDisk(95, vals)
	h.hostDisk(95, vals)
	if !store.firing(key(appDisk, app)) {
		t.Fatalf("events = %v", store.eventKinds())
	}
	store.failClear = errStore
	h.monitoring(true, false)
	if !store.firing(key(appDisk, app)) {
		t.Fatal("the failing store cleared")
	}
	h.monitoring(true, true) // still failing
	if !store.firing(key(appDisk, app)) {
		t.Fatal("the failing store cleared")
	}
	store.mu.Lock()
	store.failClear = nil
	store.mu.Unlock()
	h.monitoring(true, true)
	if store.firing(key(appDisk, app)) || !store.firing(key(hostDisk, "")) {
		t.Fatal("the app's disk alert not cleared on the next event, or the host's cleared")
	}
}

func TestMonitoringOffClearsLateFiring(t *testing.T) {
	store := newStore()
	cpu := cpuRule(store, 90, 1)
	h := newHarness(store)
	h.monitoring(false, false)
	// A replica that lagged behind writes the state after the clear.
	store.mu.Lock()
	store.states[key(cpu, "")] = alert.StateFiring
	store.mu.Unlock()
	h.monitoring(false, false)
	if store.firing(key(cpu, "")) {
		t.Fatal("the late state was kept")
	}
}

// The stored firing states read only after an off event skip what is off.
func TestLoadFiringAfterOffSkipsWhatIsOff(t *testing.T) {
	store := newStore()
	cpu := cpuRule(store, 90, 1)
	disk := store.addRule(alert.Rule{TargetKind: alert.TargetApp, Metric: alert.MetricDisk, Threshold: 1, DurationMinutes: 1})
	down := store.addRule(alert.Rule{TargetKind: alert.TargetServer, Metric: alert.MetricDown, DurationMinutes: 5})
	store.failFiring = errStore
	h := newHarness(store)
	if err := h.ev.Load(context.Background()); err == nil {
		t.Fatal("Load succeeded")
	}
	h.monitoring(true, false)
	h.ev.ObserveMonitoring(context.Background(), "srv-2", false, false)
	store.mu.Lock()
	store.dir.Servers["srv-2"] = alert.ServerRef{ID: "srv-2", OrgID: org, Name: "prod-2"}
	// Written meanwhile by another replica.
	for _, k := range []alert.Key{key(cpu, ""), key(disk, app), key(down, ""),
		{RuleID: cpu.ID, Target: alert.Target{ServerID: "srv-2"}}, {RuleID: down.ID, Target: alert.Target{ServerID: "srv-2"}}} {
		store.states[k] = alert.StateFiring
	}
	store.failFiring = nil
	store.mu.Unlock()
	h.ev.Sweep(context.Background())
	got := map[alert.Key]bool{}
	for k := range h.ev.firing {
		got[k] = true
	}
	want := map[alert.Key]bool{key(cpu, ""): true, key(down, ""): true, {RuleID: down.ID, Target: alert.Target{ServerID: "srv-2"}}: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("firing = %v", got)
	}
}

// The store refuses a transition of a server that left the cloud or was
// deleted since the directory was read: nobody is told, and the server is
// forgotten at once instead of being tried again until the next reload.
func TestTransitionOfAServerThatLeft(t *testing.T) {
	for _, resolve := range []bool{false, true} {
		store := newStore()
		cpuRule(store, 90, 1)
		h := newHarness(store)
		if resolve {
			h.sample(95, nil)
		}
		events, notices, jobs := snapshot(h)
		store.failTransitions = fmt.Errorf("fire: %w", model.ErrNotFound)
		if resolve {
			h.sample(10, nil)
		} else {
			h.sample(95, nil)
		}
		if _, known := h.ev.dir.Servers[srv]; known || len(h.ev.firing) != 0 {
			t.Errorf("resolve %v: server known %v, firing %v", resolve, known, h.ev.firing)
		}
		if e, n, j := snapshot(h); e != events || n != notices || j != jobs {
			t.Errorf("resolve %v: told of it: %d events, %d notices, %d jobs", resolve, e, n, j)
		}
	}
}
