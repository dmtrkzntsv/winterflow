package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/compose/xwinterflow"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

type UseCase struct {
	dispatcher    port.CommandDispatcher
	repo          port.AppRepository
	domains       port.AppDomainRepository
	serverDomains port.ServerDomainRepository
	// serverStorages indexes each server's storages: the storage
	// routes keep it current; save-app checks WF_STORAGE_ references
	// against it.
	serverStorages port.ServerStorageRepository
	// servers answers whether a user's organizations own a server (nil: no
	// server is known to be theirs).
	servers ServerAccess
	cloud   ServerCloud
	// instances knows the apps template instances manage (nil: none do).
	instances port.InstanceLinks
	// serverSettings mirrors each agent's settings file (nil: no mirror).
	serverSettings port.ServerSettingsRepository
	// features answers the agents' reported features (nil: the exec and
	// settings commands are refused, save-app's commands gate is skipped).
	features port.ServerFeatures
	// runs is the API's command history (nil: none).
	runs port.CommandRunRepository
	// tunnels claims the hostnames published through Cloudflare (nil: every
	// one is refused).
	tunnels port.TunnelClaims
	// lists follows the agents' lists (nil: every list answer and change is
	// written to the stored lists as it is).
	lists port.ServerLists
	// readRunWait bounds ReadRun's wait for the agent.
	readRunWait time.Duration
	background  context.Context
	log         *logger.Logger
}

// ServerAccess answers whether a server belongs to one of a user's
// organizations (port.ServerRepository satisfies it).
type ServerAccess = port.ServerOwnership

// ServerCloud answers whether a server is still in the cloud
// (port.ServerRepository satisfies it).
type ServerCloud interface {
	// ServerHub: model.ErrServerDisconnected when the server left.
	ServerHub(ctx context.Context, serverID string) (string, error)
}

type Deps struct {
	CommandDispatcher      port.CommandDispatcher
	AppRepository          port.AppRepository
	AppDomainRepository    port.AppDomainRepository
	ServerDomainRepository port.ServerDomainRepository
	// ServerStorageRepository indexes each server's storages.
	ServerStorageRepository port.ServerStorageRepository
	// Servers lets a lookup in the catalog stay within the caller's
	// organizations.
	Servers ServerAccess
	// Cloud has a save and a run on a server that left the cloud refused
	// before anything is claimed for them (nil: only the dispatch refuses).
	Cloud ServerCloud
	// Instances knows the apps template instances manage: save-app and
	// rollback-app refuse them, delete-app retires their keys (nil: no
	// templates).
	Instances port.InstanceLinks
	// ServerSettings mirrors each agent's settings file (nil: settings
	// read as the defaults, never reported).
	ServerSettings port.ServerSettingsRepository
	// Features answers the agents' reported features. Nil refuses the app
	// command and settings usecases (ErrAgentTooOld) and skips save-app's
	// check that an app declaring commands runs on an agent serving them.
	Features port.ServerFeatures
	// CommandRuns is the API's command history (nil: ListRunHistory
	// fails).
	CommandRuns port.CommandRunRepository
	// Tunnels claims the hostnames published through a Cloudflare tunnel
	// (nil: a save with one is refused).
	Tunnels port.TunnelClaims
	// Lists follows the agents' lists: a list an agent answers with a
	// revision is left to it, and a confirmed change goes through it (nil:
	// both are written as they are).
	Lists port.ServerLists
	// ReadRunWait bounds ReadRun's wait for exec.get's answer (0: 15 s).
	ReadRunWait time.Duration
	// Background is what the usecase's own goroutines are guarded under
	// (pkg/guard; nil: nothing). Its end does not stop them.
	Background context.Context
	Log        *logger.Logger
}

func NewUseCase(d *Deps) *UseCase {
	return &UseCase{
		dispatcher:     d.CommandDispatcher,
		repo:           d.AppRepository,
		domains:        d.AppDomainRepository,
		serverDomains:  d.ServerDomainRepository,
		serverStorages: d.ServerStorageRepository,
		servers:        d.Servers,
		cloud:          d.Cloud,
		instances:      d.Instances,
		serverSettings: d.ServerSettings,
		features:       d.Features,
		runs:           d.CommandRuns,
		tunnels:        d.Tunnels,
		lists:          d.Lists,
		readRunWait:    cmp.Or(d.ReadRunWait, readRunWait),
		background:     cmp.Or(d.Background, context.Background()),
		log:            d.Log,
	}
}

