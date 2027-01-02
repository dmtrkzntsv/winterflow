package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/migrate"
	"winterflow/internal/infra/db/sqlite"
)

// withCopies is a database whose rows are "now", with copies "new" and "old".
func withCopies(t testing.TB, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "winterflow.sqlite")
	populated(t, path, "now")
	populated(t, path+".copy-1", "new")
	populated(t, path+".copy-2", "old")
	return path
}

func truncate(t testing.TB, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	ok(t, err)
	ok(t, os.Truncate(path, fi.Size()/2))
}

func TestDamagedIsRestoredFromNewestSoundCopy(t *testing.T) {
	empty := func(t testing.TB, p string) { ok(t, os.Truncate(p, 0)) }
	for name, c := range map[string]struct {
		spoil func(t testing.TB, path string)
		want  string
	}{
		"no length":      {empty, "new"},
		"truncated":      {truncate, "new"},
		"flipped page":   {flipPage, "new"},
		"not a database": {func(t testing.TB, p string) { ok(t, os.WriteFile(p, []byte(strings.Repeat("no", 4096)), 0o600)) }, "new"},
		"without tables": {func(t testing.TB, p string) {
			ok(t, os.Remove(p))
			c, err := sqlite.Open(context.Background(), sqlite.Scheme+p)
			ok(t, err)
			ok(t, c.Close())
		}, "new"},
		"missing":              {func(t testing.TB, p string) { ok(t, os.Remove(p)) }, "new"},
		"newest copy damaged":  {func(t testing.TB, p string) { truncate(t, p); flipPage(t, p+".copy-1") }, "old"},
		"newest copy is empty": {func(t testing.TB, p string) { truncate(t, p); empty(t, p+".copy-1") }, "old"},
	} {
		t.Run(name, func(t *testing.T) {
			path := withCopies(t, t.TempDir())
			c.spoil(t, path)
			openedWith(t, path, connected(""), c.want)
			wantBroken := 1
			if name == "missing" {
				wantBroken = 0
			}
			if m := matching(t, path+".broken-*"); len(m) != wantBroken {
				t.Errorf("set aside: %v", m)
			}
			noFile(t, path+".restore")
			// Once per process: a disk that spoils every file doesn't end in a loop.
			truncate(t, path)
			if _, err := Open(context.Background(), path, connected("")); !sqlite.Corrupt(err) {
				t.Errorf("second damage: %v", err)
			}
		})
	}
}

func TestWithoutGoodCopyItStartsEmpty(t *testing.T) {
	path := withCopies(t, t.TempDir())
	for _, p := range []string{path, path + ".copy-1", path + ".copy-2"} {
		truncate(t, p)
	}
	need := connected("")
	need.NeedAccount = true
	if _, err := Open(context.Background(), path, need); !sqlite.Corrupt(err) {
		t.Fatalf("where an account is needed: %v", err)
	}
	conn := mustOpen(t, path, connected(""))
	if n := query(t, conn.SQL, `SELECT count(*) FROM users`); n != 0 {
		t.Errorf("%d users", n)
	}
	ok(t, conn.Shutdown())
	ok(t, mustOpen(t, path, connected("")).Shutdown()) // the bad copies don't matter now
	if m := matching(t, path+".broken-*"); len(m) != 1 {
		t.Errorf("set aside: %v", m)
	}
}

func TestRestoreEveryCrashPoint(t *testing.T) {
	dir := t.TempDir()
	path := withCopies(t, dir)
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "now") })
	flipPage(t, path+".copy-2") // never the one that is taken
	ok(t, os.Truncate(path, 5000))
	ok(t, os.Truncate(path+"-wal", 100)) // or it would make up for it
	names, states := crashPoints(t, dir, func() { openedWith(t, path, connected(""), "new") })
	for i, files := range states {
		t.Run(fmt.Sprintf("%d %s", i, names[i]), func(t *testing.T) {
			dir := t.TempDir()
			plant(t, dir, files)
			path := filepath.Join(dir, "winterflow.sqlite")
			openedWith(t, path, connected(""), "new")
			if m := matching(t, path+".broken-*[0-9]"); len(m) != 1 {
				t.Errorf("set aside: %v", m)
			}
			noFile(t, path+".restore")
			if m := matching(t, filepath.Join(dir, ".*")); len(m) > 0 {
				t.Errorf("left: %v", m)
			}
		})
	}
}

