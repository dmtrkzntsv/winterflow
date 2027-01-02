-- Cloudflare connections, tunnels and hostname claims.
--
-- Locks, in this order: the servers row, apps rows, the tunnel row (several:
-- by server_id), the connection, hostname rows. The tunnel row is the mutex of
-- a server's claims: each writer below that has no lease condition of its own
-- runs in a transaction that locked it.

-- LockServerInOrg keeps the server from being deleted until the end of the
-- transaction. No row: it is gone, left the cloud, or is another
-- organization's.
-- name: LockServerInOrg :one
SELECT server_id FROM servers
WHERE server_id = sqlc.arg(server_id) AND organization_id = sqlc.arg(org_id)
  AND disconnected_at IS NULL
FOR KEY SHARE;

-- name: GetCloudflareConnection :one
SELECT * FROM cloudflare_connections WHERE org_id = sqlc.arg(org_id);

-- LockCloudflareConnection keeps the connection from changing until the end
-- of the transaction.
-- name: LockCloudflareConnection :one
SELECT * FROM cloudflare_connections WHERE org_id = sqlc.arg(org_id)
FOR SHARE;

-- name: UpsertCloudflareConnection :exec
INSERT INTO cloudflare_connections (org_id, account_id, account_name, token_encrypted, state, zones, zones_at, error, grant_id, created_at, updated_at)
VALUES (sqlc.arg(org_id), sqlc.arg(account_id), sqlc.arg(account_name), sqlc.arg(token_encrypted), sqlc.arg(state), sqlc.arg(zones), sqlc.arg(zones_at), sqlc.arg(error), sqlc.arg(grant_id), sqlc.arg(created_at), sqlc.arg(updated_at))
ON CONFLICT (org_id) DO UPDATE
SET account_id = EXCLUDED.account_id,
    account_name = EXCLUDED.account_name,
    token_encrypted = EXCLUDED.token_encrypted,
    state = EXCLUDED.state,
    zones = EXCLUDED.zones,
    zones_at = EXCLUDED.zones_at,
    error = EXCLUDED.error,
    grant_id = EXCLUDED.grant_id,
    updated_at = EXCLUDED.updated_at;

-- SetCloudflareConnectionState: a refused token never undoes a disconnect.
-- name: SetCloudflareConnectionState :execrows
UPDATE cloudflare_connections
SET state = CASE WHEN state = 'disconnecting' AND CAST(sqlc.arg(state) AS TEXT) = 'unauthorized' THEN state ELSE CAST(sqlc.arg(state) AS TEXT) END,
    error = sqlc.arg(error), updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND token_encrypted = sqlc.arg(token_encrypted);

-- SetCloudflareZones: a token that lists zones is accepted again.
-- name: SetCloudflareZones :execrows
UPDATE cloudflare_connections
SET error = CASE WHEN state = 'unauthorized' THEN '' ELSE error END,
    state = CASE WHEN state = 'unauthorized' THEN 'active' ELSE state END,
    zones = sqlc.arg(zones), zones_at = sqlc.arg(zones_at), updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND token_encrypted = sqlc.arg(token_encrypted);

-- DeleteCleanCloudflareConnection runs after the org's tunnel rows were
-- locked, so no worker stores an id between the check and the delete. A lease
-- that has not run out may be a pass about to make something.
-- name: DeleteCleanCloudflareConnection :execrows
DELETE FROM cloudflare_connections
WHERE cloudflare_connections.org_id = sqlc.arg(org_id) AND cloudflare_connections.state = 'disconnecting'
  AND NOT EXISTS (
    SELECT 1 FROM cloudflare_tunnels AS t
    WHERE t.org_id = cloudflare_connections.org_id AND (t.tunnel_id <> '' OR t.create_id <> '' OR t.lease_until > sqlc.arg(now)))
  AND NOT EXISTS (
    SELECT 1 FROM cloudflare_hostnames AS h
    WHERE h.org_id = cloudflare_connections.org_id AND (h.record_id <> '' OR h.create_id <> ''));

-- name: ListDisconnectingCloudflareOrgs :many
SELECT org_id FROM cloudflare_connections WHERE state = 'disconnecting' ORDER BY org_id ASC;

-- name: DeleteCloudflareConnection :exec
DELETE FROM cloudflare_connections WHERE org_id = sqlc.arg(org_id);

-- name: InsertCloudflareTunnel :exec
INSERT INTO cloudflare_tunnels (server_id, org_id)
VALUES (sqlc.arg(server_id), sqlc.arg(org_id))
ON CONFLICT (server_id) DO NOTHING;

-- name: GetCloudflareTunnel :one
SELECT * FROM cloudflare_tunnels WHERE server_id = sqlc.arg(server_id);

