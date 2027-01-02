// Package server implements port.ServerRepository: claimed servers, their
// capabilities and features, pending registrations and certificates.
package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/dto"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/repository/cloudflare"
	"winterflow/internal/infra/db/repository/serversettings"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
	"winterflow/internal/infra/db/types"
	"winterflow/pkg/logger"

	"github.com/google/uuid"
)

type (
	serverRow          = sqlitegen.Server
	capabilityRow      = sqlitegen.ListCapabilitiesByUserRow
	featureRow         = sqlitegen.ServerFeature
	settingsRow        = sqlitegen.ListServerSettingsByUserRow
	registrationRow    = sqlitegen.ServerRegistration
	ownsParams         = sqlitegen.UserOwnsServerParams
	inOrgParams        = sqlitegen.ServerInOrganizationParams
	insertServerParams = sqlitegen.InsertServerParams
	touchParams        = sqlitegen.TouchServerLastSeenParams
	renameParams       = sqlitegen.RenameServerParams
	capabilityParams   = sqlitegen.UpsertCapabilityParams
	featureParams      = sqlitegen.UpsertFeatureParams
	getCapParams       = sqlitegen.GetCapabilityParams
	getFeatureParams   = sqlitegen.GetServerFeatureParams
	registrationParams = sqlitegen.InsertRegistrationParams
	certificateParams  = sqlitegen.InsertCertificateParams
	hubCountRow        = sqlitegen.CountServersByHubRow
	setHubParams       = sqlitegen.SetServerHubParams
	hubRow             = sqlitegen.GetServerHubRow
	disconnectParams   = sqlitegen.DisconnectServerParams
	loseRunsParams     = sqlitegen.LoseServerCommandRunsParams
	unlinkParams       = sqlitegen.UnlinkServerTemplateInstancesParams
)

