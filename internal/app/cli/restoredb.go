package cli

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"

	"golang.org/x/term"
)

const restoreName = "restore-database"

const restoreUsage = `Puts the newest copy of this server's database that can be used in its place.
Winterflow has to be stopped. The database that is there now is kept.

Usage:
  %[1]s restore-database [flags]

Flags:
  --env-file PATH   this server's settings file (default: %[2]s)
  --yes             don't ask
`

// askOn is where an answer is read, and whether somebody can type one there. A
// variable for the tests.
var askOn = func() (io.Reader, bool) { return os.Stdin, term.IsTerminal(int(os.Stdin.Fd())) }

// restoreDatabase restores the database of a standalone from a copy. The server
// never does that by itself, since a copy can let somebody in who was removed
// since. It returns the exit code.
func restoreDatabase(p Program, args []string, stdout, stderr io.Writer) int {
	files := recoveryEnvFiles(p)
	flags := flag.NewFlagSet(restoreName, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintf(stderr, restoreUsage, p.Name, strings.Join(files, ", then ")) }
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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	s, cfg, err := standaloneConfig(p, files)
	if err == nil {
		err = restoreFromCopy(ctx, s, cfg, *yes, stdout)
	}
	return ended(p, flags, nil, err, stderr)
}

// standaloneConfig reads the first of files that is there and answers it and the
// configuration of the standalone it describes. As with recovery-key, which
// server that is comes from the file alone.
func standaloneConfig(p Program, files []string) (*settings, *config.ServerConfig, error) {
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
	p.Connected = p.Connected || samePath(file, agentEnvFile)
	mode := "standalone"
	d, err := serverstate.ReadDisconnected(config.NewServerConfig(mode).GetAgentDataDir())
	switch {
	case err != nil:
		return nil, nil, fmt.Errorf("Whether this server was disconnected from Winterflow cloud can't be checked: %w", err)
	case d != nil && !d.Finished:
		return nil, nil, fmt.Errorf("This server was disconnected from Winterflow cloud, and its database isn't a standalone's yet. Nothing was changed: %s, and it restores a damaged database by itself until that is done.", s.start())
	case d != nil:
		mode = "disconnected"
	}
	switch isConnected, err := connected(p, config.NewServerConfig("standalone")); {
	case err != nil:
		return nil, nil, fmt.Errorf("Whether this server is connected to Winterflow cloud can't be checked: %w", err)
	case isConnected && d == nil:
		return nil, nil, fmt.Errorf("This server is connected to Winterflow cloud (settings: %s). It restores a damaged database by itself when it starts.", file)
	}
	value := s.env[databaseName]
	if d != nil && !strings.HasPrefix(value, sqlite.Scheme) {
		// It kept what a connected server has without one.
		_ = os.Unsetenv(databaseName)
		value = config.NewServerConfig(mode).GetDbURL()
	}
	if strings.Contains(value, "://") && !strings.HasPrefix(value, sqlite.Scheme) {
		return nil, nil, fmt.Errorf("DATABASE_URL in %s names a Postgres database, which Winterflow makes no copies of. Restore it from a backup of your own.", s.path)
	}
	if value == "" {
		if value, _ = fullPath(sqlite.Scheme+config.DatabaseFile, s.base); value == "" {
			return nil, nil, s.unset(databaseName)
		}
	}
	url, err := s.location(databaseName, value, here)
	if err != nil {
		return nil, nil, err
	}
	_ = os.Setenv(databaseName, url)
	cfg := config.NewServerConfig(mode)
	if cfg.DatabasePath() == "" {
		return nil, nil, fmt.Errorf("DATABASE_URL in %s names no file.", s.path)
	}
	if cfg.GetHubCertDir() == "" {
		return nil, nil, s.unset("HUB_CERT_DIR")
	}
	// Never made here: their disk may not be mounted.
	for what, dir := range map[string]string{"data": cfg.GetAgentDataDir(), "certificate": cfg.GetHubCertDir()} {
		if err := folderThere(what, dir, file); err != nil {
			return nil, nil, err
		}
	}
	return s, cfg, nil
}