func TestRestoredCopyHasNoTokens(t *testing.T) {
	path := withCopies(t, t.TempDir())
	cleaned := false
	info, err := Restore(context.Background(), path, nil, func(c *sql.DB) error {
		cleaned = true
		_, err := c.Exec(`DELETE FROM user_connected_accounts`)
		return err
	})
	ok(t, err)
	if !cleaned || info.Path != path+".copy-1" {
		t.Errorf("cleaned %v, from %s", cleaned, info.Path)
	}
	conn := mustOpen(t, path, Options{Log: dbtest.Log})
	for _, table := range []string{"access_tokens", "user_connected_accounts"} {
		if n := query(t, conn.SQL, `SELECT count(*) FROM `+table); n != 0 {
			t.Errorf("%d rows in %s", n, table)
		}
	}
	if samples(t, conn.SQL, "new") != dataRows {
		t.Error("the history is not the copy's")
	}
	c, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+path+".copy-1")
	ok(t, err)
	defer done()
	if query(t, c, `SELECT count(*) FROM access_tokens`) != 1 {
		t.Error("the copy itself was changed")
	}
}

// Before migration 21 the tokens were in another table, which it moves over.
func TestRestoredOldCopyHasNoTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	c, err := sqlite.Open(context.Background(), sqlite.Scheme+path+".copy-1")
	ok(t, err)
	ok(t, migrate.MigrateTo(context.Background(), c, backend.SQLite, 20))
	exec(t, c, `INSERT INTO users (user_id, name) VALUES ('u', 'u')`)
	exec(t, c, `INSERT INTO user_tokens (token_id, user_id, name, token_prefix, token_hash, token_type) VALUES ('p', 'u', 'n', 'x', 'h', 'pat')`)
	ok(t, c.Close())
	_, err = Restore(context.Background(), path, nil, nil)
	ok(t, err)
	if n := query(t, mustOpen(t, path, Options{Log: dbtest.Log}).SQL, `SELECT count(*) FROM access_tokens`); n != 0 {
		t.Errorf("%d tokens", n)
	}
}

func TestRestoreAsksAboutEachCopy(t *testing.T) {
	path := withCopies(t, t.TempDir())
	before := tree(t, filepath.Dir(path))
	no := errors.New("this copy has no account")
	if _, err := Restore(context.Background(), path, func(CopyInfo, *sql.DB) error { return no }, nil); !errors.Is(err, ErrNoCopy) || !errors.Is(err, no) {
		t.Fatalf("error %v", err)
	}
	if _, err := Restore(context.Background(), path, nil, func(*sql.DB) error { return no }); !errors.Is(err, no) {
		t.Fatalf("error %v", err)
	}
	sameTree(t, before, tree(t, filepath.Dir(path)))
	var asked []string
	info, err := Restore(context.Background(), path, func(i CopyInfo, c *sql.DB) error {
		asked = append(asked, i.Path)
		if samples(t, c, "old") == 0 {
			return no
		}
		return nil
	}, nil)
	ok(t, err)
	if info.Path != path+".copy-2" || !slices.Equal(asked, []string{path + ".copy-1", path + ".copy-2"}) {
		t.Errorf("asked about %v, took %s", asked, info.Path)
	}
}

func TestStaleWALNeverJoinsTheRestoredFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "winterflow.sqlite")
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "stale") })
	ok(t, os.Remove(path))
	populated(t, path+".restore", "good")
	openedWith(t, path, Options{Log: dbtest.Log}, "good")

	// The same beside a file that is adopted.
	path, from := places(t.TempDir())
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "stale") })
	ok(t, os.Remove(path))
	populated(t, from, "good")
	openedWith(t, path, connected(from), "good")
}