type querier interface {
	ListServersByUser(ctx context.Context, db backend.DBTX, userID string) ([]serverRow, error)
	ListCapabilitiesByUser(ctx context.Context, db backend.DBTX, userID string) ([]capabilityRow, error)
	ListFeaturesByUser(ctx context.Context, db backend.DBTX, userID string) ([]featureRow, error)
	ListServerSettingsByUser(ctx context.Context, db backend.DBTX, userID string) ([]settingsRow, error)
	ListServerUserIDs(ctx context.Context, db backend.DBTX, serverID string) ([]string, error)
	ListOrgUserIDs(ctx context.Context, db backend.DBTX, orgID string) ([]string, error)
	UserOwnsServer(ctx context.Context, db backend.DBTX, p ownsParams) (bool, error)
	ServerInOrganization(ctx context.Context, db backend.DBTX, p inOrgParams) (bool, error)
	HasAnyServer(ctx context.Context, db backend.DBTX) (bool, error)
	GetFirstServerID(ctx context.Context, db backend.DBTX) (string, error)
	InsertServer(ctx context.Context, db backend.DBTX, p insertServerParams) error
	TouchServerLastSeen(ctx context.Context, db backend.DBTX, p touchParams) error
	UpsertCapability(ctx context.Context, db backend.DBTX, p capabilityParams) error
	UpsertFeature(ctx context.Context, db backend.DBTX, p featureParams) error
	RenameServer(ctx context.Context, db backend.DBTX, p renameParams) error
	GetCapability(ctx context.Context, db backend.DBTX, p getCapParams) (string, error)
	GetServerFeature(ctx context.Context, db backend.DBTX, p getFeatureParams) (bool, error)
	DisableServerFeatures(ctx context.Context, db backend.DBTX, serverID string) error
	DeleteServerProblems(ctx context.Context, db backend.DBTX, serverID string) (int64, error)
	LockServerForProblems(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	InsertRegistration(ctx context.Context, db backend.DBTX, p registrationParams) error
	DeleteRegistration(ctx context.Context, db backend.DBTX, serverID string) error
	DeleteAllRegistrations(ctx context.Context, db backend.DBTX) error
	GetRegistrationByCode(ctx context.Context, db backend.DBTX, code string) (registrationRow, error)
	GetLatestRegistrationCode(ctx context.Context, db backend.DBTX) (string, error)
	InsertCertificate(ctx context.Context, db backend.DBTX, p certificateParams) error
	GetServerHub(ctx context.Context, db backend.DBTX, serverID string) (hubRow, error)
	SetServerHub(ctx context.Context, db backend.DBTX, p setHubParams) (int64, error)
	GetActiveServerCertificate(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	GetServerLeaveCertificate(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	LockServerForDisconnect(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	DisconnectServer(ctx context.Context, db backend.DBTX, p disconnectParams) (int64, error)
	DeactivateServerCertificates(ctx context.Context, db backend.DBTX, serverID string) error
	DeleteServerAlertStates(ctx context.Context, db backend.DBTX, serverID string) error
	LoseServerCommandRuns(ctx context.Context, db backend.DBTX, p loseRunsParams) error
	UnlinkServerTemplateInstances(ctx context.Context, db backend.DBTX, p unlinkParams) error
	CountServersByHub(ctx context.Context, db backend.DBTX) ([]hubCountRow, error)
	DeleteServerRow(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	DeleteServerDomainRows(ctx context.Context, db backend.DBTX, serverID string) error
	DeleteServerEnrollments(ctx context.Context, db backend.DBTX, serverID string) error
}

// Repo is the servers repository.
type Repo struct {
	tx  *backend.TxManager
	q   querier
	log *logger.Logger
	// uuidIDs: server ids are uuid columns (Postgres).
	uuidIDs bool
	// claims marks a deleted or disconnected server's tunnel hostnames.
	claims *cloudflare.Repo
	// afterDisable, in tests, runs inside SaveCapabilities right after
	// its features were disabled.
	afterDisable func()
}

var _ port.ServerRepository = (*Repo)(nil)

// New builds the repository for driver (backend.SQLite or backend.Postgres).
func New(tx *backend.TxManager, driver string, log *logger.Logger) (*Repo, error) {
	claims, err := cloudflare.New(tx, driver, log)
	if err != nil {
		return nil, fmt.Errorf("server repository: %w", err)
	}
	switch driver {
	case backend.SQLite:
		return &Repo{tx: tx, q: sqliteQuerier{}, log: log, claims: claims}, nil
	case backend.Postgres:
		return &Repo{tx: tx, q: pgsqlQuerier{}, log: log, uuidIDs: true, claims: claims}, nil
	}
	return nil, fmt.Errorf("server repository: unknown database driver %q", driver)
}

// GetServers returns the servers owned by any organization the user belongs
// to, oldest first, with their capabilities (by name) and features. For an
// agent that knows the server settings, the ingress feature is whether its
// ingress runs, from the stored settings, once they hold that state.
func (r *Repo) GetServers(ctx context.Context, userID string) ([]model.Server, error) {
	db := r.tx.Querier(ctx)
	rows, err := r.q.ListServersByUser(ctx, db, userID)
	if err != nil {
		return nil, err
	}
	caps, err := r.q.ListCapabilitiesByUser(ctx, db, userID)
	if err != nil {
		return nil, err
	}
	feats, err := r.q.ListFeaturesByUser(ctx, db, userID)
	if err != nil {
		return nil, err
	}
	capsBy := map[string][]model.Capability{}
	for _, c := range caps {
		capsBy[c.ServerID] = append(capsBy[c.ServerID], model.Capability{Name: c.Name, Value: c.Value})
	}
	featsBy := map[string]map[string]bool{}
	for _, f := range feats {
		if featsBy[f.ServerID] == nil {
			featsBy[f.ServerID] = map[string]bool{}
		}
		featsBy[f.ServerID][f.Name] = f.IsEnabled
	}
	if err := r.ingressFromSettings(ctx, db, userID, featsBy); err != nil {
		return nil, err
	}
	out := make([]model.Server, 0, len(rows))
	for _, row := range rows {
		s := hydrate(row)
		// Both stay nil when the server has none (omitted from JSON).
		s.Capabilities = capsBy[row.ServerID]
		s.Features = featsBy[row.ServerID]
		out = append(out, s)
	}
	return out, nil
}

// ingressFromSettings sets featsBy's ingress to the stored running state
// for each server whose agent reports settings_server. The settings are
// read only when one does.
func (r *Repo) ingressFromSettings(ctx context.Context, db backend.DBTX, userID string, featsBy map[string]map[string]bool) error {
	wanted := false
	for _, f := range featsBy {
		wanted = wanted || f[command.FeatureSettingsServer]
	}
	if !wanted {
		return nil
	}
	rows, err := r.q.ListServerSettingsByUser(ctx, db, userID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		f := featsBy[row.ServerID]
		if !f[command.FeatureSettingsServer] {
			continue
		}
		if running, ok := serversettings.IngressRunning(row.Settings); ok {
			f[featureIngress] = running
		}
	}
	return nil
}

// featureIngress is the feature the domain pages and the app editor need.
const featureIngress = "ingress"

func hydrate(row serverRow) model.Server {
	s := model.Server{
		ID:             row.ServerID,
		OrganizationID: row.OrganizationID,
		Name:           row.Name,
		CreatedAt:      row.CreatedAt.Time(),
	}
	if row.LastSeen != nil {
		t := row.LastSeen.Time()
		s.LastSeenAt = &t
	}
	if row.DisconnectedAt != nil {
		t := row.DisconnectedAt.Time()
		s.DisconnectedAt = &t
	}
	return s
}

// RegisterServer replaces the server's pending registration atomically: the
// old row is deleted and the new one inserted in one transaction, so a failed
// insert keeps the previous registration. The PEM is stored base64-encoded.
func (r *Repo) RegisterServer(ctx context.Context, d dto.ServerRegistrationDTO) error {
	now := types.NewDateTime()
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		db := r.tx.Querier(ctx)
		if err := r.q.DeleteRegistration(ctx, db, d.ServerID); err != nil {
			return err
		}
		return r.q.InsertRegistration(ctx, db, registrationParams{
			ServerID:             d.ServerID,
			CertificateID:        d.CertificateID,
			Hostname:             d.Hostname,
			Code:                 d.Code,
			ExpiresAt:            types.DateTime(d.ExpiresAt),
			Certificate:          base64.StdEncoding.EncodeToString(d.Certificate),
			CertificateExpiresAt: types.DateTime(d.CertificateExpiresAt),
			CreatedAt:            now,
		})
	})
}

// GetOrgUserIDs returns the user ids of every member of the organization
// (ids only: no credentials are read).
func (r *Repo) GetOrgUserIDs(ctx context.Context, orgID string) ([]string, error) {
	return r.q.ListOrgUserIDs(ctx, r.tx.Querier(ctx), orgID)
}

// GetServerUserIDs returns the user ids of every member of the organization
// that owns the server. Unknown server: empty, no error.
func (r *Repo) GetServerUserIDs(ctx context.Context, serverID string) ([]string, error) {
	return r.q.ListServerUserIDs(ctx, r.tx.Querier(ctx), serverID)
}

// UserOwnsServer reports whether the server belongs to one of the user's
// organizations. Unknown server or non-member: false, no error.
func (r *Repo) UserOwnsServer(ctx context.Context, userID, serverID string) (bool, error) {
	return r.q.UserOwnsServer(ctx, r.tx.Querier(ctx), ownsParams{ServerID: serverID, UserID: userID})
}

// ServerInOrg reports whether the server belongs to orgID. Unknown server:
// false, no error.
func (r *Repo) ServerInOrg(ctx context.Context, serverID, orgID string) (bool, error) {
	return r.q.ServerInOrganization(ctx, r.tx.Querier(ctx), inOrgParams{ServerID: serverID, OrganizationID: orgID})
}

// HasAnyServer reports whether any server has been claimed.
func (r *Repo) HasAnyServer(ctx context.Context) (bool, error) {
	return r.q.HasAnyServer(ctx, r.tx.Querier(ctx))
}

// FirstServerID returns the id of the (single, in standalone) claimed
// server, if any.
func (r *Repo) FirstServerID(ctx context.Context) (string, bool, error) {
	id, err := r.q.GetFirstServerID(ctx, r.tx.Querier(ctx))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return id, true, nil
}

// TouchLastSeen records that a server reported in just now. No-op for an
// unclaimed server.
func (r *Repo) TouchLastSeen(ctx context.Context, serverID string) error {
	now := types.NewDateTime()
	return r.q.TouchServerLastSeen(ctx, r.tx.Querier(ctx), touchParams{LastSeen: &now, ServerID: serverID})
}

// SaveCapabilities upserts a server's capabilities and features in one
// transaction. features is the agent's whole report: a feature it no
// longer reports is disabled (nil disables every one). Without
// settings_server the server's settings problems are removed, without an
// event, after the feature rows changed: a reconcile locks the feature row
// first, so it either ends before and is cleaned up, or sees it off.
// removedProblems is whether any were removed. The server row is held
// first, as a server delete takes it first too, so the two never deadlock;
// a server that is gone or left the cloud is model.ErrNotFound and nothing
// is written.
func (r *Repo) SaveCapabilities(ctx context.Context, serverID string, capabilities map[string]string, features map[string]bool) (removedProblems bool, err error) {
	now := types.NewDateTime()
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		removedProblems = false
		db := r.tx.Querier(ctx)
		if _, err := r.q.LockServerForProblems(ctx, db, serverID); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("server %s: %w", serverID, model.ErrNotFound)
		} else if err != nil {
			return err
		}
		if err := r.q.DisableServerFeatures(ctx, db, serverID); err != nil {
			return err
		}
		if r.afterDisable != nil {
			r.afterDisable()
		}
		for name, value := range capabilities {
			if err := r.q.UpsertCapability(ctx, db, capabilityParams{ServerID: serverID, Name: name, Value: value, UpdatedAt: now}); err != nil {
				return err
			}
		}
		for name, enabled := range features {
			if err := r.q.UpsertFeature(ctx, db, featureParams{ServerID: serverID, Name: name, IsEnabled: enabled}); err != nil {
				return err
			}
		}
		if !features[command.FeatureSettingsServer] {
			n, err := r.q.DeleteServerProblems(ctx, db, serverID)
			if err != nil {
				return err
			}
			removedProblems = n > 0
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return removedProblems, nil
}

// SetPublicKey records the server's public key alone, without what else its
// agent reports.
func (r *Repo) SetPublicKey(ctx context.Context, serverID, key string) error {
	return r.q.UpsertCapability(ctx, r.tx.Querier(ctx), capabilityParams{ServerID: serverID, Name: "public_key", Value: key, UpdatedAt: types.NewDateTime()})
}

// RenameServer changes what the server is called.
func (r *Repo) RenameServer(ctx context.Context, serverID, name string) error {
	return r.q.RenameServer(ctx, r.tx.Querier(ctx), renameParams{Name: name, ServerID: serverID})
}

// GetCapability returns one capability value; ok is false when the server
// has none recorded under name.
func (r *Repo) GetCapability(ctx context.Context, serverID, name string) (string, bool, error) {
	v, err := r.q.GetCapability(ctx, r.tx.Querier(ctx), getCapParams{ServerID: serverID, Name: name})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return v, true, nil
}

// ServerHasFeature reports whether the server's agent reported the feature
// enabled in its latest capabilities (no row: false).
func (r *Repo) ServerHasFeature(ctx context.Context, serverID, name string) (bool, error) {
	v, err := r.q.GetServerFeature(ctx, r.tx.Querier(ctx), getFeatureParams{ServerID: serverID, Name: name})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return v, err
}

// ClearPendingRegistrations removes all unclaimed registrations.
func (r *Repo) ClearPendingRegistrations(ctx context.Context) error {
	return r.q.DeleteAllRegistrations(ctx, r.tx.Querier(ctx))
}

// ClaimServer consumes a pending registration by code and materializes the
// server and its active certificate, owned by the organization, in one
// transaction. The returned server has no capabilities yet, and its
// CreatedAt is the unrounded local time.Now() it was stored with.
func (r *Repo) ClaimServer(ctx context.Context, d dto.ClaimServerDTO) (model.Server, error) {
	reg, err := r.q.GetRegistrationByCode(ctx, r.tx.Querier(ctx), d.Code)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Server{}, model.ErrInvalidRegistrationCode
		}
		return model.Server{}, err
	}
	if reg.ExpiresAt.Time().Before(time.Now()) {
		return model.Server{}, model.ErrRegistrationCodeExpired
	}
	created := types.NewDateTime()
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		db := r.tx.Querier(ctx)
		if err := r.q.InsertServer(ctx, db, insertServerParams{
			ServerID:       reg.ServerID,
			OrganizationID: d.OrganizationID,
			Name:           reg.Hostname,
			CreatedAt:      created,
		}); err != nil {
			return err
		}
		if err := r.q.InsertCertificate(ctx, db, certificateParams{
			CertificateID: reg.CertificateID,
			ServerID:      reg.ServerID,
			Certificate:   reg.Certificate,
			IsActive:      true,
			ExpiresAt:     reg.CertificateExpiresAt,
			CreatedAt:     types.NewDateTime(),
		}); err != nil {
			return err
		}
		return r.q.DeleteRegistration(ctx, db, reg.ServerID)
	})
	if err != nil {
		return model.Server{}, err
	}
	return model.Server{
		ID:             reg.ServerID,
		OrganizationID: d.OrganizationID,
		Name:           reg.Hostname,
		CreatedAt:      created.Time(),
	}, nil
}

