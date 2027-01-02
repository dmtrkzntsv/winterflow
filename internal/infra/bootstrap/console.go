package bootstrap

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/dto"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/alertrules"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/localdb"
	alertrepo "winterflow/internal/infra/db/repository/alert"
	"winterflow/internal/infra/db/repository/identity"
	serverrepo "winterflow/internal/infra/db/repository/server"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

const (
	// ConsoleDBFile, in the agent's data folder, was the local UI's own database
	// in older releases. It is adopted once as the server's.
	ConsoleDBFile = "console.sqlite"

	// consoleUserName is the one account of a connected server's local UI:
	// whoever signs in with a recovery key.
	consoleUserName = "Recovery key"
	// consoleProvider is that account's; its external id is the server's id,
	// which moves with the server (identity.RekeyServer).
	consoleProvider = identity.RecoveryProvider

	// consolePrepareTimeout bounds what is written at a start.
	consolePrepareTimeout = time.Minute
)

// ConsoleInput is what the local UI of a connected server is built from.
type ConsoleInput struct {
	Cfg *config.ServerConfig
	// ServerID is the id the server was enrolled under.
	ServerID string
	Keys     *recoverykeys.Store
	// Vars reads the shared variables the cloud last sent the agent.
	Vars func() (sharedvars.Snapshot, error)
	// AlertRules are the organization's alert rules, as the cloud last sent
	// them to the agent; nil for none.
	AlertRules *alertrules.Store
	CloudState func() model.CloudState
	// SameConnection reports whether the server still has the connection to the
	// cloud that the agent started with; nil means yes.
	SameConnection func() bool
	// Command makes a recovery key on this server, as it can be typed there.
	Command string
	// SetHistory gives the agent the database to answer history.list from,
	// until unset is called; nil means nobody asks.
	SetHistory func(appagent.HistorySource) (unset func())
	Log        *logger.Logger
}

// Console is what the local UI of a connected server has beyond the other
// Deps.
type Console struct {
	ServerID string
	// UserID is the account every session belongs to. It has no password and
	// no address.
	UserID string
	// Name is the machine's host name, without a domain.
	Name string
	Keys *recoverykeys.Store
	// Command makes a key on the server, as it can be typed there.
	Command string
	// Sessions signs in with a key. It is the only thing that authenticates
	// a request here: Deps.Authn does not look at the keys.
	Sessions   *KeySessions
	Vars       func() (sharedvars.Snapshot, error)
	CloudState func() model.CloudState
	// AlertRulesSent reports whether the cloud ever sent this server's alert
	// rules, which may be none.
	AlertRulesSent func() bool
	// Reconnected reports that the server was connected to the cloud again
	// since the agent started: until it restarts, keys made since open nothing.
	Reconnected func() bool
	// Closed is closed once the database is, after ctx's end. Until then it
	// can't be opened again.
	Closed <-chan struct{}
}

// firstLabel is the host's name without its domain: the sign-in page tells it to
// anybody.
func firstLabel(host string) string {
	label, _, _ := strings.Cut(host, ".")
	return label
}

// BootstrapConsole wires the API of a connected server's local UI beside its
// agent, which takes the commands from b. Unlike BootstrapStandalone it leaves
// nothing that anybody could claim, and it answers every failure instead of
// ending the process: the agent goes on without the UI. It may then be called
// again; once it succeeded, what it started runs until ctx is done. A panic on
// one of its goroutines goes to ctx's guard (pkg/guard).
func BootstrapConsole(ctx context.Context, b bus.Bus, in ConsoleInput) (*Deps, error) {
	if in.ServerID == "" {
		return nil, errors.New("the server's id is not known")
	}
	database, userID, err := openConsoleDB(ctx, in)
	if err != nil {
		return nil, err
	}
	conn := database.Conn
	ctx, cancel := context.WithCancel(ctx)
	done := false // also after a panic, which the caller may catch
	defer func() {
		if !done {
			cancel()
			shutdown(conn)
		}
	}()
	alerts, err := alertrepo.New(conn.Tx, conn.Driver, in.Log, util.GenerateID)
	if err != nil {
		return nil, err
	}
	// Before the evaluator reads which alerts are firing.
	followAlertRules(ctx, alerts, in.AlertRules, in.ServerID, in.Log)
	deps, _, err := wireCore(ctx, b, conn, in.Cfg, in.Log, WithoutCloudOwned())
	if err != nil {
		return nil, err
	}
	unset := func() {}
	if in.SetHistory != nil {
		unset = in.SetHistory(appagent.NewHistorySource(in.ServerID, deps.MetricRepository, deps.CommandRunRepository))
	}
	closed := make(chan struct{})
	context.AfterFunc(ctx, func() {
		defer guard.Recover(ctx)
		defer close(closed)
		unset()
		cancel()
		database.Close()
	})
	done = true // ctx's end closes it from here on
	sessions := &KeySessions{tokens: deps.Authn, keys: in.Keys, userID: userID, log: in.Log}
	startHourlyMaintenance(ctx, in.Log, hourlyJob{name: "recovery keys: forget those whose sessions ended", run: sessions.Forget})
	startDailyCopy(ctx, in.Cfg, database, in.Log)
	deps.Database = database
	hostname, _ := os.Hostname()
	deps.Console = &Console{ServerID: in.ServerID, UserID: userID, Name: firstLabel(hostname), Keys: in.Keys, Command: in.Command, Sessions: sessions, Vars: in.Vars, CloudState: in.CloudState, Closed: closed,
		AlertRulesSent: func() bool { return alertRulesSent(in.AlertRules, in.ServerID) },
		Reconnected:    func() bool { return in.SameConnection != nil && !in.SameConnection() }}
	return deps, nil
}