-- name: LockCloudflareTunnel :one
SELECT * FROM cloudflare_tunnels WHERE server_id = sqlc.arg(server_id)
FOR UPDATE;

-- name: LockOrgCloudflareTunnels :many
SELECT * FROM cloudflare_tunnels WHERE org_id = sqlc.arg(org_id)
ORDER BY server_id ASC
FOR UPDATE;

-- ListOrgCloudflareTunnelServers waits for no lock.
-- name: ListOrgCloudflareTunnelServers :many
SELECT server_id FROM cloudflare_tunnels WHERE org_id = sqlc.arg(org_id);

-- name: BumpCloudflareTunnel :exec
UPDATE cloudflare_tunnels SET want_rev = want_rev + 1, next_at = NULL, attempts = 0
WHERE server_id = sqlc.arg(server_id);

-- TouchCloudflareReport takes a report that says what the stored one says.
-- name: TouchCloudflareReport :exec
UPDATE cloudflare_tunnels
SET epoch = sqlc.arg(epoch), seq = sqlc.arg(seq), reported_at = sqlc.arg(reported_at)
WHERE server_id = sqlc.arg(server_id);

-- name: StoreCloudflareReport :exec
UPDATE cloudflare_tunnels
SET report = sqlc.arg(report), epoch = sqlc.arg(epoch), seq = sqlc.arg(seq), reported_at = sqlc.arg(reported_at)
WHERE server_id = sqlc.arg(server_id);

-- name: ListDueCloudflareTunnels :many
SELECT server_id FROM cloudflare_tunnels
WHERE (want_rev > done_rev OR verified_at <= sqlc.arg(verified_before))
  AND (next_at IS NULL OR next_at <= sqlc.arg(next_before))
  AND (lease_until IS NULL OR lease_until <= sqlc.arg(lease_before))
ORDER BY server_id ASC;

-- AcquireCloudflareLease sets next_at too: a bump during the pass sets it
-- back to NULL, which is how the pass's end sees it.
-- name: AcquireCloudflareLease :exec
UPDATE cloudflare_tunnels
SET lease_owner = sqlc.arg(lease_owner), lease_gen = lease_gen + 1, lease_until = sqlc.arg(lease_until), next_at = sqlc.arg(next_at)
WHERE server_id = sqlc.arg(server_id);

-- name: RenewCloudflareLease :execrows
UPDATE cloudflare_tunnels SET lease_until = sqlc.arg(lease_until)
WHERE server_id = sqlc.arg(server_id) AND lease_owner = sqlc.arg(lease_owner) AND lease_gen = sqlc.arg(lease_gen);

-- name: FinishCloudflarePass :exec
UPDATE cloudflare_tunnels
SET done_rev = sqlc.arg(done_rev), next_at = sqlc.arg(next_at), attempts = sqlc.arg(attempts), error = sqlc.arg(error),
    verified_at = sqlc.arg(verified_at), lease_owner = '', lease_until = NULL
WHERE server_id = sqlc.arg(server_id);

-- name: SetCloudflareTunnelIDs :execrows
UPDATE cloudflare_tunnels SET create_id = sqlc.arg(create_id), tunnel_id = sqlc.arg(tunnel_id)
WHERE server_id = sqlc.arg(server_id) AND lease_owner = sqlc.arg(lease_owner) AND lease_gen = sqlc.arg(lease_gen);

-- name: SetCloudflareConfigHash :execrows
UPDATE cloudflare_tunnels SET config_hash = sqlc.arg(config_hash)
WHERE server_id = sqlc.arg(server_id) AND lease_owner = sqlc.arg(lease_owner) AND lease_gen = sqlc.arg(lease_gen);

-- name: ClearCloudflareTunnel :execrows
UPDATE cloudflare_tunnels SET create_id = '', tunnel_id = '', config_hash = '', verified_at = NULL
WHERE server_id = sqlc.arg(server_id) AND tunnel_id = sqlc.arg(tunnel_id);

-- ForgetCloudflareTunnel fences off a pass that is under way. lease_owner
-- stays, so the next acquisition reads as a takeover.
-- name: ForgetCloudflareTunnel :exec
UPDATE cloudflare_tunnels
SET create_id = '', tunnel_id = '', config_hash = '', verified_at = NULL, error = '',
    lease_gen = lease_gen + 1, lease_until = NULL,
    want_rev = want_rev + 1, next_at = NULL, attempts = 0
WHERE server_id = sqlc.arg(server_id);