// PendingRegistrationCode returns the code of the newest unclaimed
// registration; ok is false when there is none.
func (r *Repo) PendingRegistrationCode(ctx context.Context) (string, bool, error) {
	code, err := r.q.GetLatestRegistrationCode(ctx, r.tx.Querier(ctx))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return code, true, nil
}

// ServerHub returns the hub the server is assigned to: "" when it has none,
// model.ErrNotFound when there is no such server and
// model.ErrServerDisconnected when it left the cloud.
func (r *Repo) ServerHub(ctx context.Context, serverID string) (string, error) {
	row, err := r.q.GetServerHub(ctx, r.tx.Querier(ctx), serverID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", model.ErrNotFound
		}
		return "", err
	}
	if row.DisconnectedAt != nil {
		return "", model.ErrServerDisconnected
	}
	if row.HubID == nil {
		return "", nil
	}
	return *row.HubID, nil
}

// SetServerHub moves the server to toHubID only while it is still on
// fromHubID ("" for none) and returns the hub it is on afterwards: toHubID,
// or the hub another mover put it on first. model.ErrNotFound when there is
// no such server, model.ErrServerDisconnected when it left the cloud.
func (r *Repo) SetServerHub(ctx context.Context, serverID, fromHubID, toHubID string) (string, error) {
	n, err := r.q.SetServerHub(ctx, r.tx.Querier(ctx), setHubParams{ToHub: &toHubID, ServerID: serverID, FromHub: &fromHubID})
	if err != nil {
		return "", err
	}
	if n == 1 {
		return toHubID, nil
	}
	return r.ServerHub(ctx, serverID)
}

