package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

// fakeIngressControl stands in for the ingress manager. Apply takes the
// settings at once (as the worker does) and, while gate is set, blocks until
// it is closed. A start that fails is modelled by failStart.
type fakeIngressControl struct {
	board *agentsettings.Board

	mu        sync.Mutex
	applied   command.IngressSettings
	running   bool
	failStart bool
	calls     []command.IngressSettings
	done      int
	gate      chan struct{}
	entered   chan struct{}
	// statusGate, while set, blocks Status until it is closed.
	statusGate    chan struct{}
	statusEntered chan struct{}
}

func (f *fakeIngressControl) Apply(s command.IngressSettings) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.applied = s
	gate, entered := f.gate, f.entered
	f.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	f.running = s.Enabled && !f.failStart
	f.done++
	f.mu.Unlock()
	if s.Enabled && f.failStart {
		f.board.Set("ingress", command.Problem{ID: "ingress.running", Section: "ingress", Key: "enabled",
			Severity: command.SeverityError, Message: "Ingress isn't running: port 80 is already taken."})
	} else {
		f.board.Clear("ingress", "ingress.running")
	}
}

func (f *fakeIngressControl) Applied() command.IngressSettings {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied
}

func (f *fakeIngressControl) Status() command.IngressStatus {
	f.mu.Lock()
	gate, entered := f.statusGate, f.statusEntered
	f.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return command.IngressStatus{Running: f.running, HTTPPort: 80, HTTPSPort: 443}
}

func (f *fakeIngressControl) applyCalls() []command.IngressSettings {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// fakeMonitorControl stands in for the monitor: Apply returns at once.
type fakeMonitorControl struct {
	mu    sync.Mutex
	want  command.MonitoringSettings
	calls []command.MonitoringSettings
}

func (f *fakeMonitorControl) Apply(s command.MonitoringSettings) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.want = s
	f.calls = append(f.calls, s)
}

func (f *fakeMonitorControl) Applied() command.MonitoringSettings {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.want
}

func (f *fakeMonitorControl) Running() (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.want.Enabled, f.want.Enabled && f.want.DiskIntervalMinutes > 0
}

func (f *fakeMonitorControl) applyCalls() []command.MonitoringSettings {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

type settingsFixture struct {
	dir     string
	store   *agentsettings.Store
	board   *agentsettings.Board
	ingress *fakeIngressControl
	monitor *fakeMonitorControl
	svc     *SettingsService
}

// newSettingsFixture starts the way the mains do: the store copied from an
// empty env, and both controls running what it holds.
func newSettingsFixture(t *testing.T) *settingsFixture {
	t.Helper()
	dir := t.TempDir()
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	store := agentsettings.New(dir)
	store.Init(func(string) (string, bool) { return "", false })
	board := agentsettings.NewBoard(log)
	vals := store.Load().Values
	ing := &fakeIngressControl{board: board, applied: vals.Ingress}
	mon := &fakeMonitorControl{want: vals.Monitoring}
	return &settingsFixture{dir: dir, store: store, board: board, ingress: ing, monitor: mon,
		svc: NewSettingsService(store, ing, mon, board, log)}
}

// handEdit changes one section of settings.json the way a person would.
func (fx *settingsFixture) handEdit(t *testing.T, section string, v any) {
	t.Helper()
	path := filepath.Join(fx.dir, agentsettings.FileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	top[section] = raw
	out, _ := json.Marshal(top)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fx *settingsFixture) fileSection(t *testing.T, section string) json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fx.dir, agentsettings.FileName))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	return top[section]
}

func hasProblem(probs []command.Problem, id string) bool {
	return slices.ContainsFunc(probs, func(p command.Problem) bool { return p.ID == id })
}

func ingressOn() command.IngressSettings {
	s := command.DefaultIngressSettings()
	s.Enabled = true
	return s
}

func saveIngress(fx *settingsFixture, s command.IngressSettings) (command.SettingsResponse, error) {
	in := command.IngressSettingsInput(s)
	return fx.svc.Save(command.SettingsSaveRequest{Ingress: &in, Bases: fx.svc.Get().Bases})
}

func saveMonitoring(fx *settingsFixture, s command.MonitoringSettings) (command.SettingsResponse, error) {
	in := command.MonitoringSettingsInput(s)
	return fx.svc.Save(command.SettingsSaveRequest{Monitoring: &in, Bases: fx.svc.Get().Bases})
}

func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out: " + what)
	}
}

