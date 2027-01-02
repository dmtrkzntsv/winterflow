package localdb

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"

	"winterflow/internal/infra/db/sqlite"
)

// DisconnectOf is the disconnect from Winterflow cloud that gave the database
// its owner, "" when there was none. The database may be of an older release.
func DisconnectOf(ctx context.Context, c *sql.DB) (string, error) {
	if has, err := hasTable(ctx, c, "installation"); err != nil || !has {
		return "", err
	}
	var id string
	err := c.QueryRowContext(ctx, `SELECT value FROM installation WHERE name = 'disconnect_id'`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// DisconnectID is DisconnectOf for the database at path, which it changes in no
// way. Without one it is fs.ErrNotExist.
func DisconnectID(ctx context.Context, path string) (string, error) {
	path, err := resolve(path)
	if err != nil {
		return "", err
	}
	return disconnectOf(ctx, path, path)
}

func disconnectOf(ctx context.Context, file, path string) (string, error) {
	if has, err := exists(file); err != nil {
		return "", err
	} else if !has {
		return "", &fs.PathError{Op: "open", Path: file, Err: fs.ErrNotExist}
	}
	conn, done, err := openReadOnly(ctx, file, path)
	if err != nil {
		return "", err
	}
	defer done()
	return DisconnectOf(ctx, conn)
}

// Converted reports whether the disconnect id gave the database at path its
// owner, as far as that or one of its copies can be read. Then it is this
// server's, whatever Foreign says.
func Converted(ctx context.Context, path, id string) (bool, error) {
	path, err := resolve(path)
	if err != nil {
		return false, err
	}
	for _, file := range []string{path, copyName(path, 1), copyName(path, 2)} {
		has, err := disconnectOf(ctx, file, path)
		switch {
		case err == nil && has == id:
			return true, nil
		case err == nil || errors.Is(err, fs.ErrNotExist) || sqlite.Corrupt(err):
		case file == path:
			return false, err
		}
	}
	return false, nil
}

// Gone reports whether nothing is left of the database at path, which was there
// once: neither the file, nor a copy or one that is being replaced, which Open
// goes on from.
func Gone(path string) (bool, error) {
	path, err := resolve(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil // what a link leads to
	}
	if err != nil {
		return false, err
	}
	for _, file := range []string{path, copyName(path, 1), copyName(path, 2), path + automatic.ready, path + byHand.ready, moving(path)} {
		if has, err := exists(file); err != nil || has {
			return false, err
		}
	}
	return true, nil
}

// KeepCopies removes the copies of the database at path but for the n newest.
func KeepCopies(path string, n int) error {
	path, err := resolve(path)
	if err != nil {
		return err
	}
	var errs []error
	for i := n + 1; i <= 2; i++ {
		errs = append(errs, remove(copyName(path, i)))
	}
	return errors.Join(errs...)
}

// NewestCopyOf reports whether the newest copy of the database at path is one of
// after the disconnect id.
func NewestCopyOf(ctx context.Context, path, id string) bool {
	path, err := resolve(path)
	if err != nil {
		return false
	}
	has, err := disconnectOf(ctx, copyName(path, 1), path)
	return err == nil && has == id
}
