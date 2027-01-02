-- Servers, their capabilities/features, registrations and certificates.

-- name: ListServersByUser :many
SELECT * FROM servers
WHERE organization_id IN (SELECT organization_id FROM organization_users WHERE user_id = $1)
ORDER BY created_at ASC, server_id ASC;

-- name: ListCapabilitiesByUser :many
SELECT c.server_id, c.name, c.value
FROM server_capabilities AS c
JOIN servers AS s ON s.server_id = c.server_id
WHERE s.organization_id IN (SELECT organization_id FROM organization_users WHERE user_id = $1)
ORDER BY c.server_id ASC, c.name ASC;

-- name: ListFeaturesByUser :many
SELECT f.server_id, f.name, f.is_enabled
FROM server_features AS f
JOIN servers AS s ON s.server_id = f.server_id
WHERE s.organization_id IN (SELECT organization_id FROM organization_users WHERE user_id = $1)
ORDER BY f.server_id ASC, f.name ASC;

-- name: ListServerUserIDs :many
SELECT user_id FROM organization_users
WHERE organization_id IN (SELECT organization_id FROM servers WHERE server_id = $1);

-- name: ListOrgUserIDs :many
-- The ids of an organization's members (the audience of its rollout events).
SELECT user_id FROM organization_users WHERE organization_id = $1;

-- name: UserOwnsServer :one
SELECT EXISTS (
    SELECT 1 FROM servers
    WHERE server_id = $1
      AND organization_id IN (SELECT organization_id FROM organization_users WHERE user_id = $2)
);

-- name: ServerInOrganization :one
-- Whether the server belongs to the organization (instance routes act for
-- the caller's primary organization only).
SELECT EXISTS (SELECT 1 FROM servers WHERE server_id = $1 AND organization_id = $2);

-- name: HasAnyServer :one
SELECT EXISTS (SELECT 1 FROM servers);

-- name: GetFirstServerID :one
SELECT server_id FROM servers ORDER BY created_at ASC, server_id ASC LIMIT 1;

-- name: InsertServer :exec
INSERT INTO servers (server_id, organization_id, name, created_at)
VALUES ($1, $2, $3, $4);

-- name: TouchServerLastSeen :exec
-- Nothing for a server that left the cloud: its last report stays the last.
UPDATE servers SET last_seen = $1 WHERE server_id = $2 AND disconnected_at IS NULL;

-- name: UpsertCapability :exec
INSERT INTO server_capabilities (server_id, name, value, updated_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (server_id, name) DO UPDATE
SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at;

-- name: UpsertFeature :exec
INSERT INTO server_features (server_id, name, is_enabled)
VALUES ($1, $2, $3)
ON CONFLICT (server_id, name) DO UPDATE
SET is_enabled = EXCLUDED.is_enabled;

-- name: GetServerFeature :one
SELECT is_enabled FROM server_features WHERE server_id = $1 AND name = $2;

-- name: DisableServerFeatures :exec
-- Before a capabilities report's upserts: a feature the agent no longer
-- reports reads disabled.
UPDATE server_features SET is_enabled = FALSE WHERE server_id = $1;

-- name: DeleteServerProblems :execrows
-- After a capabilities report without the server settings: the agent no
-- longer reports problems.
DELETE FROM server_problems WHERE server_id = $1;

-- name: GetCapability :one
SELECT value FROM server_capabilities WHERE server_id = $1 AND name = $2;

-- name: InsertRegistration :exec
INSERT INTO server_registrations (server_id, certificate_id, hostname, code, expires_at, certificate, certificate_expires_at, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: DeleteRegistration :exec
DELETE FROM server_registrations WHERE server_id = $1;

-- name: DeleteAllRegistrations :exec
DELETE FROM server_registrations;

-- name: GetRegistrationByCode :one
SELECT * FROM server_registrations WHERE code = $1;

-- name: GetLatestRegistrationCode :one
SELECT code FROM server_registrations ORDER BY created_at DESC LIMIT 1;

-- name: InsertCertificate :exec
INSERT INTO server_certificates (certificate_id, server_id, certificate, is_active, expires_at, created_at)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: GetServerHub :one
-- The hub the server was assigned to (NULL: none; no row: no server), and
-- when it left the cloud (NULL: it has not).
SELECT hub_id, disconnected_at FROM servers WHERE server_id = $1;

-- name: SetServerHub :execrows
-- Moves a server to another hub only while it is still on from_hub (empty for
-- none) and has not left the cloud: a replica that moved it first wins, the
-- caller reads that hub.
UPDATE servers SET hub_id = sqlc.arg(to_hub)
WHERE server_id = sqlc.arg(server_id) AND COALESCE(hub_id, '') = sqlc.arg(from_hub) AND disconnected_at IS NULL;

-- name: CountServersByHub :many
-- How many servers each hub carries (the hub picker's assigned counts); one
-- that left the cloud takes no place.
SELECT hub_id, count(*) AS servers FROM servers
WHERE hub_id IS NOT NULL AND disconnected_at IS NULL
GROUP BY hub_id
ORDER BY hub_id;

-- name: DeleteServerRow :one
-- Cascades to the server's certificates, capabilities, features, apps,
-- storages, shared variables, metrics, alerts and template instances.
DELETE FROM servers WHERE server_id = $1 RETURNING server_id;

-- name: DeleteServerDomainRows :exec
-- app_domains carries no foreign key to servers.
DELETE FROM app_domains WHERE server_id = $1;

-- name: DeleteServerEnrollments :exec
-- agent_enrollments.server_id carries no foreign key either; the row holds
-- the issued certificate.
DELETE FROM agent_enrollments WHERE server_id = $1;

-- name: GetActiveServerCertificate :one
-- The newest active certificate of a server (no row: none).
SELECT certificate FROM server_certificates
WHERE server_id = $1 AND is_active = TRUE
ORDER BY created_at DESC
LIMIT 1;

-- name: GetServerLeaveCertificate :one
-- The certificate a server's disconnect request is checked against: the
-- newest active one or, once the server left the cloud and none is active
-- any more, its newest (no row: none).
SELECT c.certificate FROM server_certificates AS c
JOIN servers AS s ON s.server_id = c.server_id
WHERE s.server_id = $1 AND (c.is_active = TRUE OR s.disconnected_at IS NOT NULL)
ORDER BY c.created_at DESC
LIMIT 1;

-- name: LockServerForDisconnect :one
-- Holds the server row until the end of the transaction, against every
-- writer that holds it too (a claim, a report, a delete). Answers the id as
-- it is stored.
SELECT server_id FROM servers WHERE server_id = $1
FOR UPDATE;

-- name: DisconnectServer :execrows
-- The first disconnect dates it, a repeated one changes nothing.
UPDATE servers SET disconnected_at = $1 WHERE server_id = $2 AND disconnected_at IS NULL;

-- name: DeactivateServerCertificates :exec
UPDATE server_certificates SET is_active = FALSE WHERE server_id = $1;

-- name: DeleteServerAlertStates :exec
-- Nothing would ever end the alerts of a server that no longer reports.
DELETE FROM alert_states WHERE server_id = $1;

-- name: RenameServer :exec
UPDATE servers SET name = $1 WHERE server_id = $2;
