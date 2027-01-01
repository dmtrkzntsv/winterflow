-- The revision of its agent's lists (apps, domains, storages) that a server's
-- stored lists came from. A list of an earlier one is never stored. dirty: the
-- stored lists were changed since, so they are to be read again.

CREATE TABLE server_index_revs (
    server_id VARCHAR(36) NOT NULL PRIMARY KEY,
    epoch BIGINT NOT NULL,
    seq BIGINT NOT NULL,
    dirty BOOLEAN NOT NULL,
    FOREIGN KEY (server_id) REFERENCES servers (server_id) ON DELETE CASCADE
);
