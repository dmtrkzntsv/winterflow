package cloudflare

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
	"winterflow/internal/infra/db/types"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

func (sqliteQuerier) AcquireCloudflareLease(ctx context.Context, db backend.DBTX, p acquireLeaseParams) error {
	return sqlitegen.New(db).AcquireCloudflareLease(ctx, p)
}

func (sqliteQuerier) BumpCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) error {
	return sqlitegen.New(db).BumpCloudflareTunnel(ctx, serverID)
}

func (sqliteQuerier) ClaimCloudflareHostname(ctx context.Context, db backend.DBTX, p claimHostnameParams) (int64, error) {
	return sqlitegen.New(db).ClaimCloudflareHostname(ctx, p)
}

func (sqliteQuerier) ClearCloudflarePorts(ctx context.Context, db backend.DBTX, p clearPortsParams) error {
	return sqlitegen.New(db).ClearCloudflarePorts(ctx, p)
}

func (sqliteQuerier) ClearCloudflareRecord(ctx context.Context, db backend.DBTX, p clearRecordParams) error {
	return sqlitegen.New(db).ClearCloudflareRecord(ctx, p)
}

func (sqliteQuerier) ClearCloudflareReplace(ctx context.Context, db backend.DBTX, p clearReplaceParams) (int64, error) {
	return sqlitegen.New(db).ClearCloudflareReplace(ctx, p)
}

func (sqliteQuerier) ClearCloudflareTunnel(ctx context.Context, db backend.DBTX, p clearTunnelParams) (int64, error) {
	return sqlitegen.New(db).ClearCloudflareTunnel(ctx, p)
}

func (sqliteQuerier) DeleteCleanCloudflareConnection(ctx context.Context, db backend.DBTX, p deleteCleanParams) (int64, error) {
	return sqlitegen.New(db).DeleteCleanCloudflareConnection(ctx, p)
}

func (sqliteQuerier) DeleteCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) error {
	return sqlitegen.New(db).DeleteCloudflareConnection(ctx, orgID)
}

func (sqliteQuerier) DeleteCloudflareHostname(ctx context.Context, db backend.DBTX, p deleteHostnameParams) error {
	return sqlitegen.New(db).DeleteCloudflareHostname(ctx, p)
}

func (sqliteQuerier) DeleteCloudflareTunnel(ctx context.Context, db backend.DBTX, p deleteTunnelParams) (int64, error) {
	return sqlitegen.New(db).DeleteCloudflareTunnel(ctx, p)
}

func (sqliteQuerier) DeleteRemovingCloudflareHostname(ctx context.Context, db backend.DBTX, p deleteRemovingHostnameParams) (int64, error) {
	return sqlitegen.New(db).DeleteRemovingCloudflareHostname(ctx, p)
}

func (sqliteQuerier) FinishCloudflarePass(ctx context.Context, db backend.DBTX, p finishPassParams) error {
	return sqlitegen.New(db).FinishCloudflarePass(ctx, p)
}

func (sqliteQuerier) ForgetCloudflareHostnames(ctx context.Context, db backend.DBTX, p forgetHostnamesParams) error {
	return sqlitegen.New(db).ForgetCloudflareHostnames(ctx, p)
}

func (sqliteQuerier) ForgetCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) error {
	return sqlitegen.New(db).ForgetCloudflareTunnel(ctx, serverID)
}

func (sqliteQuerier) GetCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) (connectionRow, error) {
	return sqlitegen.New(db).GetCloudflareConnection(ctx, orgID)
}

func (sqliteQuerier) GetCloudflareHostname(ctx context.Context, db backend.DBTX, p getHostnameParams) (hostnameRow, error) {
	return sqlitegen.New(db).GetCloudflareHostname(ctx, p)
}

func (sqliteQuerier) GetCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) (tunnelRow, error) {
	return sqlitegen.New(db).GetCloudflareTunnel(ctx, serverID)
}

func (sqliteQuerier) InsertCloudflareTunnel(ctx context.Context, db backend.DBTX, p insertTunnelParams) error {
	return sqlitegen.New(db).InsertCloudflareTunnel(ctx, p)
}

