-- The API's copy of each agent's settings file (the agent's file is the
-- source of truth): the JSON the agent answered to settings.get or
-- settings.save, kept so the settings page reads without a round-trip.

CREATE TABLE server_settings (
    server_id VARCHAR(36) NOT NULL PRIMARY KEY,
    settings TEXT NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    FOREIGN KEY (server_id) REFERENCES servers (server_id) ON DELETE CASCADE
);