func TestBusyOrFullIsNotDamage(t *testing.T) {
	refused := func(t *testing.T, path string) {
		t.Helper()
		before := tree(t, filepath.Dir(path))
		_, err := Open(context.Background(), path, connected(""))
		if err == nil || damaged(err) {
			t.Fatalf("error %v", err)
		}
		t.Log(err)
		after := tree(t, filepath.Dir(path))
		delete(before, filepath.Base(path)+"-shm")
		delete(after, filepath.Base(path)+"-shm")
		sameTree(t, before, after)
	}
	t.Run("busy", func(t *testing.T) {
		path := withCopies(t, t.TempDir())
		other, err := sqlite.Open(context.Background(), sqlite.Scheme+path, sqlite.Hardy)
		ok(t, err)
		defer other.Close()
		exec(t, other, `UPDATE metric_samples SET data = 'busy'`)
		refused(t, path)
	})
	t.Run("permission", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root may read everything")
		}
		dir := t.TempDir()
		path := withCopies(t, dir)
		ok(t, os.Chmod(dir, 0o500))
		defer os.Chmod(dir, 0o700)
		ok(t, os.Chmod(path, 0o400))
		refused(t, path)
	})
	t.Run("full", func(t *testing.T) {
		c, err := sqlite.Open(context.Background(), sqlite.Scheme+filepath.Join(t.TempDir(), "x"), sqlite.Hardy)
		ok(t, err)
		defer c.Close()
		exec(t, c, `CREATE TABLE t (x)`)
		exec(t, c, `PRAGMA max_page_count = 2`)
		if _, err := c.Exec(`INSERT INTO t VALUES (zeroblob(100000))`); err == nil || damaged(err) {
			t.Errorf("error %v", err)
		}
	})
}

func TestStandaloneIsNotRestored(t *testing.T) {
	for name, spoil := range map[string]func(testing.TB, string){
		"truncated": truncate,
		"no length": func(t testing.TB, p string) { ok(t, os.Truncate(p, 0)) },
	} {
		t.Run(name, func(t *testing.T) {
			path := withCopies(t, t.TempDir())
			spoil(t, path)
			before := tree(t, filepath.Dir(path))
			_, err := Open(context.Background(), path, Options{Log: dbtest.Log})
			if !sqlite.Corrupt(err) {
				t.Fatalf("error %v", err)
			}
			sameTree(t, before, tree(t, filepath.Dir(path)))
		})
	}
	t.Run("missing", func(t *testing.T) { // never an empty one that anybody could claim
		path := withCopies(t, t.TempDir())
		ok(t, os.Remove(path))
		_, err := Open(context.Background(), path, Options{Log: dbtest.Log})
		if !errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), path+".copy-1") {
			t.Fatalf("error %v", err)
		}
		noFile(t, path)
	})
}

func TestNeedAccount(t *testing.T) {
	need := Options{Log: dbtest.Log, NeedAccount: true}
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	if _, err := Open(context.Background(), path, need); !errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), path) {
		t.Fatalf("missing: %v", err)
	}
	noFile(t, path)
	makeDB(t, path, false, nil)
	if _, err := Open(context.Background(), path, need); !errors.Is(err, ErrMissing) {
		t.Fatalf("without an account: %v", err)
	}
	ok(t, os.Truncate(path, 0))
	if _, err := Open(context.Background(), path, need); !sqlite.Corrupt(err) {
		t.Fatalf("no length: %v", err)
	}
	populated(t, path, "x")
	openedWith(t, path, need, "x")
}

