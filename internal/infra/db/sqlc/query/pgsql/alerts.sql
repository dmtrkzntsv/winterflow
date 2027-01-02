-- Alerts: channels, rules, overrides, states, events (see migration 0013).

-- name: ListUnseededOrganizationIDs :many
SELECT organization_id FROM organizations
WHERE alert_defaults_seeded = FALSE
ORDER BY organization_id ASC;

-- MarkAlertDefaultsSeeded also raises the revision of the rules, for the
-- defaults that the same transaction adds.
-- name: MarkAlertDefaultsSeeded :execrows
UPDATE organizations SET alert_defaults_seeded = TRUE, alerts_revision = alerts_revision + 1
WHERE organization_id = $1 AND alert_defaults_seeded = FALSE;

-- name: BumpAlertsRevision :exec
UPDATE organizations SET alerts_revision = alerts_revision + 1 WHERE organization_id = $1;

-- BumpServerAlertsRevision raises it for the organization of a server.
-- name: BumpServerAlertsRevision :exec
UPDATE organizations SET alerts_revision = alerts_revision + 1
WHERE organization_id = (SELECT s.organization_id FROM servers AS s WHERE s.server_id = $1);

-- RaiseAlertsRevision lifts it past one that a server reported and this
-- database never gave out (it was restored); never lowers it.
-- name: RaiseAlertsRevision :exec
UPDATE organizations SET alerts_revision = sqlc.arg(revision)
WHERE organization_id = sqlc.arg(organization_id) AND alerts_revision < sqlc.arg(revision);

-- name: GetServerAlertsRevision :one
SELECT s.organization_id, o.alerts_revision
FROM servers AS s
JOIN organizations AS o ON o.organization_id = s.organization_id
WHERE s.server_id = $1 AND s.disconnected_at IS NULL;

-- name: ListOrgServersWithFeature :many
SELECT s.server_id
FROM servers AS s
JOIN server_features AS f ON f.server_id = s.server_id
WHERE s.organization_id = sqlc.arg(organization_id) AND f.name = sqlc.arg(feature) AND f.is_enabled
  AND s.disconnected_at IS NULL
ORDER BY s.server_id ASC;

-- name: GetAlertServerOrganizationID :one
SELECT organization_id FROM servers WHERE server_id = $1;

-- name: ListNotificationChannels :many
SELECT * FROM notification_channels
WHERE organization_id = $1
ORDER BY created_at ASC, channel_id ASC;

-- name: GetNotificationChannel :one
SELECT * FROM notification_channels
WHERE organization_id = $1 AND channel_id = $2;

-- name: InsertNotificationChannel :exec
INSERT INTO notification_channels (
    channel_id, organization_id, name, service, fields, url_encrypted,
    is_default, enabled, last_error, last_sent_at, created_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, '', NULL, $9);

-- name: UpdateNotificationChannel :execrows
UPDATE notification_channels
SET name = $1, service = $2, fields = $3, url_encrypted = $4, is_default = $5, enabled = $6, last_error = $7
WHERE organization_id = $8 AND channel_id = $9;

-- name: DeleteNotificationChannel :execrows
DELETE FROM notification_channels WHERE organization_id = $1 AND channel_id = $2;

-- name: RecordChannelSuccess :exec
UPDATE notification_channels SET last_error = '', last_sent_at = $1 WHERE channel_id = $2;

-- name: RecordChannelFailure :exec
UPDATE notification_channels SET last_error = $1 WHERE channel_id = $2;

-- name: ListAlertRules :many
SELECT * FROM alert_rules
WHERE organization_id = $1
ORDER BY target_kind DESC, metric ASC, threshold ASC, created_at ASC, rule_id ASC;

-- name: GetAlertRule :one
SELECT * FROM alert_rules WHERE organization_id = $1 AND rule_id = $2;

