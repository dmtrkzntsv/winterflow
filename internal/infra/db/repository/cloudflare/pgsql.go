package cloudflare

import (
	"context"

	"winterflow/internal/infra/db/backend"
	pgsqlgen "winterflow/internal/infra/db/sqlc/gen/pgsql"
	"winterflow/internal/infra/db/types"
)

type pgsqlQuerier struct{}

var _ querier = pgsqlQuerier{}

func (pgsqlQuerier) AcquireCloudflareLease(ctx context.Context, db backend.DBTX, p acquireLeaseParams) error {
	return pgsqlgen.New(db).AcquireCloudflareLease(ctx, pgsqlgen.AcquireCloudflareLeaseParams(p))
}

func (pgsqlQuerier) BumpCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) error {
	return pgsqlgen.New(db).BumpCloudflareTunnel(ctx, serverID)
}

func (pgsqlQuerier) ClaimCloudflareHostname(ctx context.Context, db backend.DBTX, p claimHostnameParams) (int64, error) {
	return pgsqlgen.New(db).ClaimCloudflareHostname(ctx, pgsqlgen.ClaimCloudflareHostnameParams(p))
}

func (pgsqlQuerier) ClearCloudflarePorts(ctx context.Context, db backend.DBTX, p clearPortsParams) error {
	return pgsqlgen.New(db).ClearCloudflarePorts(ctx, pgsqlgen.ClearCloudflarePortsParams(p))
}

func (pgsqlQuerier) ClearCloudflareRecord(ctx context.Context, db backend.DBTX, p clearRecordParams) error {
	return pgsqlgen.New(db).ClearCloudflareRecord(ctx, pgsqlgen.ClearCloudflareRecordParams(p))
}

func (pgsqlQuerier) ClearCloudflareReplace(ctx context.Context, db backend.DBTX, p clearReplaceParams) (int64, error) {
	return pgsqlgen.New(db).ClearCloudflareReplace(ctx, pgsqlgen.ClearCloudflareReplaceParams(p))
}

func (pgsqlQuerier) ClearCloudflareTunnel(ctx context.Context, db backend.DBTX, p clearTunnelParams) (int64, error) {
	return pgsqlgen.New(db).ClearCloudflareTunnel(ctx, pgsqlgen.ClearCloudflareTunnelParams(p))
}

func (pgsqlQuerier) DeleteCleanCloudflareConnection(ctx context.Context, db backend.DBTX, p deleteCleanParams) (int64, error) {
	return pgsqlgen.New(db).DeleteCleanCloudflareConnection(ctx, pgsqlgen.DeleteCleanCloudflareConnectionParams(p))
}

func (pgsqlQuerier) DeleteCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) error {
	return pgsqlgen.New(db).DeleteCloudflareConnection(ctx, orgID)
}

func (pgsqlQuerier) DeleteCloudflareHostname(ctx context.Context, db backend.DBTX, p deleteHostnameParams) error {
	return pgsqlgen.New(db).DeleteCloudflareHostname(ctx, pgsqlgen.DeleteCloudflareHostnameParams(p))
}

func (pgsqlQuerier) DeleteCloudflareTunnel(ctx context.Context, db backend.DBTX, p deleteTunnelParams) (int64, error) {
	return pgsqlgen.New(db).DeleteCloudflareTunnel(ctx, pgsqlgen.DeleteCloudflareTunnelParams(p))
}

func (pgsqlQuerier) DeleteRemovingCloudflareHostname(ctx context.Context, db backend.DBTX, p deleteRemovingHostnameParams) (int64, error) {
	return pgsqlgen.New(db).DeleteRemovingCloudflareHostname(ctx, pgsqlgen.DeleteRemovingCloudflareHostnameParams(p))
}

func (pgsqlQuerier) FinishCloudflarePass(ctx context.Context, db backend.DBTX, p finishPassParams) error {
	return pgsqlgen.New(db).FinishCloudflarePass(ctx, pgsqlgen.FinishCloudflarePassParams(p))
}

