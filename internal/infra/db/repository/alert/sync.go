package alert

import (
	"context"

	"winterflow/internal/domain/alert"
)

// AlertsRevision returns a server's org and the revision of its rules and
// overrides, or alert.ErrNotFound.
func (r *Repo) AlertsRevision(ctx context.Context, serverID string) (orgID string, rev int64, err error) {
	row, err := r.q.GetServerAlertsRevision(ctx, r.tx.Querier(ctx), serverID)
	if err != nil {
		return "", 0, notFound(err)
	}
	return row.OrganizationID, row.AlertsRevision, nil
}

// RaiseAlertsRevision lifts an org's revision to rev; it never lowers it.
func (r *Repo) RaiseAlertsRevision(ctx context.Context, orgID string, rev int64) error {
	return r.q.RaiseAlertsRevision(ctx, r.tx.Querier(ctx), raiseRevParams{Revision: rev, OrganizationID: orgID})
}

// ServerOverrides returns the overrides for one server and its apps.
func (r *Repo) ServerOverrides(ctx context.Context, serverID string) ([]alert.Override, error) {
	rows, err := r.q.ListServerAlertOverrides(ctx, r.tx.Querier(ctx), serverID)
	if err != nil {
		return nil, err
	}
	return r.overrides(rows), nil
}

// ServersWithFeature returns the ids of the org's servers whose agent has a
// feature.
func (r *Repo) ServersWithFeature(ctx context.Context, orgID, feature string) ([]string, error) {
	return r.q.ListOrgServersWithFeature(ctx, r.tx.Querier(ctx), featureParams{OrganizationID: orgID, Feature: feature})
}
