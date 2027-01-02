package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"winterflow/internal/app/agent/enroll"
	"winterflow/internal/infra/appsfolder"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"

	"github.com/joho/godotenv"
)

// enrollAgent is `connect` of winterflow-agent, as its installers call it.
func enrollAgent(args []string, stdout, stderr io.Writer) int {
	cmd, err := enroll.Parse(args, false, stderr)
	if err != nil {
		return enroll.ExitError
	}
	cmd.Connected = true
	warn := stderr
	if cmd.NewOwner { // it must not delete what is in use
		warn = nil
	}
	release, err := lockChange(cmd.DataDir, cmd.NewOwner, "stop it (sudo systemctl stop winterflow-agent, or your service's name)", warn)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return enroll.ExitError
	}
	defer release()
	// Before its certificate is looked at, which is a standalone's.
	if err := checkNotLeft(cmd.DataDir); err != nil {
		fmt.Fprintln(stderr, err)
		return enroll.ExitError
	}
	if own, _ := cert.SelfSigned(filepath.Join(cmd.CertDir, cert.AgentCertFile)); own { // an agent's comes from the control plane
		fmt.Fprintf(stderr, "%s has the certificate of a standalone Winterflow. Connect that server with: winterflow connect\n", cmd.CertDir)
		return enroll.ExitError
	}
	// What can't be read is no reason to keep quiet.
	_, err = os.Lstat(filepath.Join(cmd.CertDir, cert.AgentCertFile))
	before := !errors.Is(err, fs.ErrNotExist)
	if hub, err := hasHubFile(cmd.DataDir); hub || err != nil {
		before = true
	}
	code := cmd.Run(stdout, stderr)
	if code == enroll.ExitOK && before {
		fmt.Fprintln(stdout, "A Winterflow that is running keeps its earlier connection until you restart it.")
	}
	return code
}

// connect connects the server that one settings file describes: which server
// that is, whether it is in use and what is changed all come from that file.
func connect(args []string, stdout, stderr io.Writer) int {
	cmd, err := enroll.Parse(args, true, stderr)
	if err != nil {
		return enroll.ExitError
	}
	s, err := findSettings(cmd.EnvFile)
	release := func() {}
	if err == nil {
		release, err = s.prepare(&cmd, stderr)
	}
	defer func() { release() }() // once the settings are written
	if err != nil {
		fmt.Fprintln(stderr, err)
		return enroll.ExitError
	}
	code := cmd.Run(stdout, stderr)
	lines := s.missing(cmd.URL)
	switch code {
	case enroll.ExitOK:
	case enroll.ExitAlreadyEnrolled:
		// The last run may have ended before it wrote the lines.
		if hub, err := hasHubFile(cmd.DataDir); err != nil || !hub {
			return code
		}
		// Which API that was with isn't known.
		if n := len(lines); n > 0 && strings.HasPrefix(lines[n-1], apiURLName) {
			fmt.Fprintf(stdout, "%s in %s was left as it is. If this server was connected to %s, it has to say so.\n", apiURLName, s.path, cmd.URL)
			lines = lines[:n-1]
		}
		if len(lines) == 0 { // nothing was left to do
			return code
		}
	default:
		return code
	}
	if err := fsutil.Rewrite(s.path, withLines(lines)); err != nil {
		fmt.Fprintf(stderr, "This server is connected, but %s can't be changed: %v\nAdd this to it, then %s:\n\n    %s\n\nWithout it, the server may start as a new one that anybody can claim, or ask the wrong Winterflow where to connect.\n",
			s.path, err, s.restart(), strings.Join(lines, "\n    "))
		return enroll.ExitError
	}
	fmt.Fprintf(stdout, "%s says that this server is connected.\n", s.path)
	if cmd.NoRestartHint {
		return code
	}
	fmt.Fprintf(stdout, "Now %s. Until then, a Winterflow that was running before keeps its earlier connection, or else its old web UI, where anybody who can reach it can register.\n", s.restart())
	return code
}

const (
	connectedName = "CLOUD_CONNECTED"
	apiURLName    = "WINTERFLOW_API_URL"
)

// locations are the settings that say which server a settings file is about.
var locations = []string{"AGENT_DATA_DIR", "HUB_CERT_DIR", databaseName}

const databaseName = "DATABASE_URL"

// settings is the settings file of the server to connect.
type settings struct {
	path      string
	installed bool // the installed service's
	// base is the folder its relative paths count from, "" when not known.
	base string
	raw  []byte
	env  map[string]string
	// database is the line for DATABASE_URL that the file needs, "" for none.
	database string
	// unit is the service's name where looking for it found one.
	unit string
}

