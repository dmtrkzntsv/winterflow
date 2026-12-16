-- The history of app command runs: the API's copy of the agents' run
-- records (the exec.run events and exec.history answers), kept while the
-- app exists and removed with it or its server. An execution is the app id,
-- the run id and started_at: a run id the agent no longer keeps may start
-- again, and that later start replaces the row. started_at and ended_at are
-- Unix milliseconds; ended_at is NULL while the run is live. argv and
-- variables are JSON (variables: name, value, secret; a secret by name
-- only). The newest 1000 ended runs of each app are kept.
CREATE TABLE command_runs (
    server_id       VARCHAR(36) NOT NULL,
    app_id          VARCHAR(36) NOT NULL,
    run_id          VARCHAR(64) NOT NULL,
    command         TEXT NOT NULL,
    service         TEXT NOT NULL,
    argv            TEXT NOT NULL,
    argv_truncated  BOOLEAN NOT NULL,
    run_user        TEXT NOT NULL,
    workdir         TEXT NOT NULL,
    variables       TEXT NOT NULL,
    status          VARCHAR(16) NOT NULL,
    exit_code       INTEGER,
    started_at      BIGINT NOT NULL,
    ended_at        BIGINT,
    timeout_seconds INTEGER NOT NULL,
    output_bytes    BIGINT NOT NULL,
    truncated       BOOLEAN NOT NULL,
    output_lost     BOOLEAN NOT NULL,
    error           TEXT NOT NULL,
    started_by      TEXT NOT NULL,
    started_by_user TEXT NOT NULL,
    PRIMARY KEY (server_id, app_id, run_id),
    FOREIGN KEY (app_id) REFERENCES apps (app_id) ON DELETE CASCADE,
    FOREIGN KEY (server_id) REFERENCES servers (server_id) ON DELETE CASCADE
);

-- An app's runs newest first (its history page, pruning); the live runs;
-- the ended runs of every server newest first, in the history's order.
CREATE INDEX idx_command_runs_app_started ON command_runs (server_id, app_id, started_at, run_id);
CREATE INDEX idx_command_runs_live ON command_runs (server_id) WHERE ended_at IS NULL;
CREATE INDEX idx_command_runs_ended ON command_runs (started_at, server_id, app_id, run_id) WHERE ended_at IS NOT NULL;

-- A secret request is for an app's save (every request before this) or
-- for one run of a command.
ALTER TABLE secret_requests ADD COLUMN purpose VARCHAR(8) NOT NULL DEFAULT 'save';
