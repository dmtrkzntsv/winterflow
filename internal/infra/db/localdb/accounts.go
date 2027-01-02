package localdb

import (
	"context"
	"database/sql"
	"fmt"

	"winterflow/internal/infra/db/types"
)

// Accounts are the people who can sign in to a standalone with this database,
// by their address, or else their name. The account of a connected server's
// local UI is not one of them: it opens with recovery keys only. The database
// may be of an older release.
func Accounts(ctx context.Context, c *sql.DB) ([]string, error) {
	var email, can string // coalesce needs two values, so the name is there twice
	if has, err := hasTable(ctx, c, "user_credentials"); err != nil {
		return nil, err
	} else if has {
		email = `(SELECT p.email FROM user_credentials p WHERE p.user_id = u.user_id), `
		can = `u.user_id IN (SELECT user_id FROM user_credentials) OR `
	}
	var n int
	if err := c.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('user_connected_accounts') WHERE name = 'email'`).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		email += `(SELECT max(a.email) FROM user_connected_accounts a WHERE a.user_id = u.user_id AND a.provider <> '` + recoveryProvider + `'), `
	}
	can += `u.user_id IN (SELECT user_id FROM user_connected_accounts WHERE provider <> '` + recoveryProvider + `')`
	return texts(ctx, c, fmt.Sprintf(`SELECT coalesce(%su.name, u.name) FROM users u WHERE %s ORDER BY 1`, email, can))
}

// ServerIDs are the servers this database is about: a standalone's only itself.
func ServerIDs(ctx context.Context, c *sql.DB) ([]string, error) {
	return texts(ctx, c, `SELECT server_id FROM servers ORDER BY 1`)
}

// StopRollouts ends the jobs over many apps that were queued or under way when
// the database was copied. They would go on with what was true then.
func StopRollouts(ctx context.Context, c *sql.DB) error {
	if has, err := hasTable(ctx, c, "rollouts"); err != nil || !has {
		return err
	}
	_, err := c.ExecContext(ctx, `UPDATE rollouts SET state = 'stopped', stop_requested = TRUE, current_app_id = '', current_server_id = '',
		lease_owner = '', lease_until = NULL, finished_at = ? WHERE state IN ('queued', 'running')`, types.NewDateTime())
	return err
}

func texts(ctx context.Context, c *sql.DB, query string) (out []string, err error) {
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
