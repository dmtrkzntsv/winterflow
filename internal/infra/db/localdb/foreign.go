package localdb

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"sync"

	"winterflow/internal/infra/db/sqlite"
)

// foreign are the files found to be somebody else's, by path, so that one that
// is asked about again and again is read once.
var foreign sync.Map

// Foreign reports whether the database at path belongs to a standalone with an
// account of its own, and not to this server, which is connected to Winterflow
// cloud: it has accounts and none of them is a recovery key's. It is asked
// before Open, which already changes the file. It changes and locks nothing,
// since the other one may be running or about to start, and doesn't check the
// file.
//
// A file that is missing or whose accounts can't be read is judged by its
// copies, which would be restored. One that nothing is known of is this
// server's.
func Foreign(ctx context.Context, path string) (bool, error) {
	path, err := resolve(path)
	if err != nil {
		return false, err
	}
	now, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if was, ok := foreign.Load(path); ok && now != nil && os.SameFile(was.(os.FileInfo), now) {
		return true, nil
	}
	foreign.Delete(path)
	// First without what is only in the -wal, which is read from a copy: that
	// needs free space and time, and neither may keep a server from its own file.
	// Accounts are never removed from it, so a recovery key's settles it.
	alone, recovery, aloneErr := 0, 0, error(nil)
	if now != nil {
		if alone, recovery, aloneErr = accountsAlone(ctx, path); aloneErr == nil && recovery > 0 {
			return false, nil
		}
	}
	for _, file := range []string{path, copyName(path, 1), copyName(path, 2)} {
		accounts, recovery, err := accountsOf(ctx, file, path)
		switch {
		case errors.Is(err, fs.ErrNotExist) || sqlite.Corrupt(err):
			continue
		case err != nil && file == path && aloneErr == nil && alone > 0:
			return true, nil // as far as it can be read; the next look may see more
		case err != nil:
			// Without an account in the file there may be one in the -wal. It can be
			// this server's own or the first one of a standalone, which taking the
			// file over would sign out for good, while a refusal is only tried
			// again. The file is then still small, and so is the space it needs.
			return false, err
		case accounts == 0 && file == path && now.Size() == 0:
			continue
		}
		yes := accounts > 0 && recovery == 0
		if yes && file == path {
			foreign.Store(path, now)
		}
		return yes, nil
	}
	return false, nil
}

// accountsOf counts a database's accounts, and those of recovery keys.
func accountsOf(ctx context.Context, file, path string) (all, recovery int, err error) {
	conn, done, err := openReadOnly(ctx, file, path)
	if err != nil {
		return 0, 0, err
	}
	defer done()
	return countAccounts(ctx, conn)
}

// accountsAlone is accountsOf without what is only in the -wal.
func accountsAlone(ctx context.Context, path string) (all, recovery int, err error) {
	conn, err := sqlite.OpenAlone(ctx, sqlite.Scheme+path)
	if err != nil {
		return 0, 0, err
	}
	defer conn.Close()
	return countAccounts(ctx, conn)
}

func countAccounts(ctx context.Context, conn *sql.DB) (all, recovery int, err error) {
	if all, err = count(ctx, conn, "users"); err != nil {
		return 0, 0, err
	}
	if has, err := hasTable(ctx, conn, "user_connected_accounts"); err != nil || !has {
		return all, 0, err
	}
	err = conn.QueryRowContext(ctx, `SELECT count(*) FROM user_connected_accounts WHERE provider = ?`, recoveryProvider).Scan(&recovery)
	return all, recovery, err
}
