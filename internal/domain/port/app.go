package port

import (
	"context"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// AppRepository is the DB-backed catalog of apps (info, not live status). The
// agent's filesystem is the source of truth; the DB is a reconciled cache
// (see SyncApps + the apps.list command).
type AppRepository interface {
	GetApps(ctx context.Context, serverID string) ([]model.App, error)
	GetApp(ctx context.Context, appID string) (model.App, error)
	// AppServer returns the server that has the app, a hidden one (see
	// SyncApps) included: for a check that must hold while it may come back.
	AppServer(ctx context.Context, appID string) (string, error)
	// SaveApp upserts the catalog record (create and edit share one path);
	// nothing when the app is another server's.
	SaveApp(ctx context.Context, app model.App) error
	// DeleteApp removes the app's row on serverID with its monitoring,
	// alert and run history rows; nothing when the server has no such app.
	DeleteApp(ctx context.Context, serverID, appID string) error
	// RenameApp renames serverID's app; nothing when it has no such app.
	RenameApp(ctx context.Context, serverID, appID, name string) error
	// SyncApps makes the DB mirror the agent's reported apps for a server:
	// upsert those present and hide those absent with their history, which
	// are removed once absent for 30 days. A hidden app is in no reader's
	// answer, and comes back when it is reported or saved again. keep are
	// the apps the agent has but could not read: their rows stay as they
	// are and are never hidden; one the DB does not know is not made.
	SyncApps(ctx context.Context, serverID string, apps []model.App, keep []string) error
}

// AppDomainRepository is the DB-backed ingress index: one row per hostname an app
// claims. The repository reconciles app config blobs via ReplaceForApp or
// ReplaceForServer; external APIs query for domain conflicts via FindClaims.
type AppDomainRepository interface {
	// FindClaims returns rows on serverID holding any of the given domains,
	// excluding the app being saved (its own claims are not conflicts). A
	// hostname is unique per server, so other servers' claims never count.
	// Claims carry the app name for the error message.
	FindClaims(ctx context.Context, serverID string, domains []string, excludeAppID string) ([]model.DomainClaim, error)
	// ReplaceForApp makes the index mirror the app's ingress: delete the
	// app's rows on serverID, insert the new set, one transaction. nil ingress = no-op
	// (old clients); empty ingress = rows removed.
	ReplaceForApp(ctx context.Context, appID, serverID string, ing *model.Ingress) error
	// DeleteForApp drops the app's rows on serverID.
	DeleteForApp(ctx context.Context, serverID, appID string) error
	// ReplaceForServer rebuilds the whole server's rows from a reconciled app
	// list (apps carry .Ingress parsed from their config blobs). The apps in
	// keep could not be read: they keep the hostnames they have, also when a
	// listed app claims one.
	ReplaceForServer(ctx context.Context, serverID string, apps []model.App, keep []string) error
	// ListForServer returns display rows grouped by app id, each with how the
	// hostname is reached (Via).
	ListForServer(ctx context.Context, serverID string) (map[string][]model.AppDomainInfo, error)
}

// ServerDomainRepository is the DB-backed index of each server's domain
// registrations (the agent's domains/ dir is the source of truth): what
// save-app checks ingress hostnames against.
type ServerDomainRepository interface {
	// ListForServer returns the server's registrations sorted by name.
	ListForServer(ctx context.Context, serverID string) ([]model.RegisteredDomain, error)
	// Upsert records a registration the agent confirmed creating.
	Upsert(ctx context.Context, serverID string, d model.RegisteredDomain) error
	// Delete drops a registration the agent confirmed deleting.
	Delete(ctx context.Context, serverID, name string) error
	// ReplaceForServer makes the index mirror a domain.list answer; an
	// unchanged answer writes nothing. The registrations in keep could not
	// be read: their rows stay as they are.
	ReplaceForServer(ctx context.Context, serverID string, ds []model.RegisteredDomain, keep []string) error
}

// ServerStorageRepository is the DB-backed index of each server's storages
// (the agent's storages/ dir is the source of truth): name, type and
// location, never a secret. Save-app checks WF_STORAGE_ references
// against it.
type ServerStorageRepository interface {
	// ListForServer returns the server's storages sorted by name.
	ListForServer(ctx context.Context, serverID string) ([]model.StorageSummary, error)
	// Upsert records a storage the agent confirmed saving.
	Upsert(ctx context.Context, serverID string, s model.StorageSummary) error
	// Delete drops a storage the agent confirmed deleting.
	Delete(ctx context.Context, serverID, name string) error
	// ReplaceForServer makes the index mirror a storage.list answer; an
	// unchanged answer writes nothing. The storages in keep could not be
	// read: their rows stay as they are.
	ReplaceForServer(ctx context.Context, serverID string, ss []model.StorageSummary, keep []string) error
}

// Lists are a server's app, domain and storage lists as its agent answered
// them, all from one revision.
type Lists struct {
	Rev      command.IndexRev
	Apps     []model.App
	Domains  []model.RegisteredDomain
	Storages []model.StorageSummary
	// The ids of the apps and the names of the domains and storages that are
	// there but could not be read: their rows stay as they are.
	KeepApps, KeepDomains, KeepStorages []string
}

// ListsApplied is what ServerIndexRepository.Apply did.
type ListsApplied struct {
	// Stored is false when the lists were refused; the rest is unset then.
	Stored bool
	// Changed: a stored list reads differently now.
	Changed bool
	// Prev is the revision before (see Rev).
	Prev *command.IndexRev
}

// ServerIndexRepository stores a server's lists together with the revision
// they came from, so that an older one never replaces a newer one, whichever
// API process read it.
type ServerIndexRepository interface {
	// Rev is the revision the stored lists came from. Nil: unknown, since
	// none was stored yet or the lists were changed since (Forget).
	Rev(ctx context.Context, serverID string) (*command.IndexRev, error)
	// Apply replaces the app, app-domain, domain and storage lists and the
	// revision in one transaction that first locks the server's row. Lists
	// from before the stored revision, or of a server that is gone, change
	// nothing.
	Apply(ctx context.Context, serverID string, l Lists) (ListsApplied, error)
	// Forget marks the stored lists to be read again; the revision stays, so
	// older lists are still refused. It comes first in the transaction that
	// changes one of them, since it locks the server's row like Apply.
	Forget(ctx context.Context, serverID string) error
}

// ServerLists follows the agents' lists for the usecases that change them or
// ask an agent for one.
type ServerLists interface {
	// Refresh takes the revision an agent's list answer carried, whose own
	// reader stores nothing. The three lists are read if the stored ones are
	// older; with always, in any case. It does not block.
	Refresh(serverID string, rev command.IndexRev, always bool)
	// Change runs fn, which writes to the stored lists after the agent
	// confirmed a change, in a transaction that marks them to be read again
	// (an answer can be handled after a newer list was stored), then has
	// them read. fn's queries must use the ctx it is given, which ends after
	// 10 s. They start once this process's own reads no longer hold the
	// change up; waiting for another process's write still counts.
	Change(ctx context.Context, serverID string, fn func(ctx context.Context) error) error
}

// IngressManager owns the embedded reverse proxy. Implementations must be
// safe for concurrent use and must never let an ingress failure propagate as
// a command failure.
type IngressManager interface {
	// Reload rebuilds the merged config from the apps on disk and hot-swaps
	// it. Returned strings are warnings for the triggering command's
	// response; a load failure keeps the previous config serving.
	Reload(ctx context.Context) []string
	// Enabled reports whether the proxy runs now.
	Enabled() bool
	// ListDomains reports the domain registrations with the apps using
	// each; it works with ingress disabled.
	ListDomains(ctx context.Context) ([]command.Domain, error)
	// ListDomainsPartial also names the registrations that could not be
	// read.
	ListDomainsPartial(ctx context.Context) (doms []command.Domain, unreadable []string, err error)
	// CreateDomain registers or replaces a name (certificate mode: the
	// ECIES-encrypted key is decrypted and the pair checked first).
	CreateDomain(ctx context.Context, in command.CreateDomainRequest) (command.Domain, error)
	// DeleteDomain removes a registration unless an app has a hostname
	// only that registration covers.
	DeleteDomain(ctx context.Context, name string) error
}
