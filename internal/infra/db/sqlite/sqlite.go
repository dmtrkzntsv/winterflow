// Package sqlite opens SQLite databases with the pure-Go modernc.org/sqlite
// driver (what the CGO-off release builds always used).
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"winterflow/pkg/fsutil"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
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
// one owned by root would lock the service out. Call done when finished.
// Without the database the error is fs.ErrNotExist.
func OpenReadOnly(ctx context.Context, rawURL string) (db *sql.DB, done func(), err error) {
	path, err := filePath(rawURL)
	if err != nil {
		return nil, nil, err
	}
	// SQLite keeps the -wal beside the file itself, not beside a link to it.
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return nil, nil, err
	}
	q := url.Values{"mode": {"ro"}, "immutable": {"1"}}
	remove := func() {}
	// Without a -wal the file alone is complete, and immutable reads just
	// that. To read a -wal SQLite makes a -shm beside it, so that is done on a
	// copy.
	wal, err := os.Stat(path + "-wal")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	if err == nil && wal.Size() > 0 {
		dir, err := os.MkdirTemp("", "winterflow-db-*") // 0700
		if err != nil {
			return nil, nil, err
		}
		remove = func() { _ = os.RemoveAll(dir) }
		if path, err = snapshot(ctx, path, dir); err != nil {
			remove()
			return nil, nil, fmt.Errorf("failed to copy the SQLite database: %w", err)
		}
		q = url.Values{"mode": {"rw"}}
	}
	db, err = sql.Open("sqlite", uri(path, q))
	if err == nil {
		if err = db.PingContext(ctx); err != nil {
			_ = db.Close()
		}
	}
	if err != nil {
		remove()
		return nil, nil, fmt.Errorf("failed to open SQLite database: %w", err)
	}
	return db, func() { _ = db.Close(); remove() }, nil
}

// Absent is nil when the database a sqlite:// URL names isn't there and nothing
// says that it should be, as fsutil.Absent.
func Absent(url string) error {
	path, err := filePath(url)
	if err != nil {
		return err
	}
	return fsutil.Absent(path)
}

// snapshot copies the database at path and its -wal into dir, and answers the
// copy's path. A write meanwhile could leave two files that don't belong
// together, so it copies again until both stayed as they were.
func snapshot(ctx context.Context, path, dir string) (string, error) {
	to := filepath.Join(dir, "copy.sqlite")
	for {
		before, err := state(path)
		if err != nil {
			return "", err
		}
		for _, suffix := range []string{"", "-wal"} {
			if err := copyFile(ctx, path+suffix, to+suffix); err != nil {
				return "", err
			}
		}
		after, err := state(path)
		if err != nil {
			return "", err
		}
		if before == after {
			return to, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// state changes with every write to the database at path. The -wal's header
// has new random numbers each time it starts over.
func state(path string) (string, error) {
	var s strings.Builder
	for _, file := range []string{path, path + "-wal"} {
		fi, err := os.Stat(file)
		if errors.Is(err, fs.ErrNotExist) && file != path {
			continue // the service stopped
		}
		if err != nil {
			return "", err
		}
		if !fi.Mode().IsRegular() { // reading a pipe would wait
			return "", fmt.Errorf("%s is not a file", file)
		}
		fmt.Fprintln(&s, fi.Size(), fi.ModTime().UnixNano())
	}
	f, err := os.Open(path + "-wal")
	if errors.Is(err, fs.ErrNotExist) {
		return s.String(), nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	header := make([]byte, 32)
	n, err := io.ReadFull(f, header)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	fmt.Fprintf(&s, "%x", header[:n])
	return s.String(), nil
}

// copyFile copies from to to, which is empty after when there is no from.
func copyFile(ctx context.Context, from, to string) error {
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	in, err := os.Open(from)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.CopyN(out, in, 16<<20); err == io.EOF {
			return out.Close()
		} else if err != nil {
			return err
		}
	}
}

// filePath is the (cleaned) file a sqlite:// URL names.
func filePath(url string) (string, error) {
	raw := strings.TrimPrefix(url, Scheme)
	if raw == "" {
		return "", fmt.Errorf("invalid connection string: path is empty")
	}
	if strings.ContainsAny(raw, "?#") {
		return "", fmt.Errorf("sqlite path must not contain '?' or '#' (query parameters are not supported)")
	}
	return filepath.Clean(raw), nil
}
