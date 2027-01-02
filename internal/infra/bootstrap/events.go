package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/status"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

// statusTTL is the freshness window for the in-memory status cache. Sized to a
// small multiple of the agent heartbeat interval (30s) so a missed beat or two
// doesn't immediately flip a server to "unknown".
const statusTTL = 90 * time.Second

// sweepInterval is how often expired liveness entries are swept into
// "unknown" transitions pushed over SSE.
const sweepInterval = 15 * time.Second

// capabilitiesEvent mirrors the JSON the Hub publishes for EventCapabilities.
type capabilitiesEvent struct {
	Capabilities map[string]string `json:"capabilities"`
	Features     map[string]bool   `json:"features"`
}

// eventStore is the slice of the server repository the event sink needs.
type eventStore interface {
	TouchLastSeen(ctx context.Context, serverID string) error
	SaveCapabilities(ctx context.Context, serverID string, capabilities map[string]string, features map[string]bool) (removedProblems bool, err error)
}

// metricsStore is the slice of the metric repository the event sink needs.
type metricsStore interface {
	InsertSample(ctx context.Context, serverID string, at time.Time, server metrics.Values, apps map[string]metrics.Values) (unknownApps []string, err error)
}

// metricsInsertTimeout bounds one sample write.
const metricsInsertTimeout = 10 * time.Second

// statusFanout pushes an unsolicited status notification to every member of
// the org that owns the server. Function fields keep it trivially fakeable.
type statusFanout struct {
	userIDs func(ctx context.Context, serverID string) ([]string, error)
	publish func(userID string, n model.Notification)
	log     *logger.Logger
}

func newStatusFanout(repo port.ServerRepository, nm port.NotificationManager, log *logger.Logger) *statusFanout {
	return &statusFanout{userIDs: repo.GetServerUserIDs, publish: nm.Publish, log: log}
}

func (f *statusFanout) send(ctx context.Context, serverID string, n model.Notification) {
	if err := f.sendErr(ctx, serverID, n); err != nil {
		f.log.Debug("status fan-out: resolve users failed", "server_id", serverID, "error", err)
	}
}

// sendErr is send that returns the error of the members' look-up.
func (f *statusFanout) sendErr(ctx context.Context, serverID string, n model.Notification) error {
	users, err := f.userIDs(ctx, serverID)
	if err != nil {
		return err
	}
	for _, uid := range users {
		f.publish(uid, n)
	}
	return nil
}

// serverSettings tells the server's organization that its settings copy
// changed.
func (f *statusFanout) serverSettings(ctx context.Context, serverID string) error {
	return f.sendErr(ctx, serverID, model.Notification{
		Type:      model.NotificationServerSettings,
		Payload:   model.ServerSettingsPayload{ServerID: serverID},
		Timestamp: time.Now(),
	})
}

func (f *statusFanout) serverStatus(ctx context.Context, serverID string, liveness status.Liveness) {
	f.send(ctx, serverID, model.Notification{
		Type:      model.NotificationServerStatus,
		Payload:   model.ServerStatusPayload{ServerID: serverID, Liveness: string(liveness)},
		Timestamp: time.Now(),
	})
}

// alert pushes an alert transition to the server's org.
func (f *statusFanout) alert(ctx context.Context, serverID string, n alert.Notice) {
	f.send(ctx, serverID, model.Notification{Type: model.NotificationAlert, Payload: n, Timestamp: time.Now()})
}

// alerts pushes several alert transitions of one server to its org,
// looking the members up once.
func (f *statusFanout) alerts(ctx context.Context, serverID string, notices []alert.Notice) error {
	users, err := f.userIDs(ctx, serverID)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, n := range notices {
		for _, uid := range users {
			f.publish(uid, model.Notification{Type: model.NotificationAlert, Payload: n, Timestamp: now})
		}
	}
	return nil
}

func (f *statusFanout) appsStatus(ctx context.Context, serverID string, apps []command.AppStatus) {
	f.send(ctx, serverID, model.Notification{
		Type:      model.NotificationAppsStatus,
		Payload:   command.AppsStatusPayload{ServerID: serverID, Apps: apps},
		Timestamp: time.Now(),
	})
}

