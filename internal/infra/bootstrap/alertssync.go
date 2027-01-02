package bootstrap

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

// maxAlertsRevision is the highest revision an organization is raised to for a
// server's report, far above any that changes could reach. Changes count on past
// it, one by one: what one server reports can't use the numbers up. So it limits
// the raise alone, never what is done for a report the organization is ahead of.
const maxAlertsRevision = 1 << 53

// The pause before a server that did not take its rules is sent them again. It
// doubles with every further time, so that one that never does costs little.
const (
	alertsRetryMin = time.Minute
	alertsRetryMax = 10 * time.Minute
)

// alertsAnswerWait is how long a push is waited for. The dispatcher forgets one
// that nobody answers without telling.
const alertsAnswerWait = time.Minute

// alertsSyncStore is the slice of the alert repository the sync reads.
type alertsSyncStore interface {
	ListRules(ctx context.Context, orgID string) ([]alert.Rule, error)
	ServerOverrides(ctx context.Context, serverID string) ([]alert.Override, error)
	ServersWithFeature(ctx context.Context, orgID, feature string) ([]string, error)
	// AlertsRevision is a server's organization and its rules' revision.
	AlertsRevision(ctx context.Context, serverID string) (orgID string, rev int64, err error)
	RaiseAlertsRevision(ctx context.Context, orgID string, rev int64) error
}

// alertsSync keeps the alert rules of every connected server current, like
// varsSync its shared variables: a server gets a whole alerts.sync
//   - when its agent comes online, with the index syncs' retries;
//   - after each change of a rule or an override (syncedAlerts);
//   - when an apps.status report has an older revision, once per revision, and
//     again after a pause when the server did not take them (failed) or
//     nobody answered within alertsAnswerWait. That also covers the two above
//     when they get lost, and changes that send nothing themselves: seeded
//     default rules, and the overrides that go with a deleted app.
//
// An agent without alerts_sync gets none, nor does a server that left the cloud
// (the store answers alert.ErrNotFound for it), whatever it still reports. A standalone has no such agent.
type alertsSync struct {
	*indexSync
	store alertsSyncStore
	d     port.CommandDispatcher
	log   *logger.Logger

	mu     sync.Mutex
	pushed map[string]alertsPush // by server, while it is behind
	pushes int64                 // counts those sent for a report
	now    func() time.Time
}

// alertsPush is what a server that is behind was sent.
type alertsPush struct {
	rev     int64         // last sent for a report; 0 when it did not take it
	n       int64         // which push that was, 0 with rev
	sentAt  time.Time     // and when
	pause   time.Duration // the last one
	retryAt time.Time     // no report has the rules sent before
}

// newAlertsSync builds the sync; has looks up a feature of a server.
func newAlertsSync(ctx context.Context, d port.CommandDispatcher, store alertsSyncStore,
	has func(ctx context.Context, serverID, feature string) (bool, error), log *logger.Logger) *alertsSync {
	online := &indexSync{what: "alert rules", ctx: ctx, retryDelay: indexSyncRetryDelay, log: log, pending: map[string]*syncState{}}
	s := &alertsSync{indexSync: online, store: store, d: resultTap{d, online.result}, log: log, pushed: map[string]alertsPush{}, now: time.Now}
	online.list = func(ctx context.Context, serverID string) error {
		ok, err := has(ctx, serverID, command.FeatureAlertsSync)
		if err != nil {
			return err
		}
		if !ok {
			return errSyncSkipped
		}
		if err := s.send(ctx, serverID, 0); !errors.Is(err, alert.ErrNotFound) {
			return err
		}
		return errSyncSkipped
	}
	return s
}

// send dispatches serverID's snapshot, for no user. push is the number of one
// sent for a report, else 0.
func (s *alertsSync) send(ctx context.Context, serverID string, push int64) error {
	req, err := s.snapshot(ctx, serverID)
	if errors.Is(err, alert.ErrNotFound) {
		s.forget(serverID)
		return err
	}
	if err != nil {
		s.failed(serverID, push, math.MaxInt64)
		return err
	}
	_, atConnect := ctx.Value(syncAttemptKey{}).(syncAttempt)
	_, err = s.d.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID, Type: command.TypeAlertsSync, Payload: req,
		OnResult: func(res port.CommandResult) {
			away := res.Error == bus.ErrAgentNotConnected
			if res.Success || (away && atConnect) { // the indexSync tries that one again
				return
			}
			if !away {
				s.log.Warn("sync alert rules: the server did not take them", "server_id", serverID, "error", res.Error)
			}
			s.failed(serverID, push, req.Revision)
		},
	})
	if err != nil {
		s.failed(serverID, push, req.Revision)
	}
	return err
}

