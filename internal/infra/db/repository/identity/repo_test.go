package identity

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"winterflow/internal/infra/auth/password"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/db/types"
)

// owner is whose rows they are: a server, its organization, and the id every
// other id column has, so that all foreign keys fit.
type owner struct{ server, org, row string }

var (
	ours   = owner{dbtest.ID(1), dbtest.ID(2), dbtest.ID(3)}
	theirs = owner{dbtest.ID(11), dbtest.ID(12), dbtest.ID(13)}
	newID  = dbtest.ID(99)
)

// Gone with a server's old id, and everybody's sign-in.
var (
	oldIDsOwn = []string{"agent_enrollments", "server_certificates", "server_registrations"}
	signIns   = []string{"access_tokens", "oauth_codes", "oauth_grants", "oauth_refresh_tokens_spent"}
)

type column struct{ name, typ, def string }

// schema reads every table and its columns from the database.
func schema(t *testing.T, d *db.DB) map[string][]column {
	t.Helper()
	query := `SELECT m.name, p.name, lower(p.type), coalesce(p.dflt_value, '')
		FROM sqlite_master m, pragma_table_info(m.name) p
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%' ORDER BY m.name, p.cid`
	if d.Driver == backend.Postgres {
		query = `SELECT c.table_name, c.column_name, c.data_type, coalesce(c.column_default, '')
			FROM information_schema.columns c
			JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
			WHERE c.table_schema = current_schema() AND t.table_type = 'BASE TABLE'
			ORDER BY c.table_name, c.ordinal_position`
	}
	rows, err := d.SQL.QueryContext(dbtest.Ctx(t), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]column{}
	for rows.Next() {
		var table string
		var c column
		if err := rows.Scan(&table, &c.name, &c.typ, &c.def); err != nil {
			t.Fatal(err)
		}
		if table != "schema_migrations" {
			out[table] = append(out[table], c)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("no tables found")
	}
	return out
}

// kindOf says whose id a column of this name has: "server", "organization", or
// "" for neither.
func kindOf(name string) string {
	switch {
	case strings.HasSuffix(name, "server_id"):
		return "server"
	case strings.HasSuffix(name, "org_id"), strings.HasSuffix(name, "organization_id"):
		return "organization"
	}
	return ""
}

// value is what o's row has in a column: never the default, so that a column
// that is not copied shows.
func (o owner) value(table string, c column) any {
	switch table + "." + c.name {
	case "organization_users.role":
		return "owner"
	case "templates.source":
		return "org"
	case "templates.slug":
		return ""
	case "templates.withdrawn_at":
		return nil
	case "user_connected_accounts.provider":
		return RecoveryProvider
	case "user_connected_accounts.external_id":
		return o.server
	case "rollouts.kind":
		return "vars_reload"
	case "rollouts.scope":
		return fmt.Sprintf(`{"names":["A"],"server_ids":["%[1]s"],"all_stale":["%[1]s"],"revisions":{"%[1]s":4}}`, o.server)
	case "rollouts.scope_key":
		return o.org
	}
	switch kindOf(c.name) {
	case "server":
		return o.server
	case "organization":
		return o.org
	}
	switch {
	case c.typ == "uuid", c.typ == "varchar(36)", c.typ == "char(36)", c.name == "id", strings.HasSuffix(c.name, "_id"):
		return o.row
	case c.typ == "boolean":
		return !strings.EqualFold(c.def, "true")
	case strings.HasPrefix(c.typ, "timestamp"):
		return types.DateTime(time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC))
	case strings.Contains(c.typ, "int"), strings.HasPrefix(c.typ, "double"), c.typ == "real":
		return 7
	}
	return "t" + o.row[len(o.row)-2:]
}

// seed gives every owner a row in every table, with every column filled. What
// a foreign key wants first is found by trying.
func seed(t *testing.T, d *db.DB, owners ...owner) {
	t.Helper()
	tables := schema(t, d)
	for _, o := range owners {
		left := slices.Sorted(maps.Keys(tables))
		for len(left) > 0 {
			var failed []string
			var errs []error
			for _, table := range left {
				var names, marks []string
				var args []any
				for _, c := range tables[table] {
					names, marks, args = append(names, c.name), append(marks, "?"), append(args, o.value(table, c))
				}
				query := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, strings.Join(names, ", "), strings.Join(marks, ", "))
				if _, err := d.SQL.ExecContext(dbtest.Ctx(t), dbtest.Rebind(d.Driver, query), args...); err != nil {
					failed, errs = append(failed, table), append(errs, fmt.Errorf("%s: %w", table, err))
				}
			}
			if len(failed) == len(left) {
				t.Fatalf("no row could be made in these tables; give the columns they refuse a value in owner.value: %v", errors.Join(errs...))
			}
			left = failed
		}
	}
}

