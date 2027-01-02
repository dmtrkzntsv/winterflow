// Package template implements port.TemplateRepository over the templates,
// template_revisions and template_instances tables.
package template

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
	"winterflow/internal/infra/db/types"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

// Row and parameter types are SQLite's; pgsql.go converts Postgres's
// identically shaped ones.
type (
	templateRow    = sqlitegen.Template
	summaryRow     = sqlitegen.ListTemplatesRow
	nameRow        = sqlitegen.ListTemplateNamesRow
	revisionRow    = sqlitegen.TemplateRevision
	revisionInfo   = sqlitegen.ListTemplateRevisionsRow
	instanceRow    = sqlitegen.TemplateInstance
	insertParams   = sqlitegen.InsertTemplateParams
	bumpParams     = sqlitegen.BumpTemplateRevisionParams
	getParams      = sqlitegen.GetTemplateParams
	byNameParams   = sqlitegen.GetTemplateIDByNameParams
	deleteParams   = sqlitegen.DeleteTemplateParams
	insertRevision = sqlitegen.InsertTemplateRevisionParams
	getRevision    = sqlitegen.GetTemplateRevisionParams
	claimParams    = sqlitegen.ClaimTemplateInstanceParams
	liveParams     = sqlitegen.GetLiveTemplateInstanceParams
	savedParams    = sqlitegen.MarkTemplateInstanceSavedParams
	stateParams    = sqlitegen.SetTemplateInstanceStateParams
	backupsParams  = sqlitegen.SetTemplateInstanceBackupsParams
	errorParams    = sqlitegen.SetTemplateInstanceErrorParams
	forAppParams   = sqlitegen.GetLiveTemplateInstanceForAppParams
	retireParams   = sqlitegen.RetireTemplateInstancesForAppParams
	upgradeParams  = sqlitegen.ListUpgradableInstancesParams
	listParams     = sqlitegen.ListTemplatesParams
	catalogRow     = sqlitegen.ListCatalogTemplatesRow
	catBumpParams  = sqlitegen.BumpCatalogTemplateParams
	catUpdParams   = sqlitegen.UpdateCatalogTemplateParams
	withdrawParams = sqlitegen.WithdrawCatalogTemplateParams
)

