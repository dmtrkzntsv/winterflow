// Package sqlite opens SQLite databases with the pure-Go modernc.org/sqlite
// driver (what the CGO-off release builds always used).
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite" // registers the "sqlite" database/sql driver
	sqlite3 "modernc.org/sqlite/lib"
)

// Scheme prefixes a SQLite DATABASE_URL: sqlite://<path>.
const Scheme = "sqlite://"

// pragmas are applied by the driver to every connection it opens (the DSN's
// _pragma parameters), not once on whichever connection the pool holds:
// database/sql discards a connection the driver reports unusable (a query
// interrupted by its context deadline, say) and opens a fresh one, which
// would otherwise come up with SQLite's defaults (foreign keys off).
var pragmas = []string{
	"foreign_keys(1)",
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	"cache_size(1000)",
	"temp_store(memory)",
	"mmap_size(268435456)", // 256MB
}

// dsn builds the modernc.org/sqlite connection string for a (cleaned)
// database file path: a file: URI (the path's '%', and defensively '?' and
// '#', escaped, so none of them is taken for an escape, the query or a
// fragment) followed by the pragmas.
func dsn(path string) string {
	q := url.Values{}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	return uri(path, q)
}

func uri(path string, q url.Values) string {
	escaped := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	return "file:" + escaped + "?" + q.Encode()
}

// Open opens the database file named by a sqlite:// URL, creating its
// directory, and pins the pool to one connection (one writer). Every
// connection the pool ever opens gets the pragmas. It does not migrate.
//
// A path containing '?' or '#' is rejected: an older build handed
// "sqlite://...wf.sqlite?_pragma=..." to the driver, which applied the
// query; reading it as a file name instead would silently open a new, empty
// database (an unclaimed instance) next to the real one.
func Open(ctx context.Context, url string) (*sql.DB, error) {
	path, err := filePath(url)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create database directory: %w", err)
	}
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("failed to open SQLite database: %w", err)
	}
	// One connection that never expires: SQLite has one writer.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	// Connect now so a bad path or pragma fails at startup, not on first use.
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to open SQLite database: %w", err)
	}
	return db, nil
}

// OpenReadOnly opens an existing database to look something up, possibly as
// root and beside the service that writes it: it makes no file there, since
// one owned by root would lock the service out. Without the database the error
// is fs.ErrNotExist.
func OpenReadOnly(ctx context.Context, rawURL string) (*sql.DB, error) {
	path, err := filePath(rawURL)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	q := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(5000)"}}
	// A database in WAL mode is read through its -wal and -shm files, which
	// SQLite makes when they are not there. Without a -wal the file alone is
	// complete, and immutable reads just that.
	if wal, err := os.Stat(path + "-wal"); err != nil || wal.Size() == 0 {
		q.Set("immutable", "1")
	}
	db, err := sql.Open("sqlite", uri(path, q))
	if err != nil {
		return nil, fmt.Errorf("failed to open SQLite database: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to open SQLite database: %w", err)
	}
	return db, nil
}

// Corrupt reports whether err says that the file is damaged or not a database
// at all, rather than that it can't be opened or written right now.
func Corrupt(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	code := e.Code() & 0xff // the rest only says more about it
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
}

// filePath is the (cleaned) file a sqlite:// URL names.
func filePath(url string) (string, error) {
	raw := strings.TrimPrefix(url, Scheme)
	if raw == "" {
		return "", fmt.Errorf("invalid connection string: path is empty")
	}
	if strings.ContainsAny(raw, "?#") {
		return "", fmt.Errorf("sqlite path must not contain '?' or '#' (query parameters are not supported): %s", raw)
	}
	return filepath.Clean(raw), nil
}
