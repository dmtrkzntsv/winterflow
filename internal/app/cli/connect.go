package cli

import (
	"bytes"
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
	"winterflow/internal/infra/db/sqlite"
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
	if err == nil {
		err = s.prepare(&cmd)
	}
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
var locations = []string{"AGENT_DATA_DIR", "HUB_CERT_DIR", "DATABASE_URL"}

// settings is the settings file of the server to connect.
type settings struct {
	path      string
	installed bool // the installed service's
	// base is the folder its relative paths count from, "" when not known.
	base string
	raw  []byte
	env  map[string]string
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

// prepare gives cmd the folders in the settings, and refuses, before anything
// is changed, a server that is in use, or may be, and settings that can't be
// changed afterwards.
func (s *settings) prepare(cmd *enroll.Command) error {
	values, err := s.locations()
	if err != nil {
		return err
	}
	if s.env["AGENT_ID"] != "" { // the program believes it before the certificate
		return fmt.Errorf("AGENT_ID in %s gives this server an id, and connecting gives it a new one. Remove that line and run this again.", s.path)
	}
	for _, folder := range []struct {
		flag, setting string
		given         *string
	}{{"--data-dir", "AGENT_DATA_DIR", &cmd.DataDir}, {"--cert-dir", "HUB_CERT_DIR", &cmd.CertDir}} {
		if *folder.given != "" && !samePath(*folder.given, values[folder.setting]) {
			return fmt.Errorf("%s is not the folder that %s names in %s. Leave it out, or name the settings file of the server you mean with --env-file.", folder.flag, folder.setting, s.path)
		}
		*folder.given = values[folder.setting]
	}
	s.apply(values)
	isConnected, err := connected(Winterflow, config.NewServerConfig("standalone"))
	used := false
	if err == nil && !isConnected { // connected already, it may be connected again
		used, err = inUse()
	}
	if err != nil {
		return fmt.Errorf("Whether this server is already in use can't be checked: %w.%s", err, sudoHint(err))
	}
	if used {
		return errors.New("Connecting a server that is already in use is not available yet.")
	}
	cmd.Connected = isConnected
	// A code can be claimed only once, so find out now.
	if err := fsutil.CheckRewrite(s.path, withLines(s.missing(cmd.URL))); err != nil {
		return fmt.Errorf("%s has to say that this server is connected, but it can't be changed: %w.%s", s.path, err, sudoHint(err))
	}
	return nil
}

// locations are the values of the locations in the file, with full paths.
// What the process itself has set must be the same: it may mean another server.
func (s *settings) locations() (map[string]string, error) {
	here, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, name := range locations {
		value := s.env[name]
		if value == "" {
			return nil, fmt.Errorf("%s doesn't set %s, so which server it is about can't be told. Add a line %s=... with what the service uses, and run this again.", s.path, name, name)
		}
		if values[name], err = s.location(name, value, here); err != nil {
			return nil, err
		}
	}
	return values, nil
}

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
			return "", fmt.Errorf("%s is set to something else here than in %s. Unset it, or name the settings file of the server you mean with --env-file.", name, s.path)
		}
	}
	return full, nil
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
// app or a user, which connecting would leave behind.
func inUse() (bool, error) {
	cfg := config.NewServerConfig("standalone")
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
			name, value, _ := strings.Cut(line, "=")
			names, want[name] = append(names, name), value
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