// eventSink applies agent-initiated events to the status cache and the DB, and
// pushes liveness/app-status transitions to browsers over SSE.
type eventSink struct {
	// known, when set, tells whether serverID is a server of this API; an
	// event from any other id is dropped (a revoked or deleted agent's
	// stragglers, a forged id). Nil keeps every event (standalone).
	known *knownServers
	cache *status.Cache
	store eventStore
	fan   *statusFanout
	log   *logger.Logger
	// metrics stores server.metrics samples; nil when the API stores no
	// metrics (a distributed API with METRICS_ENABLED=false: the events are
	// then dropped). latest keeps each server's newest host
	// sample for the dashboard.
	metrics metricsStore
	latest  *metrics.LatestStore
	// alerts, when set, evaluates the alert rules on every event and on
	// the sweep.
	alerts alertObserver
	// sync, when set, fills the API's per-server indexes from the agent: it
	// starts when a server comes online (an unknown->online transition, or a
	// capabilities event: the agent (re)registered) and is nudged by every
	// heartbeat while it is still pending.
	sync serverSync
	// vars, when set, receives the shared-variable signals: key changes,
	// reported snapshot revisions and reload outcomes.
	vars varsEvents
	// rules, when set, receives the revision of the alert rules that a
	// connected server reports.
	rules alertRuleEvents
	// runs, when set, stores the command runs agents publish and reads an
	// agent's history when a report shows one was missed.
	runs runsEvents
	// lists, when set, reads an agent's lists again when a report says they
	// changed.
	lists listEvents
	// history, when set, hears of every live sample, and asks the server for
	// what it missed.
	history historyEvents
	// settings, when set, keeps the API's copy of each agent's settings
	// current from the agent.settings events and the registrations.
	settings settingsEvents
	// tunnels, when set, takes what agents report of their Cloudflare
	// tunnels.
	tunnels tunnelEvents
	// monitor is what each agent last said of its monitoring.
	monitor monitorFlags
	// now is the clock (nil: time.Now), for tests.
	now func() time.Time
}

// monitorIdle is how long a server's monitoring flags are kept without an
// agent.settings event.
const monitorIdle = 24 * time.Hour

// monitorFlags keeps what each server's agent.settings event last said is
// off; a server without an entry runs both. Safe for concurrent use (the
// events goroutine and the sweep).
type monitorFlags struct {
	mu sync.Mutex
	m  map[string]monitorFlag
}

type monitorFlag struct {
	metricsOff, diskOff bool
	at                  time.Time
}

// set records serverID's flags at now.
func (f *monitorFlags) set(serverID string, metricsOn, diskScanOn bool, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if metricsOn && diskScanOn {
		delete(f.m, serverID)
		return
	}
	if f.m == nil {
		f.m = map[string]monitorFlag{}
	}
	f.m[serverID] = monitorFlag{metricsOff: !metricsOn, diskOff: !diskScanOn, at: now}
}

// get answers what is off on serverID.
func (f *monitorFlags) get(serverID string) (metricsOff, diskOff bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fl := f.m[serverID]
	return fl.metricsOff, fl.diskOff
}

// prune forgets the servers without an event since before cutoff.
func (f *monitorFlags) prune(cutoff time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, fl := range f.m {
		if fl.at.Before(cutoff) {
			delete(f.m, id)
		}
	}
}

func (f *monitorFlags) len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.m)
}

// settingsEvents are the settings hooks of the event sink (settingsWatch).
type settingsEvents interface {
	event(ctx context.Context, serverID string, ev command.AgentSettingsEvent)
	connected(ctx context.Context, serverID string, features map[string]bool, removedProblems bool)
}

// tunnelEvents is the Cloudflare hook of the event sink
// (cloudflare.UseCase). It must not wait for Cloudflare or an agent.
type tunnelEvents interface {
	OnState(ctx context.Context, serverID string, st command.TunnelState)
}

// runsEvents are the command history hooks of the event sink (runsSync).
type runsEvents interface {
	event(ctx context.Context, serverID string, ev command.ExecRunEvent)
	report(serverID string, rev *command.RunsRev)
}

// listEvents is the list hook of the event sink (listSync). It must not wait
// for an agent or the database.
type listEvents interface {
	report(serverID string, rev *command.IndexRev)
}

// historyEvents is the history hook of the event sink (historySync): a live
// sample of at was stored, but for the apps the API doesn't have, or it could
// not be. It must not wait for an agent.
type historyEvents interface {
	sample(ctx context.Context, serverID string, at time.Time, unknownApps []string, err error)
}

// alertObserver is the alert evaluator as the event sink drives it
// (alerting.Evaluator).
type alertObserver interface {
	ObserveHeartbeat(ctx context.Context, serverID string)
	ObserveMetrics(ctx context.Context, serverID string, at time.Time, server metrics.Values, apps map[string]metrics.Values)
	ObserveAppStatus(ctx context.Context, serverID string, problematic map[string]bool)
	ObserveMonitoring(ctx context.Context, serverID string, metricsOn, diskScanOn bool)
	Sweep(ctx context.Context)
}