// findSettings reads the settings file named, or else the one that is there.
func findSettings(named string) (*settings, error) {
	path := named
	if path == "" {
		var found []string
		for _, file := range []string{systemEnvFile, ownEnvFile} {
			if _, err := os.Lstat(file); err == nil {
				found = append(found, file)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, unreadable(file, err)
			} else if err := fsutil.Absent(file); err != nil {
				return nil, unreadable(file, err)
			}
		}
		switch {
		case len(found) == 0:
			return nil, fmt.Errorf("There is no settings file: neither %s nor %s in this folder. Name the one of the server to connect with --env-file.", systemEnvFile, ownEnvFile)
		case len(found) > 1 && !samePath(found[0], found[1]):
			return nil, fmt.Errorf("There are two settings files: %s, and %s in this folder. Name the one of the server to connect with --env-file.", systemEnvFile, ownEnvFile)
		}
		path = found[0]
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	s := &settings{path: path, installed: samePath(path, systemEnvFile)}
	switch {
	case s.installed:
		s.base = serviceDir
	case samePath(path, ownEnvFile):
		s.base = filepath.Dir(path)
	default:
		if own, data := shipService(Winterflow); own != "" && samePath(path, own) {
			s.base = data
		}
	}
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a link, which is not followed. Name the file itself with --env-file.", path)
	}
	f, err := fsutil.OpenRegular(path)
	if err != nil {
		return nil, unreadable(path, err)
	}
	defer f.Close()
	if s.raw, err = io.ReadAll(f); err != nil {
		return nil, unreadable(path, err)
	}
	if s.env, err = godotenv.UnmarshalBytes(s.raw); err != nil {
		return nil, unreadable(path, envFileError(path, err))
	}
	return s, nil
}

func unreadable(path string, err error) error {
	return fmt.Errorf("The settings file %s can't be read: %w.%s", path, err, sudoHint(err))
}

// sudoHint says what to do when err is a missing permission.
func sudoHint(err error) string {
	if errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0 {
		return " Run this again with sudo."
	}
	return ""
}

// restart is what makes the service read its settings again.
func (s *settings) restart() string {
	if s.installed {
		return "restart the service (sudo systemctl restart winterflow)"
	}
	return "restart Winterflow"
}

// service is the name of the systemd service with these settings, "" when it
// isn't known.
func (s *settings) service() string {
	if s.unit != "" {
		return s.unit
	}
	if s.installed {
		return "winterflow"
	}
	if own, _ := shipService(Winterflow); own != "" && samePath(s.path, own) {
		return shellWord(filepath.Base(filepath.Dir(own)))
	}
	return ""
}

// stop is what ends the service, so that it lets go of its files.
func (s *settings) stop() string {
	if name := s.service(); name != "" {
		return "stop the service (sudo systemctl stop " + name + ")"
	}
	return "stop it"
}

// start is what begins it again.
func (s *settings) start() string {
	if name := s.service(); name != "" {
		return "start the service (sudo systemctl start " + name + ")"
	}
	return "start Winterflow"
}

// lockChange keeps other commands from connecting or disconnecting the server
// with that data folder, and with alone also keeps it from being started, until
// release. how says how it is stopped. On a filesystem without locks the second
// is left to the user, whom warn tells it; nil refuses.
func lockChange(dataDir string, alone bool, how string, warn io.Writer) (release func(), err error) {
	change, err := serverstate.ChangeLock(dataDir)
	if errors.Is(err, errors.ErrUnsupported) && warn != nil {
		change, err = func() {}, nil
	}
	var changing serverstate.ErrChanging
	if err != nil && !errors.As(err, &changing) {
		err = fmt.Errorf("Whether this server is being connected or disconnected by another command can't be checked: %w.%s", err, sudoHint(err))
	}
	if err != nil || !alone {
		return change, err
	}
	serve, err := serverstate.Lock(dataDir)
	if errors.Is(err, errors.ErrUnsupported) && warn != nil {
		fmt.Fprintf(warn, "Whether Winterflow is running can't be checked, since the disk of %s has no locks. If it is, %s now.\n", dataDir, how)
		return change, nil
	}
	if err != nil {
		change()
		return nil, stillRunning(err, how)
	}
	return func() { serve(); change() }, nil
}

