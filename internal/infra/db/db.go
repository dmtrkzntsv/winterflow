package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	neturl "net/url"
	"os"
	"strings"
	"sync"
	"time"

	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/migrate"
	"winterflow/internal/infra/db/pgsql"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/pkg/logger"
)

// migrateTimeout bounds the startup migration run, including the wait for
// another replica's Postgres advisory lock.
const migrateTimeout = 5 * time.Minute

// DB is an open, migrated database: the pool, its driver name
// (backend.SQLite or backend.Postgres) and the transaction manager every
// repository is built on.
type DB struct {
	SQL    *sql.DB
	Driver string
	Tx     *backend.TxManager

	mu     sync.Mutex
	closed bool
}

// Open connects to DATABASE_URL (sqlite://<path> or postgres://...) and
// applies pending migrations. DEBUG_SQL=true logs every statement. opts are for
// SQLite only.
func Open(log *logger.Logger, url string, opts ...sqlite.Option) (*DB, error) {
	ctx, cancel := context.WithTimeout(context.Background(), migrateTimeout)
	defer cancel()

	var (
		sqldb  *sql.DB
		driver string
		err    error
	)
	switch {
	case strings.HasPrefix(url, sqlite.Scheme):
		driver = backend.SQLite
		sqldb, err = sqlite.Open(ctx, url, opts...)
		if err != nil {
			return nil, fmt.Errorf("failed to setup SQLite: %w", err)
		}
	case strings.HasPrefix(url, pgsql.Scheme):
		driver = backend.Postgres
		sqldb, err = pgsql.Open(ctx, url)
		if err != nil {
			return nil, fmt.Errorf("failed to setup PostgreSQL: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported database type in connection string: %s", redactURL(url))
	}

	return Migrated(ctx, log, sqldb, driver)
}

// Migrated is the second half of Open, for a pool that is open already: it
// applies pending migrations. The pool is closed on an error.
func Migrated(ctx context.Context, log *logger.Logger, sqldb *sql.DB, driver string) (*DB, error) {
	if err := migrate.Migrate(ctx, sqldb, driver); err != nil {
		_ = sqldb.Close()
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}
	log.Info("Database connection established successfully")
	return &DB{
		SQL:    sqldb,
		Driver: driver,
		Tx:     backend.NewTxManager(sqldb, log, os.Getenv("DEBUG_SQL") == "true"),
	}, nil
}

// HasUser reports whether the database at url has a user. It only reads: a
// database that is not there is not made (it has none, unless a link says that
// it should be there), nor one migrated.
func HasUser(ctx context.Context, url string) (bool, error) {
	var (
		sqldb  *sql.DB
		done   func()
		tables string
		err    error
	)
	switch {
	case strings.HasPrefix(url, sqlite.Scheme):
		tables = `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'users'`
		sqldb, done, err = sqlite.OpenReadOnly(ctx, url)
		if errors.Is(err, fs.ErrNotExist) {
			return false, sqlite.Absent(url)
		}
	case strings.HasPrefix(url, pgsql.Scheme):
		tables = `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'users'`
		if sqldb, err = pgsql.Open(ctx, url); err == nil {
			done = func() { _ = sqldb.Close() }
		}
	default:
		return false, fmt.Errorf("unsupported database type in connection string: %s", redactURL(url))
	}
	if err != nil {
		return false, err
	}
	defer done()
	var n int
	if err := sqldb.QueryRowContext(ctx, tables).Scan(&n); err != nil || n == 0 {
		return false, err
	}
	err = sqldb.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n > 0 && err == nil, err
}

// redactURL renders a connection string for an error message that ends up
// in the logs: the password is masked and the query (which may carry one,
// e.g. password=) dropped; anything that is not a hierarchical URL is shown
// as its scheme at most.
func redactURL(s string) string {
	u, err := neturl.Parse(s)
	if err == nil && u.Scheme != "" && u.Opaque == "" {
		u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
		return u.Redacted()
	}
	if scheme, _, ok := strings.Cut(s, "://"); ok && validScheme(scheme) {
		return scheme + "://<unparsable>"
	}
	return "<unparsable>"
}

// validScheme reports whether s is a URL scheme (RFC 3986: a letter, then
// letters, digits, '+', '-' or '.').
func validScheme(s string) bool {
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && (r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.'):
		default:
			return false
		}
	}
	return s != ""
}

// HealthCheck pings the database within 5 s.
func (d *DB) HealthCheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.SQL.PingContext(ctx); err != nil {
		return fmt.Errorf("database health check failed: %w", err)
	}
	return nil
}

// Shutdown closes the pool; later calls are no-ops.
func (d *DB) Shutdown() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	if err := d.SQL.Close(); err != nil {
		return fmt.Errorf("failed to close database: %w", err)
	}
	return nil
}