// CountServersByHub returns how many servers each hub carries; servers
// without a hub, or that left the cloud, are not counted.
func (r *Repo) CountServersByHub(ctx context.Context) (map[string]int, error) {
	rows, err := r.q.CountServersByHub(ctx, r.tx.Querier(ctx))
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows))
	for _, row := range rows {
		if row.HubID != nil {
			out[*row.HubID] = int(row.Servers)
		}
	}
	return out, nil
}

// DeleteServer removes the server and everything that hangs off it in one
// transaction: foreign keys cascade most tables, the two without one
// (app_domains, agent_enrollments) are deleted explicitly. Its Cloudflare
// tunnel and hostnames stay, marked, for the worker to remove there; that
// comes after the row, whose delete locks the server and its apps, as an app's
// delete locks its app before the tunnel. What follows the row uses the id it
// held: serverID may spell it in another way. Unknown id: no-op.
func (r *Repo) DeleteServer(ctx context.Context, serverID string) error {
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		db := r.tx.Querier(ctx)
		id, err := r.q.DeleteServerRow(ctx, db, serverID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := r.q.DeleteServerDomainRows(ctx, db, id); err != nil {
			return err
		}
		if err := r.q.DeleteServerEnrollments(ctx, db, id); err != nil {
			return err
		}
		return r.claims.RemoveForServer(ctx, id)
	})
}

