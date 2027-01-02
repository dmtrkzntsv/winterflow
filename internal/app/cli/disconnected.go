package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/alertrules"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/hubfile"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/transport/leave"
	"winterflow/internal/infra/vars"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/logger"
)

// disconnectedText is the last thing a connected server logs.
const disconnectedText = "This server was disconnected from Winterflow cloud. It starts again as a standalone."

// disconnectLook is how often a connected server looks whether it was
// disconnected. A variable for the tests.
var disconnectLook = 5 * time.Second

// watchDisconnect calls left once the server was disconnected, and ends then or
// with ctx. A file that can't be read changes nothing: the server would refuse to
// start again with it, and its apps would be without their agent.
func watchDisconnect(ctx context.Context, dataDir string, left func(), log *logger.Logger) {
	ticker := time.NewTicker(disconnectLook)
	defer ticker.Stop()
	why := ""
	for {
		d, err := serverstate.ReadDisconnected(dataDir)
		switch {
		case err != nil && err.Error() != why:
			why = err.Error()
			log.Error("Whether this server was disconnected from Winterflow cloud can't be read. It stays connected until it is restarted, and doesn't start before that is fixed.", "error", err)
		case err == nil && d != nil:
			log.Error(disconnectedText)
			left()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// runDisconnected is a server that left Winterflow cloud: a standalone, with
// the UI beside the agent as on a connected one, so that neither the UI nor the
// database ever ends or restarts the agent. The first time, before there is any
// UI, it makes the database its own (conversion). It returns the exit code once
// ctx is done, or once it turned out that the server has to stay connected.
func runDisconnected(ctx context.Context, cfg *config.ServerConfig, lock func() (func(), error), log *logger.Logger) int {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	rt, ui := newConnected(ctx, cfg, nil, log)
	ui.lock = lock
	code := 0
	c := &conversion{cfg: cfg, log: log, retry: consoleRetry, retryMax: consoleRetryMax}
	ui.before = func(ctx context.Context) bool {
		switch c.run(ctx, ui.take, ui.refused) {
		case converted:
			return true
		case givenUp:
			code = 1 // read once the UI has ended
			stop()
		}
		return false
	}
	rt.Run(ctx)
	ended := ui.start(ctx)
	go answerCopyRequests(ctx, cfg.GetAgentDataDir(), ui.database, log)
	log.Info("Winterflow is running on this server, which was disconnected from Winterflow cloud.")
	<-ctx.Done()
	select {
	case <-ended:
	case <-time.After(consoleWait):
		log.Warn("The web UI did not end in time. The server stops without waiting for it.")
		return 0
	}
	log.Info("server gracefully stopped")
	return code
}

// conversion makes a server that was disconnected from Winterflow cloud a
// standalone, in steps that can each be repeated: wherever the process ends, the
// next start goes through all of them again. There is no UI before the last one,
// so nothing could be claimed meanwhile.
type conversion struct {
	cfg             *config.ServerConfig
	log             *logger.Logger
	retry, retryMax time.Duration
	told            bool // the cloud, by this process
}

type outcome int

const (
	stopped   outcome = iota // by ctx
	converted                // the server is a standalone
	givenUp                  // it is a connected one, as before
)

// The steps.
const (
	stepOpen = iota + 1
	stepConvert
	stepCopy
	stepTell
	stepIdentity
	stepKeys
	stepFinish
)

const (
	// giveUpAfter is how often in a row the database may not be converted before
	// the server is connected again.
	giveUpAfter = 5
	// convertAtMost bounds what is written into the database, conversionCopy
	// the copy of it.
	convertAtMost  = 5 * time.Minute
	conversionCopy = 10 * time.Minute
)

// stepDone is called after each step. What it answers counts as that step's
// failure. A variable for the tests.
var stepDone = func(step int) error { return nil }

// disconnectID is a variable for the tests.
var disconnectID = localdb.DisconnectID

// stepError is a failure with its step, 0 for what comes before them.
type stepError struct {
	step int
	err  error
}

func (e *stepError) Error() string { return e.err.Error() }
func (e *stepError) Unwrap() error { return e.err }

// run goes through the steps until they are done, ctx is, or the server has to
// stay connected. take makes sure that nobody else runs this server, and failed
// is told why it takes longer, and logs it when it changes.
func (c *conversion) run(ctx context.Context, take func() error, failed func(why string)) outcome {
	var said string
	var logged time.Time
	inRow := 0
	for wait := c.retry; ; wait = min(wait*2, c.retryMax) {
		err := c.try(ctx, take)
		if err == nil {
			return converted
		}
		if ctx.Err() != nil {
			return stopped
		}
		var at *stepError
		switch errors.As(err, &at); {
		case at == nil || at.step == 0:
		case errors.As(err, new(databaseGone)):
			inRow = 0 // for its disk, however long
		case at.step <= stepConvert:
			inRow++
		default:
			inRow = 0
		}
		reason := sentence(err.Error())
		if inRow >= giveUpAfter && c.mayGiveUp(ctx) {
			gerr := c.giveUp(reason)
			if gerr == nil {
				c.log.Error("This server can't be made a standalone, so it stays connected to Winterflow cloud: " + reason + " It starts again as before.")
				return givenUp
			}
			reason += " It can't be connected again either: " + sentence(gerr.Error())
		}
		why := "This server was disconnected from Winterflow cloud and isn't a standalone yet, so there is no web UI: " + reason
		why += " The apps, their ingress, backups and source updates go on. It is tried again by itself."
		failed(why)
		if why != said {
			said, logged = why, time.Now()
		} else if time.Since(logged) >= refusalEvery {
			// Without the cloud only the log says it.
			c.log.Error(why)
			logged = time.Now()
		}
		select {
		case <-ctx.Done():
			return stopped
		case <-time.After(wait):
		}
	}
}

// mayGiveUp reports whether the server can still be the connected one it was:
// its database was not converted, which has to be certain, and the cloud was
// never told.
func (c *conversion) mayGiveUp(ctx context.Context) (may bool) {
	defer func() {
		if p := recover(); p != nil {
			c.bug(p)
			may = false
		}
	}()
	d, err := serverstate.ReadDisconnected(c.cfg.GetAgentDataDir())
	if err != nil || d == nil || d.Converted || d.Finished || c.owned() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, convertAtMost)
	defer cancel()
	id, err := disconnectID(ctx, c.cfg.DatabasePath())
	if errors.Is(err, fs.ErrNotExist) {
		return !c.hadDatabase(d) // or none could be made
	}
	return err == nil && id != d.ID
}

// giveUp makes the server the connected one it was.
func (c *conversion) giveUp(reason string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = c.bug(p)
		}
	}()
	return serverstate.GiveUp(c.cfg.GetAgentDataDir(), reason)
}

