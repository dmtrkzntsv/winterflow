package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/sysmetrics"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

// The problem monitoring reports, under monitorProblemSource.
const (
	monitorProblemSource = "monitoring"
	// problemDiskScan: the last disk scan failed.
	problemDiskScan = "monitoring.disk_scan"
)

// Monitor runs the metrics reporter and the disk scan as the monitoring
// settings say, and switches them while the agent runs. Two goroutines live
// for the agent's lifetime, one sending samples and one scanning; with
// monitoring off both sleep without a ticker. Apply only records what is
// wanted and wakes them, so a blocked sink or a scan that ignores its cancel
// delays only its own goroutine. Each goroutine works for a generation of
// the settings it cares about: a sample is sent, and a scan's result or
// problem kept, only while that generation is still the wanted one.
type Monitor struct {
	status  *StatusSnapshot
	scanner DiskScanner
	sink    EventSink
	board   *agentsettings.Board
	log     *logger.Logger

	// newCollectors makes fresh readers each time metrics turn on, so their
	// counters are primed again.
	newCollectors func() (HostCollector, ContainerCollector)
	// interval is the time between samples; diskUnit is one minute of
	// disk_interval_minutes. Tests shorten them.
	interval time.Duration
	diskUnit time.Duration

	reporter *MetricsReporter

	start       sync.Once
	wakeMetrics chan struct{}
	wakeScan    chan struct{}

	mu   sync.Mutex
	want command.MonitoringSettings
	// metricsGen moves when metrics turn on or off; scanGen when the scan
	// turns on or off or its interval changes.
	metricsGen uint64
	scanGen    uint64
	// cancelScan cancels the scan in flight, nil when none runs.
	cancelScan context.CancelFunc
}

// NewMonitor wires the monitor. status must be the snapshot the status
// reporter polls; dataDir is the agent's data folder, whose disk is
// sampled. Nothing runs until Start.
func NewMonitor(dataDir string, status *StatusSnapshot, scanner DiskScanner, sink EventSink, board *agentsettings.Board, log *logger.Logger) *Monitor {
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	return &Monitor{
		status:  status,
		scanner: scanner,
		sink:    sink,
		board:   board,
		log:     log,
		newCollectors: func() (HostCollector, ContainerCollector) {
			return sysmetrics.NewHost("/", "/", dataDir), sysmetrics.NewContainers("/", runtime.NumCPU())
		},
		interval:    MetricsInterval,
		diskUnit:    time.Minute,
		reporter:    NewMetricsReporter(nil, nil, status),
		wakeMetrics: make(chan struct{}, 1),
		wakeScan:    make(chan struct{}, 1),
	}
}

// Start applies s and starts the two goroutines, which run until ctx (the
// agent's lifetime) is done. Only the first call does anything.
func (m *Monitor) Start(ctx context.Context, s command.MonitoringSettings) {
	m.start.Do(func() {
		m.mu.Lock()
		m.want = s
		m.mu.Unlock()
		m.logApplied(s)
		go m.runMetrics(ctx)
		go m.runScan(ctx)
	})
}

// scanEvery is the scan interval in minutes s asks for; 0 when the scan is
// off, as it is whenever metrics are.
func scanEvery(s command.MonitoringSettings) int {
	if !s.Enabled || s.DiskIntervalMinutes < 0 {
		return 0
	}
	return s.DiskIntervalMinutes
}

// Apply makes s the wanted settings. A scan no longer wanted is cancelled
// and its last result and problem dropped; the goroutines are woken. It
// waits for nothing.
func (m *Monitor) Apply(s command.MonitoringSettings) {
	m.mu.Lock()
	old := m.want
	if old == s {
		m.mu.Unlock()
		return
	}
	m.want = s
	metricsChanged := old.Enabled != s.Enabled
	scanChanged := scanEvery(old) != scanEvery(s)
	if metricsChanged {
		m.metricsGen++
	}
	if scanChanged {
		m.scanGen++
		if m.cancelScan != nil {
			m.cancelScan()
			m.cancelScan = nil
		}
		if scanEvery(s) == 0 {
			// Under the lock, so a scan that ends meanwhile can't put
			// either back.
			m.reporter.ClearDiskScan()
			m.board.Clear(monitorProblemSource, problemDiskScan)
		}
	}
	m.mu.Unlock()
	m.logApplied(s)
	if metricsChanged {
		wake(m.wakeMetrics)
	}
	if scanChanged {
		wake(m.wakeScan)
	}
}

