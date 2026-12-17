-- When a member archived the event in the Inbox (NULL: active). Archiving
-- is the organization's, not one user's, and changes nothing else: the
-- event is still pruned with the rest of the history.
ALTER TABLE alert_events ADD COLUMN archived_at TIMESTAMP;
-- The history kept so far starts archived, so an upgrade begins with an
-- empty Inbox instead of counting every past event on the badge (an event
-- still firing stays pinned under Firing now).
UPDATE alert_events SET archived_at = created_at WHERE archived_at IS NULL;