type querier interface {
	LockServerForProblems(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	InsertTemplate(ctx context.Context, db backend.DBTX, p insertParams) (int64, error)
	BumpTemplateRevision(ctx context.Context, db backend.DBTX, p bumpParams) (int64, error)
	GetTemplate(ctx context.Context, db backend.DBTX, p getParams) (templateRow, error)
	GetTemplateIDByName(ctx context.Context, db backend.DBTX, p byNameParams) (string, error)
	ListTemplates(ctx context.Context, db backend.DBTX, p listParams) ([]summaryRow, error)
	ListTemplateNames(ctx context.Context, db backend.DBTX, orgID *string) ([]nameRow, error)
	DeleteTemplate(ctx context.Context, db backend.DBTX, p deleteParams) (int64, error)
	DeleteTemplateRollouts(ctx context.Context, db backend.DBTX, templateID string) error
	InsertTemplateRevision(ctx context.Context, db backend.DBTX, p insertRevision) error
	GetTemplateRevision(ctx context.Context, db backend.DBTX, p getRevision) (revisionRow, error)
	ListTemplateRevisions(ctx context.Context, db backend.DBTX, templateID string) ([]revisionInfo, error)
	ClaimTemplateInstance(ctx context.Context, db backend.DBTX, p claimParams) (int64, error)
	GetLiveTemplateInstance(ctx context.Context, db backend.DBTX, p liveParams) (instanceRow, error)
	ListLiveTemplateInstances(ctx context.Context, db backend.DBTX, orgID string) ([]instanceRow, error)
	ListUpgradableInstances(ctx context.Context, db backend.DBTX, p upgradeParams) ([]instanceRow, error)
	MarkTemplateInstanceSaved(ctx context.Context, db backend.DBTX, p savedParams) error
	SetTemplateInstanceState(ctx context.Context, db backend.DBTX, p stateParams) error
	SetTemplateInstanceBackups(ctx context.Context, db backend.DBTX, p backupsParams) error
	SetTemplateInstanceError(ctx context.Context, db backend.DBTX, p errorParams) error
	GetTemplateInstanceByID(ctx context.Context, db backend.DBTX, id string) (instanceRow, error)
	GetLiveTemplateInstanceForApp(ctx context.Context, db backend.DBTX, p forAppParams) (string, error)
	RetireTemplateInstancesForApp(ctx context.Context, db backend.DBTX, p retireParams) error
	ListCatalogTemplates(ctx context.Context, db backend.DBTX) ([]catalogRow, error)
	BumpCatalogTemplate(ctx context.Context, db backend.DBTX, p catBumpParams) (int64, error)
	UpdateCatalogTemplate(ctx context.Context, db backend.DBTX, p catUpdParams) (int64, error)
	WithdrawCatalogTemplate(ctx context.Context, db backend.DBTX, p withdrawParams) (int64, error)
	StampCatalogTemplates(ctx context.Context, db backend.DBTX, feedAt *types.DateTime) error
}

// Repo is the templates repository.
type Repo struct {
	tx  *backend.TxManager
	q   querier
	log *logger.Logger
}

var (
	_ port.TemplateRepository = (*Repo)(nil)
	_ port.CatalogRepository  = (*Repo)(nil)
)

// New builds the repository for driver (backend.SQLite or backend.Postgres).
func New(tx *backend.TxManager, driver string, log *logger.Logger) (*Repo, error) {
	switch driver {
	case backend.SQLite:
		return &Repo{tx: tx, q: sqliteQuerier{}, log: log}, nil
	case backend.Postgres:
		return &Repo{tx: tx, q: pgsqlQuerier{}, log: log}, nil
	}
	return nil, fmt.Errorf("template repository: unknown database driver %q", driver)
}

// CreateTemplate inserts the template (latest_revision 1) and revision 1.
// An org template keeps no slug or withdrawal; a catalog one no org.
func (r *Repo) CreateTemplate(ctx context.Context, t model.Template, rev model.TemplateRevision) error {
	now := types.NewDateTime()
	p := insertParams{ID: t.ID, Source: t.Source, Name: t.Name, CreatedAt: now, CreatedBy: t.CreatedBy, UpdatedAt: now}
	switch t.Source {
	case model.TemplateSourceOrg:
		p.OrgID = &t.OrgID
	case model.TemplateSourceCatalog:
		p.Slug = t.Slug
		if t.WithdrawnAt != nil {
			at := types.DateTime(t.WithdrawnAt.UTC())
			p.WithdrawnAt = &at
		}
		meta, err := encodeMeta(t.CatalogMeta)
		if err != nil {
			return err
		}
		p.Catalog = meta
	default:
		return fmt.Errorf("template %s: unknown source %q", t.ID, t.Source)
	}
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		n, err := r.q.InsertTemplate(ctx, r.tx.Querier(ctx), p)
		if err != nil {
			return err
		}
		if n == 0 {
			return model.ErrTemplateNameTaken
		}
		rev.TemplateID, rev.Revision = t.ID, 1
		return r.insertRevision(ctx, rev, now)
	})
}

// AddRevision bumps latest_revision from base (renaming the template) and
// inserts the new revision, in one transaction.
func (r *Repo) AddRevision(ctx context.Context, orgID, templateID, name string, base int64, rev model.TemplateRevision) (int64, error) {
	now := types.NewDateTime()
	next := base + 1
	err := r.tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := r.q.GetTemplate(ctx, r.tx.Querier(ctx), getParams{ID: templateID, OrgID: &orgID})
		if errors.Is(err, sql.ErrNoRows) || (err == nil && cur.Source != model.TemplateSourceOrg) {
			return model.ErrTemplateNotFound
		}
		if err != nil {
			return err
		}
		if cur.Name != name {
			switch other, err := r.q.GetTemplateIDByName(ctx, r.tx.Querier(ctx), byNameParams{OrgID: &orgID, Name: name}); {
			case err == nil && other != templateID:
				return model.ErrTemplateNameTaken
			case err != nil && !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		n, err := r.q.BumpTemplateRevision(ctx, r.tx.Querier(ctx), bumpParams{
			Name: name, UpdatedAt: now, ID: templateID, OrgID: &orgID, LatestRevision: base,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return model.ErrRevisionConflict
		}
		rev.TemplateID, rev.Revision = templateID, next
		return r.insertRevision(ctx, rev, now)
	})
	if err != nil {
		return 0, err
	}
	return next, nil
}

func (r *Repo) insertRevision(ctx context.Context, rev model.TemplateRevision, now types.DateTime) error {
	return r.q.InsertTemplateRevision(ctx, r.tx.Querier(ctx), insertRevision{
		TemplateID: rev.TemplateID, Revision: rev.Revision, Body: string(rev.Body), Note: rev.Note,
		Digest: rev.Digest, CreatedAt: now, CreatedBy: rev.CreatedBy,
	})
}

// GetTemplate returns the org's template or a catalog one.
func (r *Repo) GetTemplate(ctx context.Context, orgID, templateID string) (model.Template, error) {
	row, err := r.q.GetTemplate(ctx, r.tx.Querier(ctx), getParams{ID: templateID, OrgID: &orgID})
	if errors.Is(err, sql.ErrNoRows) {
		return model.Template{}, model.ErrTemplateNotFound
	}
	if err != nil {
		return model.Template{}, err
	}
	return hydrateTemplate(row), nil
}

// ListTemplates returns the org's templates, then the catalog's, each by
// name, with the org's instance counts.
func (r *Repo) ListTemplates(ctx context.Context, orgID string) ([]model.TemplateSummary, error) {
	rows, err := r.q.ListTemplates(ctx, r.tx.Querier(ctx), listParams{OrgID: orgID, OrgID_2: &orgID})
	if err != nil {
		return nil, err
	}
	out := make([]model.TemplateSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, model.TemplateSummary{
			Template: hydrateTemplate(templateRow{
				ID: row.ID, Source: row.Source, OrgID: row.OrgID, Slug: row.Slug, Name: row.Name,
				LatestRevision: row.LatestRevision, WithdrawnAt: row.WithdrawnAt, Catalog: row.Catalog,
				CreatedAt: row.CreatedAt, CreatedBy: row.CreatedBy, UpdatedAt: row.UpdatedAt,
			}),
			Instances: row.Instances,
			Behind:    row.Behind,
		})
	}
	return out, nil
}