// serverSync is the per-server index fill the event sink drives.
type serverSync interface {
	online(serverID string)
	heartbeat(serverID string)
}

// varsEvents are the shared-variable hooks of the event sink.
type varsEvents interface {
	capabilities(ctx context.Context, serverID string, caps map[string]string)
	revision(ctx context.Context, serverID string, agentRev int64)
	reloaded(ctx context.Context, serverID string, payload []byte)
}

// varsDriver is varsSync as the subscriber sees it: an online sync plus
// the event hooks.
type varsDriver interface {
	serverSync
	varsEvents
}

// alertRuleEvents is the alert rule hook of the event sink (alertsSync).
type alertRuleEvents interface {
	revision(ctx context.Context, serverID string, held int64)
}

// alertRulesDriver is alertsSync as the subscriber sees it.
type alertRulesDriver interface {
	serverSync
	alertRuleEvents
}

// fanSync drives several per-server syncs from the same online/heartbeat
// signals.
type fanSync []serverSync

func (f fanSync) online(serverID string) {
	for _, s := range f {
		s.online(serverID)
	}
}

func (f fanSync) heartbeat(serverID string) {
	for _, s := range f {
		s.heartbeat(serverID)
	}
}

func (s *eventSink) handle(ctx context.Context, ev bus.EventMessage) {
	if s.known == nil {
		s.take(ctx, ev)
		return
	}
	if !s.known.known(ctx, ev.ServerID) {
		s.log.Debug("dropping event from unknown server", "server_id", ev.ServerID, "kind", ev.Kind)
		return
	}
	s.take(ctx, ev)
	// The server left the cloud while its event was taken: whatever the event
	// put back in memory goes again.
	if s.known.gone(ev.ServerID) {
		s.cache.Forget(ev.ServerID)
		if s.latest != nil {
			s.latest.Forget(ev.ServerID)
		}
	}
}

// take applies one event of a server that is in the cloud.
func (s *eventSink) take(ctx context.Context, ev bus.EventMessage) {
	var transition bool
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	switch ev.Kind {
	case bus.EventServerOnline:
		transition = s.cache.MarkOnline(ev.ServerID, now)
		if err := s.store.TouchLastSeen(ctx, ev.ServerID); err != nil {
			s.log.Debug("touch last_seen failed", "server_id", ev.ServerID, "error", err)
		}
		if transition {
			s.fan.serverStatus(ctx, ev.ServerID, status.LivenessOnline)
		}
		if s.alerts != nil {
			s.alerts.ObserveHeartbeat(ctx, ev.ServerID)
		}
	case bus.EventCapabilities:
		var c capabilitiesEvent
		if err := json.Unmarshal(ev.Payload, &c); err != nil {
			s.log.Error("failed to decode capabilities event", err)
			return
		}
		if s.vars != nil {
			s.vars.capabilities(ctx, ev.ServerID, c.Capabilities)
		}
		transition = s.cache.MarkOnline(ev.ServerID, now)
		if !c.Features[command.FeatureSettingsServer] {
			// An older agent sends no agent.settings: what a newer one
			// said no longer holds.
			s.observeMonitoring(ctx, ev.ServerID, true, true, now)
		}
		if removed, err := s.store.SaveCapabilities(ctx, ev.ServerID, c.Capabilities, c.Features); err != nil {
			s.log.Debug("save capabilities failed", "server_id", ev.ServerID, "error", err)
		} else if s.settings != nil {
			// After the save: a read's answer is checked against the
			// stored features.
			s.settings.connected(ctx, ev.ServerID, c.Features, removed)
		}
		if transition {
			s.fan.serverStatus(ctx, ev.ServerID, status.LivenessOnline)
		}
		if s.alerts != nil {
			s.alerts.ObserveHeartbeat(ctx, ev.ServerID)
		}
	case bus.EventAppsStatus:
		var body command.GetAppsStatusResponse
		if err := json.Unmarshal(ev.Payload, &body); err != nil {
			s.log.Error("failed to decode apps status event", err)
			return
		}
		// Agents predating shared variables omit vars_revision: never
		// drift-push to them.
		if s.vars != nil && body.VarsRevision != nil {
			s.vars.revision(ctx, ev.ServerID, *body.VarsRevision)
		}
		if s.rules != nil && body.AlertsRevision != nil {
			s.rules.revision(ctx, ev.ServerID, *body.AlertsRevision)
		}
		if s.runs != nil {
			s.runs.report(ev.ServerID, body.RunsRev)
		}
		if s.lists != nil {
			s.lists.report(ev.ServerID, body.IndexRev)
		}
		var changed bool
		changed, transition = s.cache.SetAppStatus(ev.ServerID, body.Apps, body.VarsRevision, now)
		// The reporter pushes on a fixed timer; only actual changes are worth
		// a DB lookup + SSE fan-out. New clients seed from the cache on load.
		if changed {
			s.fan.appsStatus(ctx, ev.ServerID, body.Apps)
		}
		if transition {
			s.fan.serverStatus(ctx, ev.ServerID, status.LivenessOnline)
		}
		// Every report counts (time passes for app-down rules), not only
		// changed ones.
		if s.alerts != nil {
			s.alerts.ObserveAppStatus(ctx, ev.ServerID, problematicApps(body.Apps))
		}
	case bus.EventServerMetrics:
		s.storeMetrics(ctx, ev, now)
		return
	case bus.EventExecRun:
		// A run's change is not a liveness or status signal.
		var run command.ExecRunEvent
		if err := json.Unmarshal(ev.Payload, &run); err != nil {
			s.log.Warn("failed to decode exec.run event", "server_id", ev.ServerID, "error", err)
			return
		}
		if s.runs != nil {
			s.runs.event(ctx, ev.ServerID, run)
		}
		return
	case bus.EventTunnelState:
		// Not a liveness signal: it says what the apps want published and
		// what the connector serves.
		var st command.TunnelState
		if err := json.Unmarshal(ev.Payload, &st); err != nil {
			s.log.Warn("failed to decode tunnel.state event", "server_id", ev.ServerID, "error", err)
			return
		}
		if s.tunnels != nil {
			s.tunnels.OnState(ctx, ev.ServerID, st)
		}
		return
	case bus.EventAgentSettings:
		// Not a status signal: the liveness cache is left alone.
		s.agentSettings(ctx, ev, now)
		return
	case bus.EventVarsReloaded:
		// A reload outcome is not a liveness or status signal.
		if s.vars != nil {
			s.vars.reloaded(ctx, ev.ServerID, ev.Payload)
		}
		return
	default:
		s.log.Warn("unknown event kind", "kind", ev.Kind)
		return
	}
	if s.sync == nil {
		return
	}
	if transition || ev.Kind == bus.EventCapabilities {
		s.sync.online(ev.ServerID)
	} else if ev.Kind == bus.EventServerOnline {
		s.sync.heartbeat(ev.ServerID)
	}
}

