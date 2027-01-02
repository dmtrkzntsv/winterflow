-- When the server left the cloud (NULL: it has not). Its agent is no longer
-- served and nothing acts on the server any more, while its history stays
-- until somebody removes it.
ALTER TABLE servers ADD COLUMN disconnected_at TIMESTAMPTZ;
