// Package dbtest opens migrated throwaway databases for tests: a SQLite temp
// file by default, or a database of its own on the Postgres server named by
// WF_TEST_DATABASE_URL. Test-only: import
// it from _test.go files.
package dbtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/types"
	"winterflow/pkg/logger"
)

// Env names the Postgres server tests run against; unset means SQLite.
const Env = "WF_TEST_DATABASE_URL"

// Log is a quiet logger for tests.
var Log = logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})

// Driver reports the engine this run exercises. A WF_TEST_DATABASE_URL that
// is neither postgres:// nor postgresql:// fails the test.
func Driver(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv(Env)
	if dsn == "" {
		return backend.SQLite
	}
	scheme, _, _ := strings.Cut(dsn, "://")
	if scheme != "postgres" && scheme != "postgresql" {
		t.Fatalf("%s: unsupported scheme %q (want postgres:// or postgresql://, or unset for SQLite)", Env, scheme)
	}
	return backend.Postgres
}

// URL returns a DATABASE_URL for a migrated database owned by t: a clone of a
// template this package migrates once (see template.go), so a test pays for
// a copy instead of the whole migration history. Open it with db.Open as
// production does. Tests of the migrations themselves start from EmptyURL.
func URL(t testing.TB) string {
	t.Helper()
	if Driver(t) == backend.SQLite {
		return SQLiteURL(t)
	}
	return cloneDatabase(t, os.Getenv(Env))
}

// SQLiteURL is URL on SQLite whatever WF_TEST_DATABASE_URL says, for tests
// whose ids are not UUIDs or that never run on Postgres.
func SQLiteURL(t testing.TB) string {
	t.Helper()
	image, err := sqliteTemplate()
	if err != nil {
		t.Fatalf("migrate the SQLite template: %v", err)
	}
	path := filepath.Join(t.TempDir(), "wf.sqlite")
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatal(err)
	}
	return "sqlite://" + path
}

// EmptyURL returns a DATABASE_URL for an empty, unmigrated database owned by
// t, on the engine this run exercises.
func EmptyURL(t testing.TB) string {
	t.Helper()
	if Driver(t) == backend.SQLite {
		return "sqlite://" + filepath.Join(t.TempDir(), "wf.sqlite")
	}
	return createDatabase(t, os.Getenv(Env), "")
}

// Open returns a migrated database through the production db.Open, closed
// on cleanup.
func Open(t testing.TB) *db.DB {
	t.Helper()
	d, err := db.Open(Log, URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

// Ctx is a context that ends after 30 s, so a repository that deadlocks on
// SQLite's single connection fails the test instead of hanging it.
func Ctx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// Rebind rewrites ? placeholders to $1, $2, ... for Postgres.
func Rebind(driver, query string) string {
	if driver != backend.Postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

// Exec runs a ?-placeholder statement on d, failing the test on error.
func Exec(t testing.TB, d *db.DB, query string, args ...any) {
	t.Helper()
	if _, err := d.SQL.ExecContext(Ctx(t), Rebind(d.Driver, query), args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// QueryString runs a ?-placeholder query returning one text value.
func QueryString(t testing.TB, d *db.DB, query string, args ...any) string {
	t.Helper()
	var s string
	if err := d.SQL.QueryRowContext(Ctx(t), Rebind(d.Driver, query), args...).Scan(&s); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return s
}

// ID returns a fixed, valid UUID for small n (Postgres columns are UUID):
// ID(1) = "00000000-0000-7000-8000-000000000001". IDs sort by n.
func ID(n int) string {
	return fmt.Sprintf("00000000-0000-7000-8000-%012d", n)
}

// SeedOrg inserts an organization row (name = its id).
func SeedOrg(t testing.TB, d *db.DB, orgID string) {
	t.Helper()
	Exec(t, d, `INSERT INTO organizations (organization_id, name, created_at) VALUES (?, ?, ?)`,
		orgID, orgID, types.NewDateTime())
}

// SeedServer inserts an organization and a claimed server it owns.
func SeedServer(t testing.TB, d *db.DB, orgID, serverID string) {
	t.Helper()
	SeedOrg(t, d, orgID)
	Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', ?)`,
		serverID, orgID, types.NewDateTime())
}

// SeedMember inserts a user who is an owner of orgID.
func SeedMember(t testing.TB, d *db.DB, userID, orgID string) {
	t.Helper()
	now := types.NewDateTime()
	Exec(t, d, `INSERT INTO users (user_id, name, created_at, last_seen) VALUES (?, ?, ?, ?)`, userID, userID, now, now)
	Exec(t, d, `INSERT INTO organization_users (organization_id, user_id, role, created_at) VALUES (?, ?, 'owner', ?)`, orgID, userID, now)
}

// SeedApp inserts an app row on serverID.
func SeedApp(t testing.TB, d *db.DB, appID, serverID, name string) {
	t.Helper()
	Exec(t, d, `INSERT INTO apps (app_id, server_id, name, icon, color, created_at) VALUES (?, ?, ?, 'i', '#000000', ?)`,
		appID, serverID, name, types.NewDateTime())
}
