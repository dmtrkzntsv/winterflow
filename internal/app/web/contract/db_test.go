package contract_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// dbEnv names the Postgres server the suite runs against. Unset means
// SQLite: one temp file per test.
const dbEnv = "WF_TEST_DATABASE_URL"

// dialect reports which database this run exercises ("sqlite" or
// "postgres"); a WF_TEST_DATABASE_URL it cannot use fails the test rather
// than silently falling back to SQLite.
func dialect(t testing.TB) string {
	t.Helper()
	d, err := dialectOf(os.Getenv(dbEnv))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// dialectOf maps a WF_TEST_DATABASE_URL to its dialect: empty is SQLite,
// postgres:// and postgresql:// are Postgres, anything else is an error.
func dialectOf(dsn string) (string, error) {
	if dsn == "" {
		return "sqlite", nil
	}
	scheme, _, _ := strings.Cut(dsn, "://")
	switch scheme {
	case "postgres", "postgresql":
		return "postgres", nil
	}
	return "", fmt.Errorf("%s: unsupported scheme %q (want postgres:// or postgresql://, or unset for SQLite)", dbEnv, scheme)
}

func TestDialectOf(t *testing.T) {
	t.Parallel()
	for dsn, want := range map[string]string{
		"":                      "sqlite",
		"postgres://u:p@h/db":   "postgres",
		"postgresql://u:p@h/db": "postgres",
		"mysql://u:p@h/db":      "",
		"sqlite:///tmp/x":       "",
		"localhost:5432":        "",
	} {
		got, err := dialectOf(dsn)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("dialectOf(%q) = %q, %v; want %q", dsn, got, err, want)
		}
	}
}
