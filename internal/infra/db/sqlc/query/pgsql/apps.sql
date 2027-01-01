-- The apps catalog (a reconciled cache of what agents report).

-- name: ListAppsByServer :many
SELECT * FROM apps
WHERE server_id = $1 AND missing_since IS NULL
ORDER BY created_at ASC, app_id ASC;

-- ListAppIDsByServer includes the missing apps: their samples are kept.
-- name: ListAppIDsByServer :many
SELECT app_id FROM apps WHERE server_id = $1;

-- ListAppPresence is every stored app of a server, the missing ones too.
-- A sync reads it first, locking the rows in app id order.
-- name: ListAppPresence :many
SELECT app_id, missing_since FROM apps WHERE server_id = $1
ORDER BY app_id ASC
FOR UPDATE;

-- GetApp reads an app its agent reports (a missing one is not found).
-- name: GetApp :one
SELECT * FROM apps WHERE app_id = $1 AND missing_since IS NULL;

-- GetAppServer is the server that has the app, a missing one too.
-- name: GetAppServer :one
SELECT server_id FROM apps WHERE app_id = $1;

-- UpsertApp changes a stored app only on its own server (else 0 rows), and
-- one that was missing is back.
-- name: UpsertApp :execrows
INSERT INTO apps (app_id, server_id, template_id, name, version, icon, color, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (app_id) DO UPDATE
SET name = EXCLUDED.name,
    version = EXCLUDED.version,
    icon = EXCLUDED.icon,
    color = EXCLUDED.color,
    template_id = EXCLUDED.template_id,
    missing_since = NULL
WHERE apps.server_id = EXCLUDED.server_id;

-- name: MarkAppMissing :exec
UPDATE apps SET missing_since = sqlc.arg(missing_since)
WHERE server_id = sqlc.arg(server_id) AND app_id = sqlc.arg(app_id) AND missing_since IS NULL;

-- name: UnhideApp :exec
UPDATE apps SET missing_since = NULL WHERE server_id = $1 AND app_id = $2;

-- GetMissingAppServer is the other server of the same organization that
-- still keeps the app as missing: the app has moved.
-- name: GetMissingAppServer :one
SELECT a.server_id FROM apps AS a
JOIN servers AS s ON s.server_id = a.server_id
WHERE a.app_id = sqlc.arg(app_id) AND a.server_id <> sqlc.arg(server_id) AND a.missing_since IS NOT NULL
  AND s.organization_id = (SELECT o.organization_id FROM servers AS o WHERE o.server_id = sqlc.arg(server_id))
FOR UPDATE OF a;

-- name: DeleteApp :exec
DELETE FROM apps WHERE server_id = $1 AND app_id = $2;

-- name: RenameApp :exec
UPDATE apps SET name = $1 WHERE server_id = $2 AND app_id = $3;
