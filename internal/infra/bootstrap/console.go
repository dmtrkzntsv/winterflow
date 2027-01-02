package bootstrap

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/dto"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/repository/identity"
	serverrepo "winterflow/internal/infra/db/repository/server"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

const (
	// ConsoleDBFile is the local UI's database in the agent's data folder: an
	// index of the agent's files, sessions and metric samples. Without it
	// nothing but those is lost.
	ConsoleDBFile = "console.sqlite"
	// brokenDBFile is what a corrupt one is renamed to.
	brokenDBFile = ConsoleDBFile + ".broken"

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
	Vars       func() (sharedvars.Snapshot, error)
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
	conn, userID, err := openConsoleDB(ctx, in)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	deps, _, err := wireCore(ctx, b, conn, in.Cfg, in.Log, WithoutCloudOwned())
	if err != nil {
		cancel()
		_ = conn.Shutdown()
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
		_ = conn.Shutdown()
	})
	sessions := &KeySessions{tokens: deps.Authn, keys: in.Keys, userID: userID, log: in.Log}
	startHourlyMaintenance(ctx, in.Log, hourlyJob{name: "recovery keys: forget those whose sessions ended", run: sessions.Forget})
	hostname, _ := os.Hostname()
	deps.Console = &Console{ServerID: in.ServerID, UserID: userID, Name: firstLabel(hostname), Keys: in.Keys, Command: in.Command, Sessions: sessions, Vars: in.Vars, CloudState: in.CloudState, Closed: closed,
		Reconnected: func() bool { return in.SameConnection != nil && !in.SameConnection() }}
	return deps, nil
}

// setAside are the databases renamed since the process started. Each is at
// most once, so a disk that spoils every file does not end in a loop.
var setAside sync.Map

// openConsoleDB opens the local UI's database, with its account and this
// server in it, and makes it where it is missing. One of another server id is
// removed first: the server was enrolled again, maybe by somebody else, and
// neither its sessions nor its history are theirs.
func openConsoleDB(ctx context.Context, in ConsoleInput) (*db.DB, string, error) {
	path := filepath.Join(in.Cfg.GetAgentDataDir(), ConsoleDBFile)
	conn, userID, err := prepareConsoleDB(ctx, path, in)
	if errors.Is(err, errOtherServer) {
		in.Log.Info("The local UI's database is another server id's, so a new one is made.", "file", path)
		if err := moveDB(path, ""); err != nil {
			return nil, "", err
		}
		conn, userID, err = prepareConsoleDB(ctx, path, in)
	}
	if !sqlite.Corrupt(err) {
		return conn, userID, err
	}
	if _, again := setAside.LoadOrStore(path, true); again {
		return nil, "", err
	}
	broken := filepath.Join(filepath.Dir(path), brokenDBFile)
	in.Log.Warn("The local UI's database is damaged. It is set aside and a new one is made, so everybody has to sign in again.", "set_aside_as", broken, "error", err)
	if err := moveDB(path, broken); err != nil {
		return nil, "", err
	}
	return prepareConsoleDB(ctx, path, in)
}

// moveDB renames the database at path, with the files SQLite keeps beside it,
// to another name, or removes it when that is "". The database itself goes
// last, so that a crash in between leaves something to do this with again.
func moveDB(path, to string) error {
	for _, suffix := range []string{"-shm", "-wal", ""} {
		var err error
		if to == "" {
			err = os.Remove(path + suffix)
		} else if err = os.Rename(path+suffix, to+suffix); errors.Is(err, fs.ErrNotExist) {
			err = os.Remove(to + suffix) // an earlier one's does not belong to this
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// RemoveConsoleDB removes the local UI's database, and one that was set aside,
// from the agent's data folder: what it knows of is the earlier owner's. A
// process that still has it open goes on with a file that has no name any more.
func RemoveConsoleDB(dataDir string) error {
	for _, name := range []string{ConsoleDBFile, brokenDBFile} {
		if err := moveDB(filepath.Join(dataDir, name), ""); err != nil {
			return err
		}
	}
	fsutil.SyncDir(dataDir)
	return nil
}

// errOtherServer: the database belongs to another server id.
var errOtherServer = errors.New("the database belongs to another server")

// prepareConsoleDB opens the database at path and adds the account and the
// server where they are missing, in one transaction. So nothing that could be
// claimed is ever in it, whenever the process ends.
func prepareConsoleDB(ctx context.Context, path string, in ConsoleInput) (_ *db.DB, userID string, err error) {
	// Made here first, for its mode: it holds sessions and plain values, and
	// SQLite gives the files beside it the same one. One that is there may be
	// SQLite's own, readable for all: a process whose database was removed
	// makes it again with its next connection.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, "", err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, "", err
	}
	err = f.Chmod(0o600)
	_ = f.Close()
	if err != nil {
		return nil, "", err
	}
	conn, err := db.Open(in.Log, sqlite.Scheme+path, sqlite.Hardy)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if err != nil {
			_ = conn.Shutdown()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, consolePrepareTimeout)
	defer cancel()
	servers, err := serverrepo.New(conn.Tx, conn.Driver, in.Log)
	if err != nil {
		return nil, "", err
	}
	users, err := userrepo.New(conn.Tx, conn.Driver, in.Log)
	if err != nil {
		return nil, "", err
	}
	id, claimed, err := servers.FirstServerID(ctx)
	if err != nil {
		return nil, "", err
	}
	if claimed && id != in.ServerID {
		return nil, "", errOtherServer
	}
	err = conn.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := servers.ClearPendingRegistrations(ctx); err != nil {
			return err
		}
		user, err := users.FindOrCreateUser(ctx, dto.UserDTO{Name: consoleUserName, Provider: consoleProvider, AccountID: in.ServerID})
		if err != nil {
			return err
		}
		userID = user.ID
		if claimed {
			return nil
		}
		orgID, err := users.PrimaryOrganizationID(ctx, userID)
		if err != nil {
			return err
		}
		return registerConsoleServer(ctx, servers, orgID, in)
	})
	if err != nil {
		return nil, "", fmt.Errorf("prepare the database: %w", err)
	}
	return conn, userID, nil
}

// registerConsoleServer adds the server to the organization. The code exists
// only inside the caller's transaction.
func registerConsoleServer(ctx context.Context, servers *serverrepo.Repo, orgID string, in ConsoleInput) error {
	code := util.GenerateID()
	hostname, _ := os.Hostname()
	certPEM, expires := consoleServerCert(in.Cfg)
	if err := servers.RegisterServer(ctx, dto.ServerRegistrationDTO{
		ServerID: in.ServerID, CertificateID: util.GenerateID(), Hostname: hostname,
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
