-- The revision each server's stored lists came from (server_index_revs).

-- LockServerForIndex is the first statement of everything that writes the
-- lists: it puts them in one order, and keeps the server from being deleted
-- meanwhile. SQLite has no row locks (its writers are serialized), so this is a
-- plain SELECT; Postgres adds FOR NO KEY UPDATE. No row: the server is gone or
-- left the cloud.
-- name: LockServerForIndex :one
SELECT server_id FROM servers WHERE server_id = ? AND disconnected_at IS NULL;

-- name: GetServerIndexRev :one
SELECT * FROM server_index_revs WHERE server_id = ?;

-- name: UpsertServerIndexRev :exec
INSERT INTO server_index_revs (server_id, epoch, seq, dirty)
VALUES (?, ?, ?, FALSE)
ON CONFLICT (server_id) DO UPDATE
SET epoch = excluded.epoch,
    seq = excluded.seq,
    dirty = FALSE;

-- name: MarkServerIndexDirty :exec
UPDATE server_index_revs SET dirty = TRUE WHERE server_id = ?;