// ActiveServerCertificate returns the stored certificate of the server's
// newest active certificate (as written: a PEM, or a base64-encoded PEM for
// registrations made by the old flow); model.ErrNotFound when there is none.
func (r *Repo) ActiveServerCertificate(ctx context.Context, serverID string) (string, error) {
	c, err := r.q.GetActiveServerCertificate(ctx, r.tx.Querier(ctx), serverID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", model.ErrNotFound
		}
		return "", err
	}
	return c, nil
}

// LeaveCertificate returns the certificate a disconnect request of the
// server is checked against, as stored: the newest active one or, once the
// server left the cloud and none is active any more, its newest. The id
// comes from a caller nobody knows, so one that Postgres would refuse to
// compare names no server, like any unknown one: model.ErrNotFound.
func (r *Repo) LeaveCertificate(ctx context.Context, serverID string) (string, error) {
	if r.uuidIDs {
		if u, err := uuid.Parse(serverID); err != nil || u.String() != serverID {
			return "", model.ErrNotFound
		}
	}
	c, err := r.q.GetServerLeaveCertificate(ctx, r.tx.Querier(ctx), serverID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", model.ErrNotFound
	}
	return c, err
}

// leftRunError is the error of a run whose server left the cloud under it.
const leftRunError = "the server was disconnected from Winterflow cloud; the end of this run was not seen"

