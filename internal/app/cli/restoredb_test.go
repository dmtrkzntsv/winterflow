package cli

import (
	"bytes"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/vars"
	"winterflow/pkg/cert"
	"winterflow/pkg/crypto"
)

// answering has restore-database read answer, as typed on a terminal.
func answering(t *testing.T, answer string, terminal bool) {
	t.Helper()
	old := askOn
	t.Cleanup(func() { askOn = old })
	askOn = func() (io.Reader, bool) { return strings.NewReader(answer), terminal }
}

// restoreDB runs restore-database and answers its exit code and both outputs.
func restoreDB(p Program, args ...string) (code int, stdout, stderr string) {
	var out, errs bytes.Buffer
	code = Main(p, append([]string{"restore-database"}, args...), &out, &errs)
	return code, out.String(), errs.String()
}

// execDB changes the database at path, which nobody has open.
func execDB(t *testing.T, path string, queries ...string) {
	t.Helper()
	d, err := db.Open(dbtest.Log, sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range queries {
		dbtest.Exec(t, d, q)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

// standaloneWithCopies is a stopped standalone in dir, whose owner is
// ann@example.com. Each database says what it is in its organizations' name.
func standaloneWithCopies(t *testing.T) (dir, path string) {
	t.Helper()
	cleanEnv(t)
	t.Chdir(t.TempDir())
	dir = t.TempDir()
	path = dir + "/wf.sqlite"
	write(t, systemEnvFile, serverSettings(dir))
	if err := os.MkdirAll(dir+"/data", 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cert.EnsureAgentIdentity(dir+"/certs", dbtest.ID(11)); err != nil {
		t.Fatal(err)
	}
	mark(t, dir, serverstate.Owned)
	for _, file := range []string{path, path + ".copy-1", path + ".copy-2"} {
		addOwner(t, file)
		execDB(t, file, `UPDATE organizations SET name = '`+filepath.Ext(file)+`'`)
	}
	return dir, path
}

// isFrom reports which of standaloneWithCopies' databases is at path now.
func isFrom(t *testing.T, path string) string {
	t.Helper()
	conn, done, err := sqlite.OpenReadOnly(t.Context(), sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var name string
	if err := conn.QueryRow(`SELECT max(name) FROM organizations`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// kept is files without the locks, which a refused run may make.
func kept(t *testing.T, dirs ...string) map[string]string {
	all := files(t, dirs...)
	maps.DeleteFunc(all, func(path, _ string) bool { return strings.HasSuffix(path, ".lock") })
	return all
}

func TestRestoreDatabaseAsksAndRestores(t *testing.T) {
	dir, path := standaloneWithCopies(t)
	at := time.Date(2026, 12, 30, 3, 4, 0, 0, time.Local)
	if err := os.Chtimes(path+".copy-1", at, at); err != nil {
		t.Fatal(err)
	}
	write(t, path, "not a database")
	before := kept(t, dir, filepath.Dir(systemEnvFile))

	for name, tt := range map[string]struct {
		answer   string
		terminal bool
		want     string
	}{
		"no":          {"n\n", true, "Nothing was changed."},
		"just Enter":  {"\n", true, "Nothing was changed."},
		"the end":     {"", true, "Nothing was changed."},
		"no terminal": {"y\n", false, "--yes"},
	} {
		answering(t, tt.answer, tt.terminal)
		if code, stdout, stderr := restoreDB(Winterflow); code != 1 || !strings.Contains(stderr, tt.want) {
			t.Errorf("%s: exit code %d: %s%s", name, code, stdout, stderr)
		}
		if after := kept(t, dir, filepath.Dir(systemEnvFile)); !maps.Equal(before, after) {
			t.Errorf("%s: changed", name)
		}
	}

	answering(t, "y\n", true)
	code, stdout, stderr := restoreDB(Winterflow)
	if code != 0 || stderr != "" {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}
	for _, want := range []string{path + ".copy-1", "2026-12-30 03:04", "ann@example.com", "[y/N]", path + ".replaced-<time>", "password", "sudo systemctl start winterflow"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the output lacks %q:\n%s", want, stdout)
		}
	}
	if got := isFrom(t, path); got != ".copy-1" {
		t.Errorf("the database is from %q", got)
	}
	aside, _ := filepath.Glob(path + ".replaced-*")
	if len(aside) != 1 {
		t.Fatalf("set aside: %v", aside)
	}
	if raw, _ := os.ReadFile(aside[0]); string(raw) != "not a database" {
		t.Errorf("set aside: %q", raw)
	}
	if _, yes, _ := serverstate.Running(dir + "/data"); yes {
		t.Error("it can't be started afterwards")
	}
}

// It reads from nobody with --yes, and takes an older copy when the newest is
// no good, which it says.
func TestRestoreDatabaseTakesAnOlderCopy(t *testing.T) {
	_, path := standaloneWithCopies(t)
	write(t, path+".copy-1", "not a database")
	answering(t, "", false)
	code, stdout, stderr := restoreDB(Winterflow, "--yes", "--env-file", systemEnvFile)
	if code != 0 || !strings.Contains(stdout, path+".copy-1: ") || strings.Contains(stdout, "[y/N]") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if got := isFrom(t, path); got != ".copy-2" {
		t.Errorf("the database is from %q", got)
	}
}

func TestRestoreDatabaseNeedsTheServiceStopped(t *testing.T) {
	dir, path := standaloneWithCopies(t)
	stop := running(t, dir+"/data")
	before := kept(t, dir)
	code, stdout, stderr := restoreDB(Winterflow, "--yes")
	if code != 1 || !strings.Contains(stderr, "Winterflow is running on this server") || !strings.Contains(stderr, "sudo systemctl stop winterflow") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if after := kept(t, dir); !maps.Equal(before, after) {
		t.Error("changed while it runs")
	}
	stop()
	held := false
	answering(t, "", true)
	askOn = func() (io.Reader, bool) {
		_, held, _ = serverstate.Running(dir + "/data")
		return strings.NewReader("y\n"), true
	}
	if code, stdout, stderr := restoreDB(Winterflow); code != 0 || !held || isFrom(t, path) != ".copy-1" {
		t.Errorf("stopped: exit code %d, kept from starting: %v: %s%s", code, held, stdout, stderr)
	}
}

func TestRestoreDatabaseRefusesACopyWithoutAccount(t *testing.T) {
	dir, path := standaloneWithCopies(t)
	// Its only account is the local UI's, from when it was connected.
	execDB(t, path+".copy-1", `DELETE FROM user_credentials`, `DELETE FROM user_connected_accounts`,
		`INSERT INTO user_connected_accounts (provider, external_id, user_id) SELECT 'recovery-key', 'x', user_id FROM users LIMIT 1`)
	execDB(t, path+".copy-2", `DELETE FROM user_credentials`, `DELETE FROM user_connected_accounts`, `DELETE FROM users`)
	before := kept(t, dir)
	code, stdout, stderr := restoreDB(Winterflow, "--yes")
	if code != 1 || strings.Count(stderr, "account") < 2 || !strings.Contains(stderr, ".copy-1") || !strings.Contains(stderr, ".copy-2") || !strings.Contains(stderr, "nothing was changed") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if after := kept(t, dir); !maps.Equal(before, after) {
		t.Error("changed")
	}
}

func TestRestoreDatabaseRefuses(t *testing.T) {
	remove := func(t *testing.T, paths ...string) {
		for _, p := range paths {
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tt := range map[string]struct {
		program Program
		setup   func(t *testing.T, dir, path string)
		want    string
	}{
		"another server's copies": {want: "another server", setup: func(t *testing.T, _, path string) {
			for _, c := range []string{".copy-1", ".copy-2"} {
				execDB(t, path+c, `UPDATE servers SET server_id = '`+dbtest.ID(12)+`'`)
			}
		}},
		"another server's copies, the certificate lost": {want: "another server", setup: func(t *testing.T, dir, path string) {
			remove(t, dir+"/certs/agent.crt")
			if err := serverstate.WriteMark(dir+"/certs", serverstate.Mark{ServerID: dbtest.ID(12), State: serverstate.Owned}); err != nil {
				t.Fatal(err)
			}
		}},
		"no copies": {want: "There is no copy of", setup: func(t *testing.T, _, path string) { remove(t, path+".copy-1", path+".copy-2") }},
		"no sound copy": {want: "nothing was changed", setup: func(t *testing.T, _, path string) {
			write(t, path+".copy-1", "x")
			write(t, path+".copy-2", "x")
		}},
		"connected by its settings": {want: "connected to Winterflow cloud", setup: func(t *testing.T, dir, _ string) {
			write(t, systemEnvFile, serverSettings(dir)+"CLOUD_CONNECTED=true\n")
		}},
		"connected by hub.json": {want: "connected to Winterflow cloud", setup: func(t *testing.T, dir, _ string) { write(t, dir+"/data/hub.json", "{}") }},
		"the agent's file": {want: "connected to Winterflow cloud", setup: func(t *testing.T, dir, _ string) {
			write(t, agentEnvFile, serverSettings(dir))
			remove(t, systemEnvFile)
		}},
		"winterflow-agent": {program: Agent, want: "connected to Winterflow cloud", setup: func(*testing.T, string, string) {}},
		"Postgres": {want: "Postgres", setup: func(t *testing.T, dir, _ string) {
			write(t, systemEnvFile, serverSettings(dir)+"DATABASE_URL=postgres://u:se$cret@127.0.0.1:1/x\n")
		}},
		"no database named, its folder unknown": {want: "doesn't set DATABASE_URL", setup: func(t *testing.T, dir, _ string) {
			write(t, systemEnvFile, strings.ReplaceAll(serverSettings(dir), "DATABASE_URL=", "#"))
			remove(t, serviceDir)
		}},
		"no data folder":        {want: "is not there", setup: func(t *testing.T, dir, _ string) { remove(t, dir+"/data") }},
		"no certificate folder": {want: "is not there", setup: func(t *testing.T, dir, _ string) { remove(t, dir+"/certs") }},
		"no settings":           {want: "--env-file", setup: func(t *testing.T, _, _ string) { remove(t, systemEnvFile) }},
	} {
		t.Run(name, func(t *testing.T) {
			dir, path := standaloneWithCopies(t)
			tt.setup(t, dir, path)
			before := kept(t, dir, filepath.Dir(systemEnvFile))
			if tt.program == (Program{}) {
				tt.program = Winterflow
			}
			code, stdout, stderr := restoreDB(tt.program, "--yes")
			if code != 1 || !strings.Contains(stderr, tt.want) || strings.Contains(stderr, "cret") {
				t.Errorf("exit code %d: %s%s\nwant %q", code, stdout, stderr, tt.want)
			}
			if after := kept(t, dir, filepath.Dir(systemEnvFile)); !maps.Equal(before, after) {
				t.Error("changed")
			}
		})
	}
	t.Run("words and flags it doesn't know", func(t *testing.T) {
		for _, args := range [][]string{{"now"}, {"--force"}} {
			if code, _, stderr := restoreDB(Winterflow, args...); code != 2 || !strings.Contains(stderr, "restore-database") {
				t.Errorf("%v: exit code %d: %s", args, code, stderr)
			}
		}
	})
}

// Without DATABASE_URL the database is in the folder the service works in.
func TestRestoreDatabaseInTheServicesFolder(t *testing.T) {
	dir, path := standaloneWithCopies(t)
	write(t, systemEnvFile, strings.ReplaceAll(serverSettings(dir), "DATABASE_URL=", "#"))
	if err := os.Rename(path+".copy-1", serviceDir+"/winterflow.sqlite.copy-1"); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := restoreDB(Winterflow, "--yes"); code != 0 {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}
	if got := isFrom(t, serviceDir+"/winterflow.sqlite"); got != ".copy-1" {
		t.Errorf("the database is from %q", got)
	}
	if got := isFrom(t, path); got != ".sqlite" {
		t.Errorf("the other one is from %q", got)
	}
}

// A process that ends between two renames leaves no database for a moment. With
// the mark of a first account that was only begun, the next start would say
// that it was lost.
func TestRestoreMarksTheServerAsOwned(t *testing.T) {
	for name, content := range map[string]string{"claiming": "", "none": "-", "not readable": "x"} {
		t.Run(name, func(t *testing.T) {
			dir, _ := standaloneWithCopies(t)
			mark(t, dir, serverstate.Claiming)
			file := filepath.Join(dir, "certs", serverstate.MarkFile)
			if content == "-" {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			} else if content != "" {
				write(t, file, content)
			}
			if code, stdout, stderr := restoreDB(Winterflow, "--yes"); code != 0 {
				t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
			}
			if m, err := serverstate.ReadMark(dir + "/certs"); err != nil || m == nil || *m != (serverstate.Mark{ServerID: dbtest.ID(11), State: serverstate.Owned}) {
				t.Errorf("mark %+v, %v", m, err)
			}
		})
	}
}

// Nobody gets in again with what was ended or used after the copy was made.
func TestRestoredCopyHasNoGrantsOrPendingSignIns(t *testing.T) {
	_, path := standaloneWithCopies(t)
	user := `(SELECT user_id FROM user_credentials)`
	execDB(t, path+".copy-1",
		`INSERT INTO access_tokens (id, user_id, kind, token_hash, scope) SELECT 's', user_id, 'session', 'h1', 'full' FROM user_credentials`,
		`INSERT INTO access_tokens (id, user_id, kind, token_hash, scope) SELECT 'p', user_id, 'pat', 'h2', 'full' FROM user_credentials`,
		`INSERT INTO oauth_clients (id, name, redirect_uris) VALUES ('c', 'c', '[]')`,
		`INSERT INTO oauth_grants (id, user_id, client_id, refresh_token_hash, expires_at) VALUES ('g', `+user+`, 'c', 'h', '2099-01-01 00:00:00')`,
		`INSERT INTO oauth_codes (code_hash, client_id, user_id, redirect_uri, code_challenge, resource, expires_at) VALUES ('o', 'c', `+user+`, 'r', 'x', 'r', '2099-01-01 00:00:00')`,
		`INSERT INTO oauth_login_states (state_hash, provider, nonce, intent, expires_at) VALUES ('l', 'google', 'n', 'login', '2099-01-01 00:00:00')`,
	)
	if code, stdout, stderr := restoreDB(Winterflow, "--yes"); code != 0 {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}
	for _, table := range []string{"access_tokens", "oauth_grants", "oauth_codes", "oauth_login_states"} {
		if n := recorded(t, path, table); recorded(t, path+".copy-1", table) == 0 || n != 0 {
			t.Errorf("%d %s", n, table)
		}
	}
	if recorded(t, path, "user_credentials") != 1 {
		t.Error("the account is gone")
	}
}

// The whole way: a standalone that lost its database starts with the copy and
// the variables its agent has, which the copy is older than.
func TestRestoredStandaloneTakesTheAgentsVariables(t *testing.T) {
	e := newServeEnv(t, nil)
	certs := filepath.Join(e.dir, "certs")
	if _, _, err := cert.EnsureAgentIdentity(certs, dbtest.ID(11)); err != nil {
		t.Fatal(err)
	}
	mark(t, e.dir, serverstate.Owned)
	addOwner(t, e.database()+".copy-1")
	key, err := crypto.PublicKeyPointFromKeyPath(filepath.Join(certs, "agent.key"))
	if err != nil {
		t.Fatal(err)
	}
	ct, err := crypto.Encrypt(key, "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	store := vars.NewStore(filepath.Join(e.dir, "data", "vars"))
	in := command.SyncVarsRequest{Revision: 7, ServerID: dbtest.ID(11), ServerName: "a name from before",
		Org:    []command.SharedVar{{Name: "HOST", Value: "new"}},
		Server: []command.SharedVar{{Name: "PASS", IsSecret: true, Ciphertext: ct}}}
	if ok, err := store.Apply(in); err != nil || !ok {
		t.Fatal(ok, err)
	}
	write(t, systemEnvFile, strings.ReplaceAll(serverSettings(e.dir), "wf.sqlite", filepath.Base(e.database())))
	if code, stdout, stderr := restoreDB(Winterflow, "--yes"); code != 0 {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}

	var got command.SyncVarsRequest
	if code := e.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		got, _, _ = store.ReadFile()
		return got.ServerName != in.ServerName // the sync went through
	}); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if got.Revision < in.Revision || !reflect.DeepEqual(got.Org, in.Org) || !reflect.DeepEqual(got.Server, in.Server) {
		t.Errorf("the agent was sent %+v", got)
	}
	if plain, err := crypto.DecryptWithPrivateKey(filepath.Join(certs, "agent.key"), got.Server[0].Ciphertext); err != nil || plain != "hunter2" {
		t.Errorf("the secret: %q, %v", plain, err)
	}
}

func TestRestoreDatabaseNeedsRoot(t *testing.T) {
	dir, _ := standaloneWithCopies(t)
	readOnly(t, dir+"/data")
	code, _, stderr := restoreDB(Winterflow, "--yes")
	if code != 1 || !strings.Contains(stderr, "sudo /usr/local/bin/winterflow restore-database --yes") {
		t.Errorf("exit code %d: %s", code, stderr)
	}
}

// Who runs it again and again, because something else is wrong, keeps the only
// file with what came after the copy, and is told what lies there.
func TestRestoreNeverDeletesWhatWasThere(t *testing.T) {
	_, path := standaloneWithCopies(t)
	for i := range 4 {
		code, stdout, stderr := restoreDB(Winterflow, "--yes")
		if code != 0 {
			t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
		}
		aside, _ := filepath.Glob(path + ".replaced-*")
		if len(aside) != i+1 || isFrom(t, aside[0]) != ".sqlite" {
			t.Fatalf("after %d: %v", i+1, aside)
		}
		for _, file := range aside[:i] {
			if !strings.Contains(stdout, file+" (") {
				t.Errorf("the output lacks %s:\n%s", file, stdout)
			}
		}
		if !strings.Contains(stdout, " MB") || strings.Contains(stdout, "together") != (i > 0) {
			t.Errorf("run %d doesn't say how much room they take:\n%s", i+1, stdout)
		}
	}
}

// Once it was decided it can't be taken back: the next run only finishes it.
func TestRestoreThatWasDecided(t *testing.T) {
	_, path := standaloneWithCopies(t)
	write(t, path+"-wal", "x")
	// Something is in the way of what is renamed first.
	inTheWay := path + ".setting-aside"
	write(t, inTheWay+"/x", "x")
	code, stdout, stderr := restoreDB(Winterflow, "--yes")
	if code != 1 || !strings.Contains(stderr, "running this again, finishes it") || isFrom(t, path+".restore-by-hand") != ".copy-1" {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}
	for _, file := range []string{inTheWay, path + ".copy-1", path + ".copy-2"} {
		if err := os.RemoveAll(file); err != nil {
			t.Fatal(err)
		}
	}
	answering(t, "n\n", true)
	code, stdout, stderr = restoreDB(Winterflow)
	if code != 0 || strings.Contains(stdout, "[y/N]") || !strings.Contains(stdout, "earlier") || !strings.Contains(stdout, "systemctl start") || isFrom(t, path) != ".copy-1" {
		t.Errorf("again: exit code %d: %s%s", code, stdout, stderr)
	}
}

// Jobs of the day of the copy would change the apps with what was true then.
func TestRestoreStopsRollouts(t *testing.T) {
	_, path := standaloneWithCopies(t)
	var insert []string
	for _, state := range []string{"queued", "running", "done"} {
		insert = append(insert, `INSERT INTO rollouts (id, org_id, kind, scope, scope_key, state, current_app_id, lease_owner, lease_until, created_at)
			SELECT '`+state+`', max(organization_id), 'template_upgrade', '{}', '`+state+`', '`+state+`', 'a', 'w', '2099-01-01 00:00:00', '2026-12-01 00:00:00' FROM organizations`)
	}
	execDB(t, path+".copy-1", insert...)
	code, stdout, stderr := restoreDB(Winterflow, "--yes")
	if code != 0 || !strings.Contains(stdout, "upgrade") {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}
	d, err := db.Open(dbtest.Log, sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Shutdown()
	if got := dbtest.QueryString(t, d, `SELECT group_concat(id || ' ' || state, ', ') FROM (SELECT * FROM rollouts ORDER BY id)`); got != "done done, queued stopped, running stopped" {
		t.Errorf("rollouts: %s", got)
	}
	if got := dbtest.QueryString(t, d, `SELECT lease_owner || current_app_id || (finished_at IS NULL) FROM rollouts WHERE id = 'running'`); got != "0" {
		t.Errorf("the stopped one: %s", got)
	}
}

// A killed service leaves a -wal. Who deletes only the database that was set
// aside must not get that -wal into the next one.
func TestRestoreAfterOnlyTheDatabaseWasDeleted(t *testing.T) {
	_, path := standaloneWithCopies(t)
	d, err := db.Open(dbtest.Log, sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, d, `UPDATE organizations SET name = 'killed'`)
	killed := map[string][]byte{}
	for _, side := range []string{"", "-wal"} {
		if killed[side], err = os.ReadFile(path + side); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	for side, raw := range killed {
		write(t, path+side, string(raw))
	}
	restored := func() string {
		code, stdout, stderr := restoreDB(Winterflow, "--yes")
		if code != 0 {
			t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
		}
		return stdout
	}
	if out := restored(); !strings.Contains(out, path+".replaced-<time>-wal (") {
		t.Errorf("the -wal is not listed:\n%s", out)
	}
	wal, _ := filepath.Glob(path + ".replaced-*-wal")
	if len(wal) != 1 {
		t.Fatalf("set aside: %v", wal)
	}
	first := strings.TrimSuffix(wal[0], "-wal")
	if got := isFrom(t, first); got != "killed" {
		t.Errorf("the first one reads %q", got)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	execDB(t, path, `UPDATE organizations SET name = 'second'`)
	if out := restored(); !strings.Contains(out, wal[0]+" (") {
		t.Errorf("the leftover is not listed:\n%s", out)
	}
	all, _ := filepath.Glob(path + ".replaced-*[0-9]")
	if len(all) != 1 || all[0] == first || isFrom(t, all[0]) != "second" {
		t.Errorf("set aside: %v", all)
	}
}
