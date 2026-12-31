package cloudflare

import (
	"context"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
	"winterflow/internal/infra/db/types"
)

type (
	grantRow                 = sqlitegen.CloudflareGrant
	flowRow                  = sqlitegen.CloudflareOauthFlow
	deleteGrantParams        = sqlitegen.DeleteCloudflareGrantParams
	insertGrantParams        = sqlitegen.InsertCloudflareGrantParams
	insertFlowParams         = sqlitegen.InsertCloudflareOAuthFlowParams
	leaseGrantParams         = sqlitegen.LeaseCloudflareGrantParams
	linkGrantParams          = sqlitegen.LinkCloudflareGrantParams
	markGrantsRevokingParams = sqlitegen.MarkCloudflareGrantsRevokingParams
	releaseGrantParams       = sqlitegen.ReleaseCloudflareGrantParams
	renewGrantParams         = sqlitegen.RenewCloudflareGrantParams
)

type grantQuerier interface {
	DeleteCloudflareGrant(ctx context.Context, db backend.DBTX, p deleteGrantParams) (int64, error)
	DeleteExpiredCloudflareOAuthFlows(ctx context.Context, db backend.DBTX, now types.DateTime) error
	GetCloudflareGrant(ctx context.Context, db backend.DBTX, id string) (grantRow, error)
	InsertCloudflareGrant(ctx context.Context, db backend.DBTX, p insertGrantParams) error
	InsertCloudflareOAuthFlow(ctx context.Context, db backend.DBTX, p insertFlowParams) error
	LeaseCloudflareGrant(ctx context.Context, db backend.DBTX, p leaseGrantParams) (int64, error)
	LinkCloudflareGrant(ctx context.Context, db backend.DBTX, p linkGrantParams) (int64, error)
	ListRevokingCloudflareGrants(ctx context.Context, db backend.DBTX) ([]grantRow, error)
	MarkCloudflareGrantsRevoking(ctx context.Context, db backend.DBTX, p markGrantsRevokingParams) error
	ReleaseCloudflareGrant(ctx context.Context, db backend.DBTX, p releaseGrantParams) error
	RenewCloudflareGrant(ctx context.Context, db backend.DBTX, p renewGrantParams) (int64, error)
	TakeCloudflareOAuthFlow(ctx context.Context, db backend.DBTX, stateHash string) (flowRow, error)
}

var _ port.CloudflareGrants = (*Repo)(nil)

// SaveFlow stores a sign-in that starts.
func (r *Repo) SaveFlow(ctx context.Context, f model.CloudflareOAuthFlow) error {
	orgID, ok := r.id(f.OrgID)
	if !ok {
		return model.ErrNotFound
	}
	return r.q.InsertCloudflareOAuthFlow(ctx, r.tx.Querier(ctx), insertFlowParams{
		StateHash: f.StateHash, FlowHash: f.FlowHash, OrgID: orgID, UserID: f.UserID, Verifier: f.Verifier,
		ExpiresAt: types.DateTime(f.ExpiresAt),
	})
}

// TakeFlow answers the flow and deletes it.
func (r *Repo) TakeFlow(ctx context.Context, stateHash string) (model.CloudflareOAuthFlow, error) {
	row, err := r.q.TakeCloudflareOAuthFlow(ctx, r.tx.Querier(ctx), stateHash)
	if err != nil {
		return model.CloudflareOAuthFlow{}, notFound(err)
	}
	return model.CloudflareOAuthFlow{
		StateHash: row.StateHash, FlowHash: row.FlowHash, OrgID: row.OrgID, UserID: row.UserID, Verifier: row.Verifier,
		ExpiresAt: row.ExpiresAt.Time(),
	}, nil
}

// DeleteExpiredFlows deletes the sign-ins nobody came back from.
func (r *Repo) DeleteExpiredFlows(ctx context.Context, now time.Time) error {
	return r.q.DeleteExpiredCloudflareOAuthFlows(ctx, r.tx.Querier(ctx), types.DateTime(now))
}

// AddGrant stores a new grant.
func (r *Repo) AddGrant(ctx context.Context, g model.CloudflareGrant) error {
	orgID, ok := r.id(g.OrgID)
	if !ok {
		return model.ErrNotFound
	}
	return r.q.InsertCloudflareGrant(ctx, r.tx.Querier(ctx), insertGrantParams{
		GrantID: g.ID, OrgID: orgID, UserID: g.UserID, AccessEncrypted: g.AccessEncrypted, RefreshEncrypted: g.RefreshEncrypted,
		ExpiresAt: types.DateTime(g.ExpiresAt), CreatedAt: types.DateTime(g.CreatedAt),
	})
}

