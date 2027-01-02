-- metric_samples: monitoring time series (see migration 0010).

-- name: InsertMetricSample :exec
INSERT INTO metric_samples (server_id, app_id, tier, bucket_start, samples, data)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (server_id, app_id, tier, bucket_start) DO NOTHING;

-- name: PutFullerMetricSample :execrows
-- A row that stands for more samples than the stored one replaces it.
INSERT INTO metric_samples (server_id, app_id, tier, bucket_start, samples, data)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (server_id, app_id, tier, bucket_start) DO UPDATE
SET samples = EXCLUDED.samples,
    data = EXCLUDED.data
WHERE EXCLUDED.samples > metric_samples.samples;

-- LockAppsForSamples is the apps, the missing ones too, whose samples can be
-- stored. The locks, in the order a sync takes them, keep an app from being
-- deleted meanwhile: samples have no foreign key to apps.
-- name: LockAppsForSamples :many
SELECT app_id FROM apps WHERE server_id = $1
ORDER BY app_id ASC
FOR KEY SHARE;

-- The two series leave out an app its agent no longer reports
-- (apps.missing_since); its samples are kept.

-- name: ListMetricSamples :many
SELECT * FROM metric_samples
WHERE metric_samples.server_id = sqlc.arg(server_id) AND metric_samples.app_id = sqlc.arg(app_id) AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(bucket_start)
  AND metric_samples.app_id NOT IN (
    SELECT a.app_id::text FROM apps AS a WHERE a.server_id = sqlc.arg(server_id) AND a.missing_since IS NOT NULL)
ORDER BY bucket_start ASC;

-- name: ListServerAppMetricSamples :many
SELECT * FROM metric_samples
WHERE metric_samples.server_id = sqlc.arg(server_id) AND metric_samples.app_id <> '' AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(bucket_start)
  AND metric_samples.app_id NOT IN (
    SELECT a.app_id::text FROM apps AS a WHERE a.server_id = sqlc.arg(server_id) AND a.missing_since IS NOT NULL)
ORDER BY metric_samples.app_id ASC, bucket_start ASC;

-- name: ListMetricSamplesInRange :many
SELECT * FROM metric_samples
WHERE tier = sqlc.arg(tier) AND bucket_start >= sqlc.arg(from_time) AND bucket_start < sqlc.arg(to_time)
ORDER BY server_id ASC, app_id ASC, bucket_start ASC;

-- name: ListServerMetricSamplesInRange :many
SELECT * FROM metric_samples
WHERE server_id = sqlc.arg(server_id) AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(from_time) AND bucket_start < sqlc.arg(to_time)
ORDER BY app_id ASC, bucket_start ASC;

-- name: ListServerMetricSampleCounts :many
SELECT app_id, bucket_start, samples FROM metric_samples
WHERE server_id = sqlc.arg(server_id) AND tier = sqlc.arg(tier)
  AND bucket_start >= sqlc.arg(from_time) AND bucket_start < sqlc.arg(to_time);

-- name: DeleteMetricSamplesBefore :execrows
DELETE FROM metric_samples WHERE tier = $1 AND bucket_start < $2;

-- name: DeleteMetricSamplesByApp :exec
DELETE FROM metric_samples WHERE server_id = $1 AND app_id = $2;
