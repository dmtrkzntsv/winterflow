package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"winterflow/internal/infra/db/sqlite"
)

// ErrTwoDatabases: the server's database and the one to adopt both have data.
var ErrTwoDatabases = errors.New("there are two databases with data")

// recoveryProvider is the provider of the account of a connected server's local
// UI (bootstrap's consoleProvider). Its external id is the server's id.
const recoveryProvider = "recovery-key"

// contents is what decides which of two databases is the server's.
type contents struct {
	migrated          bool
	accounts, samples int
	servers           []string // the server ids of its recovery-key accounts
}

func (c contents) empty() bool { return c.accounts == 0 && c.samples == 0 }

// look reads and checks a database and changes nothing of it. beside is the one
// whose folder has room for a copy.
func look(ctx context.Context, path, beside string) (c contents, err error) {
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		return c, err
	}
	conn, done, err := openReadOnly(ctx, path, beside)
	if err != nil {
		return c, err
	}
	defer done()
	if err := sqlite.Check(ctx, conn); err != nil {
		return c, err
	}
	if c.migrated, err = migrated(ctx, conn); err != nil {
		return c, err
	}
	if c.accounts, err = count(ctx, conn, "users"); err != nil {
		return c, err
	}
	if c.samples, err = count(ctx, conn, "metric_samples"); err != nil {
		return c, err
	}
	if has, err := hasTable(ctx, conn, "user_connected_accounts"); err != nil || !has {
		return c, err
	}
	rows, err := conn.QueryContext(ctx, `SELECT external_id FROM user_connected_accounts WHERE provider = ?`, recoveryProvider)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return c, err
		}
		c.servers = append(c.servers, id)
	}
	return c, rows.Err()
}

func hasTable(ctx context.Context, c *sql.DB, name string) (bool, error) {
	var n int
	err := c.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}

// count is the number of rows of a table, 0 without it.
func count(ctx context.Context, c *sql.DB, table string) (n int, err error) {
	if has, err := hasTable(ctx, c, table); err != nil || !has {
		return 0, err
	}
	err = c.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n)
	return n, err
}

