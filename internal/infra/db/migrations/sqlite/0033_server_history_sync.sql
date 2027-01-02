-- How far a server's history is complete in this database: its metric samples
-- and its ended command runs, each a time in Unix milliseconds. The server is
-- asked for what is missing from that time on. NULL: from its enrollment on.
-- day_asked_at is when it was last asked for its last day, as it is once a day.

CREATE TABLE server_history_sync (
    server_id VARCHAR(36) NOT NULL PRIMARY KEY,
    metrics_synced_at BIGINT,
    runs_synced_at BIGINT,
    day_asked_at BIGINT,
    FOREIGN KEY (server_id) REFERENCES servers (server_id) ON DELETE CASCADE
);

-- A server's ended runs in the order its history is read in, a page at a time.
CREATE INDEX idx_command_runs_server_ended ON command_runs (server_id, ended_at, app_id, run_id) WHERE ended_at IS NOT NULL;

-- A sample that did not come in live but later, as the server's history. The
-- alert rules don't start from it.
ALTER TABLE metric_samples ADD COLUMN imported BOOLEAN NOT NULL DEFAULT FALSE;
