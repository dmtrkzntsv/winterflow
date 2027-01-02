-- server_history_sync: how far each server's history is complete here.

-- name: GetServerHistorySync :one
SELECT s.created_at, h.metrics_synced_at, h.runs_synced_at, h.day_asked_at
FROM servers AS s
LEFT JOIN server_history_sync AS h ON h.server_id = s.server_id
WHERE s.server_id = sqlc.arg(server_id);

-- The times never go back, whichever process writes last. Nothing is stored
-- for a server that is gone.

-- name: AdvanceMetricsSync :exec
INSERT INTO server_history_sync (server_id, metrics_synced_at)
SELECT s.server_id, CAST(sqlc.arg(synced_at) AS INTEGER) FROM servers AS s WHERE s.server_id = sqlc.arg(server_id)
ON CONFLICT (server_id) DO UPDATE SET metrics_synced_at = excluded.metrics_synced_at
WHERE server_history_sync.metrics_synced_at IS NULL OR server_history_sync.metrics_synced_at < excluded.metrics_synced_at;

-- name: AdvanceRunsSync :exec
INSERT INTO server_history_sync (server_id, runs_synced_at)
SELECT s.server_id, CAST(sqlc.arg(synced_at) AS INTEGER) FROM servers AS s WHERE s.server_id = sqlc.arg(server_id)
ON CONFLICT (server_id) DO UPDATE SET runs_synced_at = excluded.runs_synced_at
WHERE server_history_sync.runs_synced_at IS NULL OR server_history_sync.runs_synced_at < excluded.runs_synced_at;

-- name: AdvanceDayAsked :exec
INSERT INTO server_history_sync (server_id, day_asked_at)
SELECT s.server_id, CAST(sqlc.arg(synced_at) AS INTEGER) FROM servers AS s WHERE s.server_id = sqlc.arg(server_id)
ON CONFLICT (server_id) DO UPDATE SET day_asked_at = excluded.day_asked_at
WHERE server_history_sync.day_asked_at IS NULL OR server_history_sync.day_asked_at < excluded.day_asked_at;
