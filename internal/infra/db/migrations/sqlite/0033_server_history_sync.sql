-- How far a server's history is complete in this database: its metric samples
-- and its ended command runs, each a time in Unix milliseconds. The server is
-- asked for what is missing from that time on. NULL: from its enrollment on.

CREATE TABLE server_history_sync (
    server_id VARCHAR(36) NOT NULL PRIMARY KEY,
    metrics_synced_at BIGINT,
    runs_synced_at BIGINT,
    FOREIGN KEY (server_id) REFERENCES servers (server_id) ON DELETE CASCADE
);
