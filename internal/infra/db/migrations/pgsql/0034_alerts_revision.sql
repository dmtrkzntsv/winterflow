-- The revision of an organization's alert rules and overrides, raised with
-- every change of one: its connected servers are sent them again when theirs is
-- older. It starts at 1, since a server that has none reports 0.

ALTER TABLE organizations ADD COLUMN alerts_revision BIGINT NOT NULL DEFAULT 1;