-- name: InsertAlertRule :exec
INSERT INTO alert_rules (
    rule_id, organization_id, target_kind, metric, threshold, duration_minutes,
    channel_ids, enabled, created_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: UpdateAlertRule :execrows
UPDATE alert_rules SET threshold = $1, duration_minutes = $2, channel_ids = $3, enabled = $4
WHERE organization_id = $5 AND rule_id = $6;

-- name: DeleteAlertRule :execrows
DELETE FROM alert_rules WHERE organization_id = $1 AND rule_id = $2;

-- name: ListAlertOverrides :many
SELECT o.rule_id, o.server_id, o.app_id, o.disabled, o.threshold, o.duration_minutes, o.channel_ids
FROM alert_overrides AS o
JOIN alert_rules AS r ON r.rule_id = o.rule_id
WHERE r.organization_id = $1
ORDER BY o.rule_id ASC, o.server_id ASC, o.app_id ASC;

-- ListServerAlertOverrides lists the overrides for one server and its apps, of
-- its own organization's rules.
-- name: ListServerAlertOverrides :many
SELECT o.rule_id, o.server_id, o.app_id, o.disabled, o.threshold, o.duration_minutes, o.channel_ids
FROM alert_overrides AS o
JOIN alert_rules AS r ON r.rule_id = o.rule_id
JOIN servers AS s ON s.server_id = o.server_id AND s.organization_id = r.organization_id
WHERE o.server_id = $1
ORDER BY o.rule_id ASC, o.app_id ASC;

-- name: ListTargetAlertOverrides :many
SELECT * FROM alert_overrides
WHERE server_id = $1 AND app_id = $2
ORDER BY rule_id ASC;

-- name: UpsertAlertOverride :exec
INSERT INTO alert_overrides (rule_id, server_id, app_id, disabled, threshold, duration_minutes, channel_ids)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (rule_id, server_id, app_id) DO UPDATE
SET disabled = excluded.disabled, threshold = excluded.threshold,
    duration_minutes = excluded.duration_minutes, channel_ids = excluded.channel_ids;

-- name: DeleteAlertOverride :execrows
DELETE FROM alert_overrides WHERE rule_id = $1 AND server_id = $2 AND app_id = $3;

-- FireAlertState moves a (rule, target) to firing unless it already is;
-- the row count says whether this call made the transition (several API
-- replicas evaluate the same events).
-- name: FireAlertState :execrows
INSERT INTO alert_states (rule_id, server_id, app_id, state, since, value, threshold)
VALUES ($1, $2, $3, 'firing', $4, $5, $6)
ON CONFLICT (rule_id, server_id, app_id) DO UPDATE
SET state = 'firing', since = excluded.since, value = excluded.value, threshold = excluded.threshold
WHERE alert_states.state <> 'firing';

-- name: ResolveAlertState :execrows
UPDATE alert_states SET state = 'ok', since = $1, value = $2
WHERE rule_id = $3 AND server_id = $4 AND app_id = $5 AND state = 'firing';

-- name: DeleteAlertState :exec
DELETE FROM alert_states WHERE rule_id = $1 AND server_id = $2 AND app_id = $3;

-- ClearServerAlertStates drops a server's firing states of every metric
-- but down, without an event (its monitoring was switched off). The rules
-- of the server's organization lead, so it reads by index.
-- name: ClearServerAlertStates :exec
DELETE FROM alert_states
WHERE alert_states.server_id = sqlc.arg(server_id) AND alert_states.state = 'firing' AND alert_states.rule_id IN (
    SELECT r.rule_id FROM alert_rules AS r
    JOIN servers AS sv ON sv.organization_id = r.organization_id
    WHERE sv.server_id = sqlc.arg(server_id) AND r.metric <> 'down');

-- ClearServerAppDiskAlertStates drops the firing disk states of a
-- server's apps, without an event (its disk scan was switched off).
-- name: ClearServerAppDiskAlertStates :exec
DELETE FROM alert_states
WHERE alert_states.server_id = sqlc.arg(server_id) AND alert_states.state = 'firing' AND alert_states.rule_id IN (
    SELECT r.rule_id FROM alert_rules AS r
    JOIN servers AS sv ON sv.organization_id = r.organization_id
    WHERE sv.server_id = sqlc.arg(server_id) AND r.target_kind = 'app' AND r.metric = 'disk');

-- name: ListFiringAlertStates :many
SELECT s.rule_id, s.server_id, s.app_id, s.since, s.value, s.threshold, r.target_kind, r.metric
FROM alert_states AS s
JOIN alert_rules AS r ON r.rule_id = s.rule_id
WHERE s.state = 'firing'
ORDER BY s.rule_id ASC, s.server_id ASC, s.app_id ASC;

-- ListOrgFiringAlertStates is an org's firing alerts of enabled rules
-- with their target names (app_name is '' for server targets).
-- name: ListOrgFiringAlertStates :many
SELECT s.rule_id, s.server_id, s.app_id, s.since, s.value, s.threshold, r.target_kind, r.metric,
    sv.name AS server_name, COALESCE(a.name, '') AS app_name
FROM alert_states AS s
JOIN alert_rules AS r ON r.rule_id = s.rule_id
JOIN servers AS sv ON sv.server_id = s.server_id
LEFT JOIN apps AS a ON a.app_id::text = s.app_id
WHERE r.organization_id = $1 AND s.state = 'firing' AND r.enabled AND sv.disconnected_at IS NULL
ORDER BY s.since DESC, s.rule_id ASC;

-- name: CountFiringAlertsByServer :many
SELECT s.server_id, COUNT(*) AS firing
FROM alert_states AS s
JOIN alert_rules AS r ON r.rule_id = s.rule_id
JOIN servers AS sv ON sv.server_id = s.server_id
WHERE s.state = 'firing' AND r.enabled AND sv.disconnected_at IS NULL
GROUP BY s.server_id;

-- name: InsertAlertEvent :exec
INSERT INTO alert_events (
    event_id, organization_id, rule_id, server_id, app_id, server_name, app_name,
    target_kind, metric, kind, value, threshold, title, message, severity, deliveries, created_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, '[]', $16);

-- name: SetAlertEventDeliveries :exec
UPDATE alert_events SET deliveries = $1 WHERE event_id = $2;

-- ListAlertEvents pages an org's history newest first; an empty filter
-- matches everything, the events of an app its agent no longer reports
-- (apps.missing_since) are left out, and the page starts strictly before
-- (before_at, before_id). archived picks the archived events or the
-- active ones.
-- name: ListAlertEvents :many
SELECT * FROM alert_events
WHERE organization_id = sqlc.arg(organization_id)
  AND (sqlc.arg(server_id)::text = '' OR alert_events.server_id::text = sqlc.arg(server_id)::text)
  AND (sqlc.arg(app_id)::text = '' OR alert_events.app_id = sqlc.arg(app_id)::text)
  AND (sqlc.arg(rule_id)::text = '' OR rule_id::text = sqlc.arg(rule_id)::text)
  AND (sqlc.arg(kind)::text = '' OR kind = sqlc.arg(kind)::text)
  AND ((alert_events.archived_at IS NOT NULL) = sqlc.arg(archived)::boolean)
  AND (alert_events.created_at < sqlc.arg(before_at)
       OR (alert_events.created_at = sqlc.arg(before_at) AND event_id < sqlc.arg(before_id)::text))
  AND NOT EXISTS (
    SELECT 1 FROM apps AS a
    WHERE a.server_id = alert_events.server_id AND a.app_id::text = alert_events.app_id AND a.missing_since IS NOT NULL)
ORDER BY alert_events.created_at DESC, event_id DESC
LIMIT sqlc.arg(row_limit)::bigint;

-- SetAlertEventArchived archives (a time) or restores (NULL) one event of
-- an org; an event of another org, or already in that state, is left alone.
-- name: SetAlertEventArchived :execrows
UPDATE alert_events SET archived_at = sqlc.narg(archived_at)::timestamp
WHERE organization_id = sqlc.arg(organization_id) AND event_id = sqlc.arg(event_id)::text
  AND ((archived_at IS NULL) = (sqlc.narg(archived_at)::timestamp IS NOT NULL));

-- ArchiveAlertEvents archives an org's active events up to (up_to,
-- up_to_id) in the history's order, of one server when server_id is set and
-- of one kind when kind is; like the history, it leaves out the events of an
-- app its agent no longer reports.
-- name: ArchiveAlertEvents :execrows
UPDATE alert_events SET archived_at = sqlc.arg(archived_at)
WHERE organization_id = sqlc.arg(organization_id) AND archived_at IS NULL
  AND (alert_events.created_at < sqlc.arg(up_to)
       OR (alert_events.created_at = sqlc.arg(up_to) AND event_id <= sqlc.arg(up_to_id)::text))
  AND (sqlc.arg(server_id)::text = '' OR alert_events.server_id::text = sqlc.arg(server_id)::text)
  AND (sqlc.arg(kind)::text = '' OR kind = sqlc.arg(kind)::text)
  AND NOT EXISTS (
    SELECT 1 FROM apps AS a
    WHERE a.server_id = alert_events.server_id AND a.app_id::text = alert_events.app_id AND a.missing_since IS NOT NULL);

