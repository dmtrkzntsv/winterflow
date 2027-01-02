-- A server's or an organization's rows move to another id. There is one
-- statement for every column that holds such an id, listed by column name in
-- repository/identity; its tests say which one a new column needs.

-- name: LockServerForRekey :one
-- Until the transaction ends nobody can add rows that would be deleted with
-- the old one. It only blocks tables with a foreign key to servers: a row that
-- is added to another one meanwhile keeps the old id (SQLite has one writer
-- anyway).
SELECT server_id FROM servers WHERE server_id = sqlc.arg(server_id);

-- name: LockOrganizationForRekey :one
SELECT organization_id FROM organizations WHERE organization_id = sqlc.arg(organization_id);

-- name: CopyServerRow :exec
-- Every column of servers but the id.
INSERT INTO servers (server_id, organization_id, name, created_at, last_seen, vars_revision, hub_id, disconnected_at)
SELECT CAST(sqlc.arg(to_id) AS TEXT), old.organization_id, old.name, old.created_at, old.last_seen, old.vars_revision, old.hub_id, old.disconnected_at
FROM servers AS old WHERE old.server_id = sqlc.arg(from_id);

-- name: CopyOrganizationRow :exec
-- Every column of organizations but the id.
INSERT INTO organizations (organization_id, name, created_at, icon, color, alert_defaults_seeded, alerts_revision)
SELECT CAST(sqlc.arg(to_id) AS TEXT), old.name, old.created_at, old.icon, old.color, old.alert_defaults_seeded, old.alerts_revision
FROM organizations AS old WHERE old.organization_id = sqlc.arg(from_id);

-- name: RekeyAppsServer :exec
UPDATE apps SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyAppDomainsServer :exec
UPDATE app_domains SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyAlertEventsServer :exec
UPDATE alert_events SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyAlertOverridesServer :exec
UPDATE alert_overrides SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyAlertStatesServer :exec
UPDATE alert_states SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyCloudflareHostnamesServer :exec
UPDATE cloudflare_hostnames SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyCloudflareTunnelsServer :exec
UPDATE cloudflare_tunnels SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyCommandResultsServer :exec
UPDATE command_results SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyCommandRunsServer :exec
UPDATE command_runs SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyMetricSamplesServer :exec
UPDATE metric_samples SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeySecretRequestsServer :exec
UPDATE secret_requests SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyServerCapabilitiesServer :exec
UPDATE server_capabilities SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyServerDomainsServer :exec
UPDATE server_domains SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyServerFeaturesServer :exec
UPDATE server_features SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyServerHistorySyncServer :exec
UPDATE server_history_sync SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyServerIndexRevsServer :exec
UPDATE server_index_revs SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyServerProblemsServer :exec
UPDATE server_problems SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyServerSettingsServer :exec
UPDATE server_settings SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyServerStoragesServer :exec
UPDATE server_storages SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeySharedSecretCiphertextsServer :exec
UPDATE shared_secret_ciphertexts SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeySharedVariablesServer :exec
UPDATE shared_variables SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyTemplateInstancesServer :exec
UPDATE template_instances SET server_id = sqlc.arg(to_id) WHERE server_id = sqlc.arg(from_id);

-- name: RekeyRolloutsServer :exec
UPDATE rollouts SET current_server_id = sqlc.arg(to_id) WHERE current_server_id = sqlc.arg(from_id);

-- name: RekeyRolloutScopesServer :exec
-- A reload's scope (model.ReloadScope, JSON) names servers in its lists and as
-- keys. The quotes make it whole strings only.
UPDATE rollouts
SET scope = replace(scope, '"' || CAST(sqlc.arg(from_id) AS TEXT) || '"', '"' || CAST(sqlc.arg(to_id) AS TEXT) || '"')
WHERE kind = 'vars_reload';

-- name: RekeyRecoveryAccount :exec
-- The account behind the recovery keys is known by the server's id.
UPDATE user_connected_accounts SET external_id = sqlc.arg(to_id)
WHERE provider = sqlc.arg(provider) AND external_id = sqlc.arg(from_id);