func stillRunning(err error, how string) error {
	var running serverstate.ErrRunning
	if !errors.As(err, &running) {
		return fmt.Errorf("Whether Winterflow is running on this server can't be checked: %w.%s", err, sudoHint(err))
	}
	process := ""
	if running.PID != 0 {
		process = fmt.Sprintf(" (process %d)", running.PID)
	}
	return fmt.Errorf("Winterflow is running on this server%s. First %s, then run this again.", process, how)
}

// prepare gives cmd the folders in the settings, and refuses, before anything
// is changed, a server that is in use or running, or may be, and settings that
// can't be changed afterwards. Until release, nobody else changes this server,
// and one that was not connected can't be started.
func (s *settings) prepare(cmd *enroll.Command, stderr io.Writer) (release func(), err error) {
	release = func() {}
	here, err := os.Getwd()
	if err != nil {
		return release, err
	}
	values := map[string]string{}
	for _, name := range locations[:2] {
		if s.env[name] == "" {
			return release, s.unset(name)
		}
		if values[name], err = s.location(name, s.env[name], here); err != nil {
			return release, err
		}
	}
	if s.env[databaseName] != "" {
		if values[databaseName], err = s.location(databaseName, s.env[databaseName], here); err != nil {
			return release, err
		}
	}
	if s.env["AGENT_ID"] != "" { // the program believes it before the certificate
		return release, fmt.Errorf("AGENT_ID in %s gives this server an id, and connecting gives it a new one. Remove that line and run this again.", s.path)
	}
	for _, folder := range []struct {
		flag, setting string
		given         *string
	}{{"--data-dir", "AGENT_DATA_DIR", &cmd.DataDir}, {"--cert-dir", "HUB_CERT_DIR", &cmd.CertDir}} {
		if *folder.given != "" && !samePath(*folder.given, values[folder.setting]) {
			return release, fmt.Errorf("%s is not the folder that %s names in %s. Leave it out, or name the settings file of the server you mean with --env-file.", folder.flag, folder.setting, s.path)
		}
		*folder.given = values[folder.setting]
	}
	if err := checkNotLeft(cmd.DataDir); err != nil {
		return release, err
	}
	elsewhere := os.Getenv(databaseName)
	s.apply(values)
	if s.env[databaseName] == "" {
		_ = os.Unsetenv(databaseName)
	}
	unchecked := func(err error) error {
		return fmt.Errorf("Whether this server is already in use can't be checked: %w.%s", err, sudoHint(err))
	}
	cmd.Connected, err = connected(Winterflow, config.NewServerConfig("standalone"))
	if err != nil {
		return release, unchecked(err)
	}
	if cmd.Connected {
		if err := checkNotAway(cmd.DataDir, cmd.CertDir); err != nil {
			return release, err
		}
	}
	if s.env[databaseName] == "" {
		if err := s.findDatabase(cmd.Connected, here, elsewhere); err != nil {
			return release, err
		}
	}
	if !cmd.Connected { // connected already, it may be connected again
		if pid, yes, err := serverstate.Running(cmd.DataDir); yes {
			return release, stillRunning(serverstate.ErrRunning{PID: pid}, s.stop())
		} else if err != nil && !errors.Is(err, errors.ErrUnsupported) {
			return release, unchecked(err)
		}
		if err := s.checkUnused(); err != nil {
			return release, err
		}
		// Nothing notices a Winterflow of an older release that runs, and the
		// code may take minutes: somebody can have registered by then.
		cmd.Before = func() error {
			if err := s.checkUnused(); err != nil {
				return err
			}
			if s.database == "" {
				return nil
			}
			if err := fsutil.Rewrite(s.path, withLines([]string{s.database})); err != nil {
				return fmt.Errorf("%s can't be changed to name this server's database: %w", s.path, err)
			}
			return nil
		}
	}
	if cmd.NewOwner {
		mode := "standalone"
		if cmd.Connected {
			mode = "connected"
		}
		if cmd.Database = config.NewServerConfig(mode).DatabasePath(); cmd.Database == "" {
			return release, fmt.Errorf("DATABASE_URL in %s doesn't name a file, so --new-owner can't tell which database to remove.", s.path)
		}
		if cmd.Connected && !strings.HasPrefix(s.env[databaseName], sqlite.Scheme) {
			if err := s.checkOwnDatabase(cmd.Database); err != nil {
				return release, err
			}
		} else if other := otherDatabase(cmd.Database, cmd.DataDir, s.base); other != "" {
			if fi, err := os.Stat(cmd.Database); err != nil || fi.Size() == 0 {
				return release, fmt.Errorf("DATABASE_URL in %s names %s, which isn't there, but there is %s. So --new-owner can't tell which history is this server's. Nothing was changed. Correct that line, then run this again.", s.path, cmd.Database, other)
			}
			fmt.Fprintf(stderr, "--new-owner removes the history in %s, which %s names. %s stays: if that is this server's too, remove it yourself.\n", cmd.Database, s.path, other)
		}
	}
	// A code can be claimed only once, so find out now.
	lines := s.missing(cmd.URL)
	if s.database != "" {
		lines = append(lines, s.database)
	}
	if err := fsutil.CheckRewrite(s.path, withLines(lines)); err != nil {
		return release, fmt.Errorf("%s has to say that this server is connected, but it can't be changed: %w.%s", s.path, err, sudoHint(err))
	}
	warn := stderr
	if cmd.NewOwner {
		warn = nil
	}
	held, err := lockChange(cmd.DataDir, !cmd.Connected || cmd.NewOwner, s.stop(), warn)
	if err != nil {
		return release, err
	}
	// It may have been disconnected until now.
	if err := checkNotLeft(cmd.DataDir); err != nil {
		held()
		return release, err
	}
	return held, nil
}