// agentSettings takes an agent.settings event: the rev the agent's
// settings have now and what monitoring runs. The monitoring flags are
// taken first, so the samples after the event see them.
func (s *eventSink) agentSettings(ctx context.Context, ev bus.EventMessage, now time.Time) {
	var body command.AgentSettingsEvent
	if err := json.Unmarshal(ev.Payload, &body); err != nil {
		s.log.Warn("failed to decode agent.settings event", "server_id", ev.ServerID, "error", err)
		return
	}
	// A flag the event lacks reads as running, never as off.
	var flags struct {
		Metrics  *bool `json:"metrics"`
		DiskScan *bool `json:"disk_scan"`
	}
	_ = json.Unmarshal(ev.Payload, &flags)
	s.observeMonitoring(ctx, ev.ServerID, flags.Metrics == nil || *flags.Metrics,
		flags.DiskScan == nil || *flags.DiskScan, now)
	// The event proves the server is up. With monitoring off and Docker
	// down it is the only one an embedded agent sends, and a server-down
	// alert must not start then.
	if s.alerts != nil {
		s.alerts.ObserveHeartbeat(ctx, ev.ServerID)
	}
	if s.settings != nil {
		s.settings.event(ctx, ev.ServerID, body)
	}
}

// observeMonitoring records what monitoring runs on serverID and tells the
// alert evaluator, which drops what depends on what is off.
func (s *eventSink) observeMonitoring(ctx context.Context, serverID string, metricsOn, diskScanOn bool, now time.Time) {
	s.monitor.set(serverID, metricsOn, diskScanOn, now)
	if s.alerts != nil {
		s.alerts.ObserveMonitoring(ctx, serverID, metricsOn, diskScanOn)
	}
}

