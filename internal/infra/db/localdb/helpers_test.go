package localdb

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/migrate"
	"winterflow/internal/infra/db/sqlite"
)

const (
	serverID = "00000000-0000-7000-8000-000000000001"
	dataRows = 3
)

func ok(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func connected(from string) Options {
	return Options{Log: dbtest.Log, AdoptFrom: from, ServerID: serverID, AutoRestore: true}
}

func exec(t testing.TB, c *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := c.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// seed fills a migrated database: one account, a server with samples whose
// data is mark, and a session.
func seed(t testing.TB, c *sql.DB, provider, mark string) {
	t.Helper()
	exec(t, c, `INSERT INTO organizations (organization_id, name) VALUES ('o', 'o')`)
	exec(t, c, `INSERT INTO users (user_id, name) VALUES ('u', 'u')`)
	exec(t, c, `INSERT INTO user_connected_accounts (provider, external_id, user_id) VALUES (?, ?, 'u')`, provider, serverID)
	exec(t, c, `INSERT INTO servers (server_id, organization_id, name) VALUES (?, 'o', 'box')`, serverID)
	for i := range dataRows {
		addSample(t, c, i, mark)
	}
	exec(t, c, `INSERT INTO access_tokens (id, user_id, kind, token_hash, scope) VALUES ('s', 'u', 'session', 'h', 'full')`)
}

func addSample(t testing.TB, c *sql.DB, i int, mark string) {
	t.Helper()
	exec(t, c, `INSERT INTO metric_samples (server_id, tier, bucket_start, samples, data) VALUES (?, 1, ?, 1, ?)`, serverID, fmt.Sprintf("2027-01-01 00:%02d:00", i), mark)
}

// makeDB writes a migrated database to path and fills it. With inWAL what fill
// writes is only in the -wal, as after a process that was killed.
func makeDB(t testing.TB, path string, inWAL bool, fill func(*sql.DB)) {
	t.Helper()
	src := strings.TrimPrefix(dbtest.SQLiteURL(t), sqlite.Scheme)
	c, err := sqlite.Open(context.Background(), sqlite.Scheme+src)
	ok(t, err)
	defer c.Close()
	exec(t, c, `PRAGMA wal_autocheckpoint = 0`)
	if fill != nil {
		fill(c)
	}
	if !inWAL {
		ok(t, c.Close())
	}
	ok(t, os.MkdirAll(filepath.Dir(path), 0o700))
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(src + suffix)
		if suffix != "" && !inWAL {
			continue
		}
		ok(t, err)
		ok(t, os.WriteFile(path+suffix, raw, 0o600))
	}
}

func populated(t testing.TB, path, mark string) {
	t.Helper()
	makeDB(t, path, false, func(c *sql.DB) { seed(t, c, recoveryProvider, mark) })
}

func query(t testing.TB, c *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := c.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// samples counts the rows whose data is mark.
func samples(t testing.TB, c *sql.DB, mark string) int {
	t.Helper()
	return query(t, c, `SELECT count(*) FROM metric_samples WHERE data = ?`, mark)
}

// reads is samples of a file nobody has open.
func reads(t testing.TB, path, mark string) int {
	t.Helper()
	c, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	defer done()
	return samples(t, c, mark)
}

func mustOpen(t testing.TB, path string, o Options) *db.DB {
	t.Helper()
	conn, err := Open(context.Background(), path, o)
	ok(t, err)
	t.Cleanup(func() { _ = conn.Shutdown() })
	return conn
}

// openedWith opens path, wants all rows of mark and closes it.
func openedWith(t testing.TB, path string, o Options, mark string) {
	t.Helper()
	conn := mustOpen(t, path, o)
	if n := samples(t, conn.SQL, mark); n != dataRows {
		t.Errorf("%d rows of %q, want %d", n, mark, dataRows)
	}
	ok(t, conn.Shutdown())
}

func there(path string) bool { _, err := os.Lstat(path); return err == nil }

func noFile(t testing.TB, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if there(p) {
			t.Errorf("%s is there", filepath.Base(p))
		}
	}
}

func matching(t testing.TB, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(pattern)
	ok(t, err)
	return m
}

// tree is every file below dir.
func tree(t testing.TB, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	ok(t, filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[rel] = raw
		return err
	}))
	return out
}

func sameTree(t testing.TB, before, after map[string][]byte) {
	t.Helper()
	for name, raw := range before {
		if now, ok := after[name]; !ok || !bytes.Equal(raw, now) {
			t.Errorf("%s changed (there: %v)", name, ok)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Errorf("%s is new", name)
		}
	}
}

func plant(t testing.TB, dir string, files map[string][]byte) {
	t.Helper()
	for name, raw := range files {
		p := filepath.Join(dir, name)
		ok(t, os.MkdirAll(filepath.Dir(p), 0o700))
		ok(t, os.WriteFile(p, raw, 0o600))
	}
}

// crashPoints runs work in dir and answers what was on the disk after each
// file operation: what the next start finds when the process ends there.
func crashPoints(t *testing.T, dir string, work func()) (names []string, states []map[string][]byte) {
	t.Helper()
	step = func(name string) {
		names = append(names, name)
		states = append(states, tree(t, dir))
	}
	defer func() { step = nil }()
	work()
	if len(names) < 3 {
		t.Fatalf("only the steps %v", names)
	}
	return names, states
}

// oldSchema is a filled database that lacks the last migration.
func oldSchema(t testing.TB, path, mark string) {
	t.Helper()
	c, err := sqlite.Open(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	ok(t, migrate.MigrateTo(context.Background(), c, backend.SQLite, 31))
	seed(t, c, recoveryProvider, mark)
	ok(t, c.Close())
}

// flipPage spoils a page that quick_check walks over: the root of metric_samples.
func flipPage(t testing.TB, path string) {
	t.Helper()
	flipTable(t, path, "metric_samples")
}

// flipTable spoils the first page of a table.
func flipTable(t testing.TB, path, table string) {
	t.Helper()
	c, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+path)
	ok(t, err)
	root := query(t, c, `SELECT rootpage FROM sqlite_master WHERE type = 'table' AND name = '`+table+`'`)
	size := query(t, c, `PRAGMA page_size`)
	done()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	ok(t, err)
	defer f.Close()
	page := make([]byte, size)
	_, err = f.ReadAt(page, int64((root-1)*size))
	ok(t, err)
	for i := range page {
		page[i] ^= 0xff
	}
	_, err = f.WriteAt(page, int64((root-1)*size))
	ok(t, err)
}
