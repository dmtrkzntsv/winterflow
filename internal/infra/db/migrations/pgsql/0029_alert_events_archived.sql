-- When a member archived the event in the Inbox (NULL: active). Archiving
-- is the organization's, not one user's, and changes nothing else: the
-- event is still pruned with the rest of the history.
ALTER TABLE alert_events ADD COLUMN archived_at TIMESTAMP;
