package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/auth/password"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/localdb"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/hubfile"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

const disconnectName = "disconnect"

const disconnectUsage = `Takes this server out of Winterflow cloud. It becomes a server of its own again,
with an account that you choose here. It works also when the cloud can't be
reached. First everything is tried on a copy of the database.

Usage:
  %[1]s disconnect [flags]

Flags:
  --env-file PATH   this server's settings file (default: %[2]s)
  --yes             don't ask whether to go on. Without a terminal, this command
                    reads three lines: the email address, and the password twice
`

// noVariablesText is the one failure that has nothing to add.
const noVariablesText = "Winterflow cloud has not sent this server's variables yet. Try again once it has."

var errNoVariables = errors.New(noVariablesText)

// Variables for the tests.
var (
	// interruptible is the context that Ctrl-C and a closed terminal end, and the
	// end of a program that reads what this one prints.
	interruptible = func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	}
	// disconnectPoll is how often the running service's files are looked at.
	disconnectPoll = 200 * time.Millisecond
	// copyWait is how long the service may take for the copy, disconnectWait for
	// becoming a standalone.
	copyWait       = 2 * time.Minute
	disconnectWait = 2 * time.Minute
	// comesBack is how long the service may be away. Its units start it again
	// after 5 seconds.
	comesBack = 20 * time.Second

	roomFor      = localdb.RoomFor
	rehearsed    = func(*bootstrap.Database) {}
	beforeCommit = func() {}
	committed    = func() {}
)

// disconnect takes the server out of Winterflow cloud: it checks and rehearses
// everything without changing anything, asks, and then writes the one file that
// the service does the rest for. It returns the exit code.
func disconnect(p Program, args []string, stdout, stderr io.Writer) int {
	files := recoveryEnvFiles(p)
	flags := flag.NewFlagSet(disconnectName, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintf(stderr, disconnectUsage, p.Name, strings.Join(files, ", then ")) }
	envFile := flags.String("env-file", "", "")
	yes := flags.Bool("yes", false, "")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		flags.Usage()
		return 2
	}
	if *envFile != "" {
		files = []string{*envFile}
	}
	ctx, stop := interruptible()
	defer stop()
	return ended(p, flags, nil, leaveCloud(ctx, p, files, *yes, stdout, stderr), stderr)
}

// unchangedError is a failure from before anything was decided.
type unchangedError struct{ err error }

func (e unchangedError) Error() string {
	text := sentence(e.err.Error())
	if c := text[0]; c >= 'a' && c <= 'z' {
		text = strings.ToUpper(text[:1]) + text[1:]
	}
	if strings.Contains(text, "othing was changed") {
		return text
	}
	return text + " Nothing was changed."
}

func (e unchangedError) Unwrap() error { return e.err }

// unchanged is err for whoever runs the command.
func unchanged(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil || errors.Is(err, errUnchanged):
		return errUnchanged
	case errors.Is(err, errNoVariables):
		return errNoVariables
	}
	return unchangedError{err}
}

// leaving is a server that is taken out of Winterflow cloud.
type leaving struct {
	s              *settings
	cfg            *config.ServerConfig // as it will be
	stdout, stderr io.Writer
	db             string // the database's file, without links
	serverID       string
	hadDatabase    bool // when it was copied
	tried          bool // by the service itself, what it has to write
	use            dockercompose.CloudUse
}

// account is what its owner signs in with.
type account struct{ email, password string }

func leaveCloud(ctx context.Context, p Program, files []string, yes bool, stdout, stderr io.Writer) error {
	l, before, err := findLeaving(p, files, stdout, stderr)
	if err != nil {
		return unchanged(ctx, err)
	}
	if before != nil {
		return l.again(ctx, before)
	}
	ask := newAsker(stdout)
	if !yes && !ask.terminal {
		return unchanged(ctx, errors.New("There is no terminal to ask on. To go on without being asked, add --yes, and give this command three lines to read: the email address, and the password twice"))
	}
	release, err := lockChange(l.dataDir(), false, "", stderr)
	if err != nil {
		return unchanged(ctx, err)
	}
	// The service does the rest, and may be connected again after that.
	released := false
	unlock := func() {
		if !released {
			released = true
			release()
		}
	}
	defer unlock()
	// Another command may have ended just now.
	before, err = serverstate.ReadDisconnected(l.dataDir())
	if err != nil {
		return unchanged(ctx, err)
	}
	if before != nil {
		unlock()
		return l.again(ctx, before)
	}
	d, err := l.decide(ctx, ask, yes)
	if err != nil {
		return unchanged(ctx, err)
	}
	fingerprint := consoleInfo(l.cfg).Fingerprint
	ran := l.mayRun()
	beforeCommit()
	if err := ctx.Err(); err != nil {
		return errUnchanged
	}
	if err := serverstate.Commit(l.dataDir(), *d, l.cfg.GetAgentKeyPath()); err != nil {
		// It may be there all the same.
		if now, rerr := serverstate.ReadDisconnected(l.dataDir()); rerr != nil || now == nil || now.ID != d.ID {
			return unchanged(ctx, fmt.Errorf("the disconnect can't be written down: %w", err))
		}
	}
	// Once more: it may have been started since, or may have ended for this.
	ran = l.mayRun() || ran
	unlock()
	fmt.Fprintln(stdout, "\nThis server is disconnected from Winterflow cloud.")
	committed()
	if !ran {
		l.sayStart(d.Email)
		return nil
	}
	fmt.Fprintln(stdout, "Winterflow restarts as a standalone now. This can take some minutes.")
	return l.wait(ctx, d, fingerprint, true)
}

