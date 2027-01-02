-- Organizations and memberships.

-- name: InsertOrganization :exec
INSERT INTO organizations (organization_id, name, created_at)
VALUES ($1, $2, $3);

-- name: GetOrganization :one
SELECT * FROM organizations WHERE organization_id = $1;

-- name: UpdateOrganization :execrows
UPDATE organizations SET name = $1, icon = $2, color = $3
WHERE organization_id = $4;

-- name: InsertOrganizationUser :exec
INSERT INTO organization_users (organization_id, user_id, role, created_at)
VALUES ($1, $2, $3, $4);

-- name: GetServerOrganizationID :one
SELECT organization_id FROM servers WHERE server_id = $1;

-- name: GetPrimaryOrganizationID :one
SELECT organization_id FROM organization_users
WHERE user_id = $1
ORDER BY created_at ASC
LIMIT 1;

-- LockOrganizationMember re-reads and row-locks the caller's membership
-- inside RemoveMember's transaction, so two members removing each other
-- concurrently cannot empty the org.
-- name: LockOrganizationMember :one
SELECT user_id FROM organization_users
WHERE organization_id = $1 AND user_id = $2
FOR UPDATE;

-- name: IsOrganizationMember :one
SELECT EXISTS (
    SELECT 1 FROM organization_users WHERE organization_id = $1 AND user_id = $2
);

-- name: ListOrganizationMembers :many
SELECT u.user_id, u.name, u.avatar, u.created_at, u.last_seen
FROM organization_users AS ou
JOIN users AS u ON u.user_id = ou.user_id
WHERE ou.organization_id = $1
ORDER BY ou.created_at ASC, ou.user_id ASC;

-- name: DeleteMemberships :exec
DELETE FROM organization_users WHERE user_id = $1;

-- name: DeleteEmptyOrganizations :exec
-- Those that no row but a membership names, and not the given one.
-- Three of the tables have the id as text.
DELETE FROM organizations
WHERE organizations.organization_id <> $1
  AND NOT EXISTS (SELECT 1 FROM servers x WHERE x.organization_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM alert_events x WHERE x.organization_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM alert_rules x WHERE x.organization_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM notification_channels x WHERE x.organization_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM cloudflare_connections x WHERE x.org_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM cloudflare_grants x WHERE x.org_id = organizations.organization_id::text)
  AND NOT EXISTS (SELECT 1 FROM cloudflare_hostnames x WHERE x.org_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM cloudflare_oauth_flows x WHERE x.org_id = organizations.organization_id::text)
  AND NOT EXISTS (SELECT 1 FROM cloudflare_tunnels x WHERE x.org_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM command_results x WHERE x.org_id = organizations.organization_id::text)
  AND NOT EXISTS (SELECT 1 FROM rollouts x WHERE x.org_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM secret_requests x WHERE x.org_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM shared_variables x WHERE x.org_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM template_instances x WHERE x.org_id = organizations.organization_id)
  AND NOT EXISTS (SELECT 1 FROM templates x WHERE x.org_id = organizations.organization_id);
