package bootstrap

import (
	"context"
	"sync"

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
//   - when an apps.status report has an older revision, once per revision. That
//     also covers changes that send nothing themselves: seeded default rules,
//     and the overrides that go with a deleted app.
//
// An agent without alerts_sync gets none. A standalone has no such agent.
type alertsSync struct {
	*indexSync
	store alertsSyncStore
	d     port.CommandDispatcher
	log   *logger.Logger

	mu     sync.Mutex
	pushed map[string]int64 // server -> revision last sent for a report, while it is behind
}

// newAlertsSync builds the sync; has looks up a feature of a server.
func newAlertsSync(ctx context.Context, d port.CommandDispatcher, store alertsSyncStore,
	has func(ctx context.Context, serverID, feature string) (bool, error), log *logger.Logger) *alertsSync {
	online := &indexSync{what: "alert rules", ctx: ctx, retryDelay: indexSyncRetryDelay, log: log, pending: map[string]*syncState{}}
	s := &alertsSync{indexSync: online, store: store, d: resultTap{d, online.result}, log: log, pushed: map[string]int64{}}
	online.list = func(ctx context.Context, serverID string) error {
		ok, err := has(ctx, serverID, command.FeatureAlertsSync)
		if err != nil {
			return err
		}
		if !ok {
			return errSyncSkipped
		}
		return s.send(ctx, serverID)
	}
	return s
}

// send dispatches serverID's snapshot, for no user.
func (s *alertsSync) send(ctx context.Context, serverID string) error {
	req, err := s.snapshot(ctx, serverID)
	if err != nil {
		return err
	}
	_, err = s.d.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID, Type: command.TypeAlertsSync, Payload: req,
		OnResult: func(res port.CommandResult) {
			if !res.Success && res.Error != bus.ErrAgentNotConnected {
				s.log.Warn("sync alert rules: the server did not take them", "server_id", serverID, "error", res.Error)
			}
		},
	})
	return err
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
		if err := s.send(ctx, id); err != nil {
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
	if s.pushed[serverID] == rev {
		s.mu.Unlock()
		return
	}
	s.pushed[serverID] = rev
	s.mu.Unlock()
	pctx, cancel := context.WithTimeout(s.ctx, indexSyncPublishTimeout)
	defer cancel()
	if err := s.send(pctx, serverID); err != nil {
		s.log.Warn("sync alert rules: send again", "server_id", serverID, "error", err)
		// Nothing was sent: the next report tries again.
		s.mu.Lock()
		if s.pushed[serverID] == rev {
			delete(s.pushed, serverID)
		}
		s.mu.Unlock()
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
