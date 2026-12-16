-- When the server's agent stopped reporting the app (NULL: it is reported).
-- Such an app is hidden, its history kept, until it is reported again or
-- has been missing for 30 days.
ALTER TABLE apps ADD COLUMN missing_since TIMESTAMP;
