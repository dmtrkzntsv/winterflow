package dbtest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" driver for the admin connection

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/migrations"
)

// sqliteTemplate is the bytes of a migrated SQLite database, built once per
// test process. The file is read only after the database is closed, which
// checkpoints the WAL into it.
var sqliteTemplate = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "wf-dbtest-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "template.sqlite")
	d, err := db.Open(Log, "sqlite://"+path)
	if err != nil {
		return nil, err
	}
	if err := d.Shutdown(); err != nil {
		return nil, err
	}
	if st, err := os.Stat(path + "-wal"); err == nil && st.Size() > 0 {
		return nil, fmt.Errorf("%s-wal still holds %d bytes after close", path, st.Size())
	}
	return os.ReadFile(path)
})

// templateLockKey serializes the test processes that build the Postgres
// template ("wftmpldb").
const templateLockKey int64 = 0x7766746d706c6462

// adminTimeout bounds each admin step: building the template (other
// processes wait for it) and creating or dropping one database.
const adminTimeout = 2 * time.Minute

var (
	pgTemplateOnce sync.Once
	pgTemplateName string
	pgTemplateErr  error
)

// cloneDatabase returns the URL of a new database copied from the migrated
// template on the server base names.
func cloneDatabase(t testing.TB, base string) string {
	t.Helper()
	pgTemplateOnce.Do(func() { pgTemplateName, pgTemplateErr = ensurePostgresTemplate(base) })
	if pgTemplateErr != nil {
		t.Fatalf("migrate the Postgres template on %s: %v", Env, pgTemplateErr)
	}
	return createDatabase(t, base, pgTemplateName)
}

// createDatabase creates a database owned by t, dropped on cleanup: a copy of
// template, or an empty one when template is "". Its URL asks for a non-UTC
// session zone on purpose: db.Open must pin UTC itself.
func createDatabase(t testing.TB, base, template string) string {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "t_" + hex.EncodeToString(b[:])
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()
	stmt := "CREATE DATABASE " + name
	if template != "" {
		stmt += " TEMPLATE " + template
	}
	if _, err := admin.ExecContext(ctx, stmt); err != nil {
		_ = admin.Close()
		t.Fatalf("create database on %s: %v", Env, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
		defer cancel()
		// FORCE: a closed pool's server sessions may take a moment to end.
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
		_ = admin.Close()
	})
	u, err := databaseURL(base, name)
	if err != nil {
		t.Fatalf("parse %s: %v", Env, err)
	}
	return u
}

// ensurePostgresTemplate returns the name of the migrated template database,
// creating it when no process has yet. The name carries a hash of the
// migrations, so a long-lived server never serves an outdated one. It is
// built under another name and renamed once complete: a process killed
// halfway leaves nothing a later one would take for the template.
func ensurePostgresTemplate(base string) (string, error) {
	sum, err := migrationsHash(backend.Postgres)
	if err != nil {
		return "", err
	}
	name := "wf_template_" + sum
	building := name + "_new"

	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()
	admin, err := sql.Open("pgx", base)
	if err != nil {
		return "", err
	}
	defer func() { _ = admin.Close() }() // ends the session, and with it the lock
	c, err := admin.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	if _, err := c.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, templateLockKey); err != nil {
		return "", err
	}
	var exists bool
	if err := c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return name, nil
	}
	for _, stmt := range []string{"DROP DATABASE IF EXISTS " + building + " WITH (FORCE)", "CREATE DATABASE " + building} {
		if _, err := c.ExecContext(ctx, stmt); err != nil {
			return "", err
		}
	}
	u, err := databaseURL(base, building)
	if err != nil {
		return "", err
	}
	d, err := db.Open(Log, u)
	if err != nil {
		return "", err
	}
	if err := d.Shutdown(); err != nil {
		return "", err
	}
	if _, err := c.ExecContext(ctx, "ALTER DATABASE "+building+" RENAME TO "+name); err != nil {
		return "", err
	}
	return name, nil
}

// databaseURL is base with its database replaced by name.
func databaseURL(base, name string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	u.Scheme = "postgres" // db.Open accepts only postgres://
	u.Path = "/" + name
	q := u.Query()
	q.Set("timezone", "America/New_York")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// migrationsHash identifies driver's migration files by name and content.
func migrationsHash(driver string) (string, error) {
	fsys, err := migrations.FS(driver)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	err = fs.WalkDir(fsys, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(h, "%d:%s%d:%s", len(p), p, len(b), b)
		return err
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)[:8]), nil
}
