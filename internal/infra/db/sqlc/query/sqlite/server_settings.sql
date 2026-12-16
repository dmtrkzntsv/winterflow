-- The server_settings mirror (each agent's settings file, as it answered).

-- name: UpsertServerSettings :exec
INSERT INTO server_settings (server_id, settings, updated_at)
VALUES (?, ?, ?)
ON CONFLICT (server_id) DO UPDATE
SET settings = excluded.settings,
    updated_at = excluded.updated_at;

-- name: GetServerSettings :one
SELECT * FROM server_settings WHERE server_id = ?;

-- name: ListServerSettingsByUser :many
-- The stored settings of the servers of the user's organizations.
SELECT ss.server_id, ss.settings
FROM server_settings AS ss
JOIN servers AS s ON s.server_id = ss.server_id
WHERE s.organization_id IN (SELECT organization_id FROM organization_users WHERE user_id = ?)
ORDER BY ss.server_id ASC;