// forget drops what is kept of a server that is gone or left the cloud.
func (s *alertsSync) forget(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pushed, serverID)
}

// failed has a later report send the rules again, which serverID did not take
// at rev. The failure of a push for a report which was given up, or has another
// after it, changes nothing.
func (s *alertsSync) failed(serverID string, push, rev int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if push != 0 && s.pushed[serverID].n != push {
		return
	}
	s.failedLocked(serverID, rev)
}

// failedLocked starts the pause. A failure within one doesn't make it longer.
func (s *alertsSync) failedLocked(serverID string, rev int64) {
	p := s.pushed[serverID]
	if p.rev <= rev {
		p.rev, p.n = 0, 0
	}
	if now := s.now(); !now.Before(p.retryAt) {
		p.pause = min(max(p.pause*2, alertsRetryMin), alertsRetryMax)
		p.retryAt = now.Add(p.pause)
	}
	s.pushed[serverID] = p
}

// snapshot is the organization's rules with serverID's own overrides, without
// anything of the channels they notify. The revision is read first, so the
// rules are at least as new as the revision they are sent under.
func (s *alertsSync) snapshot(ctx context.Context, serverID string) (command.AlertsSyncRequest, error) {
	orgID, rev, err := s.store.AlertsRevision(ctx, serverID)
	if err != nil {
		return command.AlertsSyncRequest{}, err
	}
	rules, err := s.store.ListRules(ctx, orgID)
	if err != nil {
		return command.AlertsSyncRequest{}, err
	}
	overrides, err := s.store.ServerOverrides(ctx, serverID)
	if err != nil {
		return command.AlertsSyncRequest{}, err
	}
	req := command.AlertsSyncRequest{Revision: rev, ServerID: serverID,
		Rules: make([]command.AlertRuleCopy, 0, len(rules)), Overrides: []command.AlertOverrideCopy{}}
	known := make(map[string]bool, len(rules))
	for _, r := range rules {
		known[r.ID] = true
		req.Rules = append(req.Rules, command.AlertRuleCopy{
			ID: r.ID, TargetKind: r.TargetKind, Metric: r.Metric, Threshold: r.Threshold,
			DurationMinutes: r.DurationMinutes, Enabled: r.Enabled, CreatedAt: r.CreatedAt,
		})
	}
	for _, o := range overrides {
		// One of a rule made since the rules were read comes with the next
		// revision. One that only picks channels changes nothing there.
		if !known[o.RuleID] || (!o.Disabled && o.Threshold == nil && o.DurationMinutes == nil) {
			continue
		}
		req.Overrides = append(req.Overrides, command.AlertOverrideCopy{
			RuleID: o.RuleID, AppID: o.AppID, Disabled: o.Disabled, Threshold: o.Threshold, DurationMinutes: o.DurationMinutes,
		})
	}
	return req, nil
}