// Saving exec applies neither ingress nor monitoring: an unfinished hand
// edit of ingress stays unapplied and keeps its warning.
func TestSaveAppliesOnlyItsSections(t *testing.T) {
	fx := newSettingsFixture(t)
	fx.handEdit(t, "ingress", ingressOn())
	if got := fx.svc.Get(); !hasProblem(got.Problems, "ingress.pending") {
		t.Fatalf("hand edit not reported: %+v", got.Problems)
	}
	exec := command.ExecSettings{TimeoutSeconds: 60, OutputBytes: 1 << 16, PerApp: 2, PerServer: 10}
	got, err := fx.svc.Save(command.SettingsSaveRequest{Exec: &exec})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(fx.ingress.applyCalls()); n != 0 {
		t.Fatalf("ingress applied %d times by an exec save", n)
	}
	if n := len(fx.monitor.applyCalls()); n != 0 {
		t.Fatalf("monitoring applied %d times by an exec save", n)
	}
	if !hasProblem(got.Problems, "ingress.pending") {
		t.Fatalf("the warning went: %+v", got.Problems)
	}
	if got.Settings.Exec != exec || !got.Settings.Ingress.Enabled || got.Ingress.Running {
		t.Fatalf("answer = %+v / %+v", got.Settings, got.Ingress)
	}
}

// A value that can't be applied stays saved and is reported.
func TestSaveKeepsValueThatCannotApply(t *testing.T) {
	fx := newSettingsFixture(t)
	fx.ingress.failStart = true
	got, err := saveIngress(fx, ingressOn())
	if err != nil {
		t.Fatalf("a start that failed failed the save: %v", err)
	}
	if !got.Settings.Ingress.Enabled || got.Ingress == nil || got.Ingress.Running {
		t.Fatalf("answer = %+v / %+v", got.Settings.Ingress, got.Ingress)
	}
	if !hasProblem(got.Problems, "ingress.running") || hasProblem(got.Problems, "ingress.pending") {
		t.Fatalf("problems = %+v", got.Problems)
	}
	var stored command.IngressSettings
	if err := json.Unmarshal(fx.fileSection(t, "ingress"), &stored); err != nil || !stored.Enabled {
		t.Fatalf("stored = %s, %v", fx.fileSection(t, "ingress"), err)
	}
	// Saving again retries it.
	fx.ingress.mu.Lock()
	fx.ingress.failStart = false
	fx.ingress.mu.Unlock()
	got, err = saveIngress(fx, ingressOn())
	if err != nil || !got.Ingress.Running || hasProblem(got.Problems, "ingress.running") {
		t.Fatalf("retry = %+v, %v", got, err)
	}
	if n := len(fx.ingress.applyCalls()); n != 2 {
		t.Fatalf("applied %d times, want 2", n)
	}
}

// A second save waits for the first one's apply: it has neither written nor
// applied meanwhile.
func TestSavesAreSerial(t *testing.T) {
	fx := newSettingsFixture(t)
	base := fx.svc.Get().Bases
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	fx.ingress.mu.Lock()
	fx.ingress.gate, fx.ingress.entered = gate, entered
	fx.ingress.mu.Unlock()

	first := make(chan error, 1)
	go func() {
		in := command.IngressSettingsInput(ingressOn())
		_, err := fx.svc.Save(command.SettingsSaveRequest{Ingress: &in, Bases: base})
		first <- err
	}()
	awaitSignal(t, entered, "the first apply")

	second := make(chan error, 1)
	go func() {
		in := command.MonitoringSettingsInput(command.MonitoringSettings{Enabled: false, DiskIntervalMinutes: 0})
		_, err := fx.svc.Save(command.SettingsSaveRequest{Monitoring: &in, Bases: base})
		second <- err
	}()
	time.Sleep(100 * time.Millisecond)
	var mon command.MonitoringSettings
	if err := json.Unmarshal(fx.fileSection(t, "monitoring"), &mon); err != nil || !mon.Enabled {
		t.Fatalf("the second save wrote during the first one's apply: %s", fx.fileSection(t, "monitoring"))
	}
	if n := len(fx.monitor.applyCalls()); n != 0 {
		t.Fatal("the second save applied during the first one's apply")
	}
	close(gate)
	for _, ch := range []chan error{first, second} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a save did not end")
		}
	}
	if err := json.Unmarshal(fx.fileSection(t, "monitoring"), &mon); err != nil || mon.Enabled {
		t.Fatalf("monitoring = %s", fx.fileSection(t, "monitoring"))
	}
	if n := len(fx.monitor.applyCalls()); n != 1 {
		t.Fatalf("monitoring applied %d times", n)
	}
}