// otherDatabase is a database with the default name in one of the folders, when
// that isn't the file at path; "" for none. It may be what the settings named
// before somebody changed them or they were cut.
func otherDatabase(path string, folders ...string) string {
	named, _ := os.Stat(path)
	for _, dir := range folders {
		other := filepath.Join(dir, config.DatabaseFile)
		if fi, err := os.Stat(other); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 && !samePath(path, other) && !(named != nil && os.SameFile(named, fi)) {
			return other
		}
	}
	return ""
}

// checkOwnDatabase refuses to remove the file with the default name when it is a
// standalone's, which early releases could put beside a connected server.
func (s *settings) checkOwnDatabase(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	foreign, err := localdb.Foreign(ctx, path)
	if err != nil {
		return fmt.Errorf("Whose database %s is can't be checked, so nothing was changed: %w.%s", path, err, sudoHint(err))
	}
	if foreign {
		return fmt.Errorf("%s is the database of another Winterflow on this machine, a standalone with its own accounts. Nothing was changed. Name this server's own database in %s with a line DATABASE_URL=sqlite:// and the file's full path, then run this again. If that file is to be removed, name it there.", path, s.path)
	}
	return nil
}

func (s *settings) unset(name string) error {
	return fmt.Errorf("%s doesn't set %s, so which server it is about can't be told. Add a line %s=... with what the service uses, and run this again.", s.path, name, name)
}

// checkUnused refuses a server that has an app or an owner.
func (s *settings) checkUnused() error {
	used, err := inUse()
	if err != nil {
		return fmt.Errorf("Whether this server is already in use can't be checked: %w.%s", err, sudoHint(err))
	}
	if used {
		return errInUse
	}
	return nil
}

var errInUse = errors.New("Connecting a server that is already in use is not available yet.")

// checkNotLeft refuses a server that left Winterflow cloud: it is a standalone
// with an owner, although its settings still say that it is connected.
func checkNotLeft(dataDir string) error {
	d, err := serverstate.ReadDisconnected(dataDir)
	if err != nil {
		return fmt.Errorf("Whether this server was disconnected from Winterflow cloud can't be checked: %w.%s", err, sudoHint(err))
	}
	if d != nil {
		return errInUse
	}
	return nil
}

// checkNotAway refuses a server that reads as connected although its certificate
// folder says that its database has an owner: it left Winterflow cloud, and the
// disk with its data, which says so, isn't there.
func checkNotAway(dataDir, certDir string) error {
	mark, err := serverstate.ReadMark(cmp.Or(certDir, "."))
	if err != nil {
		return fmt.Errorf("Whether this server was disconnected from Winterflow cloud can't be checked: %w.%s", err, sudoHint(err))
	}
	if mark == nil || mark.State != serverstate.Owned {
		return nil
	}
	path := filepath.Join(certDir, serverstate.MarkFile)
	return fmt.Errorf("This server was disconnected from Winterflow cloud and has an owner (%s), but %s is not there. Nothing was changed. Check that the disk with %s is mounted. If that disk is gone for good, remove %s and run this again.", path, filepath.Join(dataDir, serverstate.DisconnectedFile), dataDir, path)
}