// storeMetrics writes one server.metrics sample (tier 1) and remembers the
// host part as the server's latest. A write failure is logged; the next
// minute's sample is independent. Metrics never touch liveness or SSE.
// While the server's agent says its metrics are off, a sample (sent
// before) is not stored, kept or evaluated, so nothing brings it back;
// with only its disk scan off, the apps' disk and image values are left
// out.
func (s *eventSink) storeMetrics(ctx context.Context, ev bus.EventMessage, now time.Time) {
	metricsOff, diskOff := s.monitor.get(ev.ServerID)
	if s.metrics == nil || metricsOff {
		// Nothing to store or evaluate, but the event still proves the
		// server is up.
		if s.alerts != nil {
			s.alerts.ObserveHeartbeat(ctx, ev.ServerID)
		}
		return
	}
	var sample metrics.Sample
	if err := json.Unmarshal(ev.Payload, &sample); err != nil {
		s.log.Warn("failed to decode metrics event", "server_id", ev.ServerID, "error", err)
		return
	}
	at := metrics.SampleTime(sample, now)
	apps := make(map[string]metrics.Values, len(sample.Apps))
	for _, a := range sample.Apps {
		if diskOff {
			a.Disk, a.Image = nil, nil
		}
		if a.AppID != "" {
			apps[a.AppID] = a.Values()
		}
	}
	// An empty server map writes no server row (the repository skips it).
	if server := sample.Server.Values(); len(server) > 0 || len(apps) > 0 {
		wctx, cancel := context.WithTimeout(ctx, metricsInsertTimeout)
		unknown, err := s.metrics.InsertSample(wctx, ev.ServerID, at, server, apps)
		cancel()
		if errors.Is(err, model.ErrNotFound) {
			return // the server is gone, or left the cloud, since the event was let in
		}
		if err != nil {
			s.log.Warn("store metrics failed", "server_id", ev.ServerID, "error", err)
		}
		if s.history != nil {
			s.history.sample(ctx, ev.ServerID, at, unknown, err)
		}
	}
	if s.latest != nil {
		s.latest.Set(ev.ServerID, metrics.Latest{At: at, Server: sample.Server})
	}
	if s.alerts != nil {
		s.alerts.ObserveMetrics(ctx, ev.ServerID, at, sample.Server.Values(), apps)
	}
}

// problematicApps maps an apps.status report to app id -> problematic.
func problematicApps(apps []command.AppStatus) map[string]bool {
	out := make(map[string]bool, len(apps))
	for _, a := range apps {
		out[a.AppID] = a.StatusCode == command.ContainerStatusProblematic
	}
	return out
}

// sweep flips servers whose liveness expired to unknown and pushes the
// transition. Factored out of the ticker loop for testability.
func (s *eventSink) sweep(ctx context.Context, cache *status.Cache, now time.Time) {
	for _, serverID := range cache.ExpireStale(now) {
		s.fan.serverStatus(ctx, serverID, status.LivenessUnknown)
	}
	s.monitor.prune(now.Add(-monitorIdle))
	if s.alerts != nil {
		s.alerts.Sweep(ctx)
	}
}

// startEventsSubscriber drains the region's events queue (agent-initiated:
// liveness, capabilities, status), updating the in-memory status cache and the
// DB, and pushing transitions over SSE. It also runs the expiry sweeper. It is
// the API's consumer of events:<region>. known is nil in standalone.
func startEventsSubscriber(ctx context.Context, b bus.Bus, cache *status.Cache, serverRepo port.ServerRepository, nm port.NotificationManager, known *knownServers, cfg *config.ServerConfig, log *logger.Logger, indexSync serverSync, vars varsDriver, rules alertRulesDriver, ms metricsStore, latest *metrics.LatestStore, alerts alertObserver, runs runsEvents, lists listEvents, history historyEvents, settings settingsEvents, tunnels tunnelEvents) error {
	sink := &eventSink{
		known:    known,
		cache:    cache,
		store:    serverRepo,
		fan:      newStatusFanout(serverRepo, nm, log),
		log:      log,
		sync:     indexSync,
		metrics:  ms,
		latest:   latest,
		alerts:   alerts,
		runs:     runs,
		lists:    lists,
		history:  history,
		settings: settings,
		tunnels:  tunnels,
	}
	if vars != nil {
		sink.vars = vars
		sink.sync = fanSync{sink.sync, vars}
	}
	if rules != nil {
		sink.rules = rules
		sink.sync = fanSync{sink.sync, rules}
	}
	err := bus.SubscribeJSON(ctx, b, cfg.GetBusEventsQueue(), log, func(ev bus.EventMessage) {
		sink.handle(ctx, ev)
	})
	if err != nil {
		return err
	}
	guard.Go(ctx, func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				sink.sweep(ctx, cache, now)
			}
		}
	})
	log.Debug("events subscriber started", "events_queue", cfg.GetBusEventsQueue())
	return nil
}
