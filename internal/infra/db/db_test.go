package db_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
)

func TestOpenMigratesAndShutsDown(t *testing.T) {
	d, err := db.Open(dbtest.Log, dbtest.EmptyURL(t))
	if err != nil {
		t.Fatal(err)
	}
	if d.Driver != dbtest.Driver(t) {
		t.Fatalf("driver = %q", d.Driver)
	}
	if err := d.HealthCheck(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.SQL.QueryRowContext(dbtest.Ctx(t), `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil || n == 0 {
		t.Fatalf("schema_migrations rows = %d, %v", n, err)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err := d.HealthCheck(); err == nil {
		t.Fatal("HealthCheck passed on a closed database")
	}
}

// The error reaches the logs (journald), so the URL's password must not.
func TestOpenRejectsUnknownScheme(t *testing.T) {
	for in, want := range map[string]string{
		"mysql://u:s3cret@h/db":        "unsupported database type in connection string: mysql://u:xxxxx@h/db",
		"mysql://u:s3cret@h/db\x7f":    "unsupported database type in connection string: mysql://<unparsable>",
		"mysql://h/db?password=s3cret": "unsupported database type in connection string: mysql://h/db",
		"mysql:u:s3cret@h":             "unsupported database type in connection string: <unparsable>",
		"host=h password=s3cret":       "unsupported database type in connection string: <unparsable>",
		"s3cret":                       "unsupported database type in connection string: <unparsable>",
	} {
		_, err := db.Open(dbtest.Log, in)
		if err == nil || err.Error() != want {
			t.Errorf("%q: err = %v, want %q", in, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%q: err = %v leaks the password", in, err)
		}
	}
}

func TestOpenRejectsEmptySQLitePath(t *testing.T) {
	if _, err := db.Open(dbtest.Log, "sqlite://"); err == nil {
		t.Fatal("empty path accepted")
	}
}

func TestHasUser(t *testing.T) {
	ctx := dbtest.Ctx(t)
	check := func(url string, want bool) {
		t.Helper()
		if got, err := db.HasUser(ctx, url); err != nil || got != want {
			t.Errorf("HasUser = %v, %v, want %v", got, err, want)
		}
	}
	check(dbtest.EmptyURL(t), false) // no tables yet
	url := dbtest.URL(t)
	check(url, false)
	d, err := db.Open(dbtest.Log, url)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, d, `INSERT INTO users (user_id, name) VALUES (?, 'A')`, dbtest.ID(1))
	check(url, true) // while a server uses it: the row may be in the WAL only
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	check(url, true)
}

// A command run as root must leave no file the service can't write later.
func TestHasUserMakesNoFiles(t *testing.T) {
	dir := t.TempDir()
	url := "sqlite://" + filepath.Join(dir, "a", "wf.sqlite")
	if got, err := db.HasUser(dbtest.Ctx(t), url); err != nil || got {
		t.Errorf("no database: HasUser = %v, %v", got, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("it made %v", entries)
	}
	d, err := db.Open(dbtest.Log, url)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.HasUser(dbtest.Ctx(t), url); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "a")); len(entries) != 1 {
		t.Errorf("files beside the database: %v", entries)
	}
}

// A server that was killed leaves a -wal without its -shm. SQLite makes the
// -shm to read it, and as root that one would lock the service out.
func TestHasUserReadsTheWALBesideNothing(t *testing.T) {
	url := dbtest.URL(t)
	if !strings.HasPrefix(url, "sqlite://") {
		t.Skip("only SQLite has files")
	}
	d, err := db.Open(dbtest.Log, url)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Shutdown()
	dbtest.Exec(t, d, `INSERT INTO users (user_id, name) VALUES (?, 'A')`, dbtest.ID(1))
	from, dir := strings.TrimPrefix(url, "sqlite://"), t.TempDir()
	killed := filepath.Join(dir, "wf.sqlite")
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(from + suffix)
		if err != nil || len(raw) == 0 {
			t.Fatalf("%s: %d bytes, %v", suffix, len(raw), err)
		}
		if err := os.WriteFile(killed+suffix, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	watched, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := db.HasUser(dbtest.Ctx(t), "sqlite://"+killed); err != nil || !got {
		t.Errorf("HasUser = %v, %v", got, err)
	}
	// A file made and removed again changes the folder's time too.
	if after, err := os.Stat(dir); err != nil || !after.ModTime().Equal(watched.ModTime()) {
		t.Errorf("something was made beside the database (%v)", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("files beside the database: %v", entries)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("left in the temporary folder: %v", entries)
	}
}

// A link to a disk that isn't mounted says that there is a database.
func TestHasUserThroughALink(t *testing.T) {
	dir := t.TempDir()
	file, folder := filepath.Join(dir, "wf.sqlite"), filepath.Join(dir, "disk")
	for _, link := range []string{file, folder} {
		if err := os.Symlink(filepath.Join(dir, "gone"), link); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{file, filepath.Join(folder, "wf.sqlite"), filepath.Join(folder, "a", "wf.sqlite")} {
		if got, err := db.HasUser(dbtest.Ctx(t), "sqlite://"+path); err == nil {
			t.Errorf("%s: HasUser = %v, want an error", path, got)
		}
	}
	url := dbtest.URL(t)
	if !strings.HasPrefix(url, "sqlite://") {
		return
	}
	d, err := db.Open(dbtest.Log, url)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Shutdown()
	dbtest.Exec(t, d, `INSERT INTO users (user_id, name) VALUES (?, 'A')`, dbtest.ID(1))
	good := filepath.Join(dir, "good.sqlite")
	if err := os.Symlink(strings.TrimPrefix(url, "sqlite://"), good); err != nil {
		t.Fatal(err)
	}
	// The row is in the -wal beside the database, not beside the link.
	if got, err := db.HasUser(dbtest.Ctx(t), "sqlite://"+good); err != nil || !got {
		t.Errorf("HasUser = %v, %v", got, err)
	}
}

func TestHasUserErrors(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "wf.sqlite")
	if err := os.WriteFile(broken, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"", "mysql://u:s3cret@h/db", "sqlite://", "sqlite://" + broken} {
		if _, err := db.HasUser(dbtest.Ctx(t), url); err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%q: err = %v", url, err)
		}
	}
}