// findLeaving finds the server that the first of files describes, with the
// folders its service has, and its disconnect when it has one. Without one it is
// surely connected.
func findLeaving(p Program, files []string, stdout, stderr io.Writer) (*leaving, *serverstate.Disconnected, error) {
	s, file, err := firstSettings(files)
	if err != nil {
		return nil, nil, err
	}
	here, err := os.Getwd()
	if err != nil {
		return nil, nil, err
	}
	s.useServiceFolder(p, here)
	if err := s.applyForKeys(here); err != nil {
		return nil, nil, err
	}
	s.unit = unitName(p, s)
	cfg := config.NewServerConfig("disconnected")
	l := &leaving{s: s, cfg: cfg, stdout: stdout, stderr: stderr}
	// Never made here: their disk may not be mounted.
	if err := folderThere("data", l.dataDir(), file); err != nil {
		return nil, nil, err
	}
	d, err := serverstate.ReadDisconnected(l.dataDir())
	if err != nil {
		return nil, nil, fmt.Errorf("whether this server was disconnected from Winterflow cloud can't be checked: %w", err)
	}
	if d != nil {
		if !d.Finished { // its database may be what it waits for
			err = s.useLocalDatabase(here)
		}
		return l, d, err
	}
	agent := p
	agent.Connected = p.Connected || samePath(file, agentEnvFile)
	switch isConnected, err := connected(agent, cfg); {
	case err != nil:
		return nil, nil, fmt.Errorf("whether this server is connected to Winterflow cloud can't be checked: %w", err)
	case !isConnected:
		return nil, nil, fmt.Errorf("This server is not connected to Winterflow cloud (settings: %s).%s", file, otherSettings(files, file))
	case !p.Connected && !cfg.GetCloudConnected():
		// hub.json goes away. Then, with the data folder's disk not mounted, the
		// server would be one that anybody can claim.
		return nil, nil, fmt.Errorf("The settings file %[1]s doesn't say that this server is connected to Winterflow cloud, which it has to also afterwards: without that line, a server whose data folder is away for a moment could be claimed by anybody. Add the line %[2]s=true to it and run this again", s.path, connectedName)
	}
	if cfg.GetHubCertDir() == "" {
		return nil, nil, s.unset("HUB_CERT_DIR")
	}
	if err := folderThere("certificate", cfg.GetHubCertDir(), file); err != nil {
		return nil, nil, err
	}
	if err := s.useLocalDatabase(here); err != nil {
		return nil, nil, err
	}
	path := cfg.DatabasePath()
	if path == "" {
		return nil, nil, fmt.Errorf("DATABASE_URL in %s names no file", s.path)
	}
	if err := folderThere("database", filepath.Dir(path), file); err != nil {
		return nil, nil, err
	}
	if l.db, err = filepath.EvalSymlinks(path); errors.Is(err, fs.ErrNotExist) {
		l.db, err = path, fsutil.Absent(path)
	}
	return l, nil, err
}

// useLocalDatabase makes the process see the database of a server that is or was
// connected. Where the line names no file, it is the one in the data folder.
func (s *settings) useLocalDatabase(here string) error {
	value := s.env[databaseName]
	if !strings.HasPrefix(value, sqlite.Scheme) {
		if value == "" && !readAlike(s.raw, databaseName) && len(settingLines(s.raw, databaseName)) > 0 {
			return s.unset(databaseName)
		}
		return os.Unsetenv(databaseName)
	}
	url, err := s.location(databaseName, value, here)
	if err != nil {
		return err
	}
	return os.Setenv(databaseName, url)
}