-- name: DeleteCloudflareTunnel :execrows
DELETE FROM cloudflare_tunnels
WHERE cloudflare_tunnels.server_id = sqlc.arg(server_id) AND cloudflare_tunnels.want_rev = sqlc.arg(want_rev)
  AND NOT EXISTS (SELECT 1 FROM cloudflare_hostnames AS h WHERE h.server_id = cloudflare_tunnels.server_id);

-- ClaimCloudflareHostname changes no row when another app or server has the
-- hostname. A claim that was being removed starts over: its old port may be
-- another app's by now.
-- name: ClaimCloudflareHostname :execrows
INSERT INTO cloudflare_hostnames (org_id, hostname, server_id, app_id, claimed_at, updated_at)
VALUES (sqlc.arg(org_id), sqlc.arg(hostname), sqlc.arg(server_id), sqlc.arg(app_id), sqlc.arg(claimed_at), sqlc.arg(updated_at))
ON CONFLICT (org_id, hostname) DO UPDATE
SET claimed_at = EXCLUDED.claimed_at,
    port = CASE WHEN cloudflare_hostnames.removing THEN NULL ELSE cloudflare_hostnames.port END,
    replace = CASE WHEN cloudflare_hostnames.removing THEN '[]' ELSE cloudflare_hostnames.replace END,
    removing = FALSE,
    updated_at = EXCLUDED.updated_at
WHERE cloudflare_hostnames.server_id = EXCLUDED.server_id AND cloudflare_hostnames.app_id = EXCLUDED.app_id;

-- name: GetCloudflareHostname :one
SELECT * FROM cloudflare_hostnames WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname);

-- name: ListCloudflareHostnames :many
SELECT * FROM cloudflare_hostnames WHERE org_id = sqlc.arg(org_id) ORDER BY hostname ASC;

-- name: ListServerCloudflareHostnames :many
SELECT * FROM cloudflare_hostnames WHERE server_id = sqlc.arg(server_id) ORDER BY hostname ASC;

-- name: SetCloudflareHostnamePort :exec
UPDATE cloudflare_hostnames SET port = sqlc.arg(port), updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname);

-- name: MarkCloudflareHostnameRemoving :execrows
UPDATE cloudflare_hostnames SET removing = TRUE, updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname) AND server_id = sqlc.arg(server_id) AND removing = FALSE;

-- name: SetCloudflareClaimedAt :exec
UPDATE cloudflare_hostnames SET claimed_at = sqlc.arg(claimed_at), updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname);

-- name: MarkCloudflareAppRemoving :execrows
UPDATE cloudflare_hostnames SET removing = TRUE, updated_at = sqlc.arg(updated_at)
WHERE server_id = sqlc.arg(server_id) AND app_id = sqlc.arg(app_id) AND removing = FALSE;

-- name: MarkCloudflareServerRemoving :execrows
UPDATE cloudflare_hostnames SET removing = TRUE, updated_at = sqlc.arg(updated_at)
WHERE server_id = sqlc.arg(server_id) AND removing = FALSE;

-- name: SetCloudflareReplace :execrows
UPDATE cloudflare_hostnames SET replace = sqlc.arg(records), error = '', updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname) AND server_id = sqlc.arg(server_id) AND removing = FALSE;

-- name: ClearCloudflareReplace :execrows
UPDATE cloudflare_hostnames SET replace = '[]', updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname) AND server_id = sqlc.arg(server_id) AND replace = sqlc.arg(consumed);

-- name: SetCloudflareHostnameResult :execrows
UPDATE cloudflare_hostnames
SET zone_id = sqlc.arg(zone_id), create_id = sqlc.arg(create_id), record_id = sqlc.arg(record_id), state = sqlc.arg(state),
    conflict = sqlc.arg(conflict), error = sqlc.arg(error), updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname) AND server_id = sqlc.arg(server_id);

-- name: ClearCloudflareRecord :exec
UPDATE cloudflare_hostnames
SET create_id = '', record_id = '', state = CASE WHEN state = 'active' THEN 'pending' ELSE state END, updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname) AND server_id = sqlc.arg(server_id) AND record_id = sqlc.arg(record_id);

-- ClearCloudflarePorts leaves a claim that was never reported as it is.
-- name: ClearCloudflarePorts :exec
UPDATE cloudflare_hostnames SET port = 0, updated_at = sqlc.arg(updated_at)
WHERE server_id = sqlc.arg(server_id) AND port IS NOT NULL;

-- name: ForgetCloudflareHostnames :exec
UPDATE cloudflare_hostnames
SET zone_id = '', create_id = '', record_id = '', state = 'pending', conflict = '[]', replace = '[]', error = '',
    port = CASE WHEN port IS NULL THEN NULL ELSE 0 END, updated_at = sqlc.arg(updated_at)
WHERE org_id = sqlc.arg(org_id);

