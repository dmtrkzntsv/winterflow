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

// check fails t unless err is nil.
func check(t testing.TB, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// must panics unless err is nil. Only the once-per-process template builders
// use it: no test can run without them, and sync.OnceValue(s) repeats the panic
// for every test that asks.
func must(what string, err error) {
	if err != nil {
		panic(fmt.Sprintf("dbtest: %s: %v", what, err))
	}
}

// migrateAndClose applies every migration to the database at url.
func migrateAndClose(url string) {
	d, err := db.Open(Log, url)
	must("migrate the template", err)
	must("close the template", d.Shutdown())
}

// sqliteTemplate is the bytes of a migrated SQLite database, built once per
// test process. The file is read only after the database is closed, which
// checkpoints the WAL into it (and removes it).
var sqliteTemplate = sync.OnceValue(func() []byte {
	dir, err := os.MkdirTemp("", "wf-dbtest-")
	must("template folder", err)
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "template.sqlite")
	migrateAndClose("sqlite://" + path)
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		panic("dbtest: the closed template still has a WAL file")
	}
	image, err := os.ReadFile(path)
	must("read the template", err)
	return image
})

// templateLockKey serializes the test processes that build the Postgres
// template ("wftmpldb").
const templateLockKey int64 = 0x7766746d706c6462

// adminTimeout bounds each admin step: building the template (other
// processes wait for it) and creating or dropping one database.
const adminTimeout = 2 * time.Minute

// createDatabase creates a database owned by t on the server base names,
// dropped on cleanup: a copy of template, or an empty one when template is "".
// Its URL asks for a non-UTC session zone on purpose: db.Open must pin UTC
// itself.
func createDatabase(t testing.TB, base, template string) string {
	t.Helper()
	var b [6]byte
	_, err := rand.Read(b[:])
	check(t, "name a database", err)
	name := "t_" + hex.EncodeToString(b[:])
	admin, err := sql.Open("pgx", base)
	check(t, "open "+Env, err)
	exec := func(stmt string) error {
		ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
		defer cancel()
		_, err := admin.ExecContext(ctx, stmt)
		return err
	}
	// First registered, so it runs last and also when creating fails.
	t.Cleanup(func() { _ = admin.Close() })
	stmt := "CREATE DATABASE " + name
	if template != "" {
		stmt += " TEMPLATE " + template
	}
	check(t, stmt, exec(stmt))
	t.Cleanup(func() {
		// FORCE: a closed pool's server sessions may take a moment to end.
		if err := exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
	})
	u, err := databaseURL(base, name)
	check(t, "parse "+Env, err)
	return u
}

// postgresTemplate is the name of the migrated template database on the server
// WF_TEST_DATABASE_URL names, created when no process has yet. The name carries
// a hash of the migrations, so a long-lived server never serves an outdated
// one. It is built under another name and renamed once complete: a process
// killed halfway leaves nothing a later one would take for the template.
var postgresTemplate = sync.OnceValue(func() string {
	base := os.Getenv(Env)
	name := "wf_template_" + migrationsHash(backend.Postgres)
	building := name + "_new"

	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()
	admin, err := sql.Open("pgx", base)
	must("open "+Env, err)
	defer func() { _ = admin.Close() }() // ends the session, and with it the lock
	c, err := admin.Conn(ctx)
	must("connect to "+Env, err)
	defer func() { _ = c.Close() }()
	exec := func(stmt string) {
		_, err := c.ExecContext(ctx, stmt)
		must(stmt, err)
	}
	exec(fmt.Sprintf("SELECT pg_advisory_lock(%d)", templateLockKey))
	var exists bool
	must("look up the template", c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists))
	if exists {
		return name
	}
	exec("DROP DATABASE IF EXISTS " + building + " WITH (FORCE)")
	exec("CREATE DATABASE " + building)
	u, err := databaseURL(base, building)
	must("parse "+Env, err)
	migrateAndClose(u)
	exec("ALTER DATABASE " + building + " RENAME TO " + name)
	return name
})

// databaseURL is base with its database replaced by name.
func databaseURL(base, name string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	u.Scheme = "postgres" // db.Open accepts only postgres://
	u.Path = "/" + name
	q := u.Query()
	// pgx lets either of these override the path, which would send every test to
	// one shared database.
	q.Del("dbname")
	q.Del("database")
	q.Set("timezone", "America/New_York")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// migrationsHash identifies driver's migration files by name and content.
func migrationsHash(driver string) string {
	fsys, err := migrations.FS(driver)
	must("read the migrations", err)
	files, err := fs.Glob(fsys, "*.sql")
	must("list the migrations", err)
	h := sha256.New()
	for _, f := range files {
		b, err := fs.ReadFile(fsys, f)
		must("read "+f, err)
		fmt.Fprintf(h, "%d:%s%d:%s", len(f), f, len(b), b)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}
