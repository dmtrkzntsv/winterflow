package localdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/migrate"
	"winterflow/internal/infra/db/sqlite"
)

func TestAccounts(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name   string
		schema int64 // 0 for the latest
		fill   []string
		want   []string
	}{
		{name: "none"},
		// Whoever signs in with recovery keys has no way in on a standalone.
		{name: "only the local UI's", fill: []string{
			`INSERT INTO user_connected_accounts (provider, external_id, user_id) VALUES ('recovery-key', 'srv', 'u1')`}},
		{name: "nobody can sign in", fill: []string{`SELECT 1`}},
		{name: "passwords and providers", fill: []string{
			`INSERT INTO user_credentials (user_id, email, password_hash) VALUES ('u2', 'b@example.com', 'h')`,
			`INSERT INTO user_connected_accounts (provider, external_id, user_id, email) VALUES ('google', '1', 'u1', 'a@example.com')`,
			`INSERT INTO user_connected_accounts (provider, external_id, user_id, email) VALUES ('google', '2', 'u2', 'b@example.com')`,
			`INSERT INTO user_connected_accounts (provider, external_id, user_id) VALUES ('oidc', '3', 'u3')`,
		}, want: []string{"a@example.com", "b@example.com", "Third"}},
		{name: "before providers had addresses", schema: 20, fill: []string{
			`INSERT INTO user_connected_accounts (provider, external_id, user_id) VALUES ('google', '1', 'u3')`,
		}, want: []string{"Third"}},
		{name: "before passwords", schema: 2, want: nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, err := sqlite.Open(ctx, sqlite.Scheme+filepath.Join(t.TempDir(), "x.sqlite"))
			ok(t, err)
			defer c.Close()
			if tt.schema == 0 {
				tt.schema = 32
			}
			ok(t, migrate.MigrateTo(ctx, c, backend.SQLite, tt.schema))
			for id, name := range map[string]string{"u1": "First", "u2": "Second", "u3": "Third"} {
				exec(t, c, `INSERT INTO users (user_id, name) VALUES (?, ?)`, id, name)
			}
			for _, q := range tt.fill {
				exec(t, c, q)
			}
			got, err := Accounts(ctx, c)
			if slices.Sort(got); err != nil || !slices.Equal(got, sorted(tt.want)) {
				t.Errorf("accounts %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

func sorted(s []string) []string { return slices.Sorted(slices.Values(s)) }

func TestServerIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.sqlite")
	makeDB(t, path, false, func(c *sql.DB) {
		if ids, err := ServerIDs(t.Context(), c); err != nil || len(ids) != 0 {
			t.Errorf("none: %v, %v", ids, err)
		}
		seed(t, c, recoveryProvider, "x")
		if ids, err := ServerIDs(t.Context(), c); err != nil || !slices.Equal(ids, []string{serverID}) {
			t.Errorf("one: %v, %v", ids, err)
		}
	})
}