// openConsoleDB opens the server's database, with the local UI's account and
// this server in it, and makes it where it is missing. What it holds of an
// earlier id of this server, which was connected again, moves to the new one.
func openConsoleDB(ctx context.Context, in ConsoleInput) (_ *Database, userID string, err error) {
	path := in.Cfg.DatabasePath()
	if !in.Cfg.DatabaseNamed() {
		if err := checkOwn(ctx, path); err != nil {
			return nil, "", err
		}
	}
	conn, err := localdb.Open(ctx, path, localdb.Options{
		Log: in.Log, AdoptFrom: filepath.Join(in.Cfg.GetAgentDataDir(), ConsoleDBFile), ServerID: in.ServerID, AutoRestore: true,
	})
	if err != nil {
		return nil, "", err
	}
	done := false
	defer func() {
		if !done {
			shutdown(conn)
		}
	}()
	// The server left the cloud, which only its data folder says.
	if owned, err := converted(ctx, conn, in.ServerID, in.Log); err != nil {
		return nil, "", fmt.Errorf("prepare the database: %w", err)
	} else if owned {
		data := in.Cfg.GetAgentDataDir()
		return nil, "", fmt.Errorf("%s belongs to this server as a standalone: it was disconnected from Winterflow cloud. But %s, which says so, is not there, so the server started as a connected one. The database was left as it is. Check that the disk with %s is mounted, then restart Winterflow.", path, filepath.Join(data, serverstate.DisconnectedFile), data)
	}
	if userID, err = prepareConsoleDB(ctx, conn, in); err != nil {
		return nil, "", fmt.Errorf("prepare the database: %w", err)
	}
	done = true
	return &Database{Conn: conn, Path: path}, userID, nil
}

// checkOwn refuses the file with the default name when it is a standalone's:
// early releases could be installed both on one machine, where the standalone
// had its database in the agent's data folder.
func checkOwn(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, consolePrepareTimeout)
	defer cancel()
	foreign, err := localdb.Foreign(ctx, path)
	if err != nil {
		return fmt.Errorf("whose database %s is can't be read: %w", path, err)
	}
	if foreign {
		return fmt.Errorf("%s is the database of another Winterflow on this machine, a standalone with its own accounts, while this one is connected to Winterflow cloud. Nothing in it was changed. Remove one of the two, or give this one a file of its own: add the line DATABASE_URL=sqlite:// with that file's full path to its settings and restart it. If the standalone is gone for good and its history should stay, put this file's path there.", path)
	}
	return nil
}

// prepareConsoleDB makes the database a connected server's.
func prepareConsoleDB(ctx context.Context, conn *db.DB, in ConsoleInput) (userID string, err error) {
	certPEM, expires := consoleServerCert(in.Cfg)
	return prepareConnected(ctx, conn, in.ServerID, certPEM, expires, in.Log)
}

// PrepareConnected makes the database that of the connected server serverID, as
// its local UI does when it opens it: with the recovery keys' account, its
// organization and the server, where they are missing, and with what it holds of
// an earlier id of this server moved to this one. Nobody can claim it then.
//
// One that was converted for this server's disconnect has its owner and is left
// alone.
func PrepareConnected(ctx context.Context, conn *db.DB, serverID string) error {
	log := quietLog()
	if done, err := converted(ctx, conn, serverID, log); err != nil || done {
		return err
	}
	_, err := prepareConnected(ctx, conn, serverID, nil, time.Now(), log)
	return err
}

// converted reports whether the database has the owner it got when serverID was
// disconnected: a server that is connected again has another id.
func converted(ctx context.Context, conn *db.DB, serverID string, log *logger.Logger) (bool, error) {
	ids, err := identity.New(conn.Tx, conn.Driver)
	if err != nil {
		return false, err
	}
	if id, err := ids.DisconnectID(ctx); err != nil || id == "" {
		return false, err
	}
	servers, err := serverrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return false, err
	}
	if known, err := serverExists(servers)(ctx, serverID); err != nil || !known {
		return false, err
	}
	users, err := userrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return false, err
	}
	_, err = users.GetByConnectedAccount(ctx, consoleProvider, serverID)
	if errors.Is(err, model.ErrorUserNotFound) {
		return true, nil
	}
	return false, err
}