// The database may be a link to a file on another disk: its copies and its
// -wal are there, and the link stays one.
func TestRestoreThroughALink(t *testing.T) {
	dir := t.TempDir()
	real := withCopies(t, filepath.Join(dir, "disk"))
	link := filepath.Join(dir, "winterflow.sqlite")
	ok(t, os.Symlink(filepath.Join("disk", "winterflow.sqlite"), link))
	truncate(t, real)
	openedWith(t, link, connected(""), "new")
	fi, err := os.Lstat(link)
	ok(t, err)
	if fi.Mode()&os.ModeSymlink == 0 || len(Copies(link)) != 2 {
		t.Error("the link was replaced")
	}
	// The disk isn't mounted: no new database beside the link.
	ok(t, os.Rename(filepath.Join(dir, "disk"), filepath.Join(dir, "away")))
	if _, err := Open(context.Background(), link, connected("")); err == nil {
		t.Error("a database was made without the disk")
	}
	noFile(t, filepath.Join(dir, "disk"))
}

// Of what the server set aside by itself two are kept, and of what somebody
// replaced by hand all: it may be the only one with what came after the copy.
func TestOnlyTwoBrokenOnesAreKept(t *testing.T) {
	path := withCopies(t, t.TempDir())
	populated(t, path, "original")
	for range 4 {
		_, err := Restore(context.Background(), path, nil, nil)
		ok(t, err)
	}
	byHand := matching(t, path+".replaced-*")
	if len(byHand) != 4 || reads(t, byHand[0], "original") != dataRows {
		t.Errorf("set aside by hand: %v", byHand)
	}
	for range 4 {
		_, err := restore(context.Background(), path, automatic, nil, nil)
		ok(t, err)
	}
	if m := matching(t, path+".broken-*"); len(m) != 2 {
		t.Errorf("set aside: %v", m)
	}
	if m := matching(t, path+".replaced-*"); len(m) != 4 {
		t.Errorf("the automatic one left %v of those by hand", m)
	}
	files, err := SetAside(path)
	ok(t, err)
	if len(files) != 6 || files[0].Size == 0 {
		t.Errorf("listed: %+v", files)
	}
}

// What is wrong with the copies that were passed over is told with the copy.
func TestRestoreSaysWhyItPassedCopiesOver(t *testing.T) {
	path := withCopies(t, t.TempDir())
	truncate(t, path+".copy-1")
	_, err := Restore(context.Background(), path, func(c CopyInfo, _ *sql.DB) error {
		if len(c.Skipped) != 1 || !strings.Contains(c.Skipped[0], path+".copy-1: ") {
			t.Errorf("skipped %q", c.Skipped)
		}
		return nil
	}, nil)
	ok(t, err)
}

func TestFinish(t *testing.T) {
	path := withCopies(t, t.TempDir())
	if done, err := Finish(path); done || err != nil {
		t.Errorf("nothing to finish: %v, %v", done, err)
	}
	for _, ready := range []string{".restore", ".restore-by-hand"} {
		populated(t, path+ready, ready)
		if done, err := Finish(path); !done || err != nil || reads(t, path, ready) != dataRows {
			t.Errorf("%s: %v, %v", ready, done, err)
		}
	}
}

func TestRemoveLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	path := withCopies(t, dir)
	for _, name := range []string{"", ".copy-1", ".copy-2", ".restore", ".restore-by-hand", ".replaced-17", ".before-connect", ".before-connect-2", ".broken", ".broken-17", ".broken-18", ".adopted", ".adopted-2", ".setting-aside", ".rehearsal", ".copied"} {
		for _, side := range []string{"", "-wal", "-shm", "-journal"} {
			ok(t, os.WriteFile(path+name+side, []byte("x"), 0o600))
		}
	}
	plant(t, dir, map[string][]byte{
		".winterflow.sqlite-1.tmp": nil, ".winterflow.sqlite-1.tmp-wal": nil, ".winterflow.sqlite.rehearsal-2.tmp": nil,
		".winterflow.sqlite-3.tmp/winterflow-db-4/copy.sqlite": nil,
	})
	neighbours := map[string][]byte{
		"winterflow.sqlite3": nil, "winterflow.sqlite.copy-of-mine": nil, "my-winterflow.sqlite": nil,
		"console.sqlite": nil, ".winterflow.sqlite3-1.tmp": nil, "settings.json": nil,
	}
	plant(t, dir, neighbours)
	ok(t, Remove(path))
	sameTree(t, neighbours, tree(t, dir))
	if m := matching(t, filepath.Join(dir, ".winterflow.sqlite-3.tmp")); len(m) > 0 {
		t.Errorf("left: %v", m)
	}
	ok(t, Remove(path))
	ok(t, Remove(filepath.Join(dir, "gone", "x.sqlite")))
}