func (pgsqlQuerier) ForgetCloudflareHostnames(ctx context.Context, db backend.DBTX, p forgetHostnamesParams) error {
	return pgsqlgen.New(db).ForgetCloudflareHostnames(ctx, pgsqlgen.ForgetCloudflareHostnamesParams(p))
}

func (pgsqlQuerier) ForgetCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) error {
	return pgsqlgen.New(db).ForgetCloudflareTunnel(ctx, serverID)
}

func (pgsqlQuerier) GetCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) (connectionRow, error) {
	row, err := pgsqlgen.New(db).GetCloudflareConnection(ctx, orgID)
	return connectionRow(row), err
}

func (pgsqlQuerier) GetCloudflareHostname(ctx context.Context, db backend.DBTX, p getHostnameParams) (hostnameRow, error) {
	row, err := pgsqlgen.New(db).GetCloudflareHostname(ctx, pgsqlgen.GetCloudflareHostnameParams(p))
	return hostnameRow(row), err
}

func (pgsqlQuerier) GetCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) (tunnelRow, error) {
	row, err := pgsqlgen.New(db).GetCloudflareTunnel(ctx, serverID)
	return tunnelRow(row), err
}

func (pgsqlQuerier) InsertCloudflareTunnel(ctx context.Context, db backend.DBTX, p insertTunnelParams) error {
	return pgsqlgen.New(db).InsertCloudflareTunnel(ctx, pgsqlgen.InsertCloudflareTunnelParams(p))
}