// bug logs a panic and answers what people are told.
func (c *conversion) bug(p any) error {
	c.log.Error("making this server a standalone panicked", "panic", p, "stack", string(debug.Stack()))
	return errors.New("There is an error in Winterflow. The log has the details.")
}

// hadDatabase reports whether the server had a database when it was
// disconnected, or got one since: the mark and Converted are written after that.
func (c *conversion) hadDatabase(d *serverstate.Disconnected) bool {
	return d.HadDatabase || d.Converted || c.owned()
}

// owned reports whether the mark says, or may say, that the database has an
// owner. A connected server never has such a mark.
func (c *conversion) owned() bool {
	mark, err := serverstate.ReadMark(c.certDir())
	return err != nil || mark != nil && mark.State == serverstate.Owned
}

// databaseGone: the server's database is not where it was. The text names how to
// go on.
type databaseGone string

func (e databaseGone) Error() string { return string(e) }

// waitForDatabase refuses to go on without a database the server had. Its disk
// may not be there: a new one in its place would get the owner, and nobody could
// sign in to the real one any more. An empty file there is the user's word that
// it is gone.
func (c *conversion) waitForDatabase(d *serverstate.Disconnected) error {
	path := c.cfg.DatabasePath()
	gone, err := localdb.Gone(path)
	if err != nil || !gone || !c.hadDatabase(d) {
		return err
	}
	return databaseGone(fmt.Sprintf("The database %s is missing, and this server had one. If it is on another disk, mount it. If it is gone for good, this makes an empty file in its place: %s - and the server then starts without its history.", path, emptyFileCommand(path)))
}