// restoreFromCopy shows the copy that would be taken, asks, and restores it.
// Until it returns the server can't be started.
func restoreFromCopy(ctx context.Context, s *settings, cfg *config.ServerConfig, yes bool, stdout io.Writer) error {
	release, err := lockChange(cfg.GetAgentDataDir(), true, s.stop(), nil)
	if err != nil {
		return err
	}
	defer release()
	path, certDir := cfg.DatabasePath(), cfg.GetHubCertDir()
	mark, _ := serverstate.ReadMark(certDir) // one that can't be read is written again
	serverID, _ := cert.AgentIdentityID(certDir)
	if serverID == "" && mark != nil {
		serverID = mark.ServerID
	}
	// The id on a disconnected server comes from its file.
	left, err := serverstate.ReadDisconnected(cfg.GetAgentDataDir())
	if err != nil {
		return err
	}
	if left != nil {
		serverID = left.ServerID
	}
	// One that was decided has its answer, also when this run would get another.
	if done, err := localdb.Finish(path); err != nil {
		return notFinished(path, err)
	} else if done {
		fmt.Fprintf(stdout, "The database is restored: an earlier restore was decided and is finished now.\nNow %s. Everybody has to sign in again.\n", s.start())
		return nil
	}
	copies := localdb.Copies(path)
	aside, err := localdb.SetAside(path)
	if err != nil {
		return fmt.Errorf("What is beside the database %s can't be looked at, so nothing was changed: %w", path, err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var no error
	accept := func(c localdb.CopyInfo, conn *sql.DB) error {
		if left != nil {
			if id, err := localdb.DisconnectOf(ctx, conn); err != nil {
				return err
			} else if id != left.ID {
				return errors.New("it is from before this server was disconnected from Winterflow cloud, so its owner's password isn't in it")
			}
		}
		accounts, err := localdb.Accounts(ctx, conn)
		if err != nil {
			return err
		}
		if len(accounts) == 0 {
			return errors.New("it has no account, so nobody could sign in")
		}
		ids, err := localdb.ServerIDs(ctx, conn)
		if err != nil {
			return err
		}
		if serverID != "" && len(ids) > 0 && !slices.Contains(ids, serverID) {
			return errors.New("it is another server's")
		}
		if len(c.Skipped) > 0 {
			fmt.Fprintf(stdout, "This is an older copy, since the newest can't be used:\n%s\n\n", printable(strings.Join(c.Skipped, "; ")))
		}
		describeCopy(stdout, path, c, accounts, aside)
		if serverID == "" && len(ids) > 0 {
			fmt.Fprintf(stdout, "Whether the copy is this server's can't be checked, since there is no certificate in %s.\n", certDir)
		}
		if yes {
			return nil
		}
		if no = confirm(ctx, stdout, "Restore this copy?"); no != nil {
			cancel() // not the next copy either
		}
		return no
	}
	clean := func(conn *sql.DB) error {
		if err := localdb.StopRollouts(ctx, conn); err != nil {
			return err
		}
		if mark != nil && mark.State == serverstate.Owned {
			return nil
		}
		// Before the database is away for a moment: a crash must not leave one
		// that reads as never owned.
		return serverstate.WriteMark(certDir, serverstate.Mark{ServerID: serverID, State: serverstate.Owned})
	}
	info, err := localdb.Restore(ctx, path, accept, clean)
	switch {
	case no != nil:
		return no
	case err != nil && ctx.Err() != nil && info.Path == "":
		return errUnchanged
	case err != nil && info.Path != "":
		return notFinished(path, err)
	case errors.Is(err, localdb.ErrNoCopy) && len(copies) == 0:
		return fmt.Errorf("There is no copy of the database %s, so nothing was changed.", path)
	case errors.Is(err, localdb.ErrNoCopy):
		return fmt.Errorf("No copy of the database %s can be used, so nothing was changed:\n%s", path, strings.TrimPrefix(err.Error(), localdb.ErrNoCopy.Error()+": "))
	case err != nil:
		return fmt.Errorf("The database %s can't be restored, and it was not changed: %w", path, err)
	}
	fmt.Fprintf(stdout, "The database is restored from the copy of %s.\nNow %s. Everybody has to sign in again.\n", localTime(info.At), s.start())
	return nil
}

var errUnchanged = errors.New("Nothing was changed.")

// notFinished is the error of a restore that was decided.
func notFinished(path string, err error) error {
	return fmt.Errorf("The restored database is not in its place %s yet: %w. This can't be taken back any more. Starting Winterflow, or running this again, finishes it.", path, err)
}

// shownAccounts is how many accounts of a copy are named.
const shownAccounts = 20

func describeCopy(w io.Writer, path string, c localdb.CopyInfo, accounts []string, aside []localdb.File) {
	more := ""
	if n := len(accounts) - shownAccounts; n > 0 {
		accounts, more = accounts[:shownAccounts], fmt.Sprintf(" and %d more", n)
	}
	fmt.Fprintf(w, "Database:  %s\nCopy:      %s\nMade:      %s\nAccounts:  %s%s\n\n", path, c.Path, localTime(c.At), printable(strings.Join(accounts, ", ")), more)
	fmt.Fprint(w, `The copy doesn't have what was changed after it was made. A password that was
changed since is the old one again, and somebody who was removed since can sign
in again. API tokens and connected apps are gone. An upgrade of apps or a reload
of variables that was under way then is stopped.
`)
	if now, err := localdb.Files(path); err == nil && len(now) > 0 {
		aside = slices.Clone(aside)
		for _, f := range now {
			aside = append(aside, localdb.File{Path: now[0].Path + ".replaced-<time>" + strings.TrimPrefix(f.Path, now[0].Path), Size: f.Size})
		}
		fmt.Fprint(w, "\nThe database that is there now is kept. ")
	}
	if len(aside) == 0 {
		return
	}
	var all uint64
	fmt.Fprint(w, "Set aside beside it, and never deleted by this command:\n")
	for _, f := range aside {
		all += f.Size
		fmt.Fprintf(w, "  %s (%s)\n", f.Path, megabytes(f.Size))
	}
	if len(aside) > 1 {
		fmt.Fprintf(w, "They take %s together. Delete those you don't need,\na database always together with its -wal, -shm and -journal.\n", megabytes(all))
	}
}

func megabytes(n uint64) string { return fmt.Sprintf("%.1f MB", float64(n)/1e6) }

// confirm asks a question and answers nil for yes.
func confirm(ctx context.Context, stdout io.Writer, question string) error {
	in, terminal := askOn()
	if !terminal {
		return errors.New("Nothing was changed: there is no terminal to ask on. To go on without being asked, add --yes.")
	}
	fmt.Fprint(stdout, question+" [y/N] ")
	answer := make(chan string, 1)
	go func() { // a read can't be interrupted, Ctrl-C must work
		line, _ := bufio.NewReader(in).ReadString('\n')
		answer <- line
	}()
	select {
	case <-ctx.Done():
		fmt.Fprintln(stdout)
	case line := <-answer:
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return nil
		}
	}
	return errUnchanged
}