func (l *leaving) dataDir() string { return l.cfg.GetAgentDataDir() }

// mayRun is false only when it is certain that the service doesn't.
func (l *leaving) mayRun() bool {
	_, yes, err := serverstate.Running(l.dataDir())
	return yes || err != nil
}

// unitName is the service with the settings s as its unit file says, "" when
// that isn't known. winterflow-agent's has its own name, except in one that
// ship put it into together with others.
func unitName(p Program, s *settings) string {
	var names []string
	own, _ := shipService(p)
	switch {
	case samePath(s.path, agentEnvFile):
		names = []string{"winterflow-agent", "winterflow"}
	case p == Agent && own != "" && samePath(s.path, own):
		service := filepath.Base(filepath.Dir(own))
		names = []string{service + "-agent", service}
	}
	// One that is enabled first: another's file may have stayed behind.
	for _, folder := range []string{"etc/systemd/system/multi-user.target.wants", "etc/systemd/system"} {
		for _, name := range names {
			if _, err := os.Lstat(filepath.Join(shipRoot, folder, name+".service")); err == nil {
				return shellWord(name)
			}
		}
	}
	return ""
}

func (l *leaving) restart() string {
	if name := l.s.service(); name != "" {
		return "restart the service (sudo systemctl restart " + name + ")"
	}
	return "restart Winterflow"
}

// decide checks and rehearses, says what ends and asks. What it answers is ready
// to be written down, and nothing is left of the rehearsal.
func (l *leaving) decide(ctx context.Context, ask *asker, yes bool) (*serverstate.Disconnected, error) {
	if err := l.check(); err != nil {
		return nil, err
	}
	if g, err := serverstate.ReadGivenUp(l.dataDir()); err == nil && g != nil {
		fmt.Fprintf(l.stdout, "The disconnect of %s was given up: %s This one starts from the beginning.\n\n", localTime(g.At), printable(sentence(g.Reason)))
	}
	fmt.Fprintln(l.stdout, "Trying it on a copy of the database. Nothing is changed yet.")
	r, err := l.rehearse(ctx)
	if err != nil {
		return nil, err
	}
	defer r.close()
	if yes && r.empty {
		return nil, fmt.Errorf("There is no database at %s. If this server had one, its disk may not be mounted: mount it. If it never had one, %s, which makes it. Then run this again. Without --yes it asks whether to go on", l.cfg.DatabasePath(), l.s.start())
	}
	if err := l.say(ctx, r); err != nil {
		return nil, err
	}
	if !yes {
		if err := ask.confirm(ctx, "Disconnect this server?"); err != nil {
			return nil, err
		}
	}
	a, err := askAccount(ctx, ask)
	if err != nil {
		return nil, err
	}
	hash, err := password.Hash(ctx, a.password)
	if err != nil {
		return nil, err
	}
	d := &serverstate.Disconnected{ID: util.GenerateID(), ServerID: l.serverID, Email: a.email, PasswordHash: hash, At: time.Now()}
	// What the service will read is what has to be tried.
	raw, err := json.Marshal(d)
	if err == nil {
		d = &serverstate.Disconnected{}
		err = json.Unmarshal(raw, d)
	}
	if err != nil {
		return nil, err
	}
	if err := r.convert(ctx, d, a.password); err != nil {
		return nil, err
	}
	rehearsed(r.db)
	if err := r.close(); err != nil {
		return nil, fmt.Errorf("the copy of the database can't be removed: %w", err)
	}
	// The question may have been open for hours.
	if d.HadDatabase, err = l.hasDatabase(); err != nil {
		return nil, err
	}
	if l.hadDatabase && !d.HadDatabase {
		return nil, fmt.Errorf("The database %s is gone since this was started. Check that its disk is mounted and run this again", l.cfg.DatabasePath())
	}
	if !l.hadDatabase && d.HadDatabase {
		return nil, fmt.Errorf("The database %s is there now, but was not there when this was tried. Run this again, so that it is tried on that database", l.cfg.DatabasePath())
	}
	if err := l.check(); err != nil {
		return nil, err
	}
	return d, l.checkFiles()
}

// checkFiles looks whether the service can do what comes after the copy. When it
// didn't try that itself, the owners and modes have to say so.
func (l *leaving) checkFiles() error {
	if err := tryFiles(l.dataDir(), l.certDir(), l.serverID, l.hasKey()); err != nil || l.tried {
		return err
	}
	uid, err := serviceUser(l.dataDir(), l.certDir())
	if err != nil || uid == os.Geteuid() {
		return err
	}
	if err := checkFilesOf(uid, l.dataDir(), l.certDir(), filepath.Dir(l.db), l.hasKey()); err != nil {
		return fmt.Errorf("%s If that is wrong, %s and run this again: then it tries that itself", sentence(err.Error()), l.s.start())
	}
	return nil
}

