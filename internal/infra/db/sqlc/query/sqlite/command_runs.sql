-- The history of app command runs (command_runs).

-- LockServerForRuns locks the server's row on Postgres; SQLite has no row
-- locks. No row: the server is gone or left the cloud.
-- name: LockServerForRuns :one
SELECT server_id FROM servers WHERE server_id = ? AND disconnected_at IS NULL;

-- name: LockAppOnServer :one
-- LockAppOnServer reads the app's row on the server inside a run write's
-- transaction: it is the existence check and serializes the writes (and
-- the pruning) of one app. SQLite has no row locks (its writers are
-- serialized), so this is a plain SELECT; Postgres adds FOR UPDATE.
SELECT app_id FROM apps WHERE app_id = ? AND server_id = ?;

-- name: UpsertCommandRun :exec
-- A later start replaces the row; an earlier one changes nothing. At the same
-- start a live row takes any record and an ended one only an ended record;
-- of two ends, one that was seen is never replaced by lost, which is only
-- concluded.
INSERT INTO command_runs (
    server_id, app_id, run_id, command, service, argv, argv_truncated, run_user, workdir, variables,
    status, exit_code, started_at, ended_at, timeout_seconds, output_bytes, truncated, output_lost,
    error, started_by, started_by_user
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (server_id, app_id, run_id) DO UPDATE
SET command = excluded.command,
    service = excluded.service,
    argv = excluded.argv,
    argv_truncated = excluded.argv_truncated,
    run_user = excluded.run_user,
    workdir = excluded.workdir,
    variables = excluded.variables,
    status = excluded.status,
    exit_code = excluded.exit_code,
    started_at = excluded.started_at,
    ended_at = excluded.ended_at,
    timeout_seconds = excluded.timeout_seconds,
    output_bytes = excluded.output_bytes,
    truncated = excluded.truncated,
    output_lost = excluded.output_lost,
    error = excluded.error,
    started_by = excluded.started_by,
    started_by_user = excluded.started_by_user
WHERE excluded.started_at > command_runs.started_at
   OR (excluded.started_at = command_runs.started_at
       AND (command_runs.ended_at IS NULL
            OR (excluded.ended_at IS NOT NULL
                AND (excluded.status <> 'lost' OR command_runs.status = 'lost'))));

-- name: ListLiveCommandRunKeys :many
SELECT app_id, run_id, started_at FROM command_runs
WHERE server_id = ? AND ended_at IS NULL
ORDER BY app_id, run_id;

-- name: MarkCommandRunLost :execrows
UPDATE command_runs
SET status = 'lost', ended_at = sqlc.arg(ended_at), error = sqlc.arg(error)
WHERE server_id = sqlc.arg(server_id) AND app_id = sqlc.arg(app_id) AND run_id = sqlc.arg(run_id)
  AND started_at = sqlc.arg(started_at) AND ended_at IS NULL;

-- name: PruneCommandRuns :execrows
-- Deletes the app's ended runs beyond the newest keep.
DELETE FROM command_runs
WHERE command_runs.server_id = sqlc.arg(server_id) AND command_runs.app_id = sqlc.arg(app_id)
  AND command_runs.ended_at IS NOT NULL
  AND command_runs.run_id NOT IN (
    SELECT k.run_id FROM command_runs AS k
    WHERE k.server_id = sqlc.arg(server_id) AND k.app_id = sqlc.arg(app_id) AND k.ended_at IS NOT NULL
    ORDER BY k.started_at DESC, k.run_id DESC
    LIMIT sqlc.arg(keep)
  );

-- The history pages: the runs on the servers of the user's organizations
-- (the scope UserOwnsServer checks), newest first by started_at, server_id,
-- app_id, run_id, after the cursor. One query per shape, so each reads its
-- own index and stops at the limit. The runs of an app its agent no longer
-- reports (apps.missing_since) are left out; ListAppCommandRuns is asked
-- only for an app GetApp found.

-- name: ListAppCommandRuns :many
-- One app's ended runs, from idx_command_runs_app_started. The caller turns
-- the cursor into a (started_at, run_id) bound for this app.
SELECT r.server_id, r.app_id, r.run_id, r.command, r.service, r.argv, r.argv_truncated, r.run_user,
       r.workdir, r.variables, r.status, r.exit_code, r.started_at, r.ended_at, r.timeout_seconds,
       r.output_bytes, r.truncated, r.output_lost, r.error, r.started_by, r.started_by_user
FROM command_runs AS r
WHERE r.server_id = sqlc.arg(server_id) AND r.app_id = sqlc.arg(app_id) AND r.ended_at IS NOT NULL
  AND r.server_id IN (
    SELECT s.server_id FROM servers AS s
    JOIN organization_users AS ou ON ou.organization_id = s.organization_id
    WHERE ou.user_id = sqlc.arg(user_id))
  AND (r.started_at, r.run_id) < (CAST(sqlc.arg(c_started_at) AS BIGINT), CAST(sqlc.arg(c_run_id) AS TEXT))
ORDER BY r.started_at DESC, r.run_id DESC
LIMIT sqlc.arg(row_limit);

-- name: ListEndedCommandRuns :many
-- Ended runs of every server, or of one (an empty server id is no filter),
-- read newest first from idx_command_runs_ended. The unary + keeps
-- SQLite from driving the scope through the app index and sorting.
SELECT r.server_id, r.app_id, r.run_id, r.command, r.service, r.argv, r.argv_truncated, r.run_user,
       r.workdir, r.variables, r.status, r.exit_code, r.started_at, r.ended_at, r.timeout_seconds,
       r.output_bytes, r.truncated, r.output_lost, r.error, r.started_by, r.started_by_user
FROM command_runs AS r
WHERE r.ended_at IS NOT NULL
  AND +r.server_id IN (
    SELECT s.server_id FROM servers AS s
    JOIN organization_users AS ou ON ou.organization_id = s.organization_id
    WHERE ou.user_id = sqlc.arg(user_id))
  AND (CAST(sqlc.arg(server_id) AS TEXT) = '' OR r.server_id = CAST(sqlc.arg(server_id) AS TEXT))
  AND NOT EXISTS (SELECT 1 FROM apps AS a WHERE a.app_id = r.app_id AND a.missing_since IS NOT NULL)
  AND (r.started_at, r.server_id, r.app_id, r.run_id)
      < (CAST(sqlc.arg(c_started_at) AS BIGINT), CAST(sqlc.arg(c_server_id) AS TEXT),
         CAST(sqlc.arg(c_app_id) AS TEXT), CAST(sqlc.arg(c_run_id) AS TEXT))
ORDER BY r.started_at DESC, r.server_id DESC, r.app_id DESC, r.run_id DESC
LIMIT sqlc.arg(row_limit);

-- name: ListLiveCommandRuns :many
-- Live runs, from idx_command_runs_live (few rows, sorted here). An empty
-- server or app id is no filter.
SELECT r.server_id, r.app_id, r.run_id, r.command, r.service, r.argv, r.argv_truncated, r.run_user,
       r.workdir, r.variables, r.status, r.exit_code, r.started_at, r.ended_at, r.timeout_seconds,
       r.output_bytes, r.truncated, r.output_lost, r.error, r.started_by, r.started_by_user
FROM command_runs AS r
WHERE r.ended_at IS NULL
  AND r.server_id IN (
    SELECT s.server_id FROM servers AS s
    JOIN organization_users AS ou ON ou.organization_id = s.organization_id
    WHERE ou.user_id = sqlc.arg(user_id))
  AND (CAST(sqlc.arg(server_id) AS TEXT) = '' OR r.server_id = CAST(sqlc.arg(server_id) AS TEXT))
  AND (CAST(sqlc.arg(app_id) AS TEXT) = '' OR r.app_id = CAST(sqlc.arg(app_id) AS TEXT))
  AND NOT EXISTS (SELECT 1 FROM apps AS a WHERE a.app_id = r.app_id AND a.missing_since IS NOT NULL)
  AND (r.started_at, r.server_id, r.app_id, r.run_id)
      < (CAST(sqlc.arg(c_started_at) AS BIGINT), CAST(sqlc.arg(c_server_id) AS TEXT),
         CAST(sqlc.arg(c_app_id) AS TEXT), CAST(sqlc.arg(c_run_id) AS TEXT))
ORDER BY r.started_at DESC, r.server_id DESC, r.app_id DESC, r.run_id DESC
LIMIT sqlc.arg(row_limit);

-- name: LoseServerCommandRuns :exec
-- Ends the live runs of a server that leaves the cloud: nothing would ever
-- tell how they ended.
UPDATE command_runs
SET status = 'lost', ended_at = sqlc.arg(ended_at), error = sqlc.arg(error)
WHERE server_id = sqlc.arg(server_id) AND ended_at IS NULL;

-- name: ListServerEndedCommandRuns :many
-- One server's ended runs by their end, app and run id, after the cursor, for
-- its API. Only of apps the server has, as ListServerMetricHistory.
SELECT r.server_id, r.app_id, r.run_id, r.command, r.service, r.argv, r.argv_truncated, r.run_user,
       r.workdir, r.variables, r.status, r.exit_code, r.started_at, r.ended_at, r.timeout_seconds,
       r.output_bytes, r.truncated, r.output_lost, r.error, r.started_by, r.started_by_user
FROM command_runs AS r
WHERE r.server_id = sqlc.arg(server_id) AND r.ended_at IS NOT NULL
  AND r.ended_at >= CAST(sqlc.arg(from_ms) AS BIGINT) AND r.ended_at < CAST(sqlc.arg(to_ms) AS BIGINT)
  AND r.started_at >= sqlc.arg(not_before)
  AND (r.ended_at, r.app_id, r.run_id) > (CAST(sqlc.arg(c_ended_at) AS BIGINT), CAST(sqlc.arg(c_app_id) AS TEXT), CAST(sqlc.arg(c_run_id) AS TEXT))
  AND EXISTS (
    SELECT 1 FROM apps AS a
    WHERE a.app_id = r.app_id AND a.server_id = r.server_id AND a.missing_since IS NULL)
ORDER BY r.ended_at ASC, r.app_id ASC, r.run_id ASC
LIMIT sqlc.arg(row_limit);