-- name: DropServerCertificates :exec
DELETE FROM server_certificates WHERE server_id = sqlc.arg(server_id);

-- name: DropServerRegistrations :exec
DELETE FROM server_registrations WHERE server_id = sqlc.arg(server_id);

-- name: DropServerEnrollments :exec
DELETE FROM agent_enrollments WHERE server_id = sqlc.arg(server_id);

-- name: DropEveryAccessToken :exec
DELETE FROM access_tokens;

-- name: DropEveryOauthCode :exec
DELETE FROM oauth_codes;

-- name: DropEveryOauthGrant :exec
DELETE FROM oauth_grants;

-- name: DropEveryOauthLoginState :exec
DELETE FROM oauth_login_states;

-- name: DropEveryCloudflareOauthFlow :exec
DELETE FROM cloudflare_oauth_flows;

-- name: DropEverySecretRequest :exec
DELETE FROM secret_requests;

-- name: DropEveryHubJoinToken :exec
DELETE FROM hub_join_tokens;

-- name: DropEveryEnrollment :exec
DELETE FROM agent_enrollments;

-- name: GetInstallationValue :one
SELECT value FROM installation WHERE name = sqlc.arg(name);

-- name: SetInstallationValue :exec
INSERT INTO installation (name, value) VALUES (sqlc.arg(name), sqlc.arg(value))
ON CONFLICT (name) DO UPDATE SET value = excluded.value;

-- name: DropServerRow :exec
DELETE FROM servers WHERE server_id = sqlc.arg(server_id);

-- name: RekeyServersOrganization :exec
UPDATE servers SET organization_id = sqlc.arg(to_id) WHERE organization_id = sqlc.arg(from_id);

-- name: RekeyAlertEventsOrganization :exec
UPDATE alert_events SET organization_id = sqlc.arg(to_id) WHERE organization_id = sqlc.arg(from_id);

-- name: RekeyAlertRulesOrganization :exec
UPDATE alert_rules SET organization_id = sqlc.arg(to_id) WHERE organization_id = sqlc.arg(from_id);

-- name: RekeyNotificationChannelsOrganization :exec
UPDATE notification_channels SET organization_id = sqlc.arg(to_id) WHERE organization_id = sqlc.arg(from_id);

-- name: RekeyOrganizationUsersOrganization :exec
UPDATE organization_users SET organization_id = sqlc.arg(to_id) WHERE organization_id = sqlc.arg(from_id);

-- name: RekeyCloudflareConnectionsOrganization :exec
UPDATE cloudflare_connections SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyCloudflareGrantsOrganization :exec
UPDATE cloudflare_grants SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyCloudflareHostnamesOrganization :exec
UPDATE cloudflare_hostnames SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyCloudflareOauthFlowsOrganization :exec
UPDATE cloudflare_oauth_flows SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyCloudflareTunnelsOrganization :exec
UPDATE cloudflare_tunnels SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyCommandResultsOrganization :exec
UPDATE command_results SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyRolloutsOrganization :exec
UPDATE rollouts SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeySecretRequestsOrganization :exec
UPDATE secret_requests SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeySharedVariablesOrganization :exec
UPDATE shared_variables SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyTemplateInstancesOrganization :exec
UPDATE template_instances SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyTemplatesOrganization :exec
UPDATE templates SET org_id = sqlc.arg(to_id) WHERE org_id = sqlc.arg(from_id);

-- name: RekeyRolloutScopeKeysOrganization :exec
-- The organization alone (vars_reload), or before a template's id
-- (model.UpgradeScopeKey).
UPDATE rollouts SET scope_key = replace(scope_key, CAST(sqlc.arg(from_id) AS TEXT), CAST(sqlc.arg(to_id) AS TEXT))
WHERE scope_key = CAST(sqlc.arg(from_id) AS TEXT) OR scope_key LIKE CAST(sqlc.arg(from_id) AS TEXT) || ':%';

-- name: DropOrganizationRow :exec
DELETE FROM organizations WHERE organization_id = sqlc.arg(organization_id);