-- CountActiveAlertEvents counts an org's active (not archived) events the
-- history lists, every server's: the Inbox's badge.
-- name: CountActiveAlertEvents :one
SELECT COUNT(*) FROM alert_events
WHERE organization_id = sqlc.arg(organization_id) AND archived_at IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM apps AS a
    WHERE a.server_id = alert_events.server_id AND a.app_id::text = alert_events.app_id AND a.missing_since IS NOT NULL);

-- name: DeleteAlertEventsBefore :execrows
DELETE FROM alert_events WHERE created_at < $1;

-- ListOversizedAlertOrganizations lists the orgs past the history cap. The
-- literal is alert repository's EventsPerOrg (sqlc cannot bind a HAVING
-- parameter); keep them in step.
-- name: ListOversizedAlertOrganizations :many
SELECT organization_id FROM alert_events
GROUP BY organization_id
HAVING COUNT(*) > 2000;

-- GetAlertEventTrimCutoff is the newest event of an org that falls outside
-- the newest `keep` (none when the org has at most `keep`).
-- name: GetAlertEventTrimCutoff :one
SELECT created_at, event_id FROM alert_events
WHERE organization_id = sqlc.arg(organization_id)
ORDER BY created_at DESC, event_id DESC
LIMIT 1 OFFSET sqlc.arg(keep)::bigint;

