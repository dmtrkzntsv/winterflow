package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/localdb"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

// Database is a server's own database while it is open.
type Database struct {
	Conn *db.DB
	Path string
	// Damaged: it is used although it is damaged, and no copies are made of it.
	Damaged bool
}

// CloseAfter closes the database once ctx is done. The channel it answers is
// closed after that: until then the file can't be opened again.
func (d *Database) CloseAfter(ctx context.Context) <-chan struct{} {
	closed := make(chan struct{})
	context.AfterFunc(ctx, func() {
		defer guard.Recover(ctx)
		defer close(closed)
		shutdown(d.Conn)
	})
	return closed
}

// Close closes the database and waits until it lets go of the file.
func (d *Database) Close() { shutdown(d.Conn) }

// openStandaloneDB opens the database of a server that is not connected to
// Winterflow cloud. One that had an account and is missing now, or lacks it, is
// an error and never a new one: whoever came first could claim the server. A
// damaged one is an error too where a copy could take its place, since an older
// copy may let somebody in who was removed. Without a sound copy it is used as it
// is, and owner.damage says what is wrong with it.
//
// One that was disconnected from the cloud has an owner whether or not that is
// marked, and only the database that the disconnect gave one is opened.
func openStandaloneDB(ctx context.Context, log *logger.Logger, cfg *config.ServerConfig) (_ *db.DB, _ *owner, err error) {
	disconnect := ""
	if cfg.IsDisconnected() {
		d, err := serverstate.ReadDisconnected(cfg.GetAgentDataDir())
		if err != nil {
			return nil, nil, fmt.Errorf("what disconnected this server can't be read: %w", err)
		}
		if d == nil || !d.Finished {
			return nil, nil, errors.New("This server's disconnect from Winterflow cloud is not finished.")
		}
		disconnect = d.ID
	}
	o := &owner{dir: cmp.Or(cfg.GetHubCertDir(), "."), log: log, left: disconnect != ""}
	mark, err := serverstate.ReadMark(o.dir)
	if err != nil {
		return nil, nil, fmt.Errorf("whether it has an owner can't be read: %w", err)
	}
	owned := o.left || mark != nil && mark.State == serverstate.Owned
	var conn *db.DB
	if path := cfg.DatabasePath(); path == "" {
		conn, err = db.Open(log, cfg.GetDbURL())
	} else {
		if mark != nil && !owned && lost(path) {
			hint := cmp.Or(restoreHint(ctx, cfg, path), " There is no copy of the database.")
			return nil, nil, fmt.Errorf("The database %s is missing. It was lost while the first account of this server was made, and maybe with it. Put it back. If nobody has an account here, delete %s and start Winterflow again: then whoever opens it first can register.%s",
				path, filepath.Join(o.dir, serverstate.MarkFile), hint)
		}
		conn, err = localdb.Open(ctx, path, localdb.Options{Log: log, NeedAccount: owned, Damaged: func(damage error) { o.damage = damage }})
		if errors.Is(err, localdb.ErrMissing) {
			also := ""
			if len(localdb.Copies(path)) > 0 { // they say that there was a database
				also = " and the copies"
			}
			err = fmt.Errorf("%w Winterflow doesn't make a new one, which anybody could register on. Put the database back.%s", err, o.startOver(also))
		}
		if errors.Is(err, localdb.ErrMissing) || sqlite.Corrupt(err) {
			err = fmt.Errorf("%w%s", err, restoreHint(ctx, cfg, path))
		}
	}
	if err != nil {
		return nil, nil, err
	}
	done := false // also after a panic, which the caller may catch
	defer func() {
		if !done {
			shutdown(conn) // it is tried again
		}
	}()
	o.conn = conn
	if o.users, err = userrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return nil, nil, err
	}
	n, err := o.users.CountUsers(ctx)
	switch {
	case err != nil:
		return nil, nil, err
	case n == 0 && owned:
		return nil, nil, errors.New("The database in DATABASE_URL has no account, but this server had one. Winterflow doesn't go on with it, since anybody could register. Name the right database in DATABASE_URL." + o.startOver(""))
	case n > 0 && (mark == nil || mark.State != serverstate.Owned):
		o.markOwned()
	}
	if disconnect != "" {
		has, err := localdb.DisconnectOf(ctx, conn.SQL)
		if err != nil {
			return nil, nil, err
		}
		if has != disconnect {
			// A copy from before, or another server's.
			return nil, nil, fmt.Errorf("The database %s is not the one this server got when it was disconnected from Winterflow cloud. Put that one back.%s", cfg.DatabasePath(), restoreHint(ctx, cfg, cfg.DatabasePath()))
		}
	}
	err = takeAgentsVariables(ctx, conn, cfg, log)
	if o.damage != nil && sqlite.Corrupt(err) {
		// It would fail at each try, and the agent refuses an older revision.
		log.Error("The database is damaged where the shared variables are, so the agent's can't be compared with them or taken. The apps keep the agent's. Those in the web UI can be missing or older, and changing them there can fail or give the apps the older ones.", "error", err)
		err = nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("the agent's newer shared variables can't be taken: %w", err)
	}
	done = true
	return conn, o, nil
}