// changed sends the rules of an organization to its servers after a change, for
// the process's lifetime, not the request's: the change is stored. It doesn't
// fail: a server that misses them reports an older revision.
func (s *alertsSync) changed(orgID string) {
	ctx, cancel := context.WithTimeout(s.ctx, indexSyncPublishTimeout)
	defer cancel()
	servers, err := s.store.ServersWithFeature(ctx, orgID, command.FeatureAlertsSync)
	if err != nil {
		s.log.Warn("sync alert rules: list the servers", "error", err)
		return
	}
	for _, id := range servers {
		if err := s.send(ctx, id, 0); err != nil && !errors.Is(err, alert.ErrNotFound) {
			s.log.Warn("sync alert rules: send a change", "server_id", id, "error", err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// changedOn is changed for the organization of a server.
func (s *alertsSync) changedOn(serverID string) {
	ctx, cancel := context.WithTimeout(s.ctx, indexSyncPublishTimeout)
	defer cancel()
	orgID, _, err := s.store.AlertsRevision(ctx, serverID)
	if errors.Is(err, alert.ErrNotFound) {
		return
	}
	if err != nil {
		s.log.Warn("sync alert rules: find the organization", "server_id", serverID, "error", err)
		return
	}
	s.changed(orgID)
}

// revision handles the alerts_revision of an apps.status report. A server ahead
// of the organization holds rules that this database never had (it was
// restored) and would ignore older ones: the revision is raised past it first,
// so that it counts as behind, as do the organization's other servers then.
func (s *alertsSync) revision(ctx context.Context, serverID string, held int64) {
	orgID, rev, err := s.store.AlertsRevision(ctx, serverID)
	if errors.Is(err, alert.ErrNotFound) {
		s.forget(serverID)
		return
	}
	if err != nil {
		s.log.Debug("sync alert rules: read the revision", "server_id", serverID, "error", err)
		return
	}
	if held > rev {
		if held >= maxAlertsRevision {
			s.log.Debug("sync alert rules: a server reports an impossible revision", "server_id", serverID, "revision", held)
			return
		}
		if err := s.store.RaiseAlertsRevision(ctx, orgID, held+1); err != nil {
			s.log.Warn("sync alert rules: raise the revision", "server_id", serverID, "error", err)
			return
		}
		s.log.Warn("a server holds newer alert rules than the database; raised the revision", "server_id", serverID, "held", held, "revision", held+1)
		rev = held + 1
	}
	s.mu.Lock()
	if held == rev {
		delete(s.pushed, serverID)
		s.mu.Unlock()
		return
	}
	p := s.pushed[serverID]
	now := s.now()
	lost := p.rev == rev && !now.Before(p.sentAt.Add(alertsAnswerWait))
	if lost {
		s.failedLocked(serverID, rev)
	}
	if p.rev == rev || now.Before(p.retryAt) {
		s.mu.Unlock()
		if lost {
			s.log.Warn("sync alert rules: the server still has older rules", "server_id", serverID)
		}
		return
	}
	s.pushes++
	push := s.pushes
	p.rev, p.n, p.sentAt = rev, push, now
	s.pushed[serverID] = p
	s.mu.Unlock()
	pctx, cancel := context.WithTimeout(s.ctx, indexSyncPublishTimeout)
	defer cancel()
	if err := s.send(pctx, serverID, push); err != nil && !errors.Is(err, alert.ErrNotFound) {
		s.log.Warn("sync alert rules: send again", "server_id", serverID, "error", err)
	}
}

// syncedAlerts is the alert repository the routes get: what changes a rule or an
// override there is sent to the organization's servers.
type syncedAlerts struct {
	port.AlertRepository
	sync *alertsSync
}

func (r syncedAlerts) CreateRule(ctx context.Context, rule alert.Rule) (alert.Rule, error) {
	created, err := r.AlertRepository.CreateRule(ctx, rule)
	if err == nil {
		r.sync.changed(created.OrgID)
	}
	return created, err
}

func (r syncedAlerts) UpdateRule(ctx context.Context, rule alert.Rule) error {
	err := r.AlertRepository.UpdateRule(ctx, rule)
	if err == nil {
		r.sync.changed(rule.OrgID)
	}
	return err
}

func (r syncedAlerts) DeleteRule(ctx context.Context, orgID, id string) error {
	err := r.AlertRepository.DeleteRule(ctx, orgID, id)
	if err == nil {
		r.sync.changed(orgID)
	}
	return err
}

func (r syncedAlerts) SaveOverride(ctx context.Context, o alert.Override) error {
	err := r.AlertRepository.SaveOverride(ctx, o)
	if err == nil {
		r.sync.changedOn(o.ServerID)
	}
	return err
}

func (r syncedAlerts) DeleteOverride(ctx context.Context, k alert.Key) error {
	err := r.AlertRepository.DeleteOverride(ctx, k)
	if err == nil {
		r.sync.changedOn(k.ServerID)
	}
	return err
}