// emptyFileCommand makes an empty file at path that the user this runs as can
// write, in a folder it can write too.
func emptyFileCommand(path string) string {
	as, dir := "", filepath.Dir(path)
	if uid := os.Geteuid(); uid != 0 {
		name := fmt.Sprintf("#%d", uid)
		if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
			name = u.Username
		}
		as = shellWord(name)
	}
	command := "sudo touch " + shellWord(path)
	if as != "" {
		command = "sudo -u " + as + " touch " + shellWord(path)
	}
	if syscall.Access(dir, 2) == nil { // W_OK
		return command
	}
	if as == "" {
		return "sudo mkdir -p " + shellWord(dir) + " && " + command
	}
	return "sudo install -d -o " + as + " " + shellWord(dir) + " && " + command
}

// try goes through the steps once.
func (c *conversion) try(ctx context.Context, take func() error) (err error) {
	step := 0
	defer func() {
		if p := recover(); p != nil {
			err = c.bug(p)
		}
		if err != nil {
			err = &stepError{step, err}
		}
	}()
	if err := take(); err != nil {
		return err
	}
	dataDir := c.cfg.GetAgentDataDir()
	d, err := serverstate.ReadDisconnected(dataDir)
	if err != nil {
		return err
	}
	if d == nil {
		return errors.New("The file that says so is gone. Put it back, or restart Winterflow.")
	}
	if d.Finished {
		_ = serverstate.Finish(dataDir) // what a crash at its end left
		return nil
	}
	var db *bootstrap.Database
	defer func() {
		if db != nil {
			db.Close()
		}
	}()
	for _, s := range []struct {
		step int
		do   func() error
	}{
		{stepOpen, func() (err error) {
			if err := c.waitForDatabase(d); err != nil {
				return err
			}
			db, err = bootstrap.OpenToConvert(ctx, c.cfg, d.ServerID, d.ID, c.log)
			return err
		}},
		{stepConvert, func() error { return c.convert(ctx, db, d) }},
		{stepCopy, func() error {
			if err := c.copy(ctx, db, d); err != nil {
				return err
			}
			db.Close()
			db = nil
			return nil
		}},
		{stepTell, func() error { return c.tell(ctx) }},
		{stepIdentity, func() error { return c.identity(d) }},
		{stepKeys, func() error { return c.forgetCloud(d) }},
		{stepFinish, func() error { return serverstate.Finish(dataDir) }},
	} {
		step = s.step
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.do(); err != nil {
			return err
		}
		if err := stepDone(step); err != nil {
			return err
		}
	}
	c.log.Info("This server is a standalone now. Sign in with the email address and the password it was disconnected with.")
	return nil
}

// convert gives the database its owner.
func (c *conversion) convert(ctx context.Context, db *bootstrap.Database, d *serverstate.Disconnected) error {
	ctx, cancel := context.WithTimeout(ctx, convertAtMost)
	defer cancel()
	has, err := localdb.DisconnectOf(ctx, db.Conn.SQL)
	if err != nil {
		return err
	}
	in, err := conversionInput(c.cfg, d, has != d.ID, c.log)
	if err != nil {
		return err
	}
	return bootstrap.ConvertDatabase(ctx, db.Conn, in)
}

// conversionInput is what a database is converted with. fromCloud: also with the
// variables and alert rules the cloud sent, which one that was converted has
// already. Alert rules that can't be read are no reason to stay.
func conversionInput(cfg *config.ServerConfig, d *serverstate.Disconnected, fromCloud bool, log *logger.Logger) (bootstrap.Conversion, error) {
	in := bootstrap.Conversion{ID: d.ID, ServerID: d.ServerID, Email: d.Email, PasswordHash: d.PasswordHash}
	var err error
	if in.PublicKey, err = crypto.PublicKeyPointFromKeyPath(cfg.GetAgentKeyPath()); err != nil {
		return in, fmt.Errorf("the agent's key can't be used: %w", err)
	}
	if !fromCloud {
		return in, nil
	}
	rules, _, rerr := alertrules.New(filepath.Join(cfg.GetAgentDataDir(), "alerts")).Read()
	if rerr == nil {
		in.AlertRules = &rules
	} else {
		log.Warn("The alert rules from Winterflow cloud can't be read, so the server goes on with those it took from it before.", "error", rerr)
	}
	in.Snapshot, err = cloudVariables(cfg, d.ServerID)
	return in, err
}

