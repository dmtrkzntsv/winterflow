-- What this installation has to remember about itself, by name.
-- disconnect_id: the last disconnect from the cloud that gave this database an
-- owner. The same one is never done again, or its old password would come back.
CREATE TABLE installation (
    name VARCHAR(64) NOT NULL PRIMARY KEY,
    value TEXT NOT NULL
);