func (m *Monitor) logApplied(s command.MonitoringSettings) {
	if !s.Enabled {
		m.log.Info("monitoring is off")
		return
	}
	m.log.Info("monitoring is on", "disk_interval_minutes", s.DiskIntervalMinutes)
}

// wake signals ch without waiting; one pending signal is enough.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Applied answers the settings last applied.
func (m *Monitor) Applied() command.MonitoringSettings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.want
}

// Running answers whether metrics and the disk scan are wanted to run now.
func (m *Monitor) Running() (metrics, diskScan bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.want.Enabled, scanEvery(m.want) > 0
}

func (m *Monitor) metricsWanted(gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.metricsGen == gen
}

func (m *Monitor) scanWanted(gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scanGen == gen
}

// runMetrics sends samples while metrics are on and sleeps while they are
// off, until ctx is done.
func (m *Monitor) runMetrics(ctx context.Context) {
	for {
		m.mu.Lock()
		on, gen := m.want.Enabled, m.metricsGen
		m.mu.Unlock()
		if !on {
			select {
			case <-ctx.Done():
				return
			case <-m.wakeMetrics:
				continue
			}
		}
		m.reporter.useCollectors(m.newCollectors())
		if !m.reportMetrics(ctx, gen) {
			return
		}
	}
}

// reportMetrics sends a sample at once (it primes the counters: no rates
// yet) and then every interval while gen is wanted. It answers false once
// ctx is done.
func (m *Monitor) reportMetrics(ctx context.Context, gen uint64) bool {
	m.sendSample(gen, time.Now())
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-m.wakeMetrics:
			if !m.metricsWanted(gen) {
				return true
			}
		case now := <-ticker.C:
			m.sendSample(gen, now)
		}
	}
}

// sendSample sends one server.metrics event unless gen is no longer
// wanted. A send failure (stream down, server not claimed yet) skips it.
func (m *Monitor) sendSample(gen uint64, now time.Time) {
	payload, err := json.Marshal(m.reporter.Sample(now))
	if err != nil {
		m.log.Error("metrics report: marshal failed", "error", err)
		return
	}
	if !m.metricsWanted(gen) {
		return
	}
	if err := m.sink(bus.EventServerMetrics, payload); err != nil {
		m.log.Debug("metrics report: send failed", "error", err)
	}
}

// runScan measures disk usage at once and then every interval while the
// scan is on, and sleeps while it is off, until ctx is done.
func (m *Monitor) runScan(ctx context.Context) {
	for {
		m.mu.Lock()
		every, gen := scanEvery(m.want), m.scanGen
		var scanCtx context.Context
		var cancel context.CancelFunc
		if every > 0 {
			scanCtx, cancel = context.WithCancel(ctx)
			m.cancelScan = cancel
		}
		m.mu.Unlock()
		if every == 0 {
			select {
			case <-ctx.Done():
				return
			case <-m.wakeScan:
				continue
			}
		}

		scan, err := m.scanner.ScanDisk(scanCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		current := m.scanGen == gen
		if current {
			m.cancelScan = nil
			// Under the lock, so Apply turning the scan off can't be
			// undone by this result.
			if err != nil {
				m.board.Set(monitorProblemSource, command.Problem{
					ID: problemDiskScan, Section: "monitoring", Key: "disk_interval_minutes",
					Severity: command.SeverityWarning,
					Message:  "The last disk scan failed: " + sentence(command.ExternalText(err.Error())),
				})
			} else {
				m.reporter.SetDiskScan(scan)
				m.board.Clear(monitorProblemSource, problemDiskScan)
			}
		}
		m.mu.Unlock()
		if !current {
			continue
		}
		if err != nil { // the board logs the problem
			m.log.Debug("disk scan failed", "error", err)
		}

		timer := time.NewTimer(time.Duration(every) * m.diskUnit)
	wait:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-m.wakeScan:
				if !m.scanWanted(gen) {
					timer.Stop()
					break wait
				}
			case <-timer.C:
				break wait
			}
		}
	}
}

// sentence ends s with a full stop unless it already ends a sentence.
func sentence(s string) string {
	if s == "" {
		return "no reason was given."
	}
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}