// DisconnectServer marks the server as having left the cloud, in one
// transaction with everything that would go on acting on it: its
// certificates are revoked, its firing alerts and open problems end without
// an event and its live command runs as lost (nothing would ever end them),
// its template instances become ordinary apps, and its Cloudflare tunnel and
// hostnames are marked for the worker to remove there, as a delete does. The
// server row is locked first, as by every other writer, and against the key
// shares a claim, a report, a sample, an alert and a run take, so none of them
// adds anything afterwards. Its history stays. first is false when the server
// had left before, whose time is kept.
func (r *Repo) DisconnectServer(ctx context.Context, serverID string) (first bool, err error) {
	now := types.NewDateTime()
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		db := r.tx.Querier(ctx)
		id, err := r.q.LockServerForDisconnect(ctx, db, serverID)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		n, err := r.q.DisconnectServer(ctx, db, disconnectParams{DisconnectedAt: &now, ServerID: id})
		if err != nil {
			return err
		}
		if first = n == 1; !first {
			return nil
		}
		if err := r.q.DeactivateServerCertificates(ctx, db, id); err != nil {
			return err
		}
		if err := r.q.DeleteServerAlertStates(ctx, db, id); err != nil {
			return err
		}
		if _, err := r.q.DeleteServerProblems(ctx, db, id); err != nil {
			return err
		}
		ended := now.Time().UnixMilli()
		if err := r.q.LoseServerCommandRuns(ctx, db, loseRunsParams{EndedAt: &ended, Error: leftRunError, ServerID: id}); err != nil {
			return err
		}
		if err := r.q.UnlinkServerTemplateInstances(ctx, db, unlinkParams{UpdatedAt: now, ServerID: id}); err != nil {
			return err
		}
		return r.claims.RemoveForServer(ctx, id)
	})
	if err != nil {
		return false, err
	}
	return first, nil
}