-- name: DeleteRemovingCloudflareHostname :execrows
DELETE FROM cloudflare_hostnames
WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname) AND server_id = sqlc.arg(server_id) AND removing = TRUE;

-- name: DeleteCloudflareHostname :exec
DELETE FROM cloudflare_hostnames WHERE org_id = sqlc.arg(org_id) AND hostname = sqlc.arg(hostname);

-- Connecting with OAuth: the sign-ins under way and the grants.

-- name: InsertCloudflareOAuthFlow :exec
INSERT INTO cloudflare_oauth_flows (state_hash, flow_hash, org_id, user_id, verifier, expires_at)
VALUES (sqlc.arg(state_hash), sqlc.arg(flow_hash), sqlc.arg(org_id), sqlc.arg(user_id), sqlc.arg(verifier), sqlc.arg(expires_at));

-- TakeCloudflareOAuthFlow consumes a flow: of two callbacks one gets it.
-- name: TakeCloudflareOAuthFlow :one
DELETE FROM cloudflare_oauth_flows WHERE state_hash = sqlc.arg(state_hash)
RETURNING *;

-- name: DeleteExpiredCloudflareOAuthFlows :exec
DELETE FROM cloudflare_oauth_flows WHERE expires_at <= sqlc.arg(now);

-- name: InsertCloudflareGrant :exec
INSERT INTO cloudflare_grants (grant_id, org_id, user_id, access_encrypted, refresh_encrypted, expires_at, created_at)
VALUES (sqlc.arg(grant_id), sqlc.arg(org_id), sqlc.arg(user_id), sqlc.arg(access_encrypted), sqlc.arg(refresh_encrypted), sqlc.arg(expires_at), sqlc.arg(created_at));

-- name: GetCloudflareGrant :one
SELECT * FROM cloudflare_grants WHERE grant_id = sqlc.arg(grant_id);

-- LinkCloudflareGrant takes a grant for a connection, once and for good.
-- name: LinkCloudflareGrant :execrows
UPDATE cloudflare_grants SET linked_at = sqlc.arg(now)
WHERE grant_id = sqlc.arg(grant_id) AND org_id = sqlc.arg(org_id) AND user_id = sqlc.arg(user_id)
  AND linked_at IS NULL AND revoking_at IS NULL AND created_at > sqlc.arg(since);

-- name: LeaseCloudflareGrant :execrows
UPDATE cloudflare_grants SET renew_owner = sqlc.arg(owner), renew_until = sqlc.arg(until)
WHERE grant_id = sqlc.arg(grant_id) AND gen = sqlc.arg(gen) AND revoking_at IS NULL
  AND (renew_until IS NULL OR renew_until <= sqlc.arg(now));

-- name: ReleaseCloudflareGrant :exec
UPDATE cloudflare_grants SET renew_owner = '', renew_until = NULL
WHERE grant_id = sqlc.arg(grant_id) AND renew_owner = sqlc.arg(owner);

-- RenewCloudflareGrant asks for the generation, not for the lease: a late
-- answer still holds the only refresh token that works.
-- name: RenewCloudflareGrant :execrows
UPDATE cloudflare_grants
SET access_encrypted = sqlc.arg(access_encrypted), refresh_encrypted = sqlc.arg(refresh_encrypted), expires_at = sqlc.arg(expires_at),
    gen = gen + 1, renew_owner = '', renew_until = NULL
WHERE grant_id = sqlc.arg(grant_id) AND gen = sqlc.arg(gen);

-- MarkCloudflareGrantsRevoking ends the grants nobody linked in time and
-- those whose connection is gone, but none that is being renewed.
-- name: MarkCloudflareGrantsRevoking :exec
UPDATE cloudflare_grants SET revoking_at = sqlc.arg(now)
WHERE cloudflare_grants.revoking_at IS NULL AND (cloudflare_grants.renew_until IS NULL OR cloudflare_grants.renew_until <= sqlc.arg(now))
  AND ((cloudflare_grants.linked_at IS NULL AND cloudflare_grants.created_at <= sqlc.arg(before))
    OR (cloudflare_grants.linked_at <= sqlc.arg(before) AND NOT EXISTS (
      SELECT 1 FROM cloudflare_connections AS c WHERE c.grant_id = cloudflare_grants.grant_id)));

-- name: ListRevokingCloudflareGrants :many
SELECT * FROM cloudflare_grants WHERE revoking_at IS NOT NULL ORDER BY revoking_at, grant_id LIMIT 50;

-- name: DeleteCloudflareGrant :execrows
DELETE FROM cloudflare_grants WHERE grant_id = sqlc.arg(grant_id) AND gen = sqlc.arg(gen);