// content is every row of every table, as text.
func content(t *testing.T, d *db.DB) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table, columns := range schema(t, d) {
		rows, err := d.SQL.QueryContext(dbtest.Ctx(t), "SELECT * FROM "+table)
		if err != nil {
			t.Fatal(err)
		}
		out[table] = []string{}
		for rows.Next() {
			values, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			var row strings.Builder
			for i, c := range columns {
				if b, ok := values[i].([]byte); ok {
					values[i] = string(b)
				}
				fmt.Fprintf(&row, "%s=%v ", c.name, values[i])
			}
			out[table] = append(out[table], row.String())
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		slices.Sort(out[table])
	}
	return out
}

// compare fails for every table that is not as wanted.
func compare(t *testing.T, got, want map[string][]string) {
	t.Helper()
	for _, table := range slices.Sorted(maps.Keys(want)) {
		if len(got[table]) != len(want[table]) {
			t.Errorf("%s has %d rows, want %d: a row that still names the old id goes with it (ON DELETE CASCADE)", table, len(got[table]), len(want[table]))
		}
		if !slices.Equal(got[table], want[table]) {
			t.Errorf("%s:\n got %s\nwant %s\n(a column of servers or organizations that lost its value is missing in CopyServerRow or CopyOrganizationRow, sqlc/query/{sqlite,pgsql}/identity.sql)",
				table, strings.Join(got[table], "\n     "), strings.Join(want[table], "\n     "))
		}
	}
}

// moved is before with one id in place of another, wherever it is.
func moved(before map[string][]string, from, to string) map[string][]string {
	out := map[string][]string{}
	for table, rows := range before {
		out[table] = []string{}
		for _, row := range rows {
			out[table] = append(out[table], strings.ReplaceAll(row, from, to))
		}
		slices.Sort(out[table])
	}
	return out
}

func open(t *testing.T) (*db.DB, *Repo) {
	t.Helper()
	d := dbtest.Open(t)
	r, err := New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	return d, r
}

func count(t *testing.T, d *db.DB, query string, args ...any) (n int) {
	t.Helper()
	if err := d.SQL.QueryRowContext(dbtest.Ctx(t), dbtest.Rebind(d.Driver, query), args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "oracle"); err == nil {
		t.Fatal("no error")
	}
}

func TestRekeyServerMovesEveryRow(t *testing.T) {
	d, r := open(t)
	seed(t, d, ours, theirs)
	want := moved(content(t, d), ours.server, newID)
	for _, table := range oldIDsOwn {
		want[table] = slices.DeleteFunc(want[table], func(row string) bool { return strings.Contains(row, newID) })
		if len(want[table]) != 1 {
			t.Fatalf("%s: the other server's row is not there to be kept: %v", table, want[table])
		}
	}
	for _, table := range signIns {
		want[table] = []string{}
	}
	if err := r.RekeyServer(dbtest.Ctx(t), ours.server, newID); err != nil {
		t.Fatal(err)
	}
	compare(t, content(t, d), want)
}

func TestRekeyOrganizationMovesEveryRow(t *testing.T) {
	d, r := open(t)
	seed(t, d, ours, theirs)
	want := moved(content(t, d), ours.org, newID)
	if err := r.RekeyOrganization(dbtest.Ctx(t), ours.org, newID); err != nil {
		t.Fatal(err)
	}
	compare(t, content(t, d), want)
}

// An upgrade's rollout is known by the organization and the template.
func TestRekeyOrganizationMovesUpgradeScopes(t *testing.T) {
	d, r := open(t)
	seed(t, d, ours, theirs)
	dbtest.Exec(t, d, `UPDATE rollouts SET kind = 'template_upgrade', scope_key = ? WHERE org_id = ?`, ours.org+":"+ours.row, ours.org)
	if err := r.RekeyOrganization(dbtest.Ctx(t), ours.org, newID); err != nil {
		t.Fatal(err)
	}
	if got := dbtest.QueryString(t, d, `SELECT scope_key FROM rollouts WHERE id = ?`, ours.row); got != newID+":"+ours.row {
		t.Fatalf("scope_key = %s", got)
	}
}