// A read that started before a save can't put back what the save cleared:
// reads and the save's answer take turns.
func TestSlowReadCannotUndoNewerOne(t *testing.T) {
	fx := newSettingsFixture(t)
	fx.handEdit(t, "ingress", ingressOn())
	base := fx.svc.Get().Bases
	if !hasProblem(fx.board.List(), "ingress.pending") {
		t.Fatal("hand edit not reported")
	}

	// The slow read has loaded the hand edit and stops at the status.
	statusGate, statusEntered := make(chan struct{}), make(chan struct{}, 4)
	fx.ingress.mu.Lock()
	fx.ingress.statusGate, fx.ingress.statusEntered = statusGate, statusEntered
	fx.ingress.mu.Unlock()
	slow := make(chan struct{})
	go func() {
		fx.svc.Get()
		close(slow)
	}()
	awaitSignal(t, statusEntered, "the slow read")
	fx.ingress.mu.Lock()
	fx.ingress.statusGate, fx.ingress.statusEntered = nil, nil
	fx.ingress.mu.Unlock()

	// A save applies the edit meanwhile.
	saved := make(chan error, 1)
	go func() {
		in := command.IngressSettingsInput(ingressOn())
		_, err := fx.svc.Save(command.SettingsSaveRequest{Ingress: &in, Bases: base})
		saved <- err
	}()
	time.Sleep(100 * time.Millisecond)
	close(statusGate)
	awaitSignal(t, slow, "the slow read to end")
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the save did not end")
	}
	if hasProblem(fx.board.List(), "ingress.pending") {
		t.Fatalf("the slow read put the warning back: %+v", fx.board.List())
	}
}

// While a save applies its section, a read doesn't call the difference a
// hand edit.
func TestNoPendingWarningDuringSave(t *testing.T) {
	fx := newSettingsFixture(t)
	base := fx.svc.Get().Bases
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	fx.ingress.mu.Lock()
	fx.ingress.gate, fx.ingress.entered = gate, entered
	// The worker has not taken the new settings yet.
	fx.ingress.mu.Unlock()
	done := make(chan struct{})
	go func() {
		in := command.IngressSettingsInput(ingressOn())
		if _, err := fx.svc.Save(command.SettingsSaveRequest{Ingress: &in, Bases: base}); err != nil {
			t.Error(err)
		}
		close(done)
	}()
	awaitSignal(t, entered, "the apply")
	// Applied() still answers the old settings while the apply blocks.
	fx.ingress.mu.Lock()
	fx.ingress.applied = command.DefaultIngressSettings()
	fx.ingress.mu.Unlock()
	got := fx.svc.Get()
	if hasProblem(got.Problems, "ingress.pending") {
		t.Fatalf("a read during the save reported a hand edit: %+v", got.Problems)
	}
	if !got.Settings.Ingress.Enabled {
		t.Fatalf("the read did not see the saved file: %+v", got.Settings.Ingress)
	}
	fx.ingress.mu.Lock()
	fx.ingress.applied = ingressOn()
	fx.ingress.mu.Unlock()
	close(gate)
	awaitSignal(t, done, "the save")
}

// Saving one section neither hides nor keeps another's warning.
func TestOtherPendingEditSurvivesSave(t *testing.T) {
	fx := newSettingsFixture(t)
	fx.handEdit(t, "ingress", ingressOn())
	fx.handEdit(t, "monitoring", command.MonitoringSettings{Enabled: false, DiskIntervalMinutes: 0})
	got := fx.svc.Get()
	if !hasProblem(got.Problems, "ingress.pending") || !hasProblem(got.Problems, "monitoring.pending") {
		t.Fatalf("hand edits not reported: %+v", got.Problems)
	}
	got, err := saveIngress(fx, ingressOn())
	if err != nil {
		t.Fatal(err)
	}
	if hasProblem(got.Problems, "ingress.pending") || !hasProblem(got.Problems, "monitoring.pending") {
		t.Fatalf("problems = %+v", got.Problems)
	}
	if n := len(fx.monitor.applyCalls()); n != 0 {
		t.Fatal("the other section was applied")
	}
	// And the other way round.
	got, err = saveMonitoring(fx, command.MonitoringSettings{Enabled: false, DiskIntervalMinutes: 0})
	if err != nil {
		t.Fatal(err)
	}
	if hasProblem(got.Problems, "monitoring.pending") || hasProblem(got.Problems, "ingress.pending") {
		t.Fatalf("problems = %+v", got.Problems)
	}
	if got.Monitoring == nil || got.Monitoring.Metrics {
		t.Fatalf("monitoring = %+v", got.Monitoring)
	}
}