func (sqliteQuerier) ListCloudflareHostnames(ctx context.Context, db backend.DBTX, orgID string) ([]hostnameRow, error) {
	return sqlitegen.New(db).ListCloudflareHostnames(ctx, orgID)
}

func (sqliteQuerier) ListDisconnectingCloudflareOrgs(ctx context.Context, db backend.DBTX) ([]string, error) {
	return sqlitegen.New(db).ListDisconnectingCloudflareOrgs(ctx)
}

func (sqliteQuerier) ListDueCloudflareTunnels(ctx context.Context, db backend.DBTX, p listDueTunnelsParams) ([]string, error) {
	return sqlitegen.New(db).ListDueCloudflareTunnels(ctx, p)
}

func (sqliteQuerier) ListOrgCloudflareTunnelServers(ctx context.Context, db backend.DBTX, orgID string) ([]string, error) {
	return sqlitegen.New(db).ListOrgCloudflareTunnelServers(ctx, orgID)
}

func (sqliteQuerier) ListServerCloudflareHostnames(ctx context.Context, db backend.DBTX, serverID string) ([]hostnameRow, error) {
	return sqlitegen.New(db).ListServerCloudflareHostnames(ctx, serverID)
}

func (sqliteQuerier) LockCloudflareConnection(ctx context.Context, db backend.DBTX, orgID string) (connectionRow, error) {
	return sqlitegen.New(db).LockCloudflareConnection(ctx, orgID)
}

func (sqliteQuerier) LockCloudflareTunnel(ctx context.Context, db backend.DBTX, serverID string) (tunnelRow, error) {
	return sqlitegen.New(db).LockCloudflareTunnel(ctx, serverID)
}

func (sqliteQuerier) LockOrgCloudflareTunnels(ctx context.Context, db backend.DBTX, orgID string) ([]tunnelRow, error) {
	return sqlitegen.New(db).LockOrgCloudflareTunnels(ctx, orgID)
}

func (sqliteQuerier) LockServerInOrg(ctx context.Context, db backend.DBTX, p lockServerInOrgParams) (string, error) {
	return sqlitegen.New(db).LockServerInOrg(ctx, p)
}

func (sqliteQuerier) MarkCloudflareAppRemoving(ctx context.Context, db backend.DBTX, p markAppRemovingParams) (int64, error) {
	return sqlitegen.New(db).MarkCloudflareAppRemoving(ctx, p)
}

func (sqliteQuerier) MarkCloudflareHostnameRemoving(ctx context.Context, db backend.DBTX, p markHostnameRemovingParams) (int64, error) {
	return sqlitegen.New(db).MarkCloudflareHostnameRemoving(ctx, p)
}

func (sqliteQuerier) MarkCloudflareServerRemoving(ctx context.Context, db backend.DBTX, p markServerRemovingParams) (int64, error) {
	return sqlitegen.New(db).MarkCloudflareServerRemoving(ctx, p)
}

func (sqliteQuerier) RenewCloudflareLease(ctx context.Context, db backend.DBTX, p renewLeaseParams) (int64, error) {
	return sqlitegen.New(db).RenewCloudflareLease(ctx, p)
}

func (sqliteQuerier) SetCloudflareConfigHash(ctx context.Context, db backend.DBTX, p setConfigHashParams) (int64, error) {
	return sqlitegen.New(db).SetCloudflareConfigHash(ctx, p)
}

func (sqliteQuerier) SetCloudflareClaimedAt(ctx context.Context, db backend.DBTX, p setClaimedAtParams) error {
	return sqlitegen.New(db).SetCloudflareClaimedAt(ctx, p)
}

func (sqliteQuerier) SetCloudflareConnectionState(ctx context.Context, db backend.DBTX, p setConnectionStateParams) (int64, error) {
	return sqlitegen.New(db).SetCloudflareConnectionState(ctx, p)
}

func (sqliteQuerier) SetCloudflareHostnamePort(ctx context.Context, db backend.DBTX, p setHostnamePortParams) error {
	return sqlitegen.New(db).SetCloudflareHostnamePort(ctx, p)
}

func (sqliteQuerier) SetCloudflareHostnameResult(ctx context.Context, db backend.DBTX, p setHostnameResultParams) (int64, error) {
	return sqlitegen.New(db).SetCloudflareHostnameResult(ctx, p)
}