// ListTemplateNames returns the names of the templates the org may read.
func (r *Repo) ListTemplateNames(ctx context.Context, orgID string) (map[string]string, error) {
	rows, err := r.q.ListTemplateNames(ctx, r.tx.Querier(ctx), &orgID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.ID] = row.Name
	}
	return out, nil
}

// GetRevision returns one revision with its body.
func (r *Repo) GetRevision(ctx context.Context, templateID string, revision int64) (model.TemplateRevision, error) {
	row, err := r.q.GetTemplateRevision(ctx, r.tx.Querier(ctx), getRevision{TemplateID: templateID, Revision: revision})
	if errors.Is(err, sql.ErrNoRows) {
		return model.TemplateRevision{}, model.ErrTemplateRevisionGone
	}
	if err != nil {
		return model.TemplateRevision{}, err
	}
	return model.TemplateRevision{
		TemplateID: row.TemplateID, Revision: row.Revision, Body: []byte(row.Body), Note: row.Note,
		Digest: row.Digest, CreatedAt: row.CreatedAt.Time(), CreatedBy: row.CreatedBy,
	}, nil
}

// ListRevisions returns the revisions newest first, without bodies.
func (r *Repo) ListRevisions(ctx context.Context, templateID string) ([]model.TemplateRevision, error) {
	rows, err := r.q.ListTemplateRevisions(ctx, r.tx.Querier(ctx), templateID)
	if err != nil {
		return nil, err
	}
	out := make([]model.TemplateRevision, 0, len(rows))
	for _, row := range rows {
		out = append(out, model.TemplateRevision{
			TemplateID: templateID, Revision: row.Revision, Note: row.Note,
			CreatedAt: row.CreatedAt.Time(), CreatedBy: row.CreatedBy,
		})
	}
	return out, nil
}

// DeleteTemplate deletes the org's template unless an instance is live:
// one guarded statement, then a read to tell "in use" from "unknown" (a
// catalog template is unknown here). The org's upgrade rollouts of it go
// in the same transaction.
func (r *Repo) DeleteTemplate(ctx context.Context, orgID, templateID string) error {
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		n, err := r.q.DeleteTemplate(ctx, r.tx.Querier(ctx), deleteParams{ID: templateID, OrgID: &orgID})
		if err != nil {
			return err
		}
		if n > 0 {
			return r.q.DeleteTemplateRollouts(ctx, r.tx.Querier(ctx), model.UpgradeScopeKey(orgID, templateID))
		}
		cur, err := r.q.GetTemplate(ctx, r.tx.Querier(ctx), getParams{ID: templateID, OrgID: &orgID})
		if errors.Is(err, sql.ErrNoRows) || (err == nil && cur.Source != model.TemplateSourceOrg) {
			return model.ErrTemplateNotFound
		}
		if err != nil {
			return err
		}
		return model.ErrTemplateInUse
	})
}

