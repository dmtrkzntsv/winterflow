// Package localdb keeps a server's own SQLite database: one file, the same
// connected or not, with copies beside it. It adopts the database an older
// release kept for the local UI and restores a damaged one.
//
// Every change of files is made so that the process, or the power, may end at
// any point: a complete, synced file is renamed into place, what was there is
// renamed away before, and the next Open goes on from whatever it finds.
package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/migrate"
	"winterflow/internal/infra/db/migrations"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/logger"
)

// Options say what Open may do with the file.
type Options struct {
	Log *logger.Logger
	// AdoptFrom is the local UI's database of an older release, "" for none.
	AdoptFrom string
	// ServerID is the id this server has in Winterflow cloud.
	ServerID string
	// AutoRestore replaces a damaged database by its newest sound copy, or by an
	// empty one: for a connected server, whose recovery keys are in a file of
	// their own, and a conversion that isn't finished. Otherwise damage is an
	// error (sqlite.Corrupt), since an older copy can have a password that was
	// changed or a member who was removed.
	AutoRestore bool
	// NeedAccount: the database had an account, so one without it, or none at
	// all, is ErrMissing and never a new one that anybody could claim.
	NeedAccount bool
	// Damaged, when set, has a damaged database opened as it is where no sound
	// copy could take its place and its accounts can be read: releases before the
	// check went on with such a file for years. It is told once the database is
	// open. Nothing may make a copy of it, which would push out better ones. It is
	// not for AutoRestore.
	Damaged func(error)
}

// ErrMissing: a database that must be there, or its account, is not.
var ErrMissing = errors.New("the database is missing")

var (
	// errLost is beside ErrMissing when there are copies of the database.
	errLost     = errors.New("the database was lost")
	errNoTables = errors.New("it has no tables")
)

// fileError is a message for the user that errors.Is finds its kinds in.
type fileError struct {
	text  string
	kinds []error
}

func (e *fileError) Error() string   { return e.text }
func (e *fileError) Unwrap() []error { return e.kinds }

func damagedError(path string, cause error) error {
	return &fileError{text: fmt.Sprintf("The database %s is damaged: %v.%s", path, cause, copiesText(path)), kinds: []error{sqlite.ErrDamaged, cause}}
}

func missingError(path string, copied bool) error {
	e := &fileError{text: fmt.Sprintf("The database %s is missing.%s", path, copiesText(path)), kinds: []error{ErrMissing}}
	if copied {
		e.kinds = append(e.kinds, errLost)
	}
	return e
}

func copiesText(path string) string {
	all, err := copies(path)
	if err != nil {
		return " Its copies can't be read."
	}
	var names []string
	for _, c := range all {
		names = append(names, c.Path)
	}
	if len(names) == 0 {
		return " There is no copy of it."
	}
	return " Its copies: " + strings.Join(names, ", ") + "."
}

// damaged: a copy should take the database's place. A full disk, permissions
// and locks are not that.
func damaged(err error) bool { return sqlite.Corrupt(err) || errors.Is(err, errLost) }

// restored are the databases replaced since the process started, by path. Each
// is at most once, so a disk that spoils every file does not end in a loop.
var restored sync.Map

// chmod is a variable for the tests, which own their files.
var chmod = os.Chmod

// Open opens the database at path, makes it where there is none, and applies
// pending migrations. Before that it finishes a restore that was decided,
// adopts o.AdoptFrom, checks the file, and copies it when migrations are
// pending. Nobody else may have the database open, and nobody else can until it
// is closed.
func Open(ctx context.Context, path string, o Options) (*db.DB, error) {
	path, err := resolve(path)
	if err != nil {
		return nil, err
	}
	if err := fsutil.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create database directory: %w", err)
	}
	removeTemps(path)
	if _, err := finish(path); err != nil {
		return nil, fmt.Errorf("failed to finish restoring the database: %w", err)
	}
	all, err := copies(path)
	if err != nil {
		// Then only a database that is there is known not to be a new one.
		if fi, serr := os.Stat(path); serr != nil || fi.Size() == 0 {
			return nil, cantRead(err)
		}
	}
	conn, err := open(ctx, path, o, err != nil || len(all) > 0)
	if !o.AutoRestore || !damaged(err) {
		return conn, err
	}
	if _, again := restored.Load(path); again {
		return nil, err
	}
	var accept func(CopyInfo, *sql.DB) error
	if o.NeedAccount {
		accept = func(_ CopyInfo, c *sql.DB) error {
			if n, err := count(ctx, c, "users"); err != nil || n > 0 {
				return err
			}
			return errors.New("it has no account")
		}
	}
	info, rerr := restore(ctx, path, automatic, accept, nil)
	switch {
	case rerr == nil:
		restored.Store(path, true)
		o.Log.Warn("The database was damaged or missing, so its newest sound copy took its place. Everybody has to sign in again.", "copy", info.Path, "copied_at", info.At, "error", err)
		return open(ctx, path, o, true)
	case !errors.Is(rerr, ErrNoCopy):
		return nil, fmt.Errorf("%w It can't be restored now: %w", err, rerr)
	case o.NeedAccount:
		return nil, err
	}
	if has, herr := exists(path); herr != nil {
		return nil, herr
	} else if has {
		to, merr := setAsideAs(path, automatic)
		if merr != nil {
			return nil, merr
		}
		o.Log.Warn("The database is damaged and there is no sound copy. It is set aside and a new one is made, so everybody has to sign in again.", "set_aside_as", to, "error", err)
	}
	restored.Store(path, true)
	return open(ctx, path, o, false) // what copies there are say nothing any more
}