// A name that is the beginning of another database's takes none of its files.
func TestRemoveWithTheBeginningOfAName(t *testing.T) {
	dir := t.TempDir()
	others := map[string][]byte{"winterflow.sqlite": nil, "winterflow.sqlite-wal": nil, "winterflow.sqlite.copy-1": nil, ".winterflow.sqlite-1.tmp": nil, ".winterflow.sqlite.copy-1-2.tmp": nil, "winterflow.conf": nil}
	plant(t, dir, others)
	ok(t, Remove(filepath.Join(dir, "winterflow")))
	sameTree(t, others, tree(t, dir))
}

// Restore by command, over a database whose rows are only in its -wal: what is
// set aside keeps them wherever the process ended, and the next start of a
// standalone finishes what was decided.
func TestDecidedRestoreIsFinished(t *testing.T) {
	dir := t.TempDir()
	path := withCopies(t, dir)
	makeDB(t, path, true, func(c *sql.DB) { seed(t, c, recoveryProvider, "now") })
	names, states := crashPoints(t, dir, func() {
		_, err := Restore(context.Background(), path, nil, nil)
		ok(t, err)
	})
	decided := false
	for i, files := range states {
		decided = decided || names[i] == "prepared"
		t.Run(fmt.Sprintf("%d %s", i, names[i]), func(t *testing.T) {
			dir := t.TempDir()
			plant(t, dir, files)
			path := filepath.Join(dir, "winterflow.sqlite")
			if !decided {
				openedWith(t, path, Options{Log: dbtest.Log}, "now")
				return
			}
			openedWith(t, path, Options{Log: dbtest.Log}, "new")
			m := matching(t, path+".replaced-*[0-9]")
			if len(m) != 1 || reads(t, m[0], "now") != dataRows {
				t.Errorf("set aside: %v, not whole", m)
			}
		})
	}
}