// ClaimInstance inserts inst as pending, or returns the live instance that
// holds its key (the partial unique index makes the insert a no-op). The
// server's row is held: one that left the cloud takes no instance
// (model.ErrServerDisconnected).
func (r *Repo) ClaimInstance(ctx context.Context, inst model.Instance) (model.Instance, bool, error) {
	params, names, hosts, err := encodeValues(inst.Params, inst.SecretNames, inst.Hosts)
	if err != nil {
		return model.Instance{}, false, err
	}
	backups, err := encodeBackups(inst.Backups)
	if err != nil {
		return model.Instance{}, false, err
	}
	now := types.NewDateTime()
	var (
		out      model.Instance
		inserted bool
	)
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		p := claimParams{
			ID: inst.ID, OrgID: inst.OrgID, InstanceKey: inst.Key, AppID: inst.AppID, ServerID: inst.ServerID,
			TemplateID: util.RefString(inst.TemplateID), Revision: inst.Revision, Name: inst.Name, Params: params,
			SecretNames: names, Hosts: hosts, Backups: backups, RequestHash: inst.RequestHash, CreatedAt: now, UpdatedAt: now,
		}
		if _, err := r.q.LockServerForProblems(ctx, r.tx.Querier(ctx), inst.ServerID); errors.Is(err, sql.ErrNoRows) {
			return model.ErrServerDisconnected
		} else if err != nil {
			return err
		}
		n, err := r.q.ClaimTemplateInstance(ctx, r.tx.Querier(ctx), p)
		if err != nil {
			return err
		}
		inserted = n > 0
		row, err := r.q.GetLiveTemplateInstance(ctx, r.tx.Querier(ctx), liveParams{OrgID: inst.OrgID, InstanceKey: inst.Key})
		if err != nil {
			return err
		}
		out, err = hydrateInstance(row)
		return err
	})
	return out, inserted, err
}

// GetInstance returns the org's live instance with key.
func (r *Repo) GetInstance(ctx context.Context, orgID, key string) (model.Instance, error) {
	row, err := r.q.GetLiveTemplateInstance(ctx, r.tx.Querier(ctx), liveParams{OrgID: orgID, InstanceKey: key})
	if errors.Is(err, sql.ErrNoRows) {
		return model.Instance{}, model.ErrInstanceNotFound
	}
	if err != nil {
		return model.Instance{}, err
	}
	return hydrateInstance(row)
}

// GetInstanceByID returns an instance in any state.
func (r *Repo) GetInstanceByID(ctx context.Context, id string) (model.Instance, error) {
	row, err := r.q.GetTemplateInstanceByID(ctx, r.tx.Querier(ctx), id)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Instance{}, model.ErrInstanceNotFound
	}
	if err != nil {
		return model.Instance{}, err
	}
	return hydrateInstance(row)
}

// LiveInstanceForApp reports whether the app is a pending or created
// instance, with its template's name.
func (r *Repo) LiveInstanceForApp(ctx context.Context, serverID, appID string) (string, bool, error) {
	name, err := r.q.GetLiveTemplateInstanceForApp(ctx, r.tx.Querier(ctx), forAppParams{ServerID: serverID, AppID: appID})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return name, true, nil
}

// RetireForApp moves the app's pending or created instance to deleted.
func (r *Repo) RetireForApp(ctx context.Context, serverID, appID string) error {
	return r.q.RetireTemplateInstancesForApp(ctx, r.tx.Querier(ctx), retireParams{
		UpdatedAt: types.NewDateTime(), ServerID: serverID, AppID: appID,
	})
}

// ListInstances returns the org's pending and created instances.
func (r *Repo) ListInstances(ctx context.Context, orgID string) ([]model.Instance, error) {
	return hydrateInstances(r.q.ListLiveTemplateInstances(ctx, r.tx.Querier(ctx), orgID))
}

// ListUpgradableInstances returns the org's created instances of
// templateID below revision on the org's own servers, oldest first.
func (r *Repo) ListUpgradableInstances(ctx context.Context, orgID, templateID string, revision int64) ([]model.Instance, error) {
	return hydrateInstances(r.q.ListUpgradableInstances(ctx, r.tx.Querier(ctx), upgradeParams{
		OrgID: orgID, TemplateID: &templateID, Revision: revision,
	}))
}

