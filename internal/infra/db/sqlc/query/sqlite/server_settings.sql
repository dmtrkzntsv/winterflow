-- The server_settings mirror (each agent's settings file, as it answered).

-- name: UpsertServerSettings :exec
INSERT INTO server_settings (server_id, settings, updated_at)
VALUES (?, ?, ?)
ON CONFLICT (server_id) DO UPDATE
SET settings = excluded.settings,
    updated_at = excluded.updated_at;

-- name: GetServerSettings :one
SELECT * FROM server_settings WHERE server_id = ?;