// prepareConnected adds the account and the server where they are missing, in
// one transaction. So nothing that could be claimed is ever in it, whenever the
// process ends. Nothing of the server's traffic may run yet. certPEM is recorded
// with a server that is added.
func prepareConnected(ctx context.Context, conn *db.DB, serverID string, certPEM []byte, expires time.Time, log *logger.Logger) (userID string, err error) {
	if serverID == "" {
		return "", errors.New("the server's id is not known")
	}
	servers, err := serverrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return "", err
	}
	users, err := userrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return "", err
	}
	known, err := serverExists(servers)(ctx, serverID)
	if err != nil {
		return "", err
	}
	if !known {
		if known, err = takeOver(ctx, conn, servers, serverID, log); err != nil {
			return "", err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, consolePrepareTimeout)
	defer cancel()
	err = conn.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := servers.ClearPendingRegistrations(ctx); err != nil {
			return err
		}
		user, err := users.FindOrCreateUser(ctx, dto.UserDTO{Name: consoleUserName, Provider: consoleProvider, AccountID: serverID})
		if err != nil {
			return err
		}
		userID = user.ID
		if known {
			// The server may be a former owner's of a standalone.
			if owns, err := servers.UserOwnsServer(ctx, userID, serverID); err != nil || owns {
				return err
			}
			return users.JoinOrganizationOf(ctx, userID, serverID)
		}
		orgID, err := users.PrimaryOrganizationID(ctx, userID)
		if err != nil {
			return err
		}
		return registerConsoleServer(ctx, servers, orgID, serverID, certPEM, expires)
	})
	return userID, err
}

// takeOver moves what the database holds of the server's earlier id to its new
// one, and answers whether there was one. Everybody is signed out. The alert
// rules are the earlier connection's and go first: an end in between leaves the
// old id, and this is done again.
func takeOver(ctx context.Context, conn *db.DB, servers *serverrepo.Repo, serverID string, log *logger.Logger) (bool, error) {
	old, has, err := servers.FirstServerID(ctx)
	if err != nil || !has {
		return false, err
	}
	ids, err := identity.New(conn.Tx, conn.Driver)
	if err != nil {
		return false, err
	}
	alerts, err := alertrepo.New(conn.Tx, conn.Driver, log, util.GenerateID)
	if err != nil {
		return false, err
	}
	if err := alerts.ReplaceRules(ctx, old, nil, nil); err != nil {
		return false, err
	}
	if err := ids.RekeyServer(ctx, old, serverID); err != nil {
		return false, err
	}
	log.Info("The history in the database was recorded under another server id, and now belongs to this server.", "old_id", old, "server_id", serverID)
	return true, nil
}

// registerConsoleServer adds the server to the organization. The code exists
// only inside the caller's transaction.
func registerConsoleServer(ctx context.Context, servers *serverrepo.Repo, orgID, serverID string, certPEM []byte, expires time.Time) error {
	code := util.GenerateID()
	hostname, _ := os.Hostname()
	if err := servers.RegisterServer(ctx, dto.ServerRegistrationDTO{
		ServerID: serverID, CertificateID: util.GenerateID(), Hostname: hostname,
		Code: code, ExpiresAt: time.Now().Add(time.Hour),
		Certificate: certPEM, CertificateExpiresAt: expires,
	}); err != nil {
		return err
	}
	_, err := servers.ClaimServer(ctx, dto.ClaimServerDTO{Code: code, OrganizationID: orgID})
	return err
}

// consoleServerCert is the certificate to record with the server, which
// nothing here checks anything against: the agent's, else the local UI's, else
// none.
func consoleServerCert(cfg *config.ServerConfig) ([]byte, time.Time) {
	for _, path := range []string{cfg.GetAgentCertPath(), filepath.Join(cfg.GetHubCertDir(), cert.ConsoleCertFile)} {
		f, err := fsutil.OpenRegular(path)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, 64<<10))
		_ = f.Close()
		if block, _ := pem.Decode(data); err == nil && block != nil {
			if c, err := x509.ParseCertificate(block.Bytes); err == nil {
				return data, c.NotAfter
			}
		}
	}
	return nil, time.Now()
}

// anyTunnel lets every save with a Cloudflare address through: who publishes
// what is in the cloud's database, and the agent refuses what may not change
// from here.
type anyTunnel struct{}

var _ port.TunnelClaims = anyTunnel{}

func (anyTunnel) CheckTunnel(context.Context, string, string, []string) error { return nil }
func (anyTunnel) ClaimTunnel(context.Context, string, string, []string) error { return nil }
func (anyTunnel) EndGraceTunnel(context.Context, string, string, []string, time.Time) error {
	return nil
}