func grantOf(row grantRow) model.CloudflareGrant {
	return model.CloudflareGrant{
		ID: row.GrantID, OrgID: row.OrgID, UserID: row.UserID, AccessEncrypted: row.AccessEncrypted, RefreshEncrypted: row.RefreshEncrypted,
		ExpiresAt: row.ExpiresAt.Time(), Gen: row.Gen, CreatedAt: row.CreatedAt.Time(),
		LinkedAt: timePtr(row.LinkedAt), RevokingAt: timePtr(row.RevokingAt),
	}
}

// GetGrant returns the grant.
func (r *Repo) GetGrant(ctx context.Context, id string) (model.CloudflareGrant, error) {
	if !validText(id) {
		return model.CloudflareGrant{}, model.ErrNotFound
	}
	row, err := r.q.GetCloudflareGrant(ctx, r.tx.Querier(ctx), id)
	if err != nil {
		return model.CloudflareGrant{}, notFound(err)
	}
	return grantOf(row), nil
}

// ConnectGrant links the grant and stores the connection, or does neither.
func (r *Repo) ConnectGrant(ctx context.Context, c model.CloudflareConnection, userID string, now, since time.Time) (linked bool, err error) {
	orgID, ok := r.id(c.OrgID)
	if !ok || !validText(c.GrantID) {
		return false, nil
	}
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		linked, err = affected(r.q.LinkCloudflareGrant(ctx, r.tx.Querier(ctx), linkGrantParams{
			Now: at(now), GrantID: c.GrantID, OrgID: orgID, UserID: userID, Since: types.DateTime(since),
		}))
		if err != nil || !linked {
			return err
		}
		return r.SaveConnection(ctx, c)
	})
	return linked && err == nil, err
}

// LeaseGrant takes the right to renew the grant's tokens.
func (r *Repo) LeaseGrant(ctx context.Context, id string, gen int64, owner string, now, until time.Time) (bool, error) {
	return affected(r.q.LeaseCloudflareGrant(ctx, r.tx.Querier(ctx), leaseGrantParams{
		Owner: owner, Until: at(until), GrantID: id, Gen: gen, Now: at(now),
	}))
}

// ReleaseGrant gives that right back.
func (r *Repo) ReleaseGrant(ctx context.Context, id, owner string) error {
	return r.q.ReleaseCloudflareGrant(ctx, r.tx.Querier(ctx), releaseGrantParams{GrantID: id, Owner: owner})
}

// RenewGrant stores the grant's next tokens.
func (r *Repo) RenewGrant(ctx context.Context, id string, gen int64, accessEncrypted, refreshEncrypted string, expiresAt time.Time) (bool, error) {
	return affected(r.q.RenewCloudflareGrant(ctx, r.tx.Querier(ctx), renewGrantParams{
		AccessEncrypted: accessEncrypted, RefreshEncrypted: refreshEncrypted, ExpiresAt: types.DateTime(expiresAt), GrantID: id, Gen: gen,
	}))
}

// EndGrants marks the grants nobody needs for revoking.
func (r *Repo) EndGrants(ctx context.Context, now, before time.Time) error {
	return r.q.MarkCloudflareGrantsRevoking(ctx, r.tx.Querier(ctx), markGrantsRevokingParams{Now: at(now), Before: types.DateTime(before)})
}

// RevokingGrants lists marked grants.
func (r *Repo) RevokingGrants(ctx context.Context) ([]model.CloudflareGrant, error) {
	rows, err := r.q.ListRevokingCloudflareGrants(ctx, r.tx.Querier(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]model.CloudflareGrant, len(rows))
	for i, row := range rows {
		out[i] = grantOf(row)
	}
	return out, nil
}

// DeleteGrant deletes a grant that was not renewed meanwhile.
func (r *Repo) DeleteGrant(ctx context.Context, id string, gen int64) (bool, error) {
	return affected(r.q.DeleteCloudflareGrant(ctx, r.tx.Querier(ctx), deleteGrantParams{GrantID: id, Gen: gen}))
}