// RequireConnected refuses a server that left the cloud
// (model.ErrServerDisconnected). Nothing else is an answer here: whether the
// server exists and can be reached is the dispatch's.
func (uc *UseCase) RequireConnected(ctx context.Context, serverID string) error {
	if uc.cloud == nil {
		return nil
	}
	if _, err := uc.cloud.ServerHub(ctx, serverID); errors.Is(err, model.ErrServerDisconnected) {
		return model.ErrServerDisconnected
	}
	return nil
}

// GetApps returns the app list from the DB cache (API-local, synchronous). The
// agent-authoritative reconcile happens separately via RefreshApps.
func (uc *UseCase) GetApps(ctx context.Context, serverID string) ([]model.App, error) {
	return uc.repo.GetApps(ctx, serverID)
}

// ListDomains returns the server's indexed domains grouped by app id, for
// decorating the DB-backed app listing without an agent round-trip.
func (uc *UseCase) ListDomains(ctx context.Context, serverID string) (map[string][]model.AppDomainInfo, error) {
	if uc.domains == nil {
		return nil, nil
	}
	return uc.domains.ListForServer(ctx, serverID)
}

// changeLists writes to the server's stored lists after its agent confirmed a
// change, in the background of the request; fn's queries use the ctx it is
// given (see port.ServerLists.Change).
func (uc *UseCase) changeLists(serverID string, fn func(ctx context.Context) error) error {
	if uc.lists != nil {
		return uc.lists.Change(context.Background(), serverID, fn)
	}
	ctx, cancel := context.WithTimeout(context.Background(), mirrorTimeout)
	defer cancel()
	return fn(ctx)
}

// followed hands a list answer that carries a revision to the follower of
// the agents' lists, which reads and stores all three together; false when
// the caller must store it. A user's own refresh has them read in any case.
func (uc *UseCase) followed(userID, serverID string, rev *command.IndexRev) bool {
	if rev == nil || uc.lists == nil {
		return false
	}
	uc.lists.Refresh(serverID, *rev, userID != "")
	return true
}

// RefreshApps dispatches apps.list to the server's agent (its filesystem is the
// source of truth) and returns the request id. The agent's list is delivered
// to the user over SSE. An agent whose list has a revision has all its lists
// read and stored after it (an app_list notice follows if they changed); an older one's
// reconciles the DB cache first (SyncApps: upsert reported, hide missing).
func (uc *UseCase) RefreshApps(ctx context.Context, userID, serverID string) (string, error) {
	return uc.RefreshAppsObserved(ctx, userID, serverID, nil)
}