// open is Open without restoring. copied: there are copies, so a database that
// is missing or has no tables was lost and is not a new one.
func open(ctx context.Context, path string, o Options, copied bool) (_ *db.DB, err error) {
	if err := adopt(ctx, path, o, copied); err != nil {
		return nil, err
	}
	expected := copied || o.NeedAccount
	fi, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && expected:
		return nil, missingError(path, copied)
	case errors.Is(err, fs.ErrNotExist):
		if err := create(path); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case fi.Size() == 0 && expected:
		return nil, damagedError(path, errors.New("it is empty"))
	case fi.Mode().Perm() != 0o600:
		// It holds sessions and plain values, and SQLite gives the files beside it
		// the same mode.
		if err := chmod(path, 0o600); err != nil {
			// A filesystem without modes, or another owner's file.
			o.Log.Warn("Others may be able to read the database: its mode can't be changed.", "file", path, "error", err)
		}
	}
	// Reading a big one from a slow disk takes its time.
	o.Log.Info("The database is checked.", "file", path, "bytes", bytesOf(path))
	conn, err := sqlite.Open(ctx, sqlite.Scheme+path, sqlite.Hardy) // also checks it
	// What people are told, and only what was found.
	var damage, cause error
	if sqlite.Corrupt(err) {
		damage, cause = damagedError(path, err), err
		if o.Damaged == nil || o.AutoRestore {
			return nil, damage
		}
		if conn, err = openDamaged(ctx, path); err != nil && ctx.Err() == nil {
			return nil, damage
		}
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()
	// It is in use again, so what a crash left set aside of it is not its own.
	if err := remove(moving(path)); err != nil {
		o.Log.Warn("The mark of a database that was being set aside can't be removed.", "error", err)
	}
	old, err := migrated(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !old && expected {
		return nil, damagedError(path, errNoTables)
	}
	if o.NeedAccount {
		// Before a copy of it could push out one that has the account.
		if n, err := count(ctx, conn, "users"); err != nil {
			return nil, err
		} else if n == 0 {
			return nil, &fileError{text: fmt.Sprintf("The database %s has no account, but it had one.%s", path, copiesText(path)), kinds: []error{ErrMissing}}
		}
	}
	if old && damage == nil {
		if err := copyBeforeMigrating(ctx, conn, path, o.Log); err != nil {
			return nil, err
		}
	}
	d, err := db.Migrated(ctx, o.Log, conn, backend.SQLite)
	if err != nil {
		return nil, err
	}
	if err := remove(copiedMark(path)); err != nil {
		o.Log.Warn("The mark of the copy made before an update can't be removed.", "error", err)
	}
	if damage != nil {
		o.Damaged(cause)
	}
	return d, nil
}

var errSoundCopy = errors.New("there is a sound copy")

// accountTables are what a sign-in reads.
var accountTables = []string{"users", "user_credentials", "user_connected_accounts", "organizations", "organization_users", "servers"}

// newestSession reads where the next sign-in adds its session, without which it
// fails. An old session on a damaged page is no reason to keep everybody out, so
// access_tokens isn't read whole.
const newestSession = `SELECT * FROM access_tokens NOT INDEXED ORDER BY rowid DESC LIMIT 1`

// openDamaged opens a damaged database whose accounts can be read, unless a
// copy is sound, or may be.
func openDamaged(ctx context.Context, path string) (_ *sql.DB, err error) {
	if sound, err := SoundCopy(ctx, path); sound {
		return nil, errSoundCopy
	} else if err != nil {
		return nil, err
	}
	conn, err := sqlite.Open(ctx, sqlite.Scheme+path, sqlite.Hardy, sqlite.Unchecked)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()
	// One without an account would let anybody register.
	if n, err := count(ctx, conn, "users"); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, errors.New("it has no account")
	}
	// Each row, since a count may be read from an index.
	reads := map[string]string{"access_tokens": newestSession}
	for _, table := range accountTables {
		reads[table] = `SELECT * FROM ` + table + ` NOT INDEXED`
	}
	for table, query := range reads {
		if has, err := hasTable(ctx, conn, table); err != nil {
			return nil, err
		} else if !has {
			continue
		}
		rows, err := conn.QueryContext(ctx, query)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return conn, nil
}

// looked are the copies SoundCopy read, by path: a start that is tried again and
// again must not read them each time.
var looked sync.Map

type lookedAt struct {
	file  os.FileInfo
	sound bool
}

// SoundCopy reports whether a copy of the database at path can take its place.
func SoundCopy(ctx context.Context, path string) (bool, error) {
	path, err := resolve(path)
	if err != nil {
		return false, err
	}
	all, why := copies(path)
	for _, c := range all {
		now, err := os.Stat(c.Path)
		if err != nil {
			why = errors.Join(why, err)
			continue
		}
		if was, ok := looked.Load(c.Path); ok {
			was := was.(lookedAt)
			if os.SameFile(was.file, now) && was.file.Size() == now.Size() && was.file.ModTime().Equal(now.ModTime()) {
				if was.sound {
					return true, nil
				}
				continue
			}
		}
		sound, err := isSound(ctx, c.Path, path)
		if err != nil {
			why = errors.Join(why, err)
			continue
		}
		looked.Store(c.Path, lookedAt{now, sound})
		if sound {
			return true, nil
		}
	}
	return false, why
}

// isSound reports whether the copy can take the place of the database at path,
// one that has an account.
func isSound(ctx context.Context, file, path string) (bool, error) {
	conn, done, err := openReadOnly(ctx, file, path)
	if err == nil {
		defer done()
		err = checkCopy(ctx, conn)
	}
	n := 0
	if err == nil {
		n, err = count(ctx, conn, "users")
	}
	if sqlite.Corrupt(err) {
		return false, nil
	}
	return n > 0, err
}

// bytesOf is the size of the database at path for the log, 0 when not known.
func bytesOf(path string) uint64 {
	size, _ := sizeOf(path)
	return size
}

// create makes an empty file for a new database, for its mode and owner.
func create(path string) error {
	if err := removeSides(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = fsutil.MatchOwner(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// copiedMark is beside a database whose newest copy was made for an update that
// has not succeeded yet. A service whose update fails is started again and
// again, and a copy each time would push out those from before.
func copiedMark(path string) string { return path + ".copied" }

// copiedFor is how long the mark counts: a release that doesn't know it may
// have run in between. That is also its limit: when an update failed, an older
// release then wrote to the database, and the fixed update comes the same day,
// the copy lacks what was written since.
const copiedFor = 24 * time.Hour

// copyBound is how long an update waits for its copy. It can do without one.
// Nothing bounds the check before it: one that is cut would leave a big
// database on a slow disk closed for good. A variable for the tests.
var copyBound = 10 * time.Minute

// copyBeforeMigrating makes a copy when migrations are pending. Without one they
// are applied all the same, each in a transaction; only damage stops them.
func copyBeforeMigrating(ctx context.Context, conn *sql.DB, path string, log *logger.Logger) error {
	if yes, err := pending(ctx, conn); err != nil || !yes {
		return err
	}
	if hasCopy(ctx, path) {
		return nil
	}
	log.Info("The database is copied before it is updated.", "file", path, "bytes", bytesOf(path))
	cctx, cancel := context.WithTimeout(ctx, copyBound)
	defer cancel()
	err := rotate(cctx, conn, path)
	if sqlite.Corrupt(err) {
		return damagedError(path, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		log.Warn("The database is updated without a copy of it.", "file", path, "error", err)
		return nil
	}
	if err := fsutil.WriteFileOwned(copiedMark(path), nil, 0o600, tempPrefix(path)+"-*.tmp"); err != nil {
		log.Warn("The copy made before an update can't be marked, so the next start may make another.", "error", err)
	}
	did("marked")
	return nil
}

// hasCopy reports whether the newest copy was made for this update and is sound.
func hasCopy(ctx context.Context, path string) bool {
	mark, err := os.Lstat(copiedMark(path))
	if err != nil || time.Since(mark.ModTime()).Abs() > copiedFor {
		return false
	}
	c, done, err := openReadOnly(ctx, copyName(path, 1), path)
	if err != nil {
		return false
	}
	defer done()
	ours, err := migrated(ctx, c)
	return err == nil && ours && sqlite.Check(ctx, c) == nil
}

// migrated reports whether a release of Winterflow made this database.
func migrated(ctx context.Context, c *sql.DB) (bool, error) {
	for _, table := range []string{"schema_migrations", "bun_migrations"} {
		if has, err := hasTable(ctx, c, table); err != nil || has {
			return has, err
		}
	}
	return false, nil
}

// pending reports whether this build has a migration the database lacks.
func pending(ctx context.Context, c *sql.DB) (bool, error) {
	if has, err := hasTable(ctx, c, "schema_migrations"); err != nil || !has {
		return err == nil, err
	}
	fsys, err := migrations.FS(backend.SQLite)
	if err != nil {
		return false, err
	}
	all, err := migrate.Load(fsys)
	if err != nil {
		return false, err
	}
	for _, m := range all {
		var n int
		if err := c.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = ?`, m.Version).Scan(&n); err != nil {
			return false, err
		}
		if n == 0 {
			return true, nil
		}
	}
	return false, nil
}