func (pgsqlQuerier) ListCloudflareHostnames(ctx context.Context, db backend.DBTX, orgID string) ([]hostnameRow, error) {
	rows, err := pgsqlgen.New(db).ListCloudflareHostnames(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make([]hostnameRow, len(rows))
	for i, row := range rows {
		out[i] = hostnameRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) ListDisconnectingCloudflareOrgs(ctx context.Context, db backend.DBTX) ([]string, error) {
	return pgsqlgen.New(db).ListDisconnectingCloudflareOrgs(ctx)
}

func (pgsqlQuerier) ListDueCloudflareTunnels(ctx context.Context, db backend.DBTX, p listDueTunnelsParams) ([]string, error) {
	return pgsqlgen.New(db).ListDueCloudflareTunnels(ctx, pgsqlgen.ListDueCloudflareTunnelsParams(p))
}

func (pgsqlQuerier) ListOrgCloudflareTunnelServers(ctx context.Context, db backend.DBTX, orgID string) ([]string, error) {
	return pgsqlgen.New(db).ListOrgCloudflareTunnelServers(ctx, orgID)
}

func (pgsqlQuerier) ListServerCloudflareHostnames(ctx context.Context, db backend.DBTX, serverID string) ([]hostnameRow, error) {
	rows, err := pgsqlgen.New(db).ListServerCloudflareHostnames(ctx, serverID)
	if err != nil {
		return nil, err
	}
	out := make([]hostnameRow, len(rows))
	for i, row := range rows {
		out[i] = hostnameRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) LockCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) (connectionRow, error) {
	row, err := pgsqlgen.New(db).LockCloudflareConnection(ctx, orgID)
	return connectionRow(row), err
}

func (pgsqlQuerier) LockCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) (tunnelRow, error) {
	row, err := pgsqlgen.New(db).LockCloudflareTunnel(ctx, serverID)
	return tunnelRow(row), err
}

func (pgsqlQuerier) LockOrgCloudflareTunnels(ctx context.Context, db backend.DBTX, orgID string) ([]tunnelRow, error) {
	rows, err := pgsqlgen.New(db).LockOrgCloudflareTunnels(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make([]tunnelRow, len(rows))
	for i, row := range rows {
		out[i] = tunnelRow(row)
	}
	return out, nil
}

func (pgsqlQuerier) LockServerInOrg(ctx context.Context, db backend.DBTX, p lockServerInOrgParams) (string, error) {
	return pgsqlgen.New(db).LockServerInOrg(ctx, pgsqlgen.LockServerInOrgParams(p))
}

func (pgsqlQuerier) MarkCloudflareAppRemoving(ctx context.Context, db backend.DBTX, p markAppRemovingParams) (int64, error) {
	return pgsqlgen.New(db).MarkCloudflareAppRemoving(ctx, pgsqlgen.MarkCloudflareAppRemovingParams(p))
}

func (pgsqlQuerier) MarkCloudflareHostnameRemoving(ctx context.Context, db backend.DBTX, p markHostnameRemovingParams) (int64, error) {
	return pgsqlgen.New(db).MarkCloudflareHostnameRemoving(ctx, pgsqlgen.MarkCloudflareHostnameRemovingParams(p))
}

func (pgsqlQuerier) MarkCloudflareServerRemoving(ctx context.Context, db backend.DBTX, p markServerRemovingParams) (int64, error) {
	return pgsqlgen.New(db).MarkCloudflareServerRemoving(ctx, pgsqlgen.MarkCloudflareServerRemovingParams(p))
}

func (pgsqlQuerier) RenewCloudflareLease(ctx context.Context, db backend.DBTX, p renewLeaseParams) (int64, error) {
	return pgsqlgen.New(db).RenewCloudflareLease(ctx, pgsqlgen.RenewCloudflareLeaseParams(p))
}

func (pgsqlQuerier) SetCloudflareConfigHash(ctx context.Context, db backend.DBTX, p setConfigHashParams) (int64, error) {
	return pgsqlgen.New(db).SetCloudflareConfigHash(ctx, pgsqlgen.SetCloudflareConfigHashParams(p))
}

func (pgsqlQuerier) SetCloudflareClaimedAt(ctx context.Context, db backend.DBTX, p setClaimedAtParams) error {
	return pgsqlgen.New(db).SetCloudflareClaimedAt(ctx, pgsqlgen.SetCloudflareClaimedAtParams(p))
}

func (pgsqlQuerier) SetCloudflareConnectionState(ctx context.Context, db backend.DBTX, p setConnectionStateParams) (int64, error) {
	return pgsqlgen.New(db).SetCloudflareConnectionState(ctx, pgsqlgen.SetCloudflareConnectionStateParams(p))
}

func (pgsqlQuerier) SetCloudflareHostnamePort(ctx context.Context, db backend.DBTX, p setHostnamePortParams) error {
	return pgsqlgen.New(db).SetCloudflareHostnamePort(ctx, pgsqlgen.SetCloudflareHostnamePortParams(p))
}

func (pgsqlQuerier) SetCloudflareHostnameResult(ctx context.Context, db backend.DBTX, p setHostnameResultParams) (int64, error) {
	return pgsqlgen.New(db).SetCloudflareHostnameResult(ctx, pgsqlgen.SetCloudflareHostnameResultParams(p))
}

func (pgsqlQuerier) SetCloudflareReplace(ctx context.Context, db backend.DBTX, p setReplaceParams) (int64, error) {
	return pgsqlgen.New(db).SetCloudflareReplace(ctx, pgsqlgen.SetCloudflareReplaceParams(p))
}

func (pgsqlQuerier) SetCloudflareTunnelIDs(ctx context.Context, db backend.DBTX, p setTunnelIDsParams) (int64, error) {
	return pgsqlgen.New(db).SetCloudflareTunnelIDs(ctx, pgsqlgen.SetCloudflareTunnelIDsParams(p))
}

func (pgsqlQuerier) SetCloudflareZones(ctx context.Context, db backend.DBTX, p setZonesParams) (int64, error) {
	return pgsqlgen.New(db).SetCloudflareZones(ctx, pgsqlgen.SetCloudflareZonesParams(p))
}

func (pgsqlQuerier) StoreCloudflareReport(ctx context.Context, db backend.DBTX, p storeReportParams) error {
	return pgsqlgen.New(db).StoreCloudflareReport(ctx, pgsqlgen.StoreCloudflareReportParams(p))
}

func (pgsqlQuerier) TouchCloudflareReport(ctx context.Context, db backend.DBTX, p touchReportParams) error {
	return pgsqlgen.New(db).TouchCloudflareReport(ctx, pgsqlgen.TouchCloudflareReportParams(p))
}

func (pgsqlQuerier) UpsertCloudflareConnection(ctx context.Context, db backend.DBTX, p upsertConnectionParams) error {
	return pgsqlgen.New(db).UpsertCloudflareConnection(ctx, pgsqlgen.UpsertCloudflareConnectionParams(p))
}

func (pgsqlQuerier) DeleteCloudflareGrant(ctx context.Context, db backend.DBTX, p deleteGrantParams) (int64, error) {
	return pgsqlgen.New(db).DeleteCloudflareGrant(ctx, pgsqlgen.DeleteCloudflareGrantParams(p))
}

func (pgsqlQuerier) DeleteExpiredCloudflareOAuthFlows(ctx context.Context, db backend.DBTX, now types.DateTime) error {
	return pgsqlgen.New(db).DeleteExpiredCloudflareOAuthFlows(ctx, now)
}

func (pgsqlQuerier) GetCloudflareGrant(ctx context.Context, db backend.DBTX, id string) (grantRow, error) {
	row, err := pgsqlgen.New(db).GetCloudflareGrant(ctx, id)
	return grantRow(row), err
}

func (pgsqlQuerier) InsertCloudflareGrant(ctx context.Context, db backend.DBTX, p insertGrantParams) error {
	return pgsqlgen.New(db).InsertCloudflareGrant(ctx, pgsqlgen.InsertCloudflareGrantParams(p))
}

func (pgsqlQuerier) InsertCloudflareOAuthFlow(ctx context.Context, db backend.DBTX, p insertFlowParams) error {
	return pgsqlgen.New(db).InsertCloudflareOAuthFlow(ctx, pgsqlgen.InsertCloudflareOAuthFlowParams(p))
}

func (pgsqlQuerier) LeaseCloudflareGrant(ctx context.Context, db backend.DBTX, p leaseGrantParams) (int64, error) {
	return pgsqlgen.New(db).LeaseCloudflareGrant(ctx, pgsqlgen.LeaseCloudflareGrantParams(p))
}

func (pgsqlQuerier) LinkCloudflareGrant(ctx context.Context, db backend.DBTX, p linkGrantParams) (int64, error) {
	return pgsqlgen.New(db).LinkCloudflareGrant(ctx, pgsqlgen.LinkCloudflareGrantParams(p))
}

func (pgsqlQuerier) ListRevokingCloudflareGrants(ctx context.Context, db backend.DBTX) ([]grantRow, error) {
	rows, err := pgsqlgen.New(db).ListRevokingCloudflareGrants(ctx)
	out := make([]grantRow, len(rows))
	for i, row := range rows {
		out[i] = grantRow(row)
	}
	return out, err
}

func (pgsqlQuerier) MarkCloudflareGrantsRevoking(ctx context.Context, db backend.DBTX, p markGrantsRevokingParams) error {
	return pgsqlgen.New(db).MarkCloudflareGrantsRevoking(ctx, pgsqlgen.MarkCloudflareGrantsRevokingParams(p))
}

func (pgsqlQuerier) ReleaseCloudflareGrant(ctx context.Context, db backend.DBTX, p releaseGrantParams) error {
	return pgsqlgen.New(db).ReleaseCloudflareGrant(ctx, pgsqlgen.ReleaseCloudflareGrantParams(p))
}

func (pgsqlQuerier) RenewCloudflareGrant(ctx context.Context, db backend.DBTX, p renewGrantParams) (int64, error) {
	return pgsqlgen.New(db).RenewCloudflareGrant(ctx, pgsqlgen.RenewCloudflareGrantParams(p))
}

func (pgsqlQuerier) TakeCloudflareOAuthFlow(ctx context.Context, db backend.DBTX, stateHash string) (flowRow, error) {
	row, err := pgsqlgen.New(db).TakeCloudflareOAuthFlow(ctx, stateHash)
	return flowRow(row), err
}