// RefreshAppsObserved is RefreshApps with an observer on the result.
func (uc *UseCase) RefreshAppsObserved(ctx context.Context, userID, serverID string, observe Observer) (string, error) {
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppsList,
		Payload: command.ListAppsRequest{Partial: true},
		OnResult: func(res port.CommandResult) {
			if !res.Success || len(res.Payload) == 0 {
				return
			}
			var listed command.ListAppsResponse
			if err := json.Unmarshal(res.Payload, &listed); err != nil {
				uc.log.Error("RefreshApps: decode result", "error", err)
				return
			}
			if uc.followed(userID, serverID, listed.IndexRev) {
				return
			}
			if err := uc.repo.SyncApps(context.Background(), serverID, listed.Apps, listed.Unreadable); err != nil {
				uc.log.Error("RefreshApps: sync", "error", err, "server_id", serverID)
			}
			if uc.domains != nil {
				if err := uc.domains.ReplaceForServer(context.Background(), serverID, listed.Apps, listed.Unreadable); err != nil {
					uc.log.Error("RefreshApps: sync domain rows", "error", err, "server_id", serverID)
				}
			}
		},
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// ControlApp dispatches a lifecycle action (start/stop/restart/update) to the
// server's agent. Pure agent operation: no DB change; the result flows over SSE.
func (uc *UseCase) ControlApp(ctx context.Context, userID, serverID, appID string, action command.ControlAction) (string, error) {
	return uc.ControlAppObserved(ctx, userID, serverID, appID, action, nil)
}

// ControlAppObserved is ControlApp with an observer on the result.
func (uc *UseCase) ControlAppObserved(ctx context.Context, userID, serverID, appID string, action command.ControlAction, observe Observer) (string, error) {
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppControl,
		Payload: command.ControlAppRequest{AppID: appID, Action: action},
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// DeleteApp dispatches an app.delete to the agent and, on success, removes the
// app from the DB cache. deleteBackups also deletes the app's backups (else
// the agent marks them as a deleted app's).
func (uc *UseCase) DeleteApp(ctx context.Context, userID, serverID, appID string, deleteVolumes, deleteBackups bool) (string, error) {
	return uc.DeleteAppObserved(ctx, userID, serverID, appID, deleteVolumes, deleteBackups, nil)
}

// DeleteAppObserved is DeleteApp with an observer on the result (it runs
// after the app's rows are removed). On success the app's live template
// instance, if any, is retired: its key stays taken.
func (uc *UseCase) DeleteAppObserved(ctx context.Context, userID, serverID, appID string, deleteVolumes, deleteBackups bool, observe Observer) (string, error) {
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppDelete,
		Payload: command.DeleteAppRequest{AppID: appID, DeleteVolumes: deleteVolumes, DeleteBackups: deleteBackups},
		OnResult: func(res port.CommandResult) {
			if !res.Success {
				return
			}
			if err := uc.deleteRows(serverID, appID); err != nil {
				uc.log.Warn("DeleteApp: remove rows; trying again", "error", err, "app_id", appID)
				guard.Go(uc.background, func() { uc.retryDelete(serverID, appID) })
			}
			if uc.instances != nil {
				if err := uc.instances.RetireForApp(context.Background(), serverID, appID); err != nil {
					uc.log.Error("DeleteApp: retire the template instance", "error", err, "app_id", appID)
				}
			}
		},
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// deleteRows removes an app the agent has deleted with its hostnames.
func (uc *UseCase) deleteRows(serverID, appID string) error {
	return uc.changeLists(serverID, func(ctx context.Context) error {
		if err := uc.repo.DeleteApp(ctx, serverID, appID); err != nil || uc.domains == nil {
			return err
		}
		return uc.domains.DeleteForApp(ctx, serverID, appID)
	})
}

// deleteRetryPauses are the waits before each further try to delete an app's
// row.
var deleteRetryPauses = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}

// retryDelete deletes the row of an app the agent has deleted, after a first
// try failed. The same transaction unpublishes the app's hostnames at
// Cloudflare; a missing report of the app never does.
func (uc *UseCase) retryDelete(serverID, appID string) {
	var err error
	for _, pause := range deleteRetryPauses {
		time.Sleep(pause)
		if err = uc.deleteRows(serverID, appID); err == nil {
			return
		}
	}
	uc.log.Error("DeleteApp: remove rows", "error", err, "app_id", appID)
}

// RenameApp dispatches an app.rename to the agent and, on success, updates the
// app's name in the DB cache. base is the app.get answer's the new name was
// given to: without one a rename is refused like a save (ErrReloadPage).
func (uc *UseCase) RenameApp(ctx context.Context, userID, serverID, appID, name, base string) (string, error) {
	return uc.RenameAppObserved(ctx, userID, serverID, appID, name, base, nil)
}

// RenameAppObserved is RenameApp with an observer on the result (it runs
// after the catalog row is renamed).
func (uc *UseCase) RenameAppObserved(ctx context.Context, userID, serverID, appID, name, base string, observe Observer) (string, error) {
	if base == "" {
		if err := uc.requireBase(ctx, serverID, appID); err != nil {
			return "", err
		}
	}
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppRename,
		Payload: command.RenameAppRequest{AppID: appID, Name: name, Base: base},
		OnResult: func(res port.CommandResult) {
			if !res.Success {
				return
			}
			err := uc.changeLists(serverID, func(ctx context.Context) error { return uc.repo.RenameApp(ctx, serverID, appID, name) })
			if err != nil {
				uc.log.Error("RenameApp: update row", "error", err, "app_id", appID)
			}
		},
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// GetApp dispatches an app.get to the agent (its filesystem holds the config).
// The result is delivered over SSE, correlated by request id.
func (uc *UseCase) GetApp(ctx context.Context, userID, serverID, appID string) (string, error) {
	return uc.GetAppObserved(ctx, userID, serverID, appID, nil)
}

// GetAppObserved is GetApp with an observer on the result.
func (uc *UseCase) GetAppObserved(ctx context.Context, userID, serverID, appID string, observe Observer) (string, error) {
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppGet,
		Payload: command.GetAppRequest{AppID: appID},
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// GetRevisions dispatches an app.revisions to the agent: the app's git
// history, newest first. The result is delivered over SSE.
func (uc *UseCase) GetRevisions(ctx context.Context, userID, serverID, appID string) (string, error) {
	return uc.GetRevisionsObserved(ctx, userID, serverID, appID, nil)
}

// GetRevisionsObserved is GetRevisions with an observer on the result.
func (uc *UseCase) GetRevisionsObserved(ctx context.Context, userID, serverID, appID string, observe Observer) (string, error) {
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppRevisions,
		Payload: command.GetRevisionsRequest{AppID: appID},
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// RollbackApp dispatches an app.rollback: the agent restores the given commit
// as a new revision and redeploys. The result is delivered over SSE. On
// success the restored config is re-fetched so the domain index follows the
// rollback. An app a live template instance manages is refused.
func (uc *UseCase) RollbackApp(ctx context.Context, userID, serverID, appID, hash string) (string, error) {
	return uc.RollbackAppObserved(ctx, userID, serverID, appID, hash, nil)
}

// RollbackAppObserved is RollbackApp with an observer on the result (it runs
// once the follow-up app.get is dispatched, before its result).
func (uc *UseCase) RollbackAppObserved(ctx context.Context, userID, serverID, appID, hash string, observe Observer) (string, error) {
	if err := uc.requireUnmanaged(ctx, serverID, appID); err != nil {
		return "", err
	}
	// Any tunnel hostname may be gone in the restored revision.
	if uc.tunnels != nil {
		if err := uc.tunnels.EndGraceTunnel(ctx, serverID, appID, nil, time.Time{}); err != nil {
			return "", err
		}
	}
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppRollback,
		Payload: command.RollbackAppRequest{AppID: appID, Hash: hash},
		OnResult: func(res port.CommandResult) {
			if !res.Success || uc.domains == nil {
				return
			}
			_, err := uc.dispatcher.Dispatch(context.Background(), port.DispatchInput{
				AgentID: serverID,
				UserID:  userID,
				Type:    command.TypeAppGet,
				Payload: command.GetAppRequest{AppID: appID},
				OnResult: func(got port.CommandResult) {
					if !got.Success || len(got.Payload) == 0 {
						return
					}
					var resp command.GetAppResponse
					if err := json.Unmarshal(got.Payload, &resp); err != nil {
						uc.log.Error("RollbackApp: decode app.get", "error", err)
						return
					}
					ing, err := model.ParseIngress(resp.App.Config)
					if err != nil {
						uc.log.Error("RollbackApp: parse restored config", "error", err)
						return
					}
					if ing == nil {
						return
					}
					err = uc.changeLists(serverID, func(ctx context.Context) error { return uc.domains.ReplaceForApp(ctx, appID, serverID, ing) })
					if err != nil {
						uc.log.Error("RollbackApp: update domain index", "error", err, "app_id", appID)
					}
				},
			})
			if err != nil {
				uc.log.Error("RollbackApp: dispatch app.get", "error", err)
			}
		},
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// GetImageTags dispatches an image.tags to the agent, which queries the
// registry with its own docker credentials. The tag list returns over SSE.
func (uc *UseCase) GetImageTags(ctx context.Context, userID, serverID, image string) (string, error) {
	return uc.GetImageTagsObserved(ctx, userID, serverID, image, nil)
}

// GetImageTagsObserved is GetImageTags with an observer on the result.
func (uc *UseCase) GetImageTagsObserved(ctx context.Context, userID, serverID, image string, observe Observer) (string, error) {
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeImageTags,
		Payload: command.ImageTagsRequest{Image: image},
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// GetLogs dispatches an app.logs to the agent. The log entries return over SSE.
func (uc *UseCase) GetLogs(ctx context.Context, userID, serverID, appID string, since int64, tail int32) (string, error) {
	return uc.GetLogsObserved(ctx, userID, serverID, appID, since, tail, nil)
}

// GetLogsObserved is GetLogs with an observer on the result.
func (uc *UseCase) GetLogsObserved(ctx context.Context, userID, serverID, appID string, since int64, tail int32, observe Observer) (string, error) {
	return uc.GetServiceLogsObserved(ctx, userID, serverID, appID, "", since, tail, observe)
}

// GetServiceLogsObserved is GetLogsObserved for one compose service
// (service "" is every service). An agent that read only the service's
// lines echoes it in the result's service; an older one answers every
// service's lines without it.
func (uc *UseCase) GetServiceLogsObserved(ctx context.Context, userID, serverID, appID, service string, since int64, tail int32, observe Observer) (string, error) {
	req := command.GetLogsRequest{AppID: appID, Since: since, Tail: tail, Service: service}
	if err := req.Validate(); err != nil {
		return "", model.Rejected(err.Error())
	}
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppLogs,
		Payload: req,
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// DomainCheck answers GET /api/v1/domains/check: the apps on the server
// already claiming the hostname, and the registration covering it (nil when
// none does).
type DomainCheck struct {
	Claims       []model.DomainClaim
	Registration *model.RegisteredDomain
}

// ValidateCheckDomain is the syntax check of GET /api/v1/domains/check's
// hostname (the ingress rule), wrapped in ErrIngressInvalid. The handler
// runs it before any DB query.
func ValidateCheckDomain(domain string) error {
	probe := model.Ingress{Domains: []model.IngressDomain{{Domain: domain, UpstreamPort: 1}}}
	if err := probe.Validate(); err != nil {
		return fmt.Errorf("%w: %v", model.ErrIngressInvalid, err)
	}
	return nil
}

// CheckDomain reports whether a hostname (already validated with
// ValidateCheckDomain) is free and covered on serverID — the live-typing
// check behind GET /api/v1/domains/check. A hostname is unique per server
// only.
func (uc *UseCase) CheckDomain(ctx context.Context, serverID, domain, excludeAppID string) (DomainCheck, error) {
	var out DomainCheck
	if uc.serverDomains != nil {
		regs, err := uc.serverDomains.ListForServer(ctx, serverID)
		if err != nil {
			return DomainCheck{}, err
		}
		if win, ok := model.Winning(regs, domain); ok {
			out.Registration = &win
		}
	}
	if uc.domains != nil {
		claims, err := uc.domains.FindClaims(ctx, serverID, []string{domain}, excludeAppID)
		if err != nil {
			return DomainCheck{}, err
		}
		out.Claims = claims
	}
	return out, nil
}

// requireCovered refuses an ingress hostname (tunnel hostnames are not the
// ingress's) no domain registered on serverID covers (the agent drops
// uncovered hosts again in BuildConfig).
// Hostnames appID already holds are grandfathered: the registration index
// may still be empty right after an upgrade until the agent's first
// domain.list, and domain.delete is refused while an app uses a covered
// hostname. They are looked up only once a host turns out uncovered.
func (uc *UseCase) requireCovered(ctx context.Context, serverID, appID string, ing *model.Ingress) error {
	if uc.serverDomains == nil {
		return nil
	}
	regs, err := uc.serverDomains.ListForServer(ctx, serverID)
	if err != nil {
		uc.log.Error("SaveApp: list registered domains", "error", err, "server_id", serverID)
		return err
	}
	var held map[string]bool
	for _, host := range ing.ProxyDomainNames() {
		if _, ok := model.Winning(regs, host); ok {
			continue
		}
		if held == nil {
			if held, err = uc.heldHostnames(ctx, serverID, appID); err != nil {
				uc.log.Error("SaveApp: list held hostnames", "error", err, "app_id", appID)
				return err
			}
		}
		if !held[host] {
			return model.NotCoveredError(host)
		}
	}
	return nil
}

// heldHostnames is the set of ingress hostnames appID holds on serverID per
// the app_domains index (empty for a new app or without the index). A
// hostname held through a tunnel was never covered, so it is not one.
func (uc *UseCase) heldHostnames(ctx context.Context, serverID, appID string) (map[string]bool, error) {
	held := map[string]bool{}
	if uc.domains == nil {
		return held, nil
	}
	apps, err := uc.domains.ListForServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	for _, h := range apps[appID] {
		if h.Via != model.ViaCloudflare {
			held[h.Domain] = true
		}
	}
	return held, nil
}

// Observer is a caller's extra hook on a dispatched command's result: it
// runs after the usecase's own result handling (the DB is updated by
// then). It must not block.
type Observer func(port.CommandResult)

// ObservedResultTTL is how long the dispatcher keeps the result of a command
// that has an observer: its caller may hold the request for the handler's
// wait bound (10 minutes) and the observer must still run after it, while the
// dispatcher's default (10 minutes) would drop a late result unseen. It is
// the wait bound plus 5 minutes of slack.
const ObservedResultTTL = 15 * time.Minute

// CheckedSave is an app.save that passed every save-app check, ready to
// dispatch.
type CheckedSave struct {
	serverID string
	app      model.App
	req      command.SaveAppRequest
	ing      *model.Ingress
	newID    bool // a create under an id assigned here, not one its form chose
	// claimedAt is just before its tunnel hostnames were claimed: a claim
	// from then on is its own or a later save's.
	claimedAt time.Time
}

// AppID is the id the save addresses (assigned when the app was new).
func (s CheckedSave) AppID() string { return s.app.ID }

// SaveApp dispatches an app.save command to the server's agent and returns
// the request id immediately. This call does not block. It is an upsert:
// an empty app.ID means create (under check.NewAppID or an id assigned
// here), a present one means edit, which check must base on a read of the app
// (ErrReloadPage). payload carries the app's config blob plus its files and
// variables (secrets pre-encrypted by the browser); app is the catalog record
// persisted to the DB on success. When the agent confirms the save, the
// OnResult hook persists the app and the result is delivered to the user
// over SSE. An app a live template instance manages is refused: it changes
// through its instance (the instance routes use CheckSave and DispatchSave).
func (uc *UseCase) SaveApp(ctx context.Context, userID, serverID string, app model.App, payload command.AppPayload, draft bool, check SaveCheck) (string, error) {
	return uc.SaveAppObserved(ctx, userID, serverID, app, payload, draft, check, nil)
}

// SaveAppObserved is SaveApp with an observer on the result (it runs after
// the catalog record is persisted).
func (uc *UseCase) SaveAppObserved(ctx context.Context, userID, serverID string, app model.App, payload command.AppPayload, draft bool, check SaveCheck, observe Observer) (string, error) {
	_, requestID, err := uc.SaveAppAssigned(ctx, userID, serverID, app, payload, draft, check, observe)
	return requestID, err
}

// SaveAppAssigned is SaveAppObserved that also returns the id the save
// addresses: app.ID, or the one assigned to a new app. A caller that
// retries a failed create passes it back, so the retry changes the app the
// agent may already hold instead of creating another. It is "" only when
// the save was refused before the id was assigned.
func (uc *UseCase) SaveAppAssigned(ctx context.Context, userID, serverID string, app model.App, payload command.AppPayload, draft bool, check SaveCheck, observe Observer) (appID, requestID string, err error) {
	return uc.SaveAppGated(ctx, userID, serverID, app, payload, draft, check, observe, nil)
}

// SaveAppGated is SaveAppAssigned with gate, when set, run after every check
// passed and the tunnel hostnames were claimed, right before the save is
// dispatched: its error refuses the save (nothing is sent, appID is ""). A
// caller whose save carries something to be sent at most once marks it sent
// there.
func (uc *UseCase) SaveAppGated(ctx context.Context, userID, serverID string, app model.App, payload command.AppPayload, draft bool,
	check SaveCheck, observe Observer, gate func(context.Context) error) (appID, requestID string, err error) {
	if err := uc.requireUnmanaged(ctx, serverID, cmp.Or(app.ID, check.NewAppID)); err != nil {
		return "", "", err
	}
	checked, err := uc.CheckSave(ctx, serverID, app, payload, draft, check)
	if err != nil {
		return "", "", err
	}
	if err := uc.claimTunnel(ctx, &checked); err != nil {
		return "", "", err
	}
	if gate != nil {
		if err := gate(ctx); err != nil {
			uc.endCreateGrace(checked)
			return "", "", err
		}
	}
	requestID, err = uc.sendSave(ctx, userID, checked, observe)
	return checked.AppID(), requestID, err
}

// requireUnmanaged refuses an app a live template instance manages
// (model.ManagedByTemplate, a conflict).
func (uc *UseCase) requireUnmanaged(ctx context.Context, serverID, appID string) error {
	if uc.instances == nil || appID == "" {
		return nil
	}
	name, ok, err := uc.instances.LiveInstanceForApp(ctx, serverID, appID)
	if err != nil {
		uc.log.Error("look up the app's template instance", "error", err, "app_id", appID)
		return err
	}
	if ok {
		return model.ManagedByTemplate(name)
	}
	return nil
}

// CheckSave runs save-app's checks (reserved variables, ingress syntax,
// domain coverage and claims, storage and backup references) without
// dispatching anything: a template instance claims its key only once its
// rendered app passes them. An empty app.ID gets check.NewAppID or a new id.
// A server that left the cloud is refused first.
func (uc *UseCase) CheckSave(ctx context.Context, serverID string, app model.App, payload command.AppPayload, draft bool, check SaveCheck) (CheckedSave, error) {
	if err := uc.RequireConnected(ctx, serverID); err != nil {
		return CheckedSave{}, err
	}
	// A new app gets its id here, used both on the wire (the agent keys its
	// on-disk storage by app id) and on the persisted catalog record.
	create := app.ID == ""
	appID, isNew, err := uc.saveTarget(ctx, serverID, app.ID, check)
	if err != nil {
		return CheckedSave{}, err
	}
	app.ID, payload.AppID = appID, appID
	if len(payload.Config) == 0 {
		// Fall back to the catalog record as the config blob when the caller
		// didn't supply a richer config (keeps older callers working).
		cfgBytes, _ := json.Marshal(app)
		payload.Config = cfgBytes
	}

	// The agent runs the same Validate; here a reserved variable name is a
	// synchronous 400 instead of an async failure.
	req := command.SaveAppRequest{App: payload, Draft: draft, Unchecked: check.Unchecked}
	if !check.Unchecked {
		req.Base, req.SaveID, req.After, req.Create = check.Base, check.SaveID, check.After, create
	}
	if err := req.Validate(); err != nil {
		return CheckedSave{}, err
	}
	if !create && !check.Unchecked && check.Base == "" && len(check.After) == 0 {
		if err := uc.requireBase(ctx, serverID, app.ID); err != nil {
			return CheckedSave{}, err
		}
	}

	// The compose files in the request, parsed once: their x-winterflow
	// block, the declared variables' values, the pins and the ingress
	// targets are checked here. A git-sourced app's compose file is
	// upstream: the agent checks it at save and deploy.
	var spec *xwinterflow.Spec
	var contents [][]byte
	if payload.Source == nil {
		contents = payloadCompose(payload)
		s, err := xwinterflow.Parse(xwinterflow.ModeApp, contents...)
		if err != nil {
			return CheckedSave{}, err
		}
		spec = &s
	}
	if err := checkDeclared(spec, payload, draft); err != nil {
		return CheckedSave{}, err
	}
	if spec != nil && len(spec.Commands) > 0 && uc.features != nil {
		if err := uc.requireFeature(ctx, serverID, command.FeatureExec); err != nil {
			return CheckedSave{}, err
		}
		// An agent without exec_env refuses a command's env and a
		// parameter's secret key (its parser knows neither), less clearly
		// than this.
		if slices.ContainsFunc(spec.Commands, xwinterflow.DeclaredCommand.NeedsEnvFeature) {
			if err := uc.requireFeature(ctx, serverID, command.FeatureExecEnv); err != nil {
				return CheckedSave{}, err
			}
		}
	}

	// Ingress rides the config blob. Parse + validate + conflict-check here so
	// a bad config is a synchronous 400, not an async agent failure. ing==nil
	// (no "ingress" key) means the feature is untouched: skip everything.
	ing, err := model.ParseIngress(payload.Config)
	if err != nil {
		return CheckedSave{}, fmt.Errorf("%w: %v", model.ErrIngressInvalid, err)
	}
	if ing != nil {
		if err := ing.Validate(); err != nil {
			return CheckedSave{}, fmt.Errorf("%w: %v", model.ErrIngressInvalid, err)
		}
		if spec != nil {
			if err := spec.CheckTargets(ing); err != nil {
				return CheckedSave{}, err
			}
		}
		if hosts := ing.TunnelDomainNames(); len(hosts) > 0 {
			if uc.tunnels == nil {
				return CheckedSave{}, errNoTunnels
			}
			if err := uc.tunnels.CheckTunnel(ctx, serverID, app.ID, hosts); err != nil {
				return CheckedSave{}, err
			}
		}
		if err := uc.requireCovered(ctx, serverID, app.ID, ing); err != nil {
			return CheckedSave{}, err
		}
		if uc.domains != nil {
			claims, err := uc.domains.FindClaims(ctx, serverID, ing.DomainNames(), app.ID)
			if err != nil {
				uc.log.Error("SaveApp: find domain claims", "error", err, "app_id", app.ID)
				return CheckedSave{}, err
			}
			if len(claims) > 0 {
				var parts []string
				for _, c := range claims {
					parts = append(parts, fmt.Sprintf("%s is already used by app %q on this server", c.Domain, c.AppName))
				}
				return CheckedSave{}, fmt.Errorf("%w: %s", model.ErrDomainTaken, strings.Join(parts, "; "))
			}
		}
	}

	if err := uc.requireStorageRefs(ctx, serverID, payload, spec, contents, isNew); err != nil {
		return CheckedSave{}, err
	}
	return CheckedSave{serverID: serverID, app: app, req: req, ing: ing, newID: isNew && check.NewAppID == ""}, nil
}

// errNoTunnels refuses a tunnel hostname where nothing can publish it.
var errNoTunnels = model.Rejected("Publishing through a Cloudflare tunnel is not available on this Winterflow. " +
	"Publish the address through the server's ingress instead.")

// tunnelHosts are all the tunnel hostnames the app has once it is saved. A
// save without an ingress has none: the agent replaces the app's whole
// configuration.
func (s CheckedSave) tunnelHosts() []string {
	if s.ing == nil {
		return nil
	}
	return s.ing.TunnelDomainNames()
}

// claimTunnel claims the save's tunnel hostnames before it is sent. The ones
// it leaves out stay as they are until it went through (endLeftOutGrace).
func (uc *UseCase) claimTunnel(ctx context.Context, s *CheckedSave) error {
	s.claimedAt = time.Now()
	hosts := s.tunnelHosts()
	if uc.tunnels == nil || len(hosts) == 0 {
		return nil // without tunnels CheckSave let no hostname through
	}
	return uc.tunnels.ClaimTunnel(ctx, s.serverID, s.app.ID, hosts)
}

// endLeftOutGrace ends the grace of the tunnel hostnames a save that went
// through left out, so its server's next report removes them. One a later
// save claimed meanwhile keeps its grace: the answer may be late. If it
// can't, the grace runs out by itself.
func (uc *UseCase) endLeftOutGrace(s CheckedSave) {
	uc.endGrace(s, s.tunnelHosts(), s.claimedAt)
}

// endGrace ends the grace of the app's tunnel claims not in keep and made
// before before (the zero time: whenever), whatever became of the request.
func (uc *UseCase) endGrace(s CheckedSave, keep []string, before time.Time) {
	if uc.tunnels == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := uc.tunnels.EndGraceTunnel(ctx, s.serverID, s.app.ID, keep, before); err != nil {
		uc.log.Error("SaveApp: give up tunnel hostnames", "error", err, "app_id", s.app.ID)
	}
}

// DispatchSave claims a checked save's tunnel hostnames and dispatches it;
// nothing is sent when a claim fails. See sendSave.
func (uc *UseCase) DispatchSave(ctx context.Context, userID string, s CheckedSave, observe Observer) (string, error) {
	if err := uc.claimTunnel(ctx, &s); err != nil {
		return "", err
	}
	return uc.sendSave(ctx, userID, s, observe)
}

// sendSave dispatches a save whose claims are made. On the agent's
// confirmation the catalog record and the domain index are updated, then
// observe (if any) runs.
func (uc *UseCase) sendSave(ctx context.Context, userID string, s CheckedSave, observe Observer) (string, error) {
	serverID, app, ing := s.serverID, s.app, s.ing
	in := port.DispatchInput{
		AgentID: serverID,
		UserID:  userID,
		Type:    command.TypeAppSave,
		Payload: s.req,
		OnResult: func(res port.CommandResult) {
			if !res.Success {
				uc.createFailed(s, res)
				return
			}
			uc.endLeftOutGrace(s)
			var saved command.SaveAppResponse
			if len(res.Payload) > 0 {
				if err := json.Unmarshal(res.Payload, &saved); err != nil {
					uc.log.Error("SaveApp: decode result", "error", err)
					return
				}
			}
			persisted := app
			persisted.ServerID = serverID
			if saved.AppID != "" {
				persisted.ID = saved.AppID
			}
			err := uc.changeLists(serverID, func(ctx context.Context) error {
				// Each is a transaction of its own (a savepoint here), so
				// one that fails does not undo the other.
				if err := uc.repo.SaveApp(ctx, persisted); err != nil {
					uc.log.Error("SaveApp: persist", "error", err, "app_id", persisted.ID)
				}
				if uc.domains != nil && ing != nil {
					if err := uc.domains.ReplaceForApp(ctx, persisted.ID, serverID, ing); err != nil {
						// Index only: reconcile heals it on the next apps.list.
						uc.log.Error("SaveApp: update domain index", "error", err, "app_id", persisted.ID)
					}
				}
				return nil
			})
			if err != nil {
				uc.log.Error("SaveApp: store", "error", err, "app_id", persisted.ID)
			}
		},
	}
	Observe(&in, observe)
	requestID, err := uc.dispatcher.Dispatch(ctx, in)
	if err != nil {
		uc.endCreateGrace(s) // no result will come
	}
	return requestID, err
}

// createFailed ends the grace of a new app's tunnel claims once its agent
// said the save failed. They are not dropped here: an app that was saved and
// only failed to start keeps them, since its server's next report names it.
func (uc *UseCase) createFailed(s CheckedSave, res port.CommandResult) {
	if res.Error != bus.ErrDeliveryFailed {
		uc.endCreateGrace(s)
	}
}

// endCreateGrace ends the grace of a new app's tunnel claims when its create
// failed or was never sent, its own included, so without a limit. The next
// try may be another app (an older form, an MCP client), which the claims
// would keep off its own address. Nothing to do for an edit, nor for a create
// under an id its form chose: that one is sent again under the same id, and
// an earlier try whose answer was lost may still need the claims. The
// server's next report still keeps the claims of an app that is there after
// all.
func (uc *UseCase) endCreateGrace(s CheckedSave) {
	if s.newID && len(s.tunnelHosts()) > 0 {
		uc.endGrace(s, nil, time.Time{})
	}
}

// Observe hooks observe, when set, onto in: it runs after in's own
// OnResult (even one that returned early), and the result is awaited for
// ObservedResultTTL. It is for a caller that dispatches a command no
// usecase method covers (the docker resource lists).
func Observe(in *port.DispatchInput, observe Observer) {
	if observe == nil {
		return
	}
	in.Wait = ObservedResultTTL
	own := in.OnResult
	if own == nil {
		in.OnResult = observe
		return
	}
	in.OnResult = func(res port.CommandResult) {
		defer observe(res)
		own(res)
	}
}