func hydrateInstances(rows []instanceRow, err error) ([]model.Instance, error) {
	if err != nil {
		return nil, err
	}
	out := make([]model.Instance, 0, len(rows))
	for _, row := range rows {
		inst, err := hydrateInstance(row)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	return out, nil
}

// MarkSaved records a confirmed save.
func (r *Repo) MarkSaved(ctx context.Context, id string, revision int64, params map[string]string, secretNames []string, hosts []model.InstanceHost) error {
	p, names, h, err := encodeValues(params, secretNames, hosts)
	if err != nil {
		return err
	}
	return r.q.MarkTemplateInstanceSaved(ctx, r.tx.Querier(ctx), savedParams{
		Revision: revision, Params: p, SecretNames: names, Hosts: h, UpdatedAt: types.NewDateTime(), ID: id,
	})
}

// SetBackups replaces a pending instance's backup settings.
func (r *Repo) SetBackups(ctx context.Context, id string, backups map[string]model.BackupChoice) error {
	b, err := encodeBackups(backups)
	if err != nil {
		return err
	}
	return r.q.SetTemplateInstanceBackups(ctx, r.tx.Querier(ctx), backupsParams{
		Backups: b, UpdatedAt: types.NewDateTime(), ID: id,
	})
}

// SetState moves a live instance to state.
func (r *Repo) SetState(ctx context.Context, id string, state model.InstanceState) error {
	return r.q.SetTemplateInstanceState(ctx, r.tx.Querier(ctx), stateParams{
		State: string(state), UpdatedAt: types.NewDateTime(), ID: id,
	})
}

// SetError records the last failed command's error.
func (r *Repo) SetError(ctx context.Context, id, msg string) error {
	return r.q.SetTemplateInstanceError(ctx, r.tx.Querier(ctx), errorParams{
		LastError: msg, UpdatedAt: types.NewDateTime(), ID: id,
	})
}

// encodeValues serializes the plain values (an object; nil is {}), the
// secret names (sorted; nil is []) and the hosts (in order; nil is []).
func encodeValues(params map[string]string, secretNames []string, hosts []model.InstanceHost) (string, string, string, error) {
	if params == nil {
		params = map[string]string{}
	}
	p, err := json.Marshal(params)
	if err != nil {
		return "", "", "", err
	}
	names := append([]string{}, secretNames...)
	sort.Strings(names)
	n, err := json.Marshal(names)
	if err != nil {
		return "", "", "", err
	}
	h, err := json.Marshal(append([]model.InstanceHost{}, hosts...))
	if err != nil {
		return "", "", "", err
	}
	return string(p), string(n), string(h), nil
}

// encodeBackups serializes backup settings (an object; nil is {}).
func encodeBackups(backups map[string]model.BackupChoice) (string, error) {
	if backups == nil {
		backups = map[string]model.BackupChoice{}
	}
	b, err := json.Marshal(backups)
	return string(b), err
}

func hydrateTemplate(row templateRow) model.Template {
	t := model.Template{
		ID: row.ID, Source: row.Source, OrgID: util.DerefString(row.OrgID), Slug: row.Slug, Name: row.Name,
		LatestRevision: row.LatestRevision, CreatedAt: row.CreatedAt.Time(), CreatedBy: row.CreatedBy,
		UpdatedAt: row.UpdatedAt.Time(),
	}
	if row.WithdrawnAt != nil {
		at := row.WithdrawnAt.Time()
		t.WithdrawnAt = &at
	}
	if t.Catalog() {
		meta := decodeMeta(row.Catalog)
		t.CatalogMeta = &meta
	}
	return t
}

func hydrateInstance(row instanceRow) (model.Instance, error) {
	inst := model.Instance{
		ID: row.ID, OrgID: row.OrgID, Key: row.InstanceKey, AppID: row.AppID, ServerID: row.ServerID,
		TemplateID: util.DerefString(row.TemplateID), Revision: row.Revision, Name: row.Name, RequestHash: row.RequestHash,
		State: model.InstanceState(row.State), LastError: row.LastError,
		CreatedAt: row.CreatedAt.Time(), UpdatedAt: row.UpdatedAt.Time(),
	}
	if err := json.Unmarshal([]byte(row.Params), &inst.Params); err != nil {
		return model.Instance{}, fmt.Errorf("instance %s: params: %w", row.ID, err)
	}
	if err := json.Unmarshal([]byte(row.SecretNames), &inst.SecretNames); err != nil {
		return model.Instance{}, fmt.Errorf("instance %s: secret_names: %w", row.ID, err)
	}
	if err := json.Unmarshal([]byte(row.Hosts), &inst.Hosts); err != nil {
		return model.Instance{}, fmt.Errorf("instance %s: hosts: %w", row.ID, err)
	}
	if err := json.Unmarshal([]byte(row.Backups), &inst.Backups); err != nil {
		return model.Instance{}, fmt.Errorf("instance %s: backups: %w", row.ID, err)
	}
	return inst, nil
}