// A read answers at once while an apply blocks.
func TestGetWhileApplyBlocks(t *testing.T) {
	fx := newSettingsFixture(t)
	base := fx.svc.Get().Bases
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	fx.ingress.mu.Lock()
	fx.ingress.gate, fx.ingress.entered = gate, entered
	fx.ingress.mu.Unlock()
	saved := make(chan struct{})
	go func() {
		in := command.IngressSettingsInput(ingressOn())
		_, _ = fx.svc.Save(command.SettingsSaveRequest{Ingress: &in, Bases: base})
		close(saved)
	}()
	awaitSignal(t, entered, "the apply")
	answered := make(chan struct{})
	go func() {
		fx.svc.Get()
		close(answered)
	}()
	select {
	case <-answered:
	case <-time.After(time.Second):
		t.Error("Get waited for the apply")
	}
	close(gate)
	awaitSignal(t, saved, "the save")
}

// A save of the edited section applies it and the warning clears.
func TestPendingClearsAfterSave(t *testing.T) {
	fx := newSettingsFixture(t)
	edit := ingressOn()
	edit.ACMEEmail = "ops@example.com"
	edit.TrustedProxies = []string{"10.0.0.0/8"}
	fx.handEdit(t, "ingress", edit)
	if got := fx.svc.Get(); !hasProblem(got.Problems, "ingress.pending") {
		t.Fatalf("hand edit not reported: %+v", got.Problems)
	}
	got, err := saveIngress(fx, edit)
	if err != nil {
		t.Fatal(err)
	}
	if hasProblem(got.Problems, "ingress.pending") || hasProblem(fx.board.List(), "ingress.pending") {
		t.Fatalf("problems = %+v", got.Problems)
	}
	calls := fx.ingress.applyCalls()
	if len(calls) != 1 || calls[0].ACMEEmail != "ops@example.com" || !slices.Equal(calls[0].TrustedProxies, edit.TrustedProxies) {
		t.Fatalf("applied = %+v", calls)
	}
	if !got.Ingress.Running {
		t.Fatalf("ingress = %+v", got.Ingress)
	}
	// An empty and a missing proxy list are the same settings.
	fx.ingress.mu.Lock()
	fx.ingress.applied.TrustedProxies = nil
	fx.ingress.mu.Unlock()
	fx.handEdit(t, "ingress", map[string]any{"enabled": true, "acme_email": "ops@example.com",
		"rate_limit_rps": 50, "rate_limit_burst": 100, "trusted_proxies": []string{}})
	if got := fx.svc.Get(); hasProblem(got.Problems, "ingress.pending") {
		t.Fatalf("nil and empty proxies differ: %+v", got.Problems)
	}
}

// fakeTicker is a ticker the test fires.
type fakeTicker struct{ c chan time.Time }

func (f fakeTicker) tick() { f.c <- time.Now() }

func awaitEvent(t *testing.T, ch <-chan command.AgentSettingsEvent, what string) command.AgentSettingsEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out: " + what)
	}
	return command.AgentSettingsEvent{}
}

func noEvent(t *testing.T, ch <-chan command.AgentSettingsEvent, what string) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("%s: unexpected event %+v", what, ev)
	case <-time.After(150 * time.Millisecond):
	}
}

func runService(t *testing.T, fx *settingsFixture) (<-chan command.AgentSettingsEvent, fakeTicker) {
	t.Helper()
	tk := fakeTicker{c: make(chan time.Time)}
	fx.svc.newTicker = func(time.Duration) (<-chan time.Time, func()) { return tk.c, func() {} }
	events := make(chan command.AgentSettingsEvent, 16)
	sink := func(kind bus.EventKind, payload []byte) error {
		if kind != bus.EventAgentSettings {
			t.Errorf("kind = %s", kind)
		}
		var ev command.AgentSettingsEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			t.Error(err)
		}
		events <- ev
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	t.Cleanup(func() { cancel(); <-ended }) // before the folder goes
	go func() {
		fx.svc.Run(ctx, sink)
		close(ended)
	}()
	return events, tk
}

