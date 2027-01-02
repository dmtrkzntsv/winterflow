package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/localdb"
	alertrepo "winterflow/internal/infra/db/repository/alert"
	"winterflow/internal/infra/db/repository/identity"
	serverrepo "winterflow/internal/infra/db/repository/server"
	sharedvarrepo "winterflow/internal/infra/db/repository/sharedvar"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

// Conversion is what a server that leaves the cloud makes its database a
// standalone's with. It is never logged: the hash is a secret.
type Conversion struct {
	// ID is the disconnect's. The same one converts a database once.
	ID       string
	ServerID string
	// Email and PasswordHash (pkg password's) are what the owner signs in with.
	Email, PasswordHash string
	// PublicKey is the agent's, which the secrets are encrypted to.
	PublicKey string
	// Snapshot is what the cloud last sent the agent, nil for nothing. Another
	// server's counts as nothing.
	Snapshot *command.SyncVarsRequest
	// AlertRules is the alert rules the cloud last sent, none for a server that
	// got none. They go on. nil: that isn't known, so those in the database stay.
	AlertRules *command.AlertsSyncRequest
}

// OpenToConvert opens the database of a server whose disconnect id isn't
// finished, and makes it where there is none. As on a connected server a damaged
// one is replaced by its newest sound copy by itself: nobody can sign in to it
// yet whom an older copy could bring back.
func OpenToConvert(ctx context.Context, cfg *config.ServerConfig, serverID, id string, log *logger.Logger) (*Database, error) {
	return openToConvert(ctx, cfg, cfg.DatabasePath(), id, localdb.Options{
		Log: log, AdoptFrom: filepath.Join(cfg.GetAgentDataDir(), ConsoleDBFile), ServerID: serverID, AutoRestore: true,
	})
}

// OpenRehearsal is OpenToConvert for a copy of that server's database at path,
// and of the local UI's database of an older release at adoptFrom, before the
// server is disconnected. Damage is an error here: with an empty database in its
// place everything would succeed.
func OpenRehearsal(ctx context.Context, cfg *config.ServerConfig, path, adoptFrom, serverID string) (*Database, error) {
	return openToConvert(ctx, cfg, path, "", localdb.Options{Log: quietLog(), AdoptFrom: adoptFrom, ServerID: serverID})
}

func openToConvert(ctx context.Context, cfg *config.ServerConfig, path, id string, o localdb.Options) (*Database, error) {
	if !cfg.DatabaseNamed() {
		// Once converted it looks like the one of another standalone.
		ours := false
		if id != "" {
			var err error
			if ours, err = localdb.Converted(ctx, path, id); err != nil {
				return nil, err
			}
		}
		if !ours {
			if err := checkOwn(ctx, path); err != nil {
				return nil, err
			}
		}
	}
	conn, err := localdb.Open(ctx, path, o)
	if err != nil {
		return nil, err
	}
	return &Database{Conn: conn, Path: path}, nil
}

// ConvertDatabase gives a connected server's database an owner, in one
// transaction that is on the disk when it returns without an error. Afterwards
// one person can sign in and nobody can register; the history and the variables
// the apps are rendered with are as they were. An error before the commit
// changes nothing, and the server is a connected one as before.
//
// It may be called again and again. A database that has in.ID is not changed any
// more, whatever its owner did since: so an old request never sets a password
// again. Nothing of the server's traffic may run yet.
func ConvertDatabase(ctx context.Context, conn *db.DB, in Conversion) error {
	if in.ID == "" || in.ServerID == "" || in.PublicKey == "" {
		return errors.New("convert the database: the disconnect's id, the server's or its public key is missing")
	}
	ids, err := identity.New(conn.Tx, conn.Driver)
	if err != nil {
		return err
	}
	err = conn.Tx.WithTx(ctx, func(ctx context.Context) error {
		done, err := ids.DisconnectID(ctx)
		if err != nil || done == in.ID {
			return err
		}
		if err := convertDatabase(ctx, conn, ids, in); err != nil {
			return err
		}
		return ids.SetDisconnectID(ctx, in.ID)
	})
	if err != nil {
		return fmt.Errorf("convert the database: %w", err)
	}
	// Also when it was done before: that time may have ended right here.
	if err := syncDB(ctx, conn); err != nil {
		return fmt.Errorf("the converted database can't be synced to the disk: %w", err)
	}
	return nil
}

// convertDatabase runs in ConvertDatabase's transaction.
func convertDatabase(ctx context.Context, conn *db.DB, ids *identity.Repo, in Conversion) error {
	log := quietLog()
	servers, err := serverrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return err
	}
	users, err := userrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return err
	}
	repo, err := sharedvarrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return err
	}
	variables := sharedvars.New(&sharedvars.Deps{Repo: repo, Servers: servers, Log: log})

	userID, err := prepareConnected(ctx, conn, in.ServerID, nil, time.Now(), log)
	if err != nil {
		return err
	}
	// The history is that of the organization that has the server.
	orgID, err := variables.ServerOrg(ctx, in.ServerID)
	if err != nil {
		return err
	}
	// Before the organization moves: an empty one could have the new id.
	if err := users.ConvertToLocalOwner(ctx, userID, orgID, in.Email, in.PasswordHash); err != nil {
		return err
	}
	if err := ids.EndEverySignIn(ctx); err != nil {
		return err
	}
	// Noticed only later, a new key would delete every secret as one that nobody
	// can open.
	if err := servers.SetPublicKey(ctx, in.ServerID, in.PublicKey); err != nil {
		return err
	}
	if err := convertAlertRules(ctx, conn, in, log); err != nil {
		return err
	}
	s := in.Snapshot
	if s == nil || s.ServerID != in.ServerID {
		return nil
	}
	// Apps are rendered with these two as well.
	if s.ServerName != "" {
		if err := servers.RenameServer(ctx, in.ServerID, s.ServerName); err != nil {
			return err
		}
	}
	if s.OrgID != "" {
		if err := ids.RekeyOrganization(ctx, orgID, s.OrgID); err != nil {
			return err
		}
		orgID = s.OrgID
	}
	return variables.Import(ctx, orgID, in.ServerID, *s)
}

// convertAlertRules has the cloud's alert rules go on, as far as its local UI
// didn't take them: it may never have run. Firing alerts stay the same ones. No
// default rules come later. The rules' channels are the cloud's, so they notify
// this organization's default ones.
func convertAlertRules(ctx context.Context, conn *db.DB, in Conversion, log *logger.Logger) error {
	alerts, err := alertrepo.New(conn.Tx, conn.Driver, log, util.GenerateID)
	if err != nil {
		return err
	}
	r := in.AlertRules
	if r == nil {
		return alerts.NeverSeed(ctx)
	}
	if r.ServerID != in.ServerID { // an earlier connection's
		r = &command.AlertsSyncRequest{}
	}
	return alerts.ReplaceRules(ctx, in.ServerID, r.Rules, r.Overrides)
}

// syncDB has everything that was committed on the disk when it returns. SQLite
// syncs its log only then (synchronous=NORMAL); Postgres does at each commit.
func syncDB(ctx context.Context, conn *db.DB) error {
	if conn.Driver != backend.SQLite {
		return nil
	}
	var busy, frames, moved int
	if err := conn.SQL.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &moved); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("the database is in use")
	}
	return nil
}

// quietLog is for what answers all it has to say: the repositories log only
// failures they answer too.
func quietLog() *logger.Logger {
	return logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})
}