func (l *leaving) hasDatabase() (bool, error) {
	_, err := os.Stat(l.cfg.DatabasePath())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// check looks at everything but the database.
func (l *leaving) check() error {
	if err := checkNotAway(l.dataDir(), l.cfg.GetHubCertDir()); err != nil {
		return err
	}
	if recorded, err := dockercompose.RestoreRecorded(l.dataDir()); err != nil {
		return fmt.Errorf("whether a backup is being restored can't be checked: %w", err)
	} else if recorded {
		return fmt.Errorf("A restore of a backup is under way on this server, or was cut short. Wait for it to end, or %s, and run this again", l.restart())
	}
	id, err := l.identity()
	if err != nil {
		return err
	}
	if l.serverID != "" && id != l.serverID {
		return errors.New("This server got another id meanwhile. Run this again")
	}
	l.serverID = id
	if l.use, err = dockercompose.ReadCloudUse(l.cfg); err != nil {
		return err
	}
	snapshot, err := cloudVariables(l.cfg, id)
	if err != nil {
		return err
	}
	if snapshot == nil && len(l.use.Variables) > 0 {
		return errNoVariables
	}
	return nil
}

// identity is the server's id, which everything that names one has to agree on.
func (l *leaving) identity() (string, error) {
	certDir := l.cfg.GetHubCertDir()
	if _, err := crypto.PublicKeyPointFromKeyPath(l.cfg.GetAgentKeyPath()); err != nil {
		return "", fmt.Errorf("this server's key %s can't be used: %w", l.cfg.GetAgentKeyPath(), err)
	}
	crt := filepath.Join(certDir, cert.AgentCertFile)
	own, err := cert.SelfSigned(crt)
	if err != nil {
		return "", fmt.Errorf("this server's certificate %s can't be used: %w", crt, err)
	}
	id, ok := cert.AgentIdentityID(certDir)
	if !ok {
		return "", fmt.Errorf("the certificate %s is not for this server's key", crt)
	}
	if own {
		return "", fmt.Errorf("%s is the certificate of a standalone Winterflow, not one from Winterflow cloud", crt)
	}
	if said := os.Getenv("AGENT_ID"); said != "" && said != id {
		return "", fmt.Errorf("AGENT_ID in %s is %s, but this server's certificate is for %s. Remove the wrong one", l.s.path, printable(said), printable(id))
	}
	hub, err := hubfile.Read(hubfile.Path(l.dataDir()))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s can't be read: %w", hubfile.Path(l.dataDir()), err)
	}
	if said := string(hub.ServerID); said != "" && said != id {
		return "", fmt.Errorf("%s is about the server %s, but this server's certificate is for %s", hubfile.Path(l.dataDir()), said, printable(id))
	}
	return id, nil
}

// rehearsal is the conversion on a copy.
type rehearsal struct {
	l         *leaving
	dir       string
	db        *bootstrap.Database
	copied    string // the copy, and
	adoptFrom string // of the local UI's own database, "" without one
	empty     bool   // there is neither of the two
}

// rehearse copies the database and opens the copy as the service will.
func (l *leaving) rehearse(ctx context.Context) (_ *rehearsal, err error) {
	if err := localdb.RemovePrivateFolders(l.db); err != nil { // of a killed command
		return nil, err
	}
	console := filepath.Join(l.dataDir(), bootstrap.ConsoleDBFile)
	if samePath(console, l.db) {
		console = ""
	}
	var more []string
	if console != "" {
		more = append(more, console)
	}
	if err := roomFor(3, l.db, more...); err != nil {
		return nil, err
	}
	r := &rehearsal{l: l}
	defer func() {
		if err != nil {
			err = r.explain(err)
			_ = r.close()
		}
	}()
	if r.dir, err = localdb.PrivateFolder(l.db); err != nil {
		return nil, err
	}
	if r.copied, err = l.copyTo(ctx, r.dir); err != nil {
		return nil, err
	}
	if err := l.checkFiles(); err != nil {
		return nil, err
	}
	if l.hadDatabase, err = l.hasDatabase(); err != nil {
		return nil, err
	}
	r.empty = !l.hadDatabase
	if console != "" {
		adopt := filepath.Join(r.dir, "adopt")
		if err := fsutil.MkdirAll(adopt, 0o700); err != nil {
			return nil, err
		}
		if r.adoptFrom, err = localdb.CopyStopped(ctx, console, adopt); err != nil {
			return nil, l.copyFailed(console, err)
		}
		if _, err := os.Stat(r.adoptFrom); err == nil {
			r.empty = false
		}
	}
	r.db, err = bootstrap.OpenRehearsal(ctx, l.cfg, r.copied, r.adoptFrom, l.serverID)
	if errors.Is(err, sqlite.ErrDamaged) {
		err = fmt.Errorf("%s Winterflow restores a damaged database when it starts, where there is a copy: %s and run this again", sentence(err.Error()), l.s.start())
	}
	return r, err
}

