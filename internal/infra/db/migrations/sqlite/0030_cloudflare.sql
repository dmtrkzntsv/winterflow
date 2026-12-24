-- Publishing apps through a Cloudflare tunnel. What exists at Cloudflare
-- must outlive the rows that asked for it: server_id and app_id have no
-- foreign key, and organizations do not cascade (deleting one must
-- disconnect first).

CREATE TABLE cloudflare_connections (
    org_id          VARCHAR(36) NOT NULL PRIMARY KEY,
    account_id      TEXT NOT NULL,
    account_name    TEXT NOT NULL,
    token_encrypted TEXT NOT NULL,
    state           VARCHAR(16) NOT NULL,
    zones           TEXT NOT NULL,
    zones_at        TIMESTAMP,
    error           TEXT NOT NULL,
    created_at      TIMESTAMP NOT NULL,
    updated_at      TIMESTAMP NOT NULL,
    FOREIGN KEY (org_id) REFERENCES organizations (organization_id)
);

-- One tunnel per server, with the agent's last report (JSON, its epoch and
-- seq in the columns) and the worker's state. Every writer of a server's
-- claims locks this row first.
CREATE TABLE cloudflare_tunnels (
    server_id   TEXT NOT NULL PRIMARY KEY,
    org_id      VARCHAR(36) NOT NULL,
    create_id   TEXT NOT NULL DEFAULT '',
    tunnel_id   TEXT NOT NULL DEFAULT '',
    report      TEXT NOT NULL DEFAULT '',
    epoch       BIGINT NOT NULL DEFAULT 0,
    seq         BIGINT NOT NULL DEFAULT 0,
    reported_at TIMESTAMP,
    config_hash TEXT NOT NULL DEFAULT '',
    want_rev    BIGINT NOT NULL DEFAULT 0,
    done_rev    BIGINT NOT NULL DEFAULT 0,
    attempts    BIGINT NOT NULL DEFAULT 0,
    next_at     TIMESTAMP,
    error       TEXT NOT NULL DEFAULT '',
    lease_owner TEXT NOT NULL DEFAULT '',
    lease_gen   BIGINT NOT NULL DEFAULT 0,
    lease_until TIMESTAMP,
    verified_at TIMESTAMP,
    FOREIGN KEY (org_id) REFERENCES organizations (organization_id)
);

CREATE INDEX idx_cloudflare_tunnels_next ON cloudflare_tunnels (next_at);

-- The claims (a hostname published from an app) and what was made for them.
-- port: NULL while the claim was never reported, 0 when it was cleared with
-- its tunnel and waits for a fresh report. conflict and replace are JSON
-- lists of DNS records.
CREATE TABLE cloudflare_hostnames (
    org_id     VARCHAR(36) NOT NULL,
    hostname   VARCHAR(253) NOT NULL,
    server_id  TEXT NOT NULL,
    app_id     TEXT NOT NULL,
    claimed_at TIMESTAMP NOT NULL,
    port       INTEGER,
    removing   BOOLEAN NOT NULL DEFAULT FALSE,
    zone_id    TEXT NOT NULL DEFAULT '',
    create_id  TEXT NOT NULL DEFAULT '',
    record_id  TEXT NOT NULL DEFAULT '',
    state      VARCHAR(16) NOT NULL DEFAULT 'pending',
    conflict   TEXT NOT NULL DEFAULT '[]',
    replace    TEXT NOT NULL DEFAULT '[]',
    error      TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMP NOT NULL,
    PRIMARY KEY (org_id, hostname),
    FOREIGN KEY (org_id) REFERENCES organizations (organization_id)
);

CREATE INDEX idx_cloudflare_hostnames_server ON cloudflare_hostnames (server_id);

-- How a hostname is reached: '' (the server's ingress) or 'cloudflare'.
ALTER TABLE app_domains ADD COLUMN via TEXT NOT NULL DEFAULT '';