-- name: DeleteAlertEventsUpTo :execrows
DELETE FROM alert_events
WHERE organization_id = sqlc.arg(organization_id)
  AND (created_at < sqlc.arg(cutoff_at)
       OR (created_at = sqlc.arg(cutoff_at) AND event_id <= sqlc.arg(cutoff_id)::text));

-- name: ListAlertDirectoryServers :many
-- Without those that left the cloud: their silence is no alert.
SELECT server_id, organization_id, name FROM servers WHERE disconnected_at IS NULL ORDER BY server_id ASC;

-- name: ListAlertDirectoryApps :many
SELECT app_id, server_id, name FROM apps WHERE missing_since IS NULL ORDER BY app_id ASC;

-- name: DeleteAlertOverridesByApp :execrows
DELETE FROM alert_overrides WHERE server_id = $1 AND app_id = $2;

-- name: DeleteAlertStatesByApp :exec
DELETE FROM alert_states WHERE server_id = $1 AND app_id = $2;

-- name: DeleteAlertEventsByApp :exec
DELETE FROM alert_events WHERE server_id = $1 AND app_id = $2;

-- LockServerForProblems is the first statement of a reconcile and of a
-- capabilities save: it holds the server row as their later writes would
-- (their foreign keys), so a server delete, which locks that row first
-- too, waits for them or is waited for instead of deadlocking. No row: the
-- server is gone or left the cloud.
-- name: LockServerForProblems :one
SELECT server_id FROM servers WHERE server_id = $1 AND disconnected_at IS NULL FOR KEY SHARE;

-- LockServerProblems answers what a reconcile of a server's problems
-- checks: the stored settings, the server's name and organization and
-- whether the agent has the feature. After LockServerForProblems it locks
-- the feature row, then the settings row, so a capabilities report that
-- turns the feature off waits for the reconcile or is waited for. No row:
-- no feature row or no settings.
-- name: LockServerProblems :one
SELECT ss.settings, sv.name AS server_name, sv.organization_id, f.is_enabled
FROM server_features AS f
JOIN server_settings AS ss ON ss.server_id = f.server_id
JOIN servers AS sv ON sv.server_id = f.server_id
WHERE f.server_id = sqlc.arg(server_id) AND f.name = sqlc.arg(feature)
FOR UPDATE OF f, ss;

-- name: ListServerProblems :many
SELECT * FROM server_problems WHERE server_id = $1 ORDER BY problem_id ASC;

-- name: InsertServerProblem :execrows
INSERT INTO server_problems (server_id, problem_id, section, severity, message, since)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (server_id, problem_id) DO NOTHING;

-- name: UpdateServerProblem :execrows
UPDATE server_problems
SET section = $1, severity = $2, message = $3
WHERE server_id = $4 AND problem_id = $5;

-- name: DeleteServerProblem :execrows
DELETE FROM server_problems
WHERE server_id = $1 AND problem_id = $2;

-- ListOrgServerProblems is an org's open problems with their server's
-- name, newest first.
-- name: ListOrgServerProblems :many
SELECT p.server_id, p.problem_id, p.section, p.severity, p.message, p.since, sv.name AS server_name
FROM server_problems AS p
JOIN servers AS sv ON sv.server_id = p.server_id
WHERE sv.organization_id = $1
ORDER BY p.since DESC, p.server_id ASC, p.problem_id ASC;

-- name: CountServerProblemErrors :many
SELECT server_id, COUNT(*) AS errors
FROM server_problems
WHERE severity = 'error'
GROUP BY server_id;