// convert makes the copy a standalone's and signs in to it.
func (r *rehearsal) convert(ctx context.Context, d *serverstate.Disconnected, pw string) error {
	ctx, cancel := context.WithTimeout(ctx, convertAtMost)
	defer cancel()
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})
	in, err := conversionInput(r.l.cfg, d, true, log)
	if err != nil {
		return err
	}
	if err := bootstrap.ConvertDatabase(ctx, r.db.Conn, in); err != nil {
		return r.explain(fmt.Errorf("the database can't be made a standalone's: %w", err))
	}
	users, err := userrepo.New(r.db.Conn.Tx, r.db.Conn.Driver, log)
	if err != nil {
		return err
	}
	if _, err := users.VerifyLocalCredentials(ctx, d.Email, pw); err != nil {
		return r.explain(fmt.Errorf("you couldn't sign in afterwards: %w", err))
	}
	return cert.TryAgentIdentity(r.l.cfg.GetHubCertDir(), d.ServerID)
}

// explain has err name the files that were copied, not the copies.
func (r *rehearsal) explain(err error) error {
	if r.dir == "" {
		return err
	}
	if _, serr := os.Lstat(r.dir); errors.Is(serr, fs.ErrNotExist) {
		// It removes what it finds beside its database.
		return errors.New("Winterflow was started meanwhile, which ended this. Run it again")
	}
	text := err.Error()
	if r.adoptFrom != "" {
		text = strings.ReplaceAll(text, r.adoptFrom, filepath.Join(r.l.dataDir(), bootstrap.ConsoleDBFile))
	}
	if r.copied != "" {
		text = strings.ReplaceAll(text, r.copied, r.l.db)
	}
	return renamedError{text, err}
}

type renamedError struct {
	text string
	err  error
}

func (e renamedError) Error() string { return e.text }
func (e renamedError) Unwrap() error { return e.err }

func (r *rehearsal) close() error {
	if r.db != nil {
		r.db.Close()
		r.db = nil
	}
	if r.dir == "" {
		return nil
	}
	return os.RemoveAll(r.dir)
}

// copyTo copies the database into dir: the running service does it, which has
// the file for itself, and for a stopped one this command.
func (l *leaving) copyTo(ctx context.Context, dir string) (string, error) {
	release, err := serverstate.Lock(l.dataDir())
	if running := (serverstate.ErrRunning{}); errors.As(err, &running) || errors.Is(err, errors.ErrUnsupported) {
		return l.copyFromService(ctx, dir)
	}
	if err != nil {
		return "", fmt.Errorf("whether Winterflow is running on this server can't be checked: %w", err)
	}
	// Only for the copy: nobody has to wait for the answers with the service down.
	defer release()
	to, err := localdb.CopyStopped(ctx, l.db, dir)
	if err != nil {
		return "", l.copyFailed(l.db, err)
	}
	return to, nil
}

func (l *leaving) copyFailed(path string, err error) error {
	switch {
	case errors.Is(err, localdb.ErrToRestore):
		return fmt.Errorf("The database %s is missing, or a restore of it is not finished. Winterflow does that by itself: %s and run this again", path, l.s.start())
	case errors.Is(err, localdb.ErrHeld):
		return fmt.Errorf("Another program has the database %s open. If it is Winterflow, of an older release, %s so that the one you installed runs, and run this again", path, l.restart())
	}
	return fmt.Errorf("the database %s can't be copied: %w", path, err)
}

// request is what the service is asked with.
func (l *leaving) request() ([]byte, error) {
	certDir, err := filepath.Abs(l.certDir())
	if err != nil {
		return nil, err
	}
	return json.Marshal(copyRequest{Database: l.db, CertDir: certDir, ServerID: l.serverID, HasKey: l.hasKey()})
}