// adopt makes the database at path from the one a connected server had before,
// o.AdoptFrom, unless that was done. copied: there are copies, so a database
// that is missing or has no tables was lost.
func adopt(ctx context.Context, path string, o Options, copied bool) error {
	if o.AdoptFrom == "" {
		return nil
	}
	from, err := resolve(o.AdoptFrom)
	if err != nil {
		return err
	}
	fromInfo, err := os.Stat(from)
	if errors.Is(err, os.ErrNotExist) {
		return remove(moving(from))
	}
	if err != nil {
		return err
	}
	var old contents
	goingOn := false
	pathInfo, err := os.Stat(path)
	has := err == nil
	switch {
	case has && os.SameFile(fromInfo, pathInfo):
		return nil
	case has:
		old, err = look(ctx, path, path)
		if sqlite.Corrupt(err) {
			return damagedError(path, err)
		}
		if err != nil {
			return err
		}
		if !old.migrated && copied {
			return damagedError(path, errNoTables)
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	case copied:
		if goingOn, err = interrupted(ctx, path, from, o.ServerID); err != nil {
			return err
		}
		if !goingOn {
			return missingError(path, true)
		}
	}

	// It is in the way of nothing, so the next start may try again.
	leftOver := func() error {
		if _, err := setAside(from, from+".adopted"); err != nil {
			o.Log.Warn("The local UI's earlier database, which was taken over, can't be renamed.", "file", from, "error", err)
		}
		return nil
	}
	if slices.Contains(old.servers, o.ServerID) {
		return leftOver()
	}
	// Damage in the old one says nothing about the database at path, so it must
	// not be taken for that one's.
	unusable := func(err error) error {
		if !o.AutoRestore {
			return damagedError(from, err)
		}
		to, merr := setAsideAs(from, automatic)
		if merr != nil {
			return merr
		}
		o.Log.Warn("The local UI's earlier database is damaged, so its history is not taken over. It is set aside.", "set_aside_as", to, "error", err)
		return nil
	}
	found, err := look(ctx, from, path)
	did("looked at " + filepath.Base(from))
	switch {
	case sqlite.Corrupt(err) && old.empty():
		return unusable(err)
	case sqlite.Corrupt(err):
		return twoDatabases(path, from)
	case err != nil:
		return err
	case found.empty():
		return leftOver()
	case !old.empty():
		// The server may have got another id since this one was adopted.
		if slices.ContainsFunc(found.servers, func(id string) bool { return slices.Contains(old.servers, id) }) {
			return leftOver()
		}
		return twoDatabases(path, from)
	}

	if has {
		// Closing it writes its -wal back, so that it is one file.
		c, err := sqlite.Open(ctx, sqlite.Scheme+path, sqlite.Hardy)
		if sqlite.Corrupt(err) {
			return damagedError(path, err)
		}
		if err != nil {
			return err
		}
		if err := c.Close(); err != nil {
			return err
		}
	}
	size, err := sizeOf(from)
	if err == nil {
		err = room(filepath.Dir(path), from, size)
	}
	if err != nil {
		return err
	}
	// Exclusively: a process of an older release that still has it open would go
	// on writing to it.
	src, err := sqlite.Open(ctx, sqlite.Scheme+from, sqlite.Hardy)
	if sqlite.Corrupt(err) {
		return unusable(err)
	}
	if err != nil {
		return err
	}
	file, err := write(ctx, src, path, nil)
	if cerr := src.Close(); err == nil && cerr != nil {
		_ = remove(file)
		err = cerr
	}
	if sqlite.Corrupt(err) {
		return unusable(err)
	}
	if err != nil {
		return err
	}
	if has {
		_, err = setAside(path, path+".before-connect")
	}
	if err == nil && (has || goingOn) {
		err = removeEmptyCopies(ctx, path)
	}
	if err == nil {
		err = place(file, path)
	}
	if err != nil {
		_ = remove(file)
		return err
	}
	o.Log.Info("The local UI's database was taken over.", "from", from, "to", path)
	return leftOver()
}

// interrupted reports whether the database at path, which is missing, was set
// aside by an adoption that did not get to its end: the history is then in
// from, whatever the copies hold. One that has this server's account was made
// after an adoption, so the database was lost later and is to be restored.
func interrupted(ctx context.Context, path, from, serverID string) (bool, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	made := regexp.MustCompile(`^` + regexp.QuoteMeta(filepath.Base(path)) + `\.before-connect(-[0-9]+)?$`)
	if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return made.MatchString(e.Name()) }) {
		return false, nil
	}
	found, err := look(ctx, from, path)
	if sqlite.Corrupt(err) {
		return false, nil
	}
	if err != nil || found.empty() {
		return false, err
	}
	all, err := copies(path)
	if err != nil {
		return false, err
	}
	for _, c := range all {
		has, err := look(ctx, c.Path, path)
		if sqlite.Corrupt(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(has.servers, func(id string) bool { return id == serverID || slices.Contains(found.servers, id) }) {
			return false, nil
		}
	}
	return true, nil
}

// removeEmptyCopies removes the copies of a database without data, which would be
// restored in place of the one that is adopted. Before that one has its name:
// afterwards nobody would know them from its own.
func removeEmptyCopies(ctx context.Context, path string) error {
	all, err := copies(path)
	if err != nil {
		return err
	}
	for _, c := range all {
		found, err := look(ctx, c.Path, path)
		if sqlite.Corrupt(err) || sqlite.Unreadable(err) {
			continue // never restored
		}
		if err != nil {
			return err
		}
		if !found.empty() {
			continue
		}
		if err := errors.Join(removeSides(c.Path), remove(c.Path)); err != nil {
			return err
		}
		did("removed " + filepath.Base(c.Path))
	}
	return nil
}

func twoDatabases(path, from string) error {
	return &fileError{
		text:  fmt.Sprintf("There are two databases with data, %s and %s. Nothing was changed. Move the one that is not needed to another folder.", path, from),
		kinds: []error{ErrTwoDatabases},
	}
}