// findDatabase is for settings without DATABASE_URL, which here and elsewhere,
// what the process has for it, say nothing about. A connected server has its
// database in the data folder then, another one in the folder the service
// works in. One that is there gets a line, so that the server goes on with it
// once it is connected.
func (s *settings) findDatabase(isConnected bool, here, elsewhere string) error {
	url := config.NewServerConfig("connected").GetDbURL()
	if !isConnected {
		var ok bool
		if url, ok = fullPath(sqlite.Scheme+config.DatabaseFile, s.base); !ok {
			return s.unset(databaseName)
		}
	}
	if !readAlike(s.raw, databaseName) && len(settingLines(s.raw, databaseName)) > 0 {
		return s.unset(databaseName) // the service may read a value there
	}
	if elsewhere != "" {
		if set, ok := fullPath(elsewhere, here); !ok || !samePath(set, url) {
			return s.setApart(databaseName)
		}
	}
	_ = os.Setenv(databaseName, url)
	path := strings.TrimPrefix(url, sqlite.Scheme)
	if isConnected {
		return nil
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		if err := fsutil.Absent(path); err != nil {
			return fmt.Errorf("This server's database can't be looked for: %w.%s", err, sudoHint(err))
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("This server's database can't be looked for: %w.%s", err, sudoHint(err))
	}
	s.database = databaseName + "=" + url
	if !plainPath.MatchString(path) {
		s.database = databaseName + "='" + url + "'"
	}
	if !readAlike([]byte(s.database), databaseName) || strings.ContainsAny(path, "\r\n") {
		return fmt.Errorf("The path of this server's database, %q, can't be written into %s. Move this server's folder to a path of letters, digits and dashes.", path, s.path)
	}
	return nil
}

// plainPath is one that needs no quotes in an env file.
var plainPath = regexp.MustCompile(`^[A-Za-z0-9/._+@-]+$`)

// location is the full path of one location, which the service has as value,
// from the file or as its default. here is the folder this runs in.
func (s *settings) location(name, value, here string) (string, error) {
	// A line that only one of the two reads is as bad as one they read apart.
	if !readAlike(s.raw, name) && (s.env[name] != "" || len(settingLines(s.raw, name)) > 0) {
		return "", fmt.Errorf("The service may read the line for %s in %s differently than this command (because of a $, \\, #, quote, colon or \"export\"). Write the line as %s='...', with the value in single quotes and nothing else, and run this again.", name, s.path, name)
	}
	full, ok := fullPath(value, s.base)
	if !ok && value != "" {
		return "", fmt.Errorf("%s has a relative path for %s, and the folder it counts from isn't known or isn't there. Write the full path into the file and run this again.", s.path, name)
	}
	if set := os.Getenv(name); set != "" {
		if set, ok := fullPath(set, here); !ok || !samePath(set, full) {
			return "", s.setApart(name)
		}
	}
	return full, nil
}

func (s *settings) setApart(name string) error {
	return fmt.Errorf("%s is set to something else here than in %s. Unset it, or name the settings file of the server you mean with --env-file.", name, s.path)
}

// readAlike reports whether the lines for name in an env file mean the same to
// godotenv, which reads them here, and to systemd, which reads them for the
// service: godotenv expands $NAME and ends a value at " #", systemd does
// neither. It also skips a line with "export" or a colon, and joins one to the
// line before that ends in a backslash.
func readAlike(raw []byte, name string) bool {
	found := settingLines(raw, name)
	return len(found) > 0 && !slices.ContainsFunc(found, func(m [][]byte) bool {
		return len(m[1]) > 0 || len(m[2]) > 0 || string(m[3]) != "=" || !plainValue.Match(m[4])
	})
}

// settingLines finds the lines of an env file that may set name.
func settingLines(raw []byte, name string) [][][]byte {
	line := regexp.MustCompile(`(?m)(\\\r?\n)?^[ \t]*(export[ \t]+)?` + name + `[ \t]*([=:])(.*)$`)
	return line.FindAllSubmatch(raw, -1)
}

var plainValue = regexp.MustCompile(`^\s*(?:[^$\\#'"]*|"[^$\\"]*"|'[^\\']*')\s*$`)

// apply makes the process see the server as its service does: what it has set
// itself about the server no longer counts.
func (s *settings) apply(values map[string]string) {
	for name, value := range values {
		_ = os.Setenv(name, value)
	}
	_ = os.Setenv(connectedName, s.env[connectedName])
	// What a postgres:// DATABASE_URL leaves out comes from these.
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); strings.HasPrefix(name, "PG") {
			_ = os.Unsetenv(name)
		}
	}
	for name, value := range s.env {
		if strings.HasPrefix(name, "PG") {
			_ = os.Setenv(name, value)
		}
	}
}