func (sqliteQuerier) SetCloudflareReplace(ctx context.Context, db backend.DBTX, p setReplaceParams) (int64, error) {
	return sqlitegen.New(db).SetCloudflareReplace(ctx, p)
}

func (sqliteQuerier) SetCloudflareTunnelIDs(ctx context.Context, db backend.DBTX, p setTunnelIDsParams) (int64, error) {
	return sqlitegen.New(db).SetCloudflareTunnelIDs(ctx, p)
}

func (sqliteQuerier) SetCloudflareZones(ctx context.Context, db backend.DBTX, p setZonesParams) (int64, error) {
	return sqlitegen.New(db).SetCloudflareZones(ctx, p)
}

func (sqliteQuerier) StoreCloudflareReport(ctx context.Context, db backend.DBTX, p storeReportParams) error {
	return sqlitegen.New(db).StoreCloudflareReport(ctx, p)
}

func (sqliteQuerier) TouchCloudflareReport(ctx context.Context, db backend.DBTX, p touchReportParams) error {
	return sqlitegen.New(db).TouchCloudflareReport(ctx, p)
}

func (sqliteQuerier) UpsertCloudflareConnection(ctx context.Context, db backend.DBTX, p upsertConnectionParams) error {
	return sqlitegen.New(db).UpsertCloudflareConnection(ctx, p)
}

func (sqliteQuerier) DeleteCloudflareGrant(ctx context.Context, db backend.DBTX, p deleteGrantParams) (int64, error) {
	return sqlitegen.New(db).DeleteCloudflareGrant(ctx, p)
}

func (sqliteQuerier) DeleteExpiredCloudflareOAuthFlows(ctx context.Context, db backend.DBTX, now types.DateTime) error {
	return sqlitegen.New(db).DeleteExpiredCloudflareOAuthFlows(ctx, now)
}

func (sqliteQuerier) GetCloudflareGrant(ctx context.Context, db backend.DBTX, id string) (grantRow, error) {
	return sqlitegen.New(db).GetCloudflareGrant(ctx, id)
}

func (sqliteQuerier) InsertCloudflareGrant(ctx context.Context, db backend.DBTX, p insertGrantParams) error {
	return sqlitegen.New(db).InsertCloudflareGrant(ctx, p)
}

func (sqliteQuerier) InsertCloudflareOAuthFlow(ctx context.Context, db backend.DBTX, p insertFlowParams) error {
	return sqlitegen.New(db).InsertCloudflareOAuthFlow(ctx, p)
}

func (sqliteQuerier) LeaseCloudflareGrant(ctx context.Context, db backend.DBTX, p leaseGrantParams) (int64, error) {
	return sqlitegen.New(db).LeaseCloudflareGrant(ctx, p)
}

func (sqliteQuerier) LinkCloudflareGrant(ctx context.Context, db backend.DBTX, p linkGrantParams) (int64, error) {
	return sqlitegen.New(db).LinkCloudflareGrant(ctx, p)
}

func (sqliteQuerier) ListRevokingCloudflareGrants(ctx context.Context, db backend.DBTX) ([]grantRow, error) {
	return sqlitegen.New(db).ListRevokingCloudflareGrants(ctx)
}

func (sqliteQuerier) MarkCloudflareGrantsRevoking(ctx context.Context, db backend.DBTX, p markGrantsRevokingParams) error {
	return sqlitegen.New(db).MarkCloudflareGrantsRevoking(ctx, p)
}

func (sqliteQuerier) ReleaseCloudflareGrant(ctx context.Context, db backend.DBTX, p releaseGrantParams) error {
	return sqlitegen.New(db).ReleaseCloudflareGrant(ctx, p)
}

func (sqliteQuerier) RenewCloudflareGrant(ctx context.Context, db backend.DBTX, p renewGrantParams) (int64, error) {
	return sqlitegen.New(db).RenewCloudflareGrant(ctx, p)
}

func (sqliteQuerier) TakeCloudflareOAuthFlow(ctx context.Context, db backend.DBTX, stateHash string) (flowRow, error) {
	return sqlitegen.New(db).TakeCloudflareOAuthFlow(ctx, stateHash)
}