// A new column with a server's or an organization's id must be moved, or its
// rows are lost (with a foreign key) or orphaned (without one).
func TestRekeyKnowsEveryColumn(t *testing.T) {
	d := dbtest.Open(t)
	want := map[string][]string{}
	for table, columns := range schema(t, d) {
		for _, c := range columns {
			name := table + "." + c.name
			if kind := kindOf(c.name); kind != "" && name != "servers.server_id" && name != "organizations.organization_id" {
				want[kind] = append(want[kind], name)
			}
		}
	}
	for driver, q := range map[string]querier{backend.SQLite: sqliteQuerier{}, backend.Postgres: pgsqlQuerier{}} {
		for kind, listed := range map[string]map[string]step{"server": q.server(nil).columns, "organization": q.organization(nil).columns} {
			for _, name := range want[kind] {
				if listed[name] == nil {
					t.Errorf("%s: %s holds a %s id that a move does not know. Add a Rekey... statement for it (or a Drop... one, if its rows end with the old id) to sqlc/query/sqlite/identity.sql and sqlc/query/pgsql/identity.sql, run make sqlc, and list it under %q in repository/identity/sqlite.go and pgsql.go.",
						driver, name, kind, name)
				}
			}
			for name := range listed {
				if !slices.Contains(want[kind], name) {
					t.Errorf("%s: %s is listed as a %s id, but the schema has no such column. Remove it from repository/identity/%s.go and its statement from identity.sql.", driver, name, kind, driver)
				}
			}
		}
	}
}

func TestRekeyMovesTheRecoveryAccount(t *testing.T) {
	d, r := open(t)
	seed(t, d, ours, theirs)
	// The same id at a sign-in provider is somebody's account there.
	dbtest.Exec(t, d, `INSERT INTO user_connected_accounts (provider, external_id, user_id) VALUES ('oidc', ?, ?)`, ours.server, ours.row)
	if err := r.RekeyServer(dbtest.Ctx(t), ours.server, newID); err != nil {
		t.Fatal(err)
	}
	const user = `SELECT user_id FROM user_connected_accounts WHERE provider = ? AND external_id = ?`
	for _, c := range []struct{ provider, id, want string }{
		{RecoveryProvider, newID, ours.row}, {RecoveryProvider, theirs.server, theirs.row}, {"oidc", ours.server, ours.row},
	} {
		if got := dbtest.QueryString(t, d, user, c.provider, c.id); got != c.want {
			t.Errorf("%s %s is the account of %s, want %s", c.provider, c.id, got, c.want)
		}
	}
	if n := count(t, d, `SELECT count(*) FROM user_connected_accounts`); n != 3 {
		t.Errorf("%d accounts, want 3", n)
	}
}

func TestRekeyEndsSessions(t *testing.T) {
	d, r := open(t)
	seed(t, d, ours, theirs)
	if err := r.RekeyOrganization(dbtest.Ctx(t), theirs.org, newID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, `SELECT count(*) FROM access_tokens`); n != 2 {
		t.Errorf("%d tokens after an organization moved, want 2", n)
	}
	if err := r.RekeyServer(dbtest.Ctx(t), ours.server, newID); err != nil {
		t.Fatal(err)
	}
	for _, table := range signIns {
		if n := count(t, d, "SELECT count(*) FROM "+table); n != 0 {
			t.Errorf("%s still has %d rows", table, n)
		}
	}
	if n := count(t, d, `SELECT count(*) FROM users`); n != 2 {
		t.Errorf("%d users, want 2", n)
	}
}

func TestRekeyIsAllOrNothing(t *testing.T) {
	type move func(*Repo, context.Context, string, string) error
	for _, c := range []struct {
		name     string
		move     move
		from, to string
		prepare  string // a statement whose ? is the new id
		want     error
	}{
		{"server: same id", (*Repo).RekeyServer, ours.server, ours.server, "", nil},
		{"server: new id taken", (*Repo).RekeyServer, ours.server, theirs.server, "", ErrExists},
		{"server: no such server", (*Repo).RekeyServer, dbtest.ID(50), newID, "", ErrMissing},
		{"organization: same id", (*Repo).RekeyOrganization, ours.org, ours.org, "", nil},
		{"organization: new id taken", (*Repo).RekeyOrganization, ours.org, theirs.org, "", ErrExists},
		{"organization: no such organization", (*Repo).RekeyOrganization, dbtest.ID(50), newID, "", ErrMissing},
		// The account moves after every column, so all else was done by then.
		{"server: a late step fails", (*Repo).RekeyServer, ours.server, newID,
			`UPDATE user_connected_accounts SET external_id = ? WHERE external_id = '` + theirs.server + `'`, errLate},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, r := open(t)
			seed(t, d, ours, theirs)
			if c.prepare != "" {
				dbtest.Exec(t, d, c.prepare, c.to)
			}
			before := content(t, d)
			check := func(err error) {
				t.Helper()
				if c.want == errLate {
					if err == nil || !strings.Contains(err.Error(), ": "+recoveryAccount+": ") {
						t.Errorf("error = %v, want one of %s", err, recoveryAccount)
					}
					return
				}
				if !errors.Is(err, c.want) {
					t.Errorf("error = %v, want %v", err, c.want)
				}
			}
			check(c.move(r, dbtest.Ctx(t), c.from, c.to))
			compare(t, content(t, d), before)

			// Inside a caller's transaction only the move is undone.
			err := d.Tx.WithTx(dbtest.Ctx(t), func(ctx context.Context) error {
				check(c.move(r, ctx, c.from, c.to))
				_, err := d.Tx.Querier(ctx).ExecContext(ctx, `UPDATE users SET name = 'after'`)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if n := count(t, d, `SELECT count(*) FROM users WHERE name = 'after'`); n != 2 {
				t.Errorf("the caller's own change is not there")
			}
			got := content(t, d)
			got["users"] = before["users"]
			compare(t, got, before)
		})
	}
}

