package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/dto"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/auth/password"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/localdb"
	alertrepo "winterflow/internal/infra/db/repository/alert"
	serverrepo "winterflow/internal/infra/db/repository/server"
	"winterflow/internal/infra/db/repository/sharedvar"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/vars"
	"winterflow/pkg/util"
)

const (
	leaverMail = "sam@example.com"
	leaverPass = "password-of-sam"
	leaverKey  = "BNewKeyOfThisServer"
)

var leaverHash = sync.OnceValue(func() string {
	hash, err := password.Hash(context.Background(), leaverPass)
	if err != nil {
		panic(err)
	}
	return hash
})

func conversion(serverID string, snapshot *command.SyncVarsRequest) Conversion {
	return Conversion{ID: "leave-1", ServerID: serverID, Email: leaverMail, PasswordHash: leaverHash(), PublicKey: leaverKey, Snapshot: snapshot}
}

// openConnected is a connected server's database, as its local UI has it.
func openConnected(t *testing.T, serverID string) (conn *db.DB, path, userID string) {
	t.Helper()
	in, path := testConsole(t, serverID)
	d, userID, err := openConsoleDB(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Conn.Shutdown() })
	return d.Conn, path, userID
}

func convert(t *testing.T, conn *db.DB, in Conversion) {
	t.Helper()
	if err := ConvertDatabase(t.Context(), conn, in); err != nil {
		t.Fatal(err)
	}
}