// fullPath is a path, or a sqlite:// URL with one, counted from base. It
// answers false for a relative one when base is no folder.
func fullPath(value, base string) (string, bool) {
	path, isSQLite := strings.CutPrefix(value, sqlite.Scheme)
	if !isSQLite && strings.Contains(value, "://") || path == "" || filepath.IsAbs(path) {
		return value, true
	}
	if fi, err := os.Stat(base); err != nil || !fi.IsDir() {
		return "", false
	}
	return value[:len(value)-len(path)] + filepath.Join(base, path), true
}

// samePath reports whether a and b, paths or database URLs, are one file or
// folder, there or not yet.
func samePath(a, b string) bool {
	if a == b {
		return true
	}
	a, aSQLite := strings.CutPrefix(a, sqlite.Scheme)
	b, bSQLite := strings.CutPrefix(b, sqlite.Scheme)
	if aSQLite != bSQLite {
		return false
	}
	if fa, err := os.Stat(a); err == nil {
		fb, err := os.Stat(b)
		return err == nil && os.SameFile(fa, fb)
	}
	a, errA := filepath.Abs(a)
	b, errB := filepath.Abs(b)
	return errA == nil && errB == nil && a == b
}

// inUse reports whether the server the process's environment describes has an
// app or a user, which connecting would leave behind, or had one: then its
// database is missing.
func inUse() (bool, error) {
	cfg := config.NewServerConfig("standalone")
	mark, err := serverstate.ReadMark(cmp.Or(cfg.GetHubCertDir(), "."))
	if err != nil || mark != nil && mark.State == serverstate.Owned {
		return true, err
	}
	if path := cfg.DatabasePath(); mark != nil && path != "" {
		if _, err := os.Stat(path); err != nil {
			return true, fmt.Errorf("its database, which may have an account, can't be read: %w", err)
		}
	}
	apps, err := appsfolder.Read(cfg)
	if errors.Is(err, fs.ErrNotExist) {
		err = fsutil.Absent(cfg.GetAppsDataDir())
	}
	if err != nil || len(apps.Apps) > 0 {
		return true, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	used, err := db.HasUser(ctx, cfg.GetDbURL())
	if err != nil && !strings.HasPrefix(cfg.GetDbURL(), sqlite.Scheme) {
		// What the driver says can quote the URL, and with it the password.
		err = errors.New("the database in DATABASE_URL doesn't answer, or the URL is wrong")
	}
	return used, err
}

// missing are the lines the file needs once the server is connected to the API
// at url, the API's last. With the first the server stays connected while its
// data folder, and hub.json with it, isn't there.
func (s *settings) missing(url string) []string {
	var lines []string
	if !config.NewServerConfig("standalone").GetCloudConnected() {
		lines = append(lines, connectedName+"=true")
	}
	has := strings.TrimRight(strings.TrimSpace(s.env[apiURLName]), "/")
	if has != url && (has != "" || url != config.DefaultWinterflowAPIURL) {
		lines = append(lines, apiURLName+"="+url)
	}
	return lines
}

// withLines makes an env file have lines, and changes nothing else in it.
func withLines(lines []string) func([]byte) ([]byte, error) {
	return func(raw []byte) ([]byte, error) {
		if len(lines) == 0 {
			return raw, nil
		}
		want, err := godotenv.UnmarshalBytes(raw)
		if err != nil {
			return nil, errors.New("it is not a valid settings file") // err quotes it
		}
		var names []string
		for _, line := range lines {
			name, _, _ := strings.Cut(line, "=")
			one, err := godotenv.Unmarshal(line)
			if err != nil {
				return nil, errors.New("a line it needs can't be written")
			}
			names, want[name] = append(names, name), one[name]
		}
		old := regexp.MustCompile(`^\s*(export\s+)?(` + strings.Join(names, "|") + `)\s*[=:]`)
		var out []byte
		for line := range bytes.Lines(raw) {
			if !old.Match(line) {
				out = append(out, line...)
			}
		}
		if len(out) > 0 && !bytes.HasSuffix(out, []byte("\n")) {
			out = append(out, '\n')
		}
		out = append(out, strings.Join(lines, "\n")+"\n"...)
		// A value over several lines may hold what looks like one of them.
		if got, err := godotenv.UnmarshalBytes(out); err != nil || !maps.Equal(got, want) {
			return nil, errors.New("adding a line would change its other settings")
		}
		return out, nil
	}
}
