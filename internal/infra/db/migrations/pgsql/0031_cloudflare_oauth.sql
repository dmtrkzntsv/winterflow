-- Connecting Cloudflare with OAuth instead of an API token.

-- One sign-in under way at Cloudflare: single use, short-lived.
CREATE TABLE cloudflare_oauth_flows (
    state_hash TEXT NOT NULL PRIMARY KEY,
    flow_hash  TEXT NOT NULL,
    org_id     TEXT NOT NULL,
    user_id    TEXT NOT NULL,
    verifier   TEXT NOT NULL,
    expires_at TIMESTAMP NOT NULL
);

CREATE INDEX idx_cloudflare_oauth_flows_expires ON cloudflare_oauth_flows (expires_at);

-- What a person allowed at Cloudflare, with its sealed tokens. No foreign
-- key: a grant is revoked at Cloudflare before its row goes, whatever became
-- of its user, organization or connection. gen is raised by each renewal of
-- the tokens; linked_at is set once and never cleared.
CREATE TABLE cloudflare_grants (
    grant_id          TEXT NOT NULL PRIMARY KEY,
    org_id            TEXT NOT NULL,
    user_id           TEXT NOT NULL,
    access_encrypted  TEXT NOT NULL,
    refresh_encrypted TEXT NOT NULL,
    expires_at        TIMESTAMP NOT NULL,
    gen               BIGINT NOT NULL DEFAULT 1,
    created_at        TIMESTAMP NOT NULL,
    linked_at         TIMESTAMP,
    renew_owner       TEXT NOT NULL DEFAULT '',
    renew_until       TIMESTAMP,
    revoking_at       TIMESTAMP
);

-- The grant a connection works with, '' for an API token. token_encrypted is
-- the sealed grant id then: it never changes while the connection lives, as
-- everything that compares it expects.
ALTER TABLE cloudflare_connections ADD COLUMN grant_id TEXT NOT NULL DEFAULT '';
