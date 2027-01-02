-- The revision each server's stored lists came from (server_index_revs).

-- LockServerForIndex is the first statement of everything that writes the
-- lists: it puts them in one order, and keeps the server from being deleted
-- meanwhile. NO KEY, so that an insert of a row that names the server
-- (a command run, made while its app is locked) does not wait for it.
-- No row: the server is gone or left the cloud.
-- name: LockServerForIndex :one
SELECT server_id FROM servers WHERE server_id = $1 AND disconnected_at IS NULL
FOR NO KEY UPDATE;

-- name: GetServerIndexRev :one
SELECT * FROM server_index_revs WHERE server_id = $1;

-- name: UpsertServerIndexRev :exec
INSERT INTO server_index_revs (server_id, epoch, seq, dirty)
VALUES ($1, $2, $3, FALSE)
ON CONFLICT (server_id) DO UPDATE
SET epoch = EXCLUDED.epoch,
    seq = EXCLUDED.seq,
    dirty = FALSE;

-- name: MarkServerIndexDirty :exec
UPDATE server_index_revs SET dirty = TRUE WHERE server_id = $1;