func usersOf(t *testing.T, conn *db.DB) *userrepo.Repo {
	t.Helper()
	r, err := userrepo.New(conn.Tx, conn.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func countOf(t *testing.T, conn *db.DB, table string) (n int) {
	t.Helper()
	if err := conn.SQL.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// dump is every row of every table, as text.
func dump(t *testing.T, conn *db.DB) map[string][]string {
	t.Helper()
	list := func(query string) (out []string) {
		rows, err := conn.SQL.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			out = append(out, strings.TrimSuffix(fmt.Sprintln(values...), "\n"))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := map[string][]string{}
	for _, table := range list(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`) {
		if rows := list(`SELECT * FROM ` + table + ` ORDER BY rowid`); rows != nil {
			out[table] = rows
		}
	}
	return out
}

func sameRows(t *testing.T, when string, got, want map[string][]string) {
	t.Helper()
	tables := maps.Clone(want)
	maps.Copy(tables, got)
	for _, table := range slices.Sorted(maps.Keys(tables)) {
		if !slices.Equal(got[table], want[table]) {
			t.Errorf("%s: %s is\n%v\nwant\n%v", when, table, got[table], want[table])
		}
	}
}

// owned fails unless one person can sign in, with the new address and password,
// to the one organization with the one server, and nobody can register.
func owned(t *testing.T, conn *db.DB, serverID string) (userID, orgID string) {
	t.Helper()
	ctx, users := t.Context(), usersOf(t, conn)
	u, err := users.VerifyLocalCredentials(ctx, leaverMail, leaverPass)
	if err != nil {
		t.Fatalf("the owner can't sign in: %v", err)
	}
	if creds, err := users.GetCredentials(ctx, u.ID); err != nil || creds.Email != leaverMail || creds.MustChangePassword {
		t.Errorf("credentials %+v, %v", creds, err)
	}
	for _, table := range []string{"users", "user_credentials", "user_connected_accounts", "organizations", "organization_users", "servers"} {
		if n := countOf(t, conn, table); n != 1 {
			t.Errorf("%d rows in %s, want 1", n, table)
		}
	}
	if got := dbtest.QueryString(t, conn, `SELECT provider || ' ' || external_id FROM user_connected_accounts`); got != "local "+leaverMail {
		t.Errorf("the account is known as %q", got)
	}
	if got := dbtest.QueryString(t, conn, `SELECT role FROM organization_users`); got != "owner" {
		t.Errorf("role %q", got)
	}
	if orgID, err = users.PrimaryOrganizationID(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if got := dbtest.QueryString(t, conn, `SELECT server_id || ' ' || organization_id FROM servers`); got != serverID+" "+orgID {
		t.Errorf("server and organization %q, want %s %s", got, serverID, orgID)
	}
	if got := dbtest.QueryString(t, conn, `SELECT value FROM server_capabilities WHERE name = 'public_key'`); got != leaverKey {
		t.Errorf("public key %q", got)
	}
	if _, err := users.BootstrapLocalAdmin(ctx, "Eve", "eve@example.com", "password-of-eve"); !errors.Is(err, model.ErrNotBootstrap) {
		t.Errorf("a registration: %v", err)
	}
	if _, err := users.CreateProviderUser(ctx, "Eve", model.Identity{Provider: "google", Subject: "1", Email: "eve@example.com"}, true); !errors.Is(err, model.ErrNotBootstrap) {
		t.Errorf("a registration with a provider: %v", err)
	}
	if n := countOf(t, conn, "server_registrations"); n != 0 {
		t.Errorf("%d servers wait to be claimed", n)
	}
	return u.ID, orgID
}

func walSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func TestConversionGivesAnOwner(t *testing.T) {
	conn, path, user := openConnected(t, "srv-1")
	in := conversion("srv-1", nil)
	in.Email = " Sam@Example.com "
	convert(t, conn, in)
	if got, _ := owned(t, conn, "srv-1"); got != user {
		t.Errorf("the owner is user %s, want the recovery keys' %s", got, user)
	}
	if got := dbtest.QueryString(t, conn, `SELECT u.name || '/' || o.name FROM users u, organizations o`); got != "sam/sam's org" {
		t.Errorf("names %q", got)
	}
	if n := walSize(t, path); n != 0 {
		t.Errorf("%d bytes are not in the database yet, so a power cut can lose them", n)
	}
	// As the standalone's start sees it.
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL", sqlite.Scheme+path)
	again, err := localdb.Open(t.Context(), path, localdb.Options{Log: dbtest.Log, NeedAccount: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = again.Shutdown() }()
	owned(t, again, "srv-1")
}

func TestConversionTwice(t *testing.T) {
	conn, path, _ := openConnected(t, "srv-1")
	in := conversion("srv-1", &command.SyncVarsRequest{Revision: 3, ServerID: "srv-1", ServerName: "box", OrgID: "org-cloud",
		Org: []command.SharedVar{{Name: "HOST", Value: "a"}}})
	convert(t, conn, in)
	want := dump(t, conn)
	convert(t, conn, in)
	sameRows(t, "the second time", dump(t, conn), want)
	// Nor does a start that prepares the database first, as every step may be
	// repeated.
	if err := PrepareConnected(t.Context(), conn, "srv-1"); err != nil {
		t.Fatal(err)
	}
	sameRows(t, "prepared again", dump(t, conn), want)

	// The first one may have ended before it was synced.
	dbtest.Exec(t, conn, `UPDATE users SET last_seen = '2026-01-01 00:00:00'`)
	if walSize(t, path) == 0 {
		t.Fatal("nothing waits to be synced")
	}
	convert(t, conn, in)
	if n := walSize(t, path); n != 0 {
		t.Errorf("%d bytes are not synced", n)
	}
}

// The file with the old password may turn up again at any time.
func TestOldFileSetsNoPassword(t *testing.T) {
	conn, _, _ := openConnected(t, "srv-1")
	in := conversion("srv-1", nil)
	convert(t, conn, in)
	owner, _ := owned(t, conn, "srv-1")
	users := usersOf(t, conn)
	if err := users.SetPassword(t.Context(), owner, "another-password", false); err != nil {
		t.Fatal(err)
	}
	want := dump(t, conn)
	convert(t, conn, in)
	sameRows(t, "after the old file", dump(t, conn), want)
	if _, err := users.VerifyLocalCredentials(t.Context(), leaverMail, leaverPass); !errors.Is(err, model.ErrInvalidCredentials) {
		t.Errorf("the old password: %v", err)
	}
}

// Without its data folder the server reads as connected, and DATABASE_URL may
// name the converted database on another disk.
func TestConnectedStartLeavesTheOwnersDatabase(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	t.Setenv("DATABASE_URL", "sqlite://"+path)
	d, _, err := openConsoleDB(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	convert(t, d.Conn, conversion("srv-1", nil))
	want := dump(t, d.Conn)
	d.Close()

	if d, _, err := openConsoleDB(t.Context(), in); err == nil {
		sameRows(t, "opened by a connected server", dump(t, d.Conn), want)
		d.Close()
		t.Fatal("it was opened")
	} else if !strings.Contains(err.Error(), "disconnected.json") {
		t.Errorf("the reason: %v", err)
	}
	conn, err := localdb.Open(t.Context(), path, localdb.Options{Log: dbtest.Log})
	if err != nil {
		t.Fatal(err)
	}
	sameRows(t, "refused", dump(t, conn), want)
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// Connected again it has another id, and its history goes on.
	in.ServerID = "srv-2"
	d, _, err = openConsoleDB(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
}

// Another disconnect, after the server was connected again, does count.
func TestConversionAfterConnectingAgain(t *testing.T) {
	conn, _, _ := openConnected(t, "srv-1")
	first := conversion("srv-1", &command.SyncVarsRequest{Revision: 3, ServerID: "srv-1", ServerName: "box", OrgID: "org-cloud"})
	convert(t, conn, first)
	before, _ := owned(t, conn, "srv-1")
	if err := PrepareConnected(t.Context(), conn, "srv-2"); err != nil {
		t.Fatal(err)
	}
	if n := countOf(t, conn, "users"); n != 2 {
		t.Fatalf("%d users while connected, want the owner and the recovery keys' account", n)
	}
	second := conversion("srv-2", &command.SyncVarsRequest{Revision: 1, ServerID: "srv-2", ServerName: "box", OrgID: "org-cloud"})
	second.ID = "leave-2"
	convert(t, conn, second)
	after, org := owned(t, conn, "srv-2")
	if after == before || org != "org-cloud" {
		t.Errorf("owner %s, was %s; organization %s", after, before, org)
	}
}

func TestConversionEndsEveryToken(t *testing.T) {
	conn, _, user := openConnected(t, "srv-1")
	org := dbtest.QueryString(t, conn, `SELECT organization_id FROM organizations`)
	const at, later = `'2026-01-01 00:00:00'`, `'2099-01-01 00:00:00'`
	for _, q := range []string{
		`INSERT INTO access_tokens (id, user_id, kind, token_hash, scope) VALUES ('t1', '` + user + `', 'session', 'h1', 'full'), ('t2', '` + user + `', 'pat', 'h2', 'full'), ('t3', '` + user + `', 'oauth', 'h3', 'full')`,
		`INSERT INTO oauth_clients (id, name, redirect_uris) VALUES ('c1', 'client', '[]')`,
		`INSERT INTO oauth_codes (code_hash, client_id, user_id, redirect_uri, code_challenge, resource, expires_at) VALUES ('h', 'c1', '` + user + `', '', '', '', ` + later + `)`,
		`INSERT INTO oauth_grants (id, user_id, client_id, refresh_token_hash, expires_at) VALUES ('g1', '` + user + `', 'c1', 'h', ` + later + `)`,
		`INSERT INTO oauth_refresh_tokens_spent (token_hash, grant_id) VALUES ('h0', 'g1')`,
		`INSERT INTO oauth_login_states (state_hash, provider, nonce, intent, link_user_id, expires_at) VALUES ('h', 'google', 'n', 'link', '` + user + `', ` + later + `)`,
		`INSERT INTO cloudflare_oauth_flows (state_hash, flow_hash, org_id, user_id, verifier, expires_at) VALUES ('h', 'h', '` + org + `', '` + user + `', 'v', ` + later + `)`,
		`INSERT INTO secret_requests (id, org_id, server_id, created_by, names, notes, message, token_hash, status, expires_at) VALUES ('s1', '` + org + `', 'srv-1', '` + user + `', '[]', '{}', '', 'h', 'pending', ` + later + `)`,
		`INSERT INTO hub_join_tokens (token_hash, expires_at, created_at) VALUES ('h', ` + later + `, ` + at + `)`,
		`INSERT INTO agent_enrollments (enrollment_id, poll_secret_hash, csr, hostname, code, codes_issued, state) VALUES ('e1', 'h', '', '', 'ABC123', 1, 'pending')`,
		`INSERT INTO server_registrations (server_id, certificate_id, hostname, code, expires_at, certificate, certificate_expires_at) VALUES ('srv-9', 'c', '', 'ABC123', ` + later + `, '', ` + later + `)`,
	} {
		dbtest.Exec(t, conn, q)
	}
	before := dump(t, conn)
	convert(t, conn, conversion("srv-1", nil))
	after := dump(t, conn)
	// What a restored copy loses, a converted database loses, and nothing else.
	want := slices.DeleteFunc(slices.Sorted(slices.Values(localdb.CredentialTables)), func(table string) bool {
		return table == "user_tokens" // only an older copy has it
	})
	var emptied []string
	for _, table := range slices.Sorted(maps.Keys(before)) {
		if after[table] == nil {
			emptied = append(emptied, table)
		}
	}
	if !slices.Equal(emptied, want) {
		t.Errorf("emptied are\n%v\nwant\n%v\n(a new one needs a row here, and a statement in signIns of repository/identity)", emptied, want)
	}
	if n := countOf(t, conn, "user_connected_accounts WHERE provider = '"+consoleProvider+"'"); n != 0 {
		t.Error("the recovery keys' account is still known as that")
	}
	owned(t, conn, "srv-1")
}

// seedEverybodysHistory has what a former standalone's people left: everything
// that says who made it names user.
func seedEverybodysHistory(t *testing.T, conn *db.DB, server, app, org, user string) {
	t.Helper()
	const at = `'2026-01-01 00:00:00'`
	dbtest.SeedApp(t, conn, app, server, "Blog")
	addRun(t, conn, server, app)
	dbtest.Exec(t, conn, `UPDATE command_runs SET started_by = ?`, "ui:"+user)
	addSample(t, conn, server)
	dbtest.Exec(t, conn, `INSERT INTO alert_rules (rule_id, organization_id, target_kind, metric, duration_minutes, created_at) VALUES ('rule-1', ?, 'server', 'cpu', 5, `+at+`)`, org)
	dbtest.Exec(t, conn, `INSERT INTO alert_overrides (rule_id, server_id, threshold) VALUES ('rule-1', ?, 90)`, server)
	dbtest.Exec(t, conn, `INSERT INTO alert_states (rule_id, server_id, state, since) VALUES ('rule-1', ?, 'firing', `+at+`)`, server)
	dbtest.Exec(t, conn, `INSERT INTO alert_events (event_id, organization_id, rule_id, server_id, target_kind, metric, kind, title, message, created_at) VALUES ('event-1', ?, 'rule-1', ?, 'server', 'cpu', 'firing', 't', 'm', `+at+`)`, org, server)
	dbtest.Exec(t, conn, `INSERT INTO server_problems (server_id, problem_id, section, severity, message, since) VALUES (?, 'p', 'ingress', 'error', 'm', `+at+`)`, server)
	dbtest.Exec(t, conn, `INSERT INTO templates (id, source, org_id, name, latest_revision, created_at, created_by, updated_at) VALUES ('tpl-1', 'org', ?, 'Blog', 1, `+at+`, ?, `+at+`)`, org, user)
	dbtest.Exec(t, conn, `INSERT INTO template_revisions (template_id, revision, body, created_at, created_by) VALUES ('tpl-1', 1, '{}', `+at+`, ?)`, user)
	dbtest.Exec(t, conn, `INSERT INTO template_instances (id, org_id, instance_key, app_id, server_id, template_id, revision, name, params, secret_names, hosts, backups, request_hash, state, created_at, updated_at) VALUES ('inst-1', ?, 'k', ?, ?, 'tpl-1', 1, 'Blog', '{}', '[]', '[]', '[]', 'h', 'created', `+at+`, `+at+`)`, org, app, server)
	dbtest.Exec(t, conn, `INSERT INTO server_settings (server_id, settings, updated_at) VALUES (?, '{}', `+at+`)`, server)
	dbtest.Exec(t, conn, `INSERT INTO notification_channels (channel_id, organization_id, name, service, url_encrypted, created_at) VALUES ('channel-1', ?, 'Mail', 'smtp', 'sealed', `+at+`)`, org)
	dbtest.Exec(t, conn, `INSERT INTO shared_variables (id, org_id, name, value, is_secret, updated_at, updated_by) VALUES ('var-1', ?, 'HOST', 'a', FALSE, `+at+`, ?)`, org, user)
}

// cloudAlertRules are two rules and an override, as the cloud sends them.
func cloudAlertRules(server string) *command.AlertsSyncRequest {
	threshold := 70.0
	return &command.AlertsSyncRequest{Revision: 4, ServerID: server, Rules: []command.AlertRuleCopy{
		{ID: "cloud-cpu", TargetKind: "server", Metric: "cpu", Threshold: 90, DurationMinutes: 5, Enabled: true},
		{ID: "cloud-down", TargetKind: "server", Metric: "down", DurationMinutes: 5, Enabled: true},
	}, Overrides: []command.AlertOverrideCopy{{RuleID: "cloud-cpu", Threshold: &threshold}}}
}

func alertsOf(t *testing.T, conn *db.DB) *alertrepo.Repo {
	t.Helper()
	r, err := alertrepo.New(conn.Tx, conn.Driver, dbtest.Log, util.GenerateID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func rulesOf(t *testing.T, conn *db.DB, org string) (ids []string) {
	t.Helper()
	rules, err := alertsOf(t, conn).ListRules(t.Context(), org)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	return ids
}

// The cloud's alert rules go on under the owner: a firing alert stays the same
// one, a local UI that never ran had taken none, and no default ones are added.
func TestConversionKeepsAlertRules(t *testing.T) {
	for name, taken := range map[string]bool{"taken by the local UI": true, "never taken": false} {
		conn, _, _ := openConnected(t, "srv-1")
		if taken {
			r := cloudAlertRules("srv-1")
			if err := alertsOf(t, conn).ReplaceRules(t.Context(), "srv-1", r.Rules, r.Overrides); err != nil {
				t.Fatal(err)
			}
			dbtest.Exec(t, conn, `INSERT INTO alert_states (rule_id, server_id, state, since) VALUES ('cloud-cpu', 'srv-1', 'firing', '2026-01-01 00:00:00')`)
		}
		in := conversion("srv-1", &command.SyncVarsRequest{Revision: 1, ServerID: "srv-1", OrgID: "org-cloud"})
		in.AlertRules = cloudAlertRules("srv-1")
		convert(t, conn, in)
		if n, err := alertsOf(t, conn).SeedDefaults(t.Context()); err != nil || n != 0 {
			t.Errorf("%s: default rules for %d organizations, %v", name, n, err)
		}
		if got := rulesOf(t, conn, "org-cloud"); !slices.Equal(got, []string{"cloud-cpu", "cloud-down"}) {
			t.Errorf("%s: rules are %v", name, got)
		}
		if n := countOf(t, conn, "alert_overrides WHERE threshold = 70"); n != 1 {
			t.Errorf("%s: %d overrides", name, n)
		}
		if n := countOf(t, conn, "alert_states WHERE state = 'firing'"); (n == 1) != taken {
			t.Errorf("%s: %d firing alerts", name, n)
		}
		// The owner's from here on: the same disconnect doesn't bring them back.
		if err := alertsOf(t, conn).DeleteRule(t.Context(), "org-cloud", "cloud-down"); err != nil {
			t.Fatal(err)
		}
		convert(t, conn, in)
		if got := rulesOf(t, conn, "org-cloud"); !slices.Equal(got, []string{"cloud-cpu"}) {
			t.Errorf("%s: after a repeat: %v", name, got)
		}
	}

	// A file that can't be read keeps what was taken, one of an earlier
	// connection counts as none, and neither brings default rules.
	for name, tt := range map[string]struct {
		rules *command.AlertsSyncRequest
		want  int
	}{"unreadable": {nil, 2}, "another server's": {cloudAlertRules("srv-0"), 0}, "never sent": {&command.AlertsSyncRequest{}, 0}} {
		conn, _, _ := openConnected(t, "srv-1")
		r := cloudAlertRules("srv-1")
		if err := alertsOf(t, conn).ReplaceRules(t.Context(), "srv-1", r.Rules, r.Overrides); err != nil {
			t.Fatal(err)
		}
		dbtest.Exec(t, conn, `UPDATE organizations SET alert_defaults_seeded = FALSE`)
		in := conversion("srv-1", nil)
		in.AlertRules = tt.rules
		convert(t, conn, in)
		if n, err := alertsOf(t, conn).SeedDefaults(t.Context()); err != nil || n != 0 || countOf(t, conn, "alert_rules") != tt.want {
			t.Errorf("%s: %d rules, seeded %d, %v", name, countOf(t, conn, "alert_rules"), n, err)
		}
	}
}

// The database of a server that was a standalone with an owner and a team, then
// connected, and now leaves without ever having opened its local UI since.
func TestConversionKeepsHistory(t *testing.T) {
	cfg, _ := testStandalone(t)
	conn, o := openStandalone(t, cfg)
	register(t, o)
	old, server, app := dbtest.ID(1), dbtest.ID(2), dbtest.ID(21)
	org := dbtest.QueryString(t, conn, `SELECT organization_id FROM organizations`)
	dbtest.Exec(t, conn, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', '2026-01-01 00:00:00')`, old, org)
	ann := dbtest.QueryString(t, conn, `SELECT user_id FROM users`)
	seedEverybodysHistory(t, conn, old, app, org, ann)
	tables := []string{"apps", "command_runs", "metric_samples", "alert_events", "server_problems",
		"server_settings", "notification_channels", "templates", "template_revisions", "template_instances", "shared_variables"}
	want := dump(t, conn)

	in := conversion(server, &command.SyncVarsRequest{ServerID: server, Revision: 1, ServerName: "box", OrgID: "org-cloud",
		Org: []command.SharedVar{{Name: "HOST", Value: "a"}}})
	in.AlertRules = cloudAlertRules(server)
	convert(t, conn, in)
	owned(t, conn, server)
	got := dump(t, conn)
	// The standalone's rules went when it was connected, and the cloud's go on.
	if rules := rulesOf(t, conn, "org-cloud"); !slices.Equal(rules, []string{"cloud-cpu", "cloud-down"}) {
		t.Errorf("rules are %v", rules)
	}
	for _, table := range tables {
		var moved []string
		for _, row := range want[table] {
			moved = append(moved, strings.NewReplacer(old, server, org, "org-cloud").Replace(row))
		}
		if len(moved) != 1 || !slices.Equal(got[table], moved) {
			t.Errorf("%s is\n%v\nwant\n%v", table, got[table], moved)
		}
	}

	// What goes with an account. History may not join them.
	gone := []string{"access_tokens", "oauth_codes", "oauth_grants", "organization_users", "secret_requests", "user_connected_accounts", "user_credentials"}
	rows, err := conn.SQL.Query(`SELECT DISTINCT m.name FROM sqlite_master m, pragma_foreign_key_list(m.name) f WHERE m.type = 'table' AND f."table" = 'users' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var with []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		with = append(with, table)
	}
	if err := rows.Err(); err != nil || !slices.Equal(with, gone) {
		t.Errorf("rows of %v go with an account, want %v: a conversion deletes every other account (%v)", with, gone, err)
	}
}

// sent is what the standalone's first vars.sync would hold.
func sent(t *testing.T, conn *db.DB, serverID string) command.SyncVarsRequest {
	t.Helper()
	repo, err := sharedvar.New(conn.Tx, conn.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	d := &varsDispatcher{}
	if err := sharedvars.New(&sharedvars.Deps{Repo: repo, Dispatcher: d, Log: dbtest.Log}).Sync(t.Context(), serverID); err != nil {
		t.Fatal(err)
	}
	return d.syncs()[0].Payload.(command.SyncVarsRequest)
}

// The apps' variables read the same before and after, so none is stale.
func TestConversionKeepsRenderedVariables(t *testing.T) {
	for name, revision := range map[string]int64{"a new database": 0, "an older set in the database": 3, "a former standalone's higher revision": 40} {
		t.Run(name, func(t *testing.T) {
			conn, _, _ := openConnected(t, "srv-1")
			if revision > 0 {
				dbtest.Exec(t, conn, `UPDATE servers SET vars_revision = ?`, revision)
				dbtest.Exec(t, conn, `INSERT INTO shared_variables (id, org_id, name, value, is_secret, updated_at) SELECT 'var-1', organization_id, 'OLD', 'x', FALSE, '2026-01-01 00:00:00' FROM organizations`)
			}
			dbtest.Exec(t, conn, `INSERT INTO server_capabilities (server_id, name, value, updated_at) VALUES ('srv-1', 'public_key', 'older', '2026-01-01 00:00:00')`)
			in := command.SyncVarsRequest{Revision: 7, ServerID: "srv-1", ServerName: "My box", OrgID: "org-cloud",
				Org:    []command.SharedVar{{Name: "HOST", Value: "a"}, {Name: "PASS", IsSecret: true, Ciphertext: "ciphertext-1"}},
				Server: []command.SharedVar{{Name: "HOST", Value: "b"}, {Name: "TOKEN", IsSecret: true}}}
			agent := vars.NewStore(filepath.Join(t.TempDir(), "vars"))
			if ok, err := agent.Apply(in); err != nil || !ok {
				t.Fatal(ok, err)
			}
			convert(t, conn, conversion("srv-1", &in))
			owned(t, conn, "srv-1")

			got := sent(t, conn, "srv-1")
			want := in
			want.Revision = max(in.Revision, revision) // never lower, or the agent's file counts as the newer one
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the first sync sends\n%+v\nwant\n%+v", got, want)
			}
			if ok, err := agent.Apply(got); err != nil || !ok {
				t.Errorf("the agent takes it: %v, %v", ok, err)
			}
			read := func(s command.SyncVarsRequest) any {
				return []any{vars.Resolve(s, nil, func(c string) (string, error) { return "plain " + c, nil }), vars.ServerBuiltins(s, "/data", "UTC")}
			}
			if before, after := read(in), read(agent.Current()); !reflect.DeepEqual(before, after) {
				t.Errorf("rendered\n%+v\nbefore\n%+v", after, before)
			}
			servers, err := serverrepo.New(conn.Tx, conn.Driver, dbtest.Log)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := sharedvar.New(conn.Tx, conn.Driver, dbtest.Log)
			if err != nil {
				t.Fatal(err)
			}
			if sharedvars.New(&sharedvars.Deps{Repo: repo, Servers: servers, Log: dbtest.Log}).KeyObserved(t.Context(), "srv-1", map[string]string{"public_key": leaverKey}) {
				t.Error("the secrets were deleted as ones for another key")
			}
		})
	}
}

// Nothing is known to have changed, so nothing is changed.
func TestConversionWithoutSnapshot(t *testing.T) {
	testWithoutVariables(t, nil)
}

// What the cloud sent before the server was connected again is not its.
func TestConversionIgnoresAnotherServersSnapshot(t *testing.T) {
	testWithoutVariables(t, &command.SyncVarsRequest{Revision: 9, ServerID: "srv-2", ServerName: "theirs", OrgID: "org-2",
		Org: []command.SharedVar{{Name: "HOST", Value: "theirs"}}})
}

func testWithoutVariables(t *testing.T, snapshot *command.SyncVarsRequest) {
	t.Helper()
	conn, _, _ := openConnected(t, "srv-1")
	org := dbtest.QueryString(t, conn, `SELECT organization_id FROM organizations`)
	dbtest.Exec(t, conn, `UPDATE servers SET name = 'box', vars_revision = 2`)
	dbtest.Exec(t, conn, `INSERT INTO shared_variables (id, org_id, name, value, is_secret, updated_at) VALUES ('var-1', ?, 'HOST', 'ours', FALSE, '2026-01-01 00:00:00')`, org)
	want := sent(t, conn, "srv-1")
	convert(t, conn, conversion("srv-1", snapshot))
	owned(t, conn, "srv-1")
	if got := sent(t, conn, "srv-1"); got.OrgID != org || !reflect.DeepEqual(got, want) {
		t.Errorf("variables\n%+v\nwant\n%+v", got, want)
	}
}

func TestConversionOfAnEmptyDatabase(t *testing.T) {
	_, path := testConsole(t, "srv-1")
	conn, err := localdb.Open(t.Context(), path, localdb.Options{Log: dbtest.Log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Shutdown() })
	convert(t, conn, conversion("srv-1", &command.SyncVarsRequest{Revision: 1, ServerID: "srv-1", ServerName: "box", OrgID: "org-cloud"}))
	if _, org := owned(t, conn, "srv-1"); org != "org-cloud" {
		t.Errorf("organization %s", org)
	}
	if got := dbtest.QueryString(t, conn, `SELECT name FROM servers`); got != "box" {
		t.Errorf("the server is called %q", got)
	}
}

func TestConversionDeletesOtherAccounts(t *testing.T) {
	conn, _, user := openConnected(t, "srv-1")
	org := dbtest.QueryString(t, conn, `SELECT organization_id FROM organizations`)
	users := usersOf(t, conn)
	// One has the address that the owner takes now.
	for _, mail := range []string{leaverMail, "ann@example.com"} {
		if _, err := users.CreateMemberUser(t.Context(), org, "Member", mail, "password-of-before"); err != nil {
			t.Fatal(err)
		}
	}
	// This one has an organization of its own, and signs in with a provider.
	if _, err := users.CreateUser(t.Context(), dto.UserDTO{Name: "Bob", Provider: "google", AccountID: "1"}); err != nil {
		t.Fatal(err)
	}
	convert(t, conn, conversion("srv-1", nil))
	if got, _ := owned(t, conn, "srv-1"); got != user {
		t.Errorf("the owner is %s, want %s", got, user)
	}
	for _, mail := range []string{leaverMail, "ann@example.com"} {
		if _, err := users.VerifyLocalCredentials(t.Context(), mail, "password-of-before"); !errors.Is(err, model.ErrInvalidCredentials) {
			t.Errorf("%s with the password of before: %v", mail, err)
		}
	}
}

// Whatever fails, and be it the last step: the server is connected as before,
// and the next try starts from there.
func TestFailedConversionChangesNothing(t *testing.T) {
	conn, _, _ := openConnected(t, "srv-1")
	org := dbtest.QueryString(t, conn, `SELECT organization_id FROM organizations`)
	seedEverybodysHistory(t, conn, "srv-1", dbtest.ID(21), org, "somebody")
	dbtest.Exec(t, conn, `INSERT INTO access_tokens (id, user_id, kind, token_hash, scope) SELECT 't1', user_id, 'session', 'h1', 'full' FROM users`)
	good := conversion("srv-1", &command.SyncVarsRequest{Revision: 3, ServerID: "srv-1", ServerName: "other", OrgID: "org-cloud",
		Org: []command.SharedVar{{Name: "HOST", Value: "b"}}})
	want := dump(t, conn)
	for name, spoil := range map[string]func(*Conversion){
		"no id":           func(c *Conversion) { c.ID = "" },
		"no server":       func(c *Conversion) { c.ServerID = "" },
		"no address":      func(c *Conversion) { c.Email = " " },
		"no hash":         func(c *Conversion) { c.PasswordHash = "" },
		"no hash of ours": func(c *Conversion) { c.PasswordHash = leaverPass },
		"a cut hash":      func(c *Conversion) { c.PasswordHash = leaverHash()[:len(leaverHash())-10] },
		"no public key":   func(c *Conversion) { c.PublicKey = "" },
		"a broken snapshot": func(c *Conversion) {
			c.Snapshot = &command.SyncVarsRequest{ServerID: "srv-1", Org: []command.SharedVar{{Name: "no such"}}}
		},
		"a negative revision": func(c *Conversion) {
			c.Snapshot = &command.SyncVarsRequest{ServerID: "srv-1", Revision: -1}
		},
	} {
		in := good
		spoil(&in)
		err := ConvertDatabase(t.Context(), conn, in)
		if err == nil {
			t.Fatalf("%s: converted", name)
		}
		if strings.Contains(err.Error(), leaverHash()[:40]) || strings.Contains(err.Error(), leaverPass) {
			t.Errorf("%s: the error has the secret in it", name)
		}
		sameRows(t, name, dump(t, conn), want)
	}
	dbtest.Exec(t, conn, `CREATE TRIGGER no BEFORE INSERT ON installation BEGIN SELECT RAISE(ABORT, 'no'); END`)
	if err := ConvertDatabase(t.Context(), conn, good); err == nil {
		t.Fatal("converted without writing its id down")
	}
	sameRows(t, "the last step", dump(t, conn), want)
	dbtest.Exec(t, conn, `DROP TRIGGER no`)
	convert(t, conn, good)
	owned(t, conn, "srv-1")
}

func TestPrepareConnected(t *testing.T) {
	_, path := testConsole(t, "srv-1")
	conn, err := localdb.Open(t.Context(), path, localdb.Options{Log: dbtest.Log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Shutdown() })
	var want map[string][]string
	for range 2 { // the second time changes nothing
		if err := PrepareConnected(t.Context(), conn, "srv-1"); err != nil {
			t.Fatal(err)
		}
		if want == nil {
			want = dump(t, conn)
		}
		sameRows(t, "again", dump(t, conn), want)
	}
	if got := dbtest.QueryString(t, conn, `SELECT a.provider || ' ' || a.external_id || ' ' || s.server_id FROM user_connected_accounts a
		JOIN organization_users m ON m.user_id = a.user_id JOIN servers s ON s.organization_id = m.organization_id`); got != consoleProvider+" srv-1 srv-1" {
		t.Errorf("account and server %q", got)
	}
	if err := PrepareConnected(t.Context(), conn, ""); err == nil {
		t.Error("prepared without a server id")
	}
}