// copyFromService asks the service for a copy and takes it.
func (l *leaving) copyFromService(ctx context.Context, dir string) (string, error) {
	request := filepath.Join(l.dataDir(), serverstate.CopyRequestFile)
	answer := filepath.Join(l.dataDir(), serverstate.CopyAnswerFile)
	copied := l.db + serverstate.RehearsalSuffix
	// The request first: without it the service removes what it is making.
	clean := func() error {
		var errs []error
		for _, file := range []string{request, copied, answer} {
			if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	defer func() { _ = clean() }()
	ask, err := l.request()
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(copyWait)
	for {
		if err := clean(); err != nil { // what a killed command left
			return "", err
		}
		if err := fsutil.WriteNew(request, ask, 0o600, "."+serverstate.CopyRequestFile+"-*.tmp", l.cfg.GetAgentKeyPath()); err != nil {
			return "", err
		}
		if err := l.answered(ctx, request, deadline); err != nil {
			return "", err
		}
		to := filepath.Join(dir, filepath.Base(l.db))
		switch fi, err := os.Lstat(copied); {
		case err == nil && !fi.Mode().IsRegular():
			return "", fmt.Errorf("%s is not a file", copied)
		case err == nil:
			l.tried = true
			return to, os.Rename(copied, to)
		case !errors.Is(err, fs.ErrNotExist):
			return "", err
		}
		why, err := readAnswer(answer)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if why != "" {
			return "", errors.New(why)
		}
		// Neither: that was the end of the answer to a killed command's request.
	}
}

// answered waits for the service to remove the request.
func (l *leaving) answered(ctx context.Context, request string, deadline time.Time) error {
	for {
		if _, err := os.Lstat(request); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		_, yes, runErr := serverstate.Running(l.dataDir())
		if runErr == nil && !yes {
			return errors.New("Winterflow ended while it was asked for a copy of its database. Run this again")
		}
		if time.Now().After(deadline) {
			if runErr != nil {
				return fmt.Errorf("Winterflow did not copy its database in time, and whether it runs can't be told on this file system. If it doesn't, %s and run this again. If it does, it may be an older release than the one installed: %s", l.s.start(), l.restart())
			}
			return fmt.Errorf("Winterflow did not copy its database in time. It may still run an older release than the one installed: %s and run this again", l.restart())
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(disconnectPoll):
		return nil
	}
}

func readAnswer(path string) (string, error) {
	f, err := fsutil.OpenRegular(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	return printable(strings.TrimSpace(string(raw))), err
}

// say tells what stays and what ends. The copy knows what the cloud doesn't.
func (l *leaving) say(ctx context.Context, r *rehearsal) error {
	var channels int
	if err := r.db.Conn.SQL.QueryRowContext(ctx, `SELECT count(*) FROM notification_channels`).Scan(&channels); err != nil {
		return err
	}
	alerts := "- alert notifications, until you add a channel here"
	if channels > 0 { // it was a standalone before
		alerts = "- alert notifications through the cloud's channels. Those through this server's own channels begin again"
	}
	w := l.stdout
	fmt.Fprintf(w, `
This server will no longer be managed from Winterflow cloud.

Your apps keep running. Their charts, command and alert history, variables and backups stay.
These end:
- managing this server from the cloud, for everybody in your organization
- its recovery keys: you sign in with an email and a password instead
%s
`, alerts)
	if names := l.addresses(); names != "" {
		fmt.Fprintf(w, "- these Cloudflare addresses, until you connect Cloudflare here: %s\n", names)
	}
	fmt.Fprint(w, `Web addresses are away for some seconds while Winterflow restarts.
A server with apps can't be connected to the cloud again yet.
Don't install an older release afterwards: it doesn't know a disconnected server.
`)
	if r.empty {
		fmt.Fprintf(w, "There is no database at %s, so there are no charts and no history to keep. If this server had one, its disk may not be mounted: then don't go on.\n", l.cfg.DatabasePath())
	}
	if !l.tried {
		fmt.Fprintf(w, "Winterflow isn't running, so it could not try itself whether it can write to its folders. If its service was changed by hand, %s first and run this again.\n", l.s.start())
	}
	if !consoleInfo(l.cfg).Enabled {
		fmt.Fprintf(w, "%s To sign in to it afterwards, set a port in %s.\n", uiOff, l.s.path)
	}
	fmt.Fprintln(w)
	return nil
}

func (l *leaving) addresses() string {
	names := strings.Join(l.use.Addresses, ", ")
	if unread := l.use.Unread; len(unread) > 0 {
		app := "app"
		if len(unread) > 1 {
			app = "apps"
		}
		if names != "" {
			names += ", and "
		}
		names += fmt.Sprintf("those of the %s %s, whose settings can't be read", app, strings.Join(unread, ", "))
	}
	return printable(names)
}

// askAccount asks for the address and the password, by the rules of a
// registration. On a terminal it asks again for what can't be used.
func askAccount(ctx context.Context, ask *asker) (account, error) {
	if ask.terminal {
		fmt.Fprintln(ask.out, "\nChoose what you sign in to this server with from now on.")
	}
	// refused is nil to ask again.
	refused := func(why string) error {
		if !ask.terminal {
			return errors.New(why)
		}
		fmt.Fprintln(ask.out, why)
		return nil
	}
	failed := func(err error) error {
		if errors.Is(err, io.EOF) && !ask.terminal {
			return errors.New("The input ended before the email address and the password, twice, were read")
		}
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(ask.out)
			return errUnchanged
		}
		return err
	}
	var a account
	for {
		line, err := ask.line(ctx, "Email address: ")
		if err != nil {
			return a, failed(err)
		}
		if a.email = strings.ToLower(strings.TrimSpace(line)); model.ValidEmail(a.email) {
			break
		}
		if err := refused("The address is not a valid email address."); err != nil {
			return a, err
		}
		if strings.ContainsFunc(line, unicode.IsControl) {
			// On the screen it may look right.
			fmt.Fprintln(ask.out, "It has a key in it that isn't a character, such as an arrow.")
		}
	}
	for {
		first, err := ask.secret(ctx, "Password: ")
		if err != nil {
			return a, failed(err)
		}
		if len(first) < model.MinPasswordLen {
			if err := refused(fmt.Sprintf("The password needs at least %d characters.", model.MinPasswordLen)); err != nil {
				return a, err
			}
			continue
		}
		if !utf8.ValidString(first) || strings.ContainsFunc(first, unicode.IsControl) {
			if err := refused("The password has something in it that can't be typed into a web page, such as an arrow key."); err != nil {
				return a, err
			}
			continue
		}
		second, err := ask.secret(ctx, "Password again: ")
		if err != nil {
			return a, failed(err)
		}
		if first == second {
			a.password = first
			return a, nil
		}
		if err := refused("The two passwords are not the same."); err != nil {
			return a, err
		}
	}
}

// again is for a server that was disconnected before.
func (l *leaving) again(ctx context.Context, d *serverstate.Disconnected) error {
	if !d.Finished {
		fmt.Fprintf(l.stdout, "This server was disconnected from Winterflow cloud on %s and isn't a standalone yet.\n", localTime(d.At))
		return l.wait(ctx, d, "", false)
	}
	fmt.Fprintf(l.stdout, "This server was disconnected from Winterflow cloud on %s. Nothing is left to do.\n", localTime(d.At))
	l.signIn("your account's email address", "")
	if _, yes, err := serverstate.Running(l.dataDir()); err == nil && !yes {
		fmt.Fprintf(l.stdout, "Winterflow isn't running: %s.\n", l.s.start())
	}
	return nil
}

// sayStart is for a service that doesn't run: the rest happens when it starts.
func (l *leaving) sayStart(email string) {
	fmt.Fprintf(l.stdout, "Winterflow isn't running. Now %s: it becomes a standalone then, which can take some minutes.\n", l.s.start())
	l.signIn(printable(email), "")
}

// wait follows what the service makes of the disconnect d. ran: the service ran
// when it was decided, so that it has to come back.
func (l *leaving) wait(ctx context.Context, d *serverstate.Disconnected, fingerprint string, ran bool) error {
	deadline := time.Now().Add(disconnectWait)
	var down time.Time
	done, away := false, ""
	for {
		now, err := serverstate.ReadDisconnected(l.dataDir())
		switch {
		case err != nil:
		case now == nil:
			if g, err := serverstate.ReadGivenUp(l.dataDir()); err == nil && g != nil && g.ID == d.ID {
				return fmt.Errorf("This server could not be made a standalone, so it stays connected to Winterflow cloud, as it was before: %s Once that is fixed, run this again.", printable(sentence(g.Reason)))
			}
			return fmt.Errorf("%s is gone, which says that this server was disconnected. Check that the disk with %s is mounted, and look at Winterflow's log%s.", filepath.Join(l.dataDir(), serverstate.DisconnectedFile), l.dataDir(), l.logCommand())
		case now.Finished:
			done, away = true, ""
		default:
			was := away
			if away = l.databaseAway(now); away != "" && was == "" {
				fmt.Fprintln(l.stdout, away)
			}
		}
		if done && (!consoleInfo(l.cfg).Enabled || l.answers(ctx)) {
			fmt.Fprintln(l.stdout, "\nThis server is a standalone now.")
			l.signIn(printable(d.Email), fingerprint)
			fmt.Fprintln(l.stdout, "If Winterflow cloud still shows the server, as offline, remove it there.")
			return nil
		}
		if _, yes, err := serverstate.Running(l.dataDir()); err != nil || yes {
			down = time.Time{}
		} else if down.IsZero() {
			down = time.Now()
		} else if time.Since(down) >= comesBack {
			if done {
				return fmt.Errorf("This server is a standalone now, but Winterflow isn't running any more. Now %s. You sign in as %s.", l.s.start(), printable(d.Email))
			}
			if !ran {
				l.sayStart(d.Email)
				return nil
			}
			return fmt.Errorf("This server is disconnected from Winterflow cloud, but Winterflow wasn't started again. Now %s: the rest happens then. You sign in as %s.", l.s.start(), printable(d.Email))
		}
		if time.Now().After(deadline) {
			if done {
				return fmt.Errorf("This server is a standalone now, but its sign-in page doesn't answer at %s. Look at Winterflow's log%s. You sign in as %s.", strings.Join(consoleURLs(l.cfg), " "), l.logCommand(), printable(d.Email))
			}
			if away != "" {
				return fmt.Errorf("This server is disconnected from Winterflow cloud, but it isn't a standalone yet. %s", away)
			}
			back := ""
			if now != nil && !now.Converted {
				back = " If the disk is full, free some room. If its database can't be changed for another reason, it gives up and stays connected, as it was before."
			}
			return fmt.Errorf("This server is disconnected from Winterflow cloud, but it isn't a standalone yet. Winterflow goes on trying by itself, and its log says what holds it up%s.%s To see how it went, or to wait again, run this again.", l.logCommand(), back)
		}
		if pause(ctx) != nil {
			return errors.New("This server is disconnected all the same: only the waiting was ended. Winterflow goes on making it a standalone. To see how that went, run this again.")
		}
	}
}

// databaseAway says that the service waits for a database that isn't there, ""
// when it doesn't.
func (l *leaving) databaseAway(d *serverstate.Disconnected) string {
	gone, err := localdb.Gone(l.cfg.DatabasePath())
	if err != nil || !gone || !(&conversion{cfg: l.cfg}).hadDatabase(d) {
		return ""
	}
	uid, err := serviceUser(l.dataDir(), l.certDir())
	if err != nil {
		return ""
	}
	path := finalPath(l.cfg.DatabasePath())
	return fmt.Sprintf("The database %s is missing, and nothing is made in its place. If it is on another disk, mount it: a running Winterflow then goes on by itself. If it is gone for good, this makes an empty file in its place: %s - and the server then starts without its history.", path, emptyFileCommand(path, uid))
}

// logCommand shows the service's log, which the installers put into a
// namespace of its own.
func (l *leaving) logCommand() string {
	if name := l.s.service(); name != "" {
		return " (sudo journalctl --namespace='*' -u " + name + " -n 50)"
	}
	return ""
}

// signIn says where and how. before is the certificate's fingerprint from
// before, "" when it isn't known.
func (l *leaving) signIn(as, before string) {
	console := consoleInfo(l.cfg)
	if !console.Enabled {
		fmt.Fprintf(l.stdout, "%s To sign in, set a port in %s and %s.\n", uiOff, l.s.path, l.restart())
		return
	}
	for _, url := range console.URLs {
		fmt.Fprintf(l.stdout, "Address:      %s\n", url)
	}
	if console.Fingerprint != "" {
		same := ""
		if console.Fingerprint == before {
			same = " (the same as before)"
		}
		fmt.Fprintf(l.stdout, "Certificate:  SHA-256 fingerprint %s%s\n", console.Fingerprint, same)
	}
	fmt.Fprintf(l.stdout, "Sign in with: %s and your password\n", as)
}

// answers reports whether the sign-in page is there.
func (l *leaving) answers(ctx context.Context) bool {
	host, port, err := net.SplitHostPort(l.cfg.GetWebListenAddr())
	if err != nil {
		return false
	}
	hosts := []string{host}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		hosts = []string{"127.0.0.1", "::1"}
	}
	scheme := "http"
	if l.cfg.WebTLS() {
		scheme = "https"
	}
	// Its certificate is its own, and nothing secret is sent.
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	for _, host := range hosts {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+net.JoinHostPort(host, port)+"/api/v1/auth/state", nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"bootstrap"`) {
			return true
		}
	}
	return false
}
