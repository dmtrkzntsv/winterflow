package agent

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/transport/bus"
)

// monitorScanner is a DiskScanner whose answers a test chooses per call.
type monitorScanner struct {
	mu    sync.Mutex
	calls int
	// answer gives call n's result; nil answers a scan of n volumes.
	answer func(ctx context.Context, n int) (metrics.DiskScan, error)
}

func (s *monitorScanner) ScanDisk(ctx context.Context) (metrics.DiskScan, error) {
	s.mu.Lock()
	s.calls++
	n, answer := s.calls, s.answer
	s.mu.Unlock()
	if answer != nil {
		return answer(ctx, n)
	}
	return metrics.DiskScan{Docker: metrics.DockerDF{Volumes: float64(n)}}, nil
}

func (s *monitorScanner) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type testMonitor struct {
	*Monitor
	board   *agentsettings.Board
	samples chan metrics.Sample
	mu      sync.Mutex
	readers int // collectors made
}

func (tm *testMonitor) collectorsMade() int {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.readers
}

// newTestMonitor returns a monitor with fake collectors, sampling every
// interval and counting a disk interval minute as diskUnit. A nil sink
// sends samples to the returned channel.
func newTestMonitor(t *testing.T, scanner DiskScanner, sink EventSink, interval, diskUnit time.Duration) *testMonitor {
	t.Helper()
	tm := &testMonitor{board: agentsettings.NewBoard(testLog()), samples: make(chan metrics.Sample, 64)}
	if sink == nil {
		sink = func(kind bus.EventKind, payload []byte) error {
			if kind != bus.EventServerMetrics {
				t.Errorf("kind = %q", kind)
			}
			var s metrics.Sample
			if err := json.Unmarshal(payload, &s); err != nil {
				t.Errorf("payload = %s (%v)", payload, err)
			}
			tm.samples <- s
			return nil
		}
	}
	tm.Monitor = NewMonitor(t.TempDir(), NewStatusSnapshot(&fakeStatus{}), scanner, sink, tm.board, testLog())
	tm.newCollectors = func() (HostCollector, ContainerCollector) {
		tm.mu.Lock()
		tm.readers++
		tm.mu.Unlock()
		return &fakeHost{}, &fakeContainers{}
	}
	tm.interval, tm.diskUnit = interval, diskUnit
	return tm
}

func (tm *testMonitor) nextSample(t *testing.T) metrics.Sample {
	t.Helper()
	select {
	case s := <-tm.samples:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("no sample")
		return metrics.Sample{}
	}
}

func (tm *testMonitor) noSample(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case s := <-tm.samples:
		t.Fatalf("unexpected sample %+v", s)
	case <-time.After(d):
	}
}

func (tm *testMonitor) diskProblem() (command.Problem, bool) {
	for _, p := range tm.board.List() {
		if p.ID == "monitoring.disk_scan" {
			return p, true
		}
	}
	return command.Problem{}, false
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// applyAtOnce applies s and fails when Apply waited.
func applyAtOnce(t *testing.T, m *Monitor, s command.MonitoringSettings) {
	t.Helper()
	start := time.Now()
	m.Apply(s)
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("Apply(%+v) took %v", s, d)
	}
}

func mon(enabled bool, minutes int) command.MonitoringSettings {
	return command.MonitoringSettings{Enabled: enabled, DiskIntervalMinutes: minutes}
}

func TestMonitorSendsServerMetrics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tm := newTestMonitor(t, &monitorScanner{}, nil, 20*time.Millisecond, time.Hour)
	tm.Start(ctx, mon(true, 0))
	for i := 0; i < 2; i++ { // at once, then one tick
		if s := tm.nextSample(t); s.Server.MemTotal != 2 || s.Apps == nil {
			t.Fatalf("sample = %+v", s)
		}
	}
	cancel()
	time.Sleep(50 * time.Millisecond)
	for len(tm.samples) > 0 {
		<-tm.samples
	}
	tm.noSample(t, 60*time.Millisecond)
}

func TestMonitorStartedOffSendsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc := &monitorScanner{}
	tm := newTestMonitor(t, sc, nil, 10*time.Millisecond, time.Millisecond)
	tm.Start(ctx, mon(false, 5))
	tm.noSample(t, 60*time.Millisecond)
	if sc.count() != 0 {
		t.Fatal("disk scan ran with monitoring off")
	}
	if m, d := tm.Running(); m || d {
		t.Fatalf("Running() = %v %v", m, d)
	}
	if tm.Applied() != mon(false, 5) {
		t.Fatalf("Applied() = %+v", tm.Applied())
	}
}

func TestMonitorOnOffOn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc := &monitorScanner{}
	// Samples a long interval apart: every sample seen is one sent at once.
	tm := newTestMonitor(t, sc, nil, time.Hour, time.Hour)
	tm.Start(ctx, mon(true, 0))
	tm.nextSample(t)
	if m, d := tm.Running(); !m || d {
		t.Fatalf("Running() = %v %v", m, d)
	}

	applyAtOnce(t, tm.Monitor, mon(true, 0)) // the same: nothing happens
	tm.noSample(t, 50*time.Millisecond)

	applyAtOnce(t, tm.Monitor, mon(false, 0))
	if m, d := tm.Running(); m || d {
		t.Fatalf("Running() after off = %v %v", m, d)
	}
	tm.noSample(t, 50*time.Millisecond)

	applyAtOnce(t, tm.Monitor, mon(true, 0))
	tm.nextSample(t) // at once, not after the interval
	if tm.Applied() != mon(true, 0) {
		t.Fatalf("Applied() = %+v", tm.Applied())
	}
	if n := tm.collectorsMade(); n != 2 {
		t.Fatalf("collectors made %d times, want a fresh pair per start", n)
	}
	if sc.count() != 0 {
		t.Fatal("disk scan ran with disk_interval_minutes 0")
	}
}

func TestMonitorOffStopsTicking(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tm := newTestMonitor(t, &monitorScanner{}, nil, 10*time.Millisecond, time.Hour)
	tm.Start(ctx, mon(true, 0))
	tm.nextSample(t)
	tm.Apply(mon(false, 0))
	time.Sleep(30 * time.Millisecond) // a tick in flight may still land
	for len(tm.samples) > 0 {
		<-tm.samples
	}
	tm.noSample(t, 60*time.Millisecond)
}

func TestMonitorIntervalRestartsScanOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc := &monitorScanner{}
	tm := newTestMonitor(t, sc, nil, time.Hour, time.Hour)
	tm.Start(ctx, mon(true, 60))
	tm.nextSample(t)
	eventually(t, "the first scan", func() bool { return sc.count() == 1 })
	if m, d := tm.Running(); !m || !d {
		t.Fatalf("Running() = %v %v", m, d)
	}

	applyAtOnce(t, tm.Monitor, mon(true, 30))
	eventually(t, "a scan at the new interval", func() bool { return sc.count() == 2 })
	tm.noSample(t, 50*time.Millisecond)
	if n := tm.collectorsMade(); n != 1 {
		t.Fatalf("metrics restarted: collectors made %d times", n)
	}

	// An interval change while metrics are off concerns nothing running.
	applyAtOnce(t, tm.Monitor, mon(false, 30))
	applyAtOnce(t, tm.Monitor, mon(false, 45))
	time.Sleep(30 * time.Millisecond)
	if sc.count() != 2 {
		t.Fatalf("scans = %d with monitoring off", sc.count())
	}
	applyAtOnce(t, tm.Monitor, mon(true, 45))
	tm.nextSample(t)
	eventually(t, "a scan once on again", func() bool { return sc.count() == 3 })
}

func TestMonitorScanRepeatsAtItsInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc := &monitorScanner{}
	tm := newTestMonitor(t, sc, nil, time.Hour, 2*time.Millisecond)
	tm.Start(ctx, mon(true, 5))
	eventually(t, "repeated scans", func() bool { return sc.count() >= 3 })
}

func TestMonitorScanOffDropsLastScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	returned := make(chan struct{})
	sc := &monitorScanner{}
	sc.answer = func(ctx context.Context, n int) (metrics.DiskScan, error) {
		if n == 2 { // the second scan returns only after the stop
			<-release
			defer close(returned)
		}
		return metrics.DiskScan{Docker: metrics.DockerDF{Volumes: float64(n)}}, nil
	}
	tm := newTestMonitor(t, sc, nil, 5*time.Millisecond, time.Hour)
	tm.Start(ctx, mon(true, 60))
	eventually(t, "a sample with the scan", func() bool {
		s := tm.nextSample(t)
		return s.Server.DockerDF != nil && s.Server.DockerDF.Volumes == 1
	})

	applyAtOnce(t, tm.Monitor, mon(true, 0))
	if tm.reporter.diskScan() != nil {
		t.Fatal("turning the scan off kept the last scan")
	}

	applyAtOnce(t, tm.Monitor, mon(true, 60))
	eventually(t, "the second scan", func() bool { return sc.count() == 2 })
	applyAtOnce(t, tm.Monitor, mon(true, 0))
	close(release)
	<-returned
	time.Sleep(30 * time.Millisecond)
	if s := tm.reporter.diskScan(); s != nil {
		t.Fatalf("a scan returning after the stop was kept: %+v", s)
	}
	for len(tm.samples) > 0 {
		<-tm.samples
	}
	if s := tm.nextSample(t); s.Server.DockerDF != nil {
		t.Fatalf("sample still carries a scan: %+v", s.Server.DockerDF)
	}
}

func TestMonitorDiskScanProblem(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fail := make(chan bool, 1)
	fail <- false
	sc := &monitorScanner{}
	sc.answer = func(ctx context.Context, n int) (metrics.DiskScan, error) {
		if <-fail {
			return metrics.DiskScan{}, errors.New("exit status 1: Cannot connect to the Docker daemon at\nunix:///var/run/docker.sock")
		}
		return metrics.DiskScan{Docker: metrics.DockerDF{Volumes: float64(n)}}, nil
	}
	tm := newTestMonitor(t, sc, nil, time.Hour, time.Hour)
	tm.Start(ctx, mon(true, 60))
	eventually(t, "the first scan", func() bool { return tm.reporter.diskScan() != nil })
	if _, ok := tm.diskProblem(); ok {
		t.Fatal("a good scan reported a problem")
	}

	fail <- true
	applyAtOnce(t, tm.Monitor, mon(true, 30))
	eventually(t, "the problem", func() bool { _, ok := tm.diskProblem(); return ok })
	p, _ := tm.diskProblem()
	if p.Section != "monitoring" || p.Key != "disk_interval_minutes" || p.Severity != command.SeverityWarning {
		t.Fatalf("problem = %+v", p)
	}
	if strings.Contains(p.Message, "unix://") || strings.Contains(p.Message, "\n") || !strings.HasSuffix(p.Message, ".") ||
		!strings.Contains(p.Message, "Cannot connect to the Docker daemon") {
		t.Fatalf("message = %q", p.Message)
	}
	if s := tm.reporter.diskScan(); s == nil || s.Docker.Volumes != 1 {
		t.Fatalf("a failed scan must keep the last good one: %+v", s)
	}

	fail <- false
	applyAtOnce(t, tm.Monitor, mon(true, 60))
	eventually(t, "the problem to clear", func() bool { _, ok := tm.diskProblem(); return !ok })

	fail <- true
	applyAtOnce(t, tm.Monitor, mon(true, 30))
	eventually(t, "the problem again", func() bool { _, ok := tm.diskProblem(); return ok })
	applyAtOnce(t, tm.Monitor, mon(true, 0))
	if _, ok := tm.diskProblem(); ok {
		t.Fatal("turning the scan off kept its problem")
	}
}