// Nothing anybody can sign in with, or finish a sign-in with, comes back.
func TestRestoredCopyHasNoCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	makeDB(t, path+".copy-1", false, func(c *sql.DB) {
		seed(t, c, "local", "x") // with a session
		for _, q := range []string{
			`INSERT INTO oauth_clients (id, name, redirect_uris) VALUES ('c', 'c', '[]')`,
			`INSERT INTO oauth_codes (code_hash, client_id, user_id, redirect_uri, code_challenge, resource, expires_at) VALUES ('h', 'c', 'u', '', '', '', '2099-01-01')`,
			`INSERT INTO oauth_grants (id, user_id, client_id, refresh_token_hash, expires_at) VALUES ('g', 'u', 'c', 'h', '2099-01-01')`,
			`INSERT INTO oauth_refresh_tokens_spent (token_hash, grant_id) VALUES ('h0', 'g')`,
			`INSERT INTO oauth_login_states (state_hash, provider, nonce, intent, expires_at) VALUES ('h', 'google', '', 'login', '2099-01-01')`,
			`INSERT INTO cloudflare_oauth_flows (state_hash, flow_hash, org_id, user_id, verifier, expires_at) VALUES ('h', 'h', 'o', 'u', '', '2099-01-01')`,
			`INSERT INTO cloudflare_grants (grant_id, org_id, user_id, access_encrypted, refresh_encrypted, expires_at, created_at) VALUES ('g', 'o', 'u', '', '', '2099-01-01', '2027-01-01')`,
			`INSERT INTO hub_join_tokens (token_hash, expires_at) VALUES ('h', '2099-01-01')`,
			`INSERT INTO agent_enrollments (enrollment_id, poll_secret_hash, csr, hostname, code, codes_issued, state) VALUES ('e', 'h', '', '', '123456', 1, 'pending')`,
			`INSERT INTO server_registrations (server_id, certificate_id, hostname, code, expires_at, certificate, certificate_expires_at) VALUES ('s2', 'c', '', '123456', '2099-01-01', '', '2099-01-01')`,
			`INSERT INTO secret_requests (id, org_id, server_id, created_by, names, notes, message, token_hash, status, expires_at) VALUES ('r', 'o', '` + serverID + `', 'u', '[]', '{}', '', 'h', 'pending', '2099-01-01')`,
			`INSERT INTO user_credentials (user_id, email, password_hash) VALUES ('u', 'a@example.com', 'h')`,
		} {
			exec(t, c, q)
		}
	})
	// connected and standalone alike: without a clean of the caller's
	_, err := Restore(context.Background(), path, nil, nil)
	ok(t, err)
	c, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	defer done()
	for _, table := range CredentialTables {
		if has, err := hasTable(context.Background(), c, table); err != nil || !has {
			if table != "user_tokens" {
				t.Errorf("no table %s: %v", table, err)
			}
			continue
		}
		if n := query(t, c, `SELECT count(*) FROM `+table); n != 0 {
			t.Errorf("%d rows in %s", n, table)
		}
	}
	for _, table := range []string{"cloudflare_grants", "oauth_clients", "user_credentials", "users", "metric_samples"} {
		if query(t, c, `SELECT count(*) FROM `+table) == 0 {
			t.Errorf("%s was emptied", table)
		}
	}
}

// A new table with something like a credential has to be decided about.
func TestEveryCredentialTableIsKnown(t *testing.T) {
	kept := map[string]string{
		"user_credentials":       "the passwords: accept shows whose they are",
		"oauth_clients":          "a client alone signs nobody in",
		"template_instances":     "request_hash is a request's",
		"cloudflare_connections": "the publishing connection",
		"cloudflare_tunnels":     "config_hash is a configuration's",
		"cloudflare_grants":      "the publishing connection",
		"app_domains":            "code is an HTTP status",
	}
	path := filepath.Join(t.TempDir(), "x.sqlite")
	makeDB(t, path, false, nil)
	c, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	defer done()
	rows, err := c.Query(`SELECT DISTINCT m.name FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table'
		AND (p.name LIKE '%hash' OR p.name = 'code' OR p.name LIKE '%verifier' OR p.name LIKE '%token%' OR p.name LIKE '%password%')`)
	ok(t, err)
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var table string
		ok(t, rows.Scan(&table))
		seen++
		if !slices.Contains(CredentialTables, table) && kept[table] == "" {
			t.Errorf("%s: should a restored copy keep it? Add it to CredentialTables or to this test.", table)
		}
	}
	ok(t, rows.Err())
	if seen < 12 {
		t.Errorf("only %d tables were looked at", seen)
	}
}