// errLate stands for a failure of the step that moves the recovery account.
var errLate = errors.New("the recovery account's step fails")

// A caller that fails after the move takes it back.
func TestRekeyUsesTheCallersTransaction(t *testing.T) {
	d, r := open(t)
	seed(t, d, ours, theirs)
	before := content(t, d)
	failed := errors.New("later step")
	err := d.Tx.WithTx(dbtest.Ctx(t), func(ctx context.Context) error {
		if err := r.RekeyServer(ctx, ours.server, newID); err != nil {
			return err
		}
		if err := r.RekeyOrganization(ctx, ours.org, newID); err != nil {
			return err
		}
		var n int
		if err := d.Tx.Querier(ctx).QueryRowContext(ctx, `SELECT count(*) FROM servers WHERE server_id = organization_id`).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			t.Errorf("the caller does not see the move")
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatal(err)
	}
	compare(t, content(t, d), before)
}

// What a person signs in with, finishes something begun with, or is asked with
// goes; the history stays.
func TestEndEverySignIn(t *testing.T) {
	d, r := open(t)
	seed(t, d, ours, theirs)
	want := content(t, d)
	for _, table := range append([]string{"oauth_login_states", "cloudflare_oauth_flows", "secret_requests", "hub_join_tokens", "agent_enrollments"}, signIns...) {
		if len(want[table]) != 2 {
			t.Fatalf("%s has no rows to delete", table)
		}
		want[table] = []string{}
	}
	if err := r.EndEverySignIn(dbtest.Ctx(t)); err != nil {
		t.Fatal(err)
	}
	compare(t, content(t, d), want)
}

// A conversion deletes the organizations that hold nothing. Every table with an
// organization's id counts, be it a new one: only a membership holds nothing.
func TestConvertToLocalOwnerKeepsWhatAnOrganizationHolds(t *testing.T) {
	d, _ := open(t)
	seed(t, d, ours, theirs)
	holds := map[string]string{} // an organization, and the one column that names it
	for table, columns := range schema(t, d) {
		for _, c := range columns {
			if kindOf(c.name) != "organization" || table == "organizations" {
				continue
			}
			org := dbtest.ID(200 + len(holds))
			holds[org] = table + "." + c.name
			dbtest.SeedOrg(t, d, org)
			dbtest.Exec(t, d, fmt.Sprintf(`UPDATE %s SET %[2]s = ? WHERE %[2]s = ?`, table, c.name), org, ours.org)
		}
	}
	users, err := userrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := password.Hash(dbtest.Ctx(t), "password-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.ConvertToLocalOwner(dbtest.Ctx(t), ours.row, theirs.org, "sam@example.com", hash); err != nil {
		t.Fatal(err)
	}
	for org, column := range holds {
		want := 1
		if column == "organization_users.organization_id" {
			want = 0
		}
		if n := count(t, d, `SELECT count(*) FROM organizations WHERE organization_id = ?`, org); n != want {
			t.Errorf("%d organizations that only %s names, want %d. Add the table to DeleteEmptyOrganizations in sqlc/query/sqlite/organizations.sql and sqlc/query/pgsql/organizations.sql and run make sqlc.", n, column, want)
		}
	}
	if n := count(t, d, `SELECT count(*) FROM organizations WHERE organization_id = ?`, ours.org); n != 0 {
		t.Error("an organization that nothing names is kept")
	}
}

func TestDisconnectID(t *testing.T) {
	_, r := open(t)
	for _, want := range []string{"", "leave-1", "leave-2"} {
		if want != "" {
			if err := r.SetDisconnectID(dbtest.Ctx(t), want); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := r.DisconnectID(dbtest.Ctx(t)); err != nil || got != want {
			t.Errorf("id %q, %v; want %q", got, err, want)
		}
	}
}