func TestMonitorBlockedScanner(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(map[bool]string{false: "result", true: "error"}[fails], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			returned := make(chan struct{})
			sc := &monitorScanner{}
			sc.answer = func(_ context.Context, n int) (metrics.DiskScan, error) {
				if n != 1 {
					t.Errorf("scan %d started while the first one hangs", n)
				}
				<-release // ignores its ctx
				defer close(returned)
				if fails {
					return metrics.DiskScan{}, errors.New("df hung")
				}
				return metrics.DiskScan{Docker: metrics.DockerDF{Volumes: 1}}, nil
			}
			tm := newTestMonitor(t, sc, nil, time.Hour, time.Hour)
			tm.Start(ctx, mon(true, 60))
			tm.nextSample(t)
			eventually(t, "the scan to hang", func() bool { return sc.count() == 1 })
			before := runtime.NumGoroutine()
			for i := 0; i < 10; i++ {
				applyAtOnce(t, tm.Monitor, mon(true, 0))
				applyAtOnce(t, tm.Monitor, mon(true, 60))
				applyAtOnce(t, tm.Monitor, mon(false, 60))
				applyAtOnce(t, tm.Monitor, mon(true, 60))
			}
			applyAtOnce(t, tm.Monitor, mon(true, 0))
			if after := runtime.NumGoroutine(); after > before+1 {
				t.Fatalf("goroutines grew from %d to %d", before, after)
			}
			close(release)
			<-returned
			time.Sleep(30 * time.Millisecond)
			if s := tm.reporter.diskScan(); s != nil {
				t.Fatalf("the hung scan left a measurement: %+v", s)
			}
			if p, ok := tm.diskProblem(); ok {
				t.Fatalf("the hung scan left a warning: %+v", p)
			}
		})
	}
}

func TestMonitorBlockedSink(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	sent := 0
	release := make(chan struct{})
	sink := func(bus.EventKind, []byte) error {
		mu.Lock()
		sent++
		r := release
		mu.Unlock()
		<-r
		return nil
	}
	sends := func() int {
		mu.Lock()
		defer mu.Unlock()
		return sent
	}
	sc := &monitorScanner{}
	tm := newTestMonitor(t, sc, sink, time.Millisecond, time.Hour)
	tm.Start(ctx, mon(true, 60))
	eventually(t, "the sink to block", func() bool { return sends() == 1 })
	eventually(t, "the first scan", func() bool { return sc.count() == 1 })
	before := runtime.NumGoroutine()

	// Only the scan switched: it goes on although the sink blocks.
	for i := 0; i < 10; i++ {
		applyAtOnce(t, tm.Monitor, mon(true, 0))
		applyAtOnce(t, tm.Monitor, mon(true, 60))
		want := i + 2
		eventually(t, "a scan per switch", func() bool { return sc.count() == want })
	}
	// Metrics switched.
	for i := 0; i < 10; i++ {
		applyAtOnce(t, tm.Monitor, mon(false, 60))
		applyAtOnce(t, tm.Monitor, mon(true, 60))
	}
	applyAtOnce(t, tm.Monitor, mon(false, 60))
	if after := runtime.NumGoroutine(); after > before+1 {
		t.Fatalf("goroutines grew from %d to %d", before, after)
	}

	// Released while off, the reporter sends nothing more: a tick that was
	// due meanwhile is of a generation no longer wanted. Repeated, since
	// which of the tick and the wake-up it sees first is chance.
	for round := 1; round <= 10; round++ {
		mu.Lock()
		close(release)
		release = make(chan struct{})
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		if n := sends(); n != round {
			t.Fatalf("round %d: sink called %d times; only the sample handed over before the switch may arrive", round, n)
		}
		applyAtOnce(t, tm.Monitor, mon(true, 60))
		eventually(t, "the sink to block again", func() bool { return sends() == round+1 })
		applyAtOnce(t, tm.Monitor, mon(false, 60))
	}
	mu.Lock()
	close(release)
	mu.Unlock()
}

// blockingHost holds its first reading until release is closed.
type blockingHost struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *blockingHost) Collect(time.Time) metrics.ServerSample {
	h.once.Do(func() {
		close(h.entered)
		<-h.release
	})
	return metrics.ServerSample{MemTotal: 2}
}

func TestMonitorDropsSampleTakenBeforeOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tm := newTestMonitor(t, &monitorScanner{}, nil, time.Hour, time.Hour)
	host := &blockingHost{entered: make(chan struct{}), release: make(chan struct{})}
	tm.newCollectors = func() (HostCollector, ContainerCollector) { return host, &fakeContainers{} }
	tm.Start(ctx, mon(true, 0))
	<-host.entered
	applyAtOnce(t, tm.Monitor, mon(false, 0))
	close(host.release)
	tm.noSample(t, 60*time.Millisecond)
}