// cloudVariables is what the cloud last sent this server, nil for nothing.
// Without it apps would be rendered without their variables later, so what can't
// be read is an error.
func cloudVariables(cfg *config.ServerConfig, serverID string) (*command.SyncVarsRequest, error) {
	snapshot, present, err := vars.NewStore(filepath.Join(cfg.GetAgentDataDir(), "vars")).ReadFile()
	if err == nil && present && snapshot.ServerID == serverID {
		err = snapshot.Validate()
	}
	if err != nil {
		return nil, fmt.Errorf("the shared variables from Winterflow cloud can't be read: %w", err)
	}
	if !present || snapshot.ServerID != serverID {
		return nil, nil
	}
	return &snapshot, nil
}

// copy makes a copy of the converted database and removes those from before,
// whose owner is the cloud's.
func (c *conversion) copy(ctx context.Context, db *bootstrap.Database, d *serverstate.Disconnected) error {
	ctx, cancel := context.WithTimeout(ctx, conversionCopy)
	defer cancel()
	if !localdb.NewestCopyOf(ctx, db.Path, d.ID) {
		err := localdb.Copy(ctx, db.Conn, db.Path)
		if errors.Is(err, localdb.ErrNoRoom) {
			c.log.Warn("There is no room for a copy of the database, so the older copies, from before the disconnect, are removed.", "error", err)
			if err := localdb.KeepCopies(db.Path, 0); err != nil {
				return err
			}
			if err = localdb.Copy(ctx, db.Conn, db.Path); errors.Is(err, localdb.ErrNoRoom) {
				c.log.Warn("There is still no room for a copy of the database. It is tried again once a day.", "error", err)
				err = nil
			}
		}
		if err != nil {
			return fmt.Errorf("the database can't be copied: %w", err)
		}
	}
	if err := localdb.KeepCopies(db.Path, 1); err != nil {
		return err
	}
	if err := localdb.RemoveAdopted(filepath.Join(c.cfg.GetAgentDataDir(), bootstrap.ConsoleDBFile)); err != nil {
		return err
	}
	return serverstate.WriteMark(c.certDir(), serverstate.Mark{ServerID: d.ServerID, State: serverstate.Owned})
}

// tell tells the cloud, at most once per process. That it can't be reached
// holds up nothing: it may be why the server was disconnected.
func (c *conversion) tell(ctx context.Context) error {
	// First, as from now on the cloud may know.
	if err := serverstate.MarkConverted(c.cfg.GetAgentDataDir()); err != nil {
		return err
	}
	if c.told {
		return nil
	}
	if err := leave.Tell(ctx, c.cfg); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.log.Warn("Winterflow cloud wasn't told that this server left. It shows the server as offline until it is removed there.", "error", err)
		return nil
	}
	c.told = true
	return nil
}

// identity makes the files a standalone has beside the agent's key.
func (c *conversion) identity(d *serverstate.Disconnected) error {
	if err := cert.RenewAgentIdentity(c.certDir(), d.ServerID); err != nil {
		return err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	err := fsutil.WriteNew(c.cfg.EncryptionKeyPath(), []byte(hex.EncodeToString(random[:])+"\n"), 0o600, "."+config.EncryptionKeyFile+"-*.tmp", "")
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("the encryption key can't be written: %w", err)
	}
	return nil
}

// forgetCloud removes what only a connected server has. hub.json goes last: it
// alone may say that the server was connected.
func (c *conversion) forgetCloud(d *serverstate.Disconnected) error {
	dataDir := c.cfg.GetAgentDataDir()
	if err := recoverykeys.New(dataDir, recoverykeys.Of(d.ServerID)).Clear(); err != nil {
		return fmt.Errorf("the recovery keys can't be removed: %w", err)
	}
	if err := os.Remove(hubfile.Path(dataDir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fsutil.SyncDir(dataDir)
	return nil
}

func (c *conversion) certDir() string { return cmp.Or(c.cfg.GetHubCertDir(), ".") }
