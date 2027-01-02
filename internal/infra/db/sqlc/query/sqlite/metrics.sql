-- metric_samples: monitoring time series (see migration 0010).

-- name: InsertMetricSample :exec
INSERT INTO metric_samples (server_id, app_id, tier, bucket_start, samples, data)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (server_id, app_id, tier, bucket_start) DO NOTHING;

-- name: PutFullerMetricSample :execrows
-- A row that stands for more samples than the stored one replaces it.
INSERT INTO metric_samples (server_id, app_id, tier, bucket_start, samples, data, imported)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (server_id, app_id, tier, bucket_start) DO UPDATE
SET samples = excluded.samples,
    data = excluded.data,
    imported = excluded.imported
WHERE excluded.samples > metric_samples.samples;

-- LockAppsForSamples is the apps, the missing ones too, whose samples can be
-- stored. SQLite has no row locks.
-- name: LockAppsForSamples :many
SELECT app_id FROM apps WHERE server_id = ?
ORDER BY app_id ASC;

-- The two series leave out an app its agent no longer reports
-- (apps.missing_since); its samples are kept.

-- name: ListMetricSamples :many
SELECT * FROM metric_samples
WHERE metric_samples.server_id = sqlc.arg(server_id) AND metric_samples.app_id = sqlc.arg(app_id) AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(bucket_start)
  AND metric_samples.app_id NOT IN (
    SELECT a.app_id FROM apps AS a WHERE a.server_id = sqlc.arg(server_id) AND a.missing_since IS NOT NULL)
ORDER BY bucket_start ASC;

-- name: ListServerAppMetricSamples :many
SELECT * FROM metric_samples
WHERE metric_samples.server_id = sqlc.arg(server_id) AND metric_samples.app_id <> '' AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(bucket_start)
  AND metric_samples.app_id NOT IN (
    SELECT a.app_id FROM apps AS a WHERE a.server_id = sqlc.arg(server_id) AND a.missing_since IS NOT NULL)
ORDER BY metric_samples.app_id ASC, bucket_start ASC;

-- name: ListMetricSamplesInRange :many
SELECT * FROM metric_samples
WHERE tier = sqlc.arg(tier) AND bucket_start >= sqlc.arg(from_time) AND bucket_start < sqlc.arg(to_time)
ORDER BY server_id ASC, app_id ASC, bucket_start ASC;

-- name: ListLiveMetricSamplesInRange :many
-- Without what came in later, as a server's history.
SELECT * FROM metric_samples
WHERE tier = sqlc.arg(tier) AND bucket_start >= sqlc.arg(from_time) AND bucket_start < sqlc.arg(to_time)
  AND NOT imported
ORDER BY server_id ASC, app_id ASC, bucket_start ASC;

-- name: ListTargetMetricSamplesInRange :many
-- The rows of a server ('') or of one of its apps, also of a missing one.
SELECT * FROM metric_samples
WHERE server_id = sqlc.arg(server_id) AND app_id = sqlc.arg(app_id) AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(from_time) AND bucket_start < sqlc.arg(to_time)
ORDER BY bucket_start ASC;

-- name: ListServerMetricHistory :many
-- One server's rows of a tier by time and app, after (after_time, after_app).
-- Only of apps the server has: its API would wait for any other's list entry
-- for ever. One its agent no longer reports (apps.missing_since) is none.
SELECT * FROM metric_samples
WHERE metric_samples.server_id = sqlc.arg(server_id) AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(from_time) AND bucket_start < sqlc.arg(to_time)
  AND (bucket_start > sqlc.arg(after_time)
       OR (bucket_start = sqlc.arg(after_time) AND metric_samples.app_id > sqlc.arg(after_app)))
  AND (metric_samples.app_id = '' OR EXISTS (
    SELECT 1 FROM apps AS a
    WHERE a.app_id = metric_samples.app_id AND a.server_id = metric_samples.server_id AND a.missing_since IS NULL))
ORDER BY bucket_start ASC, metric_samples.app_id ASC
LIMIT sqlc.arg(row_limit);

-- name: ListServerMetricSampleCounts :many
SELECT app_id, bucket_start, samples FROM metric_samples
WHERE server_id = sqlc.arg(server_id) AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(from_time) AND bucket_start < sqlc.arg(to_time);

-- name: DeleteMetricSamplesBefore :execrows
DELETE FROM metric_samples WHERE tier = ? AND bucket_start < ?;

-- name: DeleteMetricSamplesByApp :exec
DELETE FROM metric_samples WHERE server_id = ? AND app_id = ?;
