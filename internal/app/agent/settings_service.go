package agent

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/agentsettings"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

// IngressControl is the ingress manager as the settings service uses it.
// Apply waits for its outcome and never fails; Applied is what the proxy
// took last, Status what runs now.
type IngressControl interface {
	Apply(command.IngressSettings)
	Applied() command.IngressSettings
	Status() command.IngressStatus
}

// MonitorControl is the monitor as the settings service uses it. Apply
// returns at once.
type MonitorControl interface {
	Apply(command.MonitoringSettings)
	Applied() command.MonitoringSettings
	Running() (metrics, diskScan bool)
}

// The board sources the settings service writes: the store's problems and
// the hand edits not applied yet.
const (
	storeProblemSource   = "store"
	pendingProblemSource = "pending"
)

// The hand-edit warnings, one per section that applies at once.
const (
	problemIngressPending    = "ingress.pending"
	problemMonitoringPending = "monitoring.pending"
)

// settingsEventInterval is how often agent.settings is sent unchanged.
const settingsEventInterval = time.Minute

// SettingsService serves settings.get and settings.save: a save writes the
// file and applies the sections it carries at once; every answer says what
// is stored, what runs and what is wrong. Run sends agent.settings when
// any of that changes and once a minute.
//
// Locks, in order: saveMu (one save at a time, held for its whole run),
// viewMu (one read or write of the answer at a time, never held while the
// proxy or the monitor applies), then the store's and the board's leaf
// locks.
type SettingsService struct {
	store   *agentsettings.Store
	ingress IngressControl
	monitor MonitorControl
	board   *agentsettings.Board
	log     *logger.Logger

	saveMu sync.Mutex

	viewMu sync.Mutex
	// applying names the sections a save is applying now; their hand-edit
	// warning is left as it was until the save has applied them.
	applying map[string]bool

	// saved wakes Run after a save.
	saved chan struct{}
	// announce has Run send the event even when nothing changed.
	announce chan struct{}
	// newTicker makes Run's minute ticker; tests replace it.
	newTicker func(time.Duration) (<-chan time.Time, func())
}

// NewSettingsService wires the service. Nothing may serve a settings.save
// before the ingress manager and the monitor have been started: their
// Start sets what they run, which a save applied earlier would lose.
func NewSettingsService(store *agentsettings.Store, ingress IngressControl, monitor MonitorControl, board *agentsettings.Board, log *logger.Logger) *SettingsService {
	return &SettingsService{
		store:    store,
		ingress:  ingress,
		monitor:  monitor,
		board:    board,
		log:      log,
		applying: map[string]bool{},
		saved:    make(chan struct{}, 1),
		announce: make(chan struct{}, 1),
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		},
	}
}

// Get answers the settings, what runs now and the problems.
func (s *SettingsService) Get() command.SettingsResponse {
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	return s.getLocked()
}

// Save writes the sections given, applies ingress and monitoring when the
// request carries them, then answers like Get. A value that can't be
// applied stays saved and is reported. An apply runs to its end whatever
// became of the request that asked for it.
func (s *SettingsService) Save(req command.SettingsSaveRequest) (command.SettingsResponse, error) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	defer wake(s.saved)

	// The write and the marks are one step for readers: none sees the new
	// file without them, so none calls the section a hand edit.
	s.viewMu.Lock()
	snap, err := s.store.Save(req)
	if err != nil {
		s.viewMu.Unlock()
		return command.SettingsResponse{}, err
	}
	if req.Ingress != nil {
		s.applying["ingress"] = true
	}
	if req.Monitoring != nil {
		s.applying["monitoring"] = true
	}
	s.viewMu.Unlock()

	if req.Ingress != nil {
		s.ingress.Apply(snap.Values.Ingress)
	}
	if req.Monitoring != nil {
		s.monitor.Apply(snap.Values.Monitoring)
	}

	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	delete(s.applying, "ingress")
	delete(s.applying, "monitoring")
	return s.getLocked(), nil
}

// getLocked reads everything the answer holds, then records the store's
// problems and the hand-edit warnings on the board and lists it. Every
// input is read before the board is written. Called with viewMu held, so
// an older read never writes after a newer one.
func (s *SettingsService) getLocked() command.SettingsResponse {
	snap := s.store.Load()
	ingressApplied := s.ingress.Applied()
	monitoringApplied := s.monitor.Applied()
	status := s.ingress.Status()
	metrics, diskScan := s.monitor.Running()

	s.board.Replace(storeProblemSource, snap.Problems)
	if !s.applying["ingress"] {
		s.setPending(problemIngressPending, "ingress", "ingress",
			!sameIngress(snap.Values.Ingress, ingressApplied))
	}
	if !s.applying["monitoring"] {
		s.setPending(problemMonitoringPending, "monitoring", "monitoring",
			snap.Values.Monitoring != monitoringApplied)
	}

	return command.SettingsResponse{
		Settings:   snap.Values.Settings(),
		Warning:    snap.Warning(),
		Problems:   s.board.List(),
		Bases:      snap.Bases,
		Ingress:    &status,
		Monitoring: &command.MonitoringStatus{Metrics: metrics, DiskScan: diskScan},
	}.WithRev()
}

// setPending reports or clears one section's hand-edit warning.
func (s *SettingsService) setPending(id, section, name string, pending bool) {
	if !pending {
		s.board.Clear(pendingProblemSource, id)
		return
	}
	s.board.Set(pendingProblemSource, command.Problem{
		ID: id, Section: section, Severity: command.SeverityWarning,
		Message: "The " + name + " settings in settings.json differ from what is running. " +
			"They apply at the next agent start, or when they are saved here.",
	})
}

// sameIngress compares two ingress settings by value: a missing and an
// empty proxy list are the same, and the proxies' order counts.
func sameIngress(a, b command.IngressSettings) bool {
	return a.Enabled == b.Enabled && a.ACMEEmail == b.ACMEEmail &&
		a.RateLimitRPS == b.RateLimitRPS && a.RateLimitBurst == b.RateLimitBurst &&
		slices.Equal(a.TrustedProxies, b.TrustedProxies)
}

// Announce has Run send agent.settings at once, changed or not. It doesn't wait.
func (s *SettingsService) Announce() { wake(s.announce) }

// Run sends agent.settings at start and every minute, and in between when
// the problems change, a save changed the rev or what monitoring runs, or
// Announce asks for it, until ctx is done. A send that fails is dropped; the
// next minute repeats it.
func (s *SettingsService) Run(ctx context.Context, sink EventSink) {
	ticks, stop := s.newTicker(settingsEventInterval)
	defer stop()
	var last command.AgentSettingsEvent
	send := func(always bool) {
		resp := s.Get()
		ev := command.AgentSettingsEvent{Rev: resp.Rev}
		if resp.Monitoring != nil {
			ev.Metrics, ev.DiskScan = resp.Monitoring.Metrics, resp.Monitoring.DiskScan
		}
		if !always && ev == last {
			return
		}
		last = ev
		payload, err := json.Marshal(ev)
		if err != nil {
			return
		}
		if err := sink(bus.EventAgentSettings, payload); err != nil {
			s.log.Debug("agent settings event not sent", "error", err)
		}
	}
	send(true)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			send(true)
		case <-s.announce:
			send(true)
		case <-s.board.Changed():
			send(false)
		case <-s.saved:
			send(false)
		}
	}
}
