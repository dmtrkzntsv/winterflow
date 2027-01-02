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
	"slices"
	"strings"
	"time"

	"winterflow/pkg/fsutil"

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

// hardyPragmas are for Hardy. locking_mode=EXCLUSIVE, set before the WAL is
// first read, keeps its index in memory instead of a mapped -shm file. So
// nothing here may read the database before it: the driver runs the list in
// alphabetical order, and journal_mode goes in through the parameter it
// applies after the list. cache_size reads the database, so it is left out.
var hardyPragmas = []string{
	"busy_timeout(5000)",
	"foreign_keys(1)",
	"locking_mode(EXCLUSIVE)",
	"mmap_size(0)",
	"synchronous(NORMAL)",
	"temp_store(memory)",
}

// Option changes how Open opens a database.
type Option int

// Hardy is for a database whose damage must not end the process. None of its
// files are mapped into memory: reading a mapped file that became shorter, or
// that the disk can't read, is a signal no code can catch. And the whole file
// is checked before it is used, so that damage is an error (Corrupt) now and not
// some day. The one connection has the database for itself until it is closed.
const Hardy Option = 1

// Unchecked, with Hardy, leaves the check out: for a file that is known to be
// damaged and is used all the same.
const Unchecked Option = 2

// dsn builds the modernc.org/sqlite connection string for a (cleaned)
// database file path: a file: URI (the path's '%', and defensively '?' and
// '#', escaped, so none of them is taken for an escape, the query or a
// fragment) followed by the pragmas.
func dsn(path string, hardy bool) string {
	q := url.Values{}
	list := pragmas
	if hardy {
		list = hardyPragmas
		q.Set("_journal_mode", "WAL")
	}
	for _, p := range list {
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
func Open(ctx context.Context, url string, opts ...Option) (*sql.DB, error) {
	path, err := filePath(url)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create database directory: %w", err)
	}
	hardy := slices.Contains(opts, Hardy)
	db, err := sql.Open("sqlite", dsn(path, hardy))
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
	if hardy && !slices.Contains(opts, Unchecked) {
		if err := Check(ctx, db); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("failed to check the SQLite database: %w", err)
		}
	}
	return db, nil
}

// ErrDamaged: quick_check found something. Corrupt is true for it.
var ErrDamaged = errors.New("the database is damaged")

// Check reads the whole database and reports damage.
func Check(ctx context.Context, db *sql.DB) error {
	var found string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&found); err != nil {
		return err
	}
	if found != "ok" {
		return fmt.Errorf("%w: %s", ErrDamaged, found)
	}
	return nil
}

// OpenReadOnly opens an existing database to look something up, possibly as
// root and beside the service that writes it: it makes no file there, since
// one owned by root would lock the service out. Call done when finished.
// Without the database the error is fs.ErrNotExist.
func OpenReadOnly(ctx context.Context, rawURL string) (db *sql.DB, done func(), err error) {
	return OpenReadOnlyIn(ctx, rawURL, "")
}

// OpenReadOnlyIn is OpenReadOnly, with the folder in which a copy of the
// database is made where one is needed: the system's own for temporary files
// may be small.
func OpenReadOnlyIn(ctx context.Context, rawURL, tmp string) (db *sql.DB, done func(), err error) {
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
		dir, err := os.MkdirTemp(tmp, "winterflow-db-*") // 0700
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

// OpenAlone opens the file of a database without its -wal, which may hold newer
// rows, and makes no file anywhere. While somebody writes to the database, what
// it reads may look damaged.
func OpenAlone(ctx context.Context, rawURL string) (*sql.DB, error) {
	path, err := filePath(rawURL)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri(path, url.Values{"mode": {"ro"}, "immutable": {"1"}}))
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to open SQLite database: %w", err)
	}
	return db, nil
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

// snapshot is CopyFiles into dir, and answers the copy's path.
func snapshot(ctx context.Context, path, dir string) (string, error) {
	to := filepath.Join(dir, "copy.sqlite")
	return to, CopyFiles(ctx, path, to)
}

// CopyFiles copies the files of the database at path and its -wal to to, without
// opening it. A write meanwhile could leave two files that don't belong
// together, so it copies again until both stayed as they were.
func CopyFiles(ctx context.Context, path, to string) error {
	for {
		before, err := state(path)
		if err != nil {
			return err
		}
		for _, suffix := range []string{"", "-wal"} {
			if err := copyFile(ctx, path+suffix, to+suffix); err != nil {
				return err
			}
		}
		after, err := state(path)
		if err != nil {
			return err
		}
		if before == after {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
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

// copyFile copies from to to, which is empty after when there is no from. What is
// there is replaced: a link in somebody else's folder is never written through.
func copyFile(ctx context.Context, from, to string) error {
	if err := os.Remove(to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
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

// Corrupt reports whether err says that the file is damaged or not a database
// at all, rather than that it can't be opened or written right now.
func Corrupt(err error) bool {
	if errors.Is(err, ErrDamaged) {
		return true
	}
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	code := e.Code() & 0xff // the rest only says more about it
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
}

// Locked reports whether err says that somebody else has the database open.
func Locked(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	code := e.Code() & 0xff
	return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
}

// Unreadable reports whether err says that the disk failed to read or write.
func Unreadable(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqlite3.SQLITE_IOERR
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