// Announced, the event is sent though nothing changed.
func TestSettingsAnnounce(t *testing.T) {
	fx := newSettingsFixture(t)
	events, _ := runService(t, fx)
	first := awaitEvent(t, events, "the event at start")
	for range 2 {
		fx.svc.Announce()
		if again := awaitEvent(t, events, "the announced event"); again != first {
			t.Fatalf("announced %+v, want %+v", again, first)
		}
	}
	noEvent(t, events, "nothing changed")
}

// Run sends at start, when the problems or a save change the answer, and
// every minute even when nothing changed.
func TestRunSendsOnChangeAndEachMinute(t *testing.T) {
	fx := newSettingsFixture(t)
	events, tk := runService(t, fx)
	first := awaitEvent(t, events, "the event at start")
	if first.Rev == "" || !first.Metrics || !first.DiskScan {
		t.Fatalf("first = %+v", first)
	}
	noEvent(t, events, "nothing changed")

	// A problem appears.
	fx.board.Set("monitoring", command.Problem{ID: "monitoring.disk_scan", Section: "monitoring",
		Severity: command.SeverityWarning, Message: "The last disk scan failed: no space."})
	changed := awaitEvent(t, events, "the event after a problem")
	if changed.Rev == first.Rev {
		t.Fatal("same rev after a change")
	}
	noEvent(t, events, "nothing changed after the problem")

	// A save that turns metrics off.
	if _, err := saveMonitoring(fx, command.MonitoringSettings{Enabled: false, DiskIntervalMinutes: 60}); err != nil {
		t.Fatal(err)
	}
	off := awaitEvent(t, events, "the event after the save")
	if off.Metrics || off.DiskScan || off.Rev == changed.Rev {
		t.Fatalf("off = %+v", off)
	}
	noEvent(t, events, "nothing changed after the save")

	// The minute: sent again, unchanged.
	tk.tick()
	again := awaitEvent(t, events, "the event of the minute")
	if again != off {
		t.Fatalf("tick = %+v, want %+v", again, off)
	}
}

// The event names the answer a read gives.
func TestEventRevEqualsGetRev(t *testing.T) {
	fx := newSettingsFixture(t)
	fx.handEdit(t, "ingress", ingressOn())
	events, tk := runService(t, fx)
	ev := awaitEvent(t, events, "the event at start")
	got := fx.svc.Get()
	if got.Rev == "" || ev.Rev != got.Rev {
		t.Fatalf("event rev %q, get rev %q", ev.Rev, got.Rev)
	}
	if got.WithRev().Rev != got.Rev {
		t.Fatal("the answer's rev is not its own")
	}
	if ev.Metrics != got.Monitoring.Metrics || ev.DiskScan != got.Monitoring.DiskScan {
		t.Fatalf("event %+v, answer %+v", ev, got.Monitoring)
	}
	tk.tick()
	if ev := awaitEvent(t, events, "the event of the minute"); ev.Rev != fx.svc.Get().Rev {
		t.Fatal("tick rev differs from get rev")
	}
}

// Every build reports settings_server.
func TestFeaturesSettingsServer(t *testing.T) {
	for _, ingress := range []bool{true, false} {
		if f := Features(ingress); !f[command.FeatureSettingsServer] || f["ingress"] != ingress {
			t.Errorf("Features(%v) = %v", ingress, f)
		}
	}
}

// The answer keeps the warning an older API shows.
func TestSettingsAnswerKeepsWarning(t *testing.T) {
	fx := newSettingsFixture(t)
	fx.handEdit(t, "exec", map[string]any{"timeout_seconds": 0})
	got := fx.svc.Get()
	if got.Warning == "" || got.Settings.Exec.TimeoutSeconds != 1 {
		t.Fatalf("get = %+v", got)
	}
	exec := command.ExecSettings{TimeoutSeconds: 60, OutputBytes: 1 << 16, PerApp: 2, PerServer: 10}
	saved, err := fx.svc.Save(command.SettingsSaveRequest{Exec: &exec})
	if err != nil || saved.Warning != "" || saved.Settings.Exec != exec {
		t.Fatalf("save = %+v, %v", saved, err)
	}
	bad := exec
	bad.PerApp = 0
	if _, err := fx.svc.Save(command.SettingsSaveRequest{Exec: &bad}); err == nil {
		t.Fatal("an out-of-range setting was saved")
	}
}
