package bootstrap

import (
	"context"
	"errors"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

const (
	// indexSyncRetryDelay is the pause before the one retry of a sync the
	// hub bounced because the agent's stream was not active yet.
	indexSyncRetryDelay = 3 * time.Second
	// indexSyncTimeout bounds one attempt: past it an attempt whose result
	// never arrived no longer blocks the next one.
	indexSyncTimeout = time.Minute
	// indexSyncMaxAttempts caps the attempts per online period (the first
	// dispatch, its retry, re-fires on heartbeats), so a server the hub keeps
	// reporting as not connected is not asked again on every heartbeat.
	indexSyncMaxAttempts = 3
	// indexSyncPublishTimeout bounds the publish of one list command.
	indexSyncPublishTimeout = 10 * time.Second
)

// indexSync fills one of a server's API indexes (server_domains,
// server_storages, server_settings) when its agent comes online: a list
// command dispatched for no user (the result reaches no SSE stream) whose
// result replaces the index rows. An agent that answers a revision is left to
// the listSync, which the answer starts. The domain and storage syncs write
// nothing when their rows did not change; the settings sync rewrites its
// one row every time, its updated_at saying when the agent last reported.
//
// In the distributed topology the hub publishes the capabilities event from
// RegisterAgent, before the agent's stream is active, so the first attempt
// usually bounces with bus.ErrAgentNotConnected. A sync therefore stays pending
// until a result arrives: a not-connected result is retried once after a
// short delay, and the agent's next heartbeat (EventServerOnline, sent as
// soon as the stream is up) re-fires a pending sync, up to
// indexSyncMaxAttempts. Any other result clears it — an agent without the
// list command answers an error that a retry would not change.
// Standalone's in-process bridge answers the first attempt, so it syncs once.
//
// Only the result of the sync's own current attempt settles it: list's
// dispatch carries the attempt in its context (see resultTap), so other
// commands sent through the same dispatcher, and late answers to an attempt
// already superseded, never clear or retry a pending sync.
type indexSync struct {
	what       string // what is synced, for logs: "registered domains"
	ctx        context.Context
	list       func(ctx context.Context, serverID string) error
	retryDelay time.Duration
	log        *logger.Logger

	mu      sync.Mutex
	pending map[string]*syncState
}

type syncState struct {
	attempts      int
	retried       bool
	inFlightUntil time.Time
}

// syncAttempt identifies one dispatch of a pending sync.
type syncAttempt struct {
	state *syncState
	n     int
}

type syncAttemptKey struct{}

// newIndexSync builds a sync whose list is an app usecase method (built on
// deps) dispatching a list command for no user; a dispatcher tap observes
// each result.
func newIndexSync(ctx context.Context, what string, d port.CommandDispatcher, deps appuc.Deps,
	list func(uc *appuc.UseCase, ctx context.Context, userID, serverID string) (string, error), log *logger.Logger) *indexSync {
	s := &indexSync{what: what, ctx: ctx, retryDelay: indexSyncRetryDelay, log: log, pending: map[string]*syncState{}}
	deps.CommandDispatcher, deps.Log = resultTap{d, s.result}, log
	uc := appuc.NewUseCase(&deps)
	s.list = func(ctx context.Context, serverID string) error {
		_, err := list(uc, ctx, "", serverID)
		return err
	}
	return s
}

// newDomainSync fills server_domains through ListServerDomains.
func newDomainSync(ctx context.Context, d port.CommandDispatcher, repo port.ServerDomainRepository, lists port.ServerLists, log *logger.Logger) *indexSync {
	return newIndexSync(ctx, "registered domains", d, appuc.Deps{ServerDomainRepository: repo, Lists: lists}, (*appuc.UseCase).ListServerDomains, log)
}

// newStorageSync fills server_storages through ListServerStorages.
func newStorageSync(ctx context.Context, d port.CommandDispatcher, repo port.ServerStorageRepository, lists port.ServerLists, log *logger.Logger) *indexSync {
	return newIndexSync(ctx, "storages", d, appuc.Deps{ServerStorageRepository: repo, Lists: lists}, (*appuc.UseCase).ListServerStorages, log)
}

// errSyncSkipped settles a sync that is not needed.
var errSyncSkipped = errors.New("sync not needed")

// newSettingsSync fills server_settings through SyncSettings (settings.get)
// for agents without settings_server; an agent without the command answers
// an error, which settles the sync. The settings watch reads the others
// (has looks the feature up; a failed look-up syncs).
func newSettingsSync(ctx context.Context, d port.CommandDispatcher, repo port.ServerSettingsRepository,
	has func(ctx context.Context, serverID, feature string) (bool, error), log *logger.Logger) *indexSync {
	return newIndexSync(ctx, "settings", d, appuc.Deps{ServerSettings: repo},
		func(uc *appuc.UseCase, ctx context.Context, userID, serverID string) (string, error) {
			if ok, err := has(ctx, serverID, command.FeatureSettingsServer); err == nil && ok {
				return "", errSyncSkipped
			}
			return uc.SyncSettings(ctx, userID, serverID)
		}, log)
}

// indexSyncs drives every index sync from the same server events.
type indexSyncs []serverSync

func (all indexSyncs) online(serverID string) {
	for _, s := range all {
		s.online(serverID)
	}
}

func (all indexSyncs) heartbeat(serverID string) {
	for _, s := range all {
		s.heartbeat(serverID)
	}
}

// online starts a fresh sync for a server that came online or (re)registered.
func (s *indexSync) online(serverID string) {
	s.mu.Lock()
	st, ok := s.pending[serverID]
	if !ok || time.Now().After(st.inFlightUntil) {
		st = &syncState{}
		s.pending[serverID] = st
	}
	a, fire := s.claimLocked(st)
	s.mu.Unlock()
	if fire {
		s.dispatch(serverID, a)
	}
}

// heartbeat re-fires a pending sync: the agent's stream is active now.
func (s *indexSync) heartbeat(serverID string) {
	s.mu.Lock()
	st, ok := s.pending[serverID]
	var a syncAttempt
	var fire bool
	if ok {
		a, fire = s.claimLocked(st)
	}
	s.mu.Unlock()
	if fire {
		s.dispatch(serverID, a)
	}
}

// claimLocked reserves an attempt unless one is in flight or the budget is
// spent.
func (s *indexSync) claimLocked(st *syncState) (syncAttempt, bool) {
	now := time.Now()
	if now.Before(st.inFlightUntil) || st.attempts >= indexSyncMaxAttempts {
		return syncAttempt{}, false
	}
	st.attempts++
	st.inFlightUntil = now.Add(indexSyncTimeout)
	return syncAttempt{state: st, n: st.attempts}, true
}

// currentLocked reports whether a is the pending sync's latest attempt.
func (s *indexSync) currentLocked(serverID string, a syncAttempt) bool {
	st, ok := s.pending[serverID]
	return ok && st == a.state && st.attempts == a.n
}

func (s *indexSync) dispatch(serverID string, a syncAttempt) {
	ctx, cancel := context.WithTimeout(s.ctx, indexSyncPublishTimeout)
	defer cancel()
	err := s.list(context.WithValue(ctx, syncAttemptKey{}, a), serverID)
	if errors.Is(err, errSyncSkipped) {
		s.mu.Lock()
		if s.currentLocked(serverID, a) {
			delete(s.pending, serverID)
		}
		s.mu.Unlock()
		return
	}
	if err != nil {
		s.log.Warn("sync "+s.what+": dispatch", "error", err, "server_id", serverID)
		s.mu.Lock()
		if s.currentLocked(serverID, a) {
			a.state.inFlightUntil = time.Time{}
		}
		s.mu.Unlock()
	}
}

// result settles the current attempt: anything but not-connected clears
// the pending sync; not-connected keeps it for the next heartbeat and
// schedules the one retry. Results of other dispatches are ignored.
func (s *indexSync) result(serverID string, a syncAttempt, res port.CommandResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.currentLocked(serverID, a) {
		return
	}
	st := a.state
	if res.Success || res.Error != bus.ErrAgentNotConnected {
		if !res.Success {
			s.log.Debug("sync "+s.what+": agent answered an error", "error", res.Error, "server_id", serverID)
		}
		delete(s.pending, serverID)
		return
	}
	st.inFlightUntil = time.Time{}
	if st.attempts >= indexSyncMaxAttempts {
		s.log.Warn("sync "+s.what+": agent not connected, giving up until it comes online again", "server_id", serverID)
		delete(s.pending, serverID)
		return
	}
	if !st.retried {
		st.retried = true
		time.AfterFunc(s.retryDelay, func() {
			defer guard.Recover(s.ctx)
			if s.ctx.Err() == nil {
				s.heartbeat(serverID)
			}
		})
	}
}

// resultTap is a dispatcher that reports the result of every command a sync
// attempt dispatched (its context carries the syncAttempt), after the
// command's own OnResult, to tap. Commands dispatched without an attempt
// pass through untouched. The attempt rides the context rather than the
// returned request id because a result can arrive before Dispatch returns.
type resultTap struct {
	port.CommandDispatcher
	tap func(serverID string, a syncAttempt, res port.CommandResult)
}

func (d resultTap) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	a, ok := ctx.Value(syncAttemptKey{}).(syncAttempt)
	if !ok {
		return d.CommandDispatcher.Dispatch(ctx, in)
	}
	own, serverID := in.OnResult, in.AgentID
	in.OnResult = func(res port.CommandResult) {
		if own != nil {
			own(res)
		}
		d.tap(serverID, a, res)
	}
	return d.CommandDispatcher.Dispatch(ctx, in)
}