// Somebody deletes a database that was set aside, but not its -wal. The next
// one must not be put beside that: SQLite would read the old -wal into it.
func TestALeftoverNeverJoinsWhatIsSetAside(t *testing.T) {
	leftovers := func(t *testing.T, pattern string) []string {
		var left []string
		for _, f := range matching(t, pattern) {
			if strings.HasSuffix(f, "-wal") {
				left = append(left, f)
			} else {
				ok(t, os.Remove(f))
			}
		}
		if len(left) != 1 {
			t.Fatalf("leftovers: %v", left)
		}
		return left
	}
	check := func(t *testing.T, pattern string, left []string) {
		t.Helper()
		var whole []string
		for _, f := range matching(t, pattern) {
			if !strings.HasSuffix(f, "-wal") {
				whole = append(whole, f)
			}
		}
		if len(whole) != 1 || reads(t, whole[0], "second") != dataRows || reads(t, whole[0], "first") != 0 {
			t.Errorf("set aside: %v, not as it was", whole)
		}
		if !there(left[0]) {
			t.Error("the leftover was deleted")
		}
	}
	for name, k := range map[string]kind{"by hand": byHand, "automatic": automatic} {
		t.Run(name, func(t *testing.T) {
			path := withCopies(t, t.TempDir())
			again := func(mark string, inWAL bool) {
				makeDB(t, path, inWAL, func(c *sql.DB) { seed(t, c, recoveryProvider, mark) })
				_, err := restore(context.Background(), path, k, nil, nil)
				ok(t, err)
			}
			again("first", true)
			left := leftovers(t, path+k.aside+"*")
			files, err := SetAside(path)
			ok(t, err)
			if len(files) != 1 || files[0].Path != left[0] {
				t.Errorf("listed: %+v", files)
			}
			ok(t, os.Remove(path))
			again("second", false) // with its own -wal it would hide the mistake
			check(t, path+k.aside+"*", left)
		})
	}
	for _, suffix := range []string{".before-connect", ".adopted"} {
		t.Run(suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.sqlite")
			again := func(mark string, inWAL bool) {
				makeDB(t, path, inWAL, func(c *sql.DB) { seed(t, c, recoveryProvider, mark) })
				_, err := setAside(path, path+suffix)
				ok(t, err)
			}
			again("first", true)
			left := leftovers(t, path+suffix+"*")
			again("second", false) // with its own -wal it would hide the mistake
			check(t, path+suffix+"*", left)
		})
	}
}

// A crash left a -wal under the new name, and then the database was used
// again. That -wal is not what it has now.
func TestSetAsideStartsAnewOnceTheDatabaseWasUsed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.sqlite")
	populated(t, path, "x")
	ok(t, os.WriteFile(path+".setting-aside", []byte("x.sqlite.replaced-17"), 0o600))
	ok(t, os.WriteFile(path+".replaced-17-wal", []byte("old"), 0o600))
	openedWith(t, path, connected(""), "x")
	noFile(t, path+".setting-aside")
	to, err := setAsideAs(path, byHand)
	ok(t, err)
	if to == path+".replaced-17" || !there(path+".replaced-17-wal") || reads(t, to, "x") != dataRows {
		t.Errorf("set aside as %s", to)
	}
	noFile(t, path+".setting-aside")
}

// The database is in use as soon as it is open, also when its update fails.
func TestSetAsideStartsAnewAfterAFailedUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.sqlite")
	oldSchema(t, path, "x")
	c, err := sqlite.Open(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	exec(t, c, `CREATE TRIGGER no BEFORE INSERT ON schema_migrations BEGIN SELECT RAISE(ABORT, 'no'); END`)
	ok(t, c.Close())
	ok(t, os.WriteFile(path+".setting-aside", []byte("x.sqlite.replaced-17"), 0o600))
	if _, err := Open(context.Background(), path, connected("")); err == nil {
		t.Fatal("it was updated")
	}
	noFile(t, path+".setting-aside")
}

func TestSoundCopy(t *testing.T) {
	path := withCopies(t, t.TempDir())
	want := func(when string, sound bool) {
		t.Helper()
		if got, err := SoundCopy(context.Background(), path); err != nil || got != sound {
			t.Errorf("%s: %v, %v; want %v", when, got, err, sound)
		}
	}
	want("both", true)
	truncate(t, path+".copy-1")
	want("only the older one", true)
	good, err := os.ReadFile(path + ".copy-2")
	ok(t, err)
	truncate(t, path+".copy-2")
	want("none", false)
	// The answer is remembered for a file that stays as it is.
	old := checkCopy
	defer func() { checkCopy = old }()
	checkCopy = func(context.Context, *sql.DB) error { t.Error("read again"); return nil }
	want("none, again", false)
	checkCopy = old
	ok(t, os.WriteFile(path+".copy-1", good, 0o600))
	want("one put back", true)
}
