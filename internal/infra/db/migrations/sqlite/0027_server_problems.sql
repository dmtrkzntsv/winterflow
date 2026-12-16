-- The open problems each agent reports about its settings (errors and
-- warnings; info is not kept), removed with the server or when its agent
-- no longer has the server settings. Each one's start and end are
-- alert_events rows without a rule: rule_id is the zero UUID there, and
-- severity is the problem's ('' for an alert rule's event).
CREATE TABLE server_problems (
    server_id VARCHAR(36) NOT NULL,
    problem_id VARCHAR(300) NOT NULL,
    section VARCHAR(16) NOT NULL,
    severity VARCHAR(8) NOT NULL,
    message TEXT NOT NULL,
    since TIMESTAMP NOT NULL,
    PRIMARY KEY (server_id, problem_id),
    FOREIGN KEY (server_id) REFERENCES servers (server_id) ON DELETE CASCADE
);

ALTER TABLE alert_events ADD COLUMN severity VARCHAR(8) NOT NULL DEFAULT '';
