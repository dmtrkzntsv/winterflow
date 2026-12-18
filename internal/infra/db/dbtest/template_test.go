package dbtest

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
)

func open(t *testing.T, url string) *db.DB {
	t.Helper()
	d, err := db.Open(Log, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

func lines(t *testing.T, d *db.DB, query string) []string {
	t.Helper()
	rows, err := d.SQL.QueryContext(Ctx(t), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A clone is what migrating an empty database gives: the same schema, the
// same recorded versions and the same rows the migrations seed.
func TestCloneEqualsMigratedDatabase(t *testing.T) {
	schema := `SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM sqlite_master ORDER BY 1`
	if Driver(t) == backend.Postgres {
		schema = `SELECT table_name || ' ' || column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, '')
			FROM information_schema.columns WHERE table_schema = 'public'
			UNION ALL SELECT indexdef FROM pg_indexes WHERE schemaname = 'public'
			UNION ALL SELECT conrelid::regclass || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace = 'public'::regnamespace
			ORDER BY 1`
	}
	clone, migrated := open(t, URL(t)), open(t, EmptyURL(t))
	for _, q := range []string{schema, `SELECT CAST(version AS TEXT) FROM schema_migrations ORDER BY version`} {
		got, want := lines(t, clone, q), lines(t, migrated, q)
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("clone differs from a migrated database (%d and %d rows) for %s", len(got), len(want), q)
		}
	}
}

// Writes in one clone are seen neither by another nor by the template.
func TestClonesAreIsolated(t *testing.T) {
	a, b := Open(t), Open(t)
	SeedOrg(t, a, ID(1))
	for name, d := range map[string]*db.DB{"earlier clone": b, "later clone": Open(t)} {
		if n := lines(t, d, `SELECT name FROM organizations`); len(n) != 0 {
			t.Errorf("%s has the organizations %v", name, n)
		}
	}
}

// A database named in the query must not win over the test's own.
func TestDatabaseURLNamesOnlyTheGivenDatabase(t *testing.T) {
	for _, param := range []string{"dbname", "database"} {
		u, err := databaseURL("postgresql://u:p@localhost:5432/postgres?sslmode=disable&"+param+"=shared", "t_1")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := pgx.ParseConfig(u)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Database != "t_1" {
			t.Errorf("%s in the query: connects to %q, want t_1", param, cfg.Database)
		}
	}
}

func TestEmptyURLIsUnmigrated(t *testing.T) {
	driver, dsn := "sqlite", strings.TrimPrefix(EmptyURL(t), "sqlite://")
	query := `SELECT name FROM sqlite_master`
	if Driver(t) == backend.Postgres {
		driver, query = "pgx", `SELECT table_name FROM information_schema.tables WHERE table_schema = 'public'`
	}
	raw, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if got := lines(t, &db.DB{SQL: raw}, query); len(got) != 0 {
		t.Fatalf("tables in an empty database: %v", got)
	}
}