// restoreHint names the command that restores a copy, where one is sound, and
// says so where none is. Without copies the error has said that.
func restoreHint(ctx context.Context, cfg *config.ServerConfig, path string) string {
	if len(localdb.Copies(path)) == 0 {
		return ""
	}
	sound, err := localdb.SoundCopy(ctx, path)
	switch {
	case err != nil:
		return fmt.Sprintf(" Whether a copy of the database is sound can't be checked: %v.", err)
	case !sound:
		return " No copy of the database is sound."
	}
	return " To restore the newest good copy, stop Winterflow and run: " + cfg.GetRestoreCommand()
}

// shutdown closes the database and waits until it lets go of the file, which a
// query that is under way still has. Until then it can't be opened again.
func shutdown(conn *db.DB) {
	_ = conn.Shutdown()
	for end := time.Now().Add(consolePrepareTimeout); conn.SQL.Stats().OpenConnections > 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}

// lost reports whether there is no database at path, or nothing in it.
func lost(path string) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist) // Open tells the rest
	}
	wal, err := os.Stat(path + "-wal")
	return fi.Size() == 0 && (err != nil || wal.Size() == 0)
}

// owner keeps the mark that says a standalone's database has an account.
type owner struct {
	dir   string // the certificates'
	conn  *db.DB
	users *userrepo.Repo
	log   *logger.Logger
	mu    sync.Mutex // one first account at a time
	// damage is what is wrong with a database that is used all the same.
	damage error
	// left: the server was disconnected from the cloud. Nobody can register on
	// it, not even without the mark.
	left bool
}

// startOver says how to give up the accounts on purpose, and what has to go
// besides the mark.
func (o *owner) startOver(also string) string {
	if o.left {
		return ""
	}
	return fmt.Sprintf(" To start over without it and its accounts, delete %s%s: then whoever opens Winterflow first can register.", filepath.Join(o.dir, serverstate.MarkFile), also)
}

// making runs a transaction that may make the first account between the marks
// for that: wherever the process ends, a database that is lost afterwards is
// known to have had an owner, or maybe to have.
func (o *owner) making(ctx context.Context, create func() error) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, err := o.users.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return create()
	}
	mark, err := serverstate.ReadMark(o.dir)
	if err == nil && mark != nil && mark.State == serverstate.Owned {
		err = errors.New("the database had an account")
	}
	if err == nil {
		err = o.write(serverstate.Claiming)
	}
	if err != nil {
		return fmt.Errorf("mark the database as one with an owner: %w", err)
	}
	if err := create(); err != nil {
		return err
	}
	if o.conn.Driver == backend.SQLite {
		// Synced, so that no power cut leaves the mark without the account.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, err := o.conn.SQL.ExecContext(cctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			o.log.Warn("The database was not synced after the first account. The next start goes on from there.", "error", err)
			return nil
		}
	}
	o.markOwned()
	return nil
}

func (o *owner) markOwned() {
	if err := o.write(serverstate.Owned); err != nil {
		o.log.Warn("That this server has an owner can't be written down. It is tried again at the next start.", "file", filepath.Join(o.dir, serverstate.MarkFile), "error", err)
	}
}

func (o *owner) write(state string) error {
	id, _ := cert.AgentIdentityID(o.dir)
	return serverstate.WriteMark(o.dir, serverstate.Mark{ServerID: id, State: state})
}

const (
	// copyEvery is how old the newest copy of the database gets. Somewhat less
	// than a day, since it is looked at once an hour.
	copyEvery = 23*time.Hour + 30*time.Minute
	// copyTimeout bounds one copy, which has the database for itself: nobody can
	// sign in and nothing is recorded meanwhile. One that takes longer is tried
	// again the next day.
	copyTimeout = 2 * time.Minute
)

// startDailyCopy copies the database once a day. It has an hourly loop of its
// own, so that the other jobs don't wait for it.
func startDailyCopy(ctx context.Context, cfg *config.ServerConfig, d *Database, log *logger.Logger) {
	c := &dailyCopy{db: d, adopted: filepath.Join(cfg.GetAgentDataDir(), ConsoleDBFile), now: time.Now}
	startHourlyMaintenance(ctx, log, hourlyJob{name: "database copy", run: c.run, atMost: copyTimeout})
}

type dailyCopy struct {
	db *Database
	// adopted is the database of an older release that was taken over and
	// renamed. The first copy takes its place.
	adopted string
	now     func() time.Time
	failed  time.Time
}

// run makes a copy when it is time. After a failure, such as a full disk, it
// waits a day too, so the log has one line a day.
func (c *dailyCopy) run(ctx context.Context) error {
	recent := func(at time.Time) bool { return c.now().Sub(at).Abs() < copyEvery }
	if all := localdb.Copies(c.db.Path); len(all) > 0 && recent(all[0].At) || recent(c.failed) {
		return nil
	}
	if err := localdb.Copy(ctx, c.db.Conn, c.db.Path); err != nil {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			c.failed = c.now()
		}
		return err
	}
	return localdb.RemoveAdopted(c.adopted)
}
