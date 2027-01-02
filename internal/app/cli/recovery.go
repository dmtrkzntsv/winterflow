package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/sysinfo"
	"winterflow/pkg/util"
)

// agentEnvFile is the one written by scripts/install-agent.sh (and ship). Only
// systemd loads it. A variable for the tests.
var agentEnvFile = "/etc/winterflow/agent.env"

const recoveryUsage = `Recovery keys open this server's local UI when Winterflow cloud can't be reached.

Usage:
  %[1]s recovery-key [--label TEXT]   make a key and print it
  %[1]s recovery-key list             list the keys
  %[1]s recovery-key delete ID        delete a key and end its sessions

Flags:
  --env-file PATH   this server's settings file (default: %[2]s)
  --label TEXT      what the key is for
`

// recoveryKey manages the recovery keys in the server's data folder, whether
// or not the agent runs. It returns the exit code.
func recoveryKey(p Program, args []string, stdout, stderr io.Writer) int {
	files := recoveryEnvFiles(p)
	flags := flag.NewFlagSet("recovery-key", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintf(stderr, recoveryUsage, p.Name, strings.Join(files, ", then ")) }
	envFile := flags.String("env-file", "", "")
	label := flags.String("label", "Made on the server", "")
	var words []string
	for rest := args; ; { // flags may come after the words too
		if err := flags.Parse(rest); errors.Is(err, flag.ErrHelp) {
			return 0
		} else if err != nil {
			return 2
		}
		if flags.NArg() == 0 {
			break
		}
		words, rest = append(words, flags.Arg(0)), flags.Args()[1:]
	}
	labelled := false
	flags.Visit(func(f *flag.Flag) { labelled = labelled || f.Name == "label" })

	var run func(*config.ServerConfig, *recoverykeys.Store) error
	switch {
	case len(words) == 0:
		run = func(cfg *config.ServerConfig, keys *recoverykeys.Store) error {
			return makeKey(cfg, keys, *label, stdout)
		}
	case labelled:
	case len(words) == 1 && words[0] == "list":
		run = func(cfg *config.ServerConfig, keys *recoverykeys.Store) error {
			return listKeys(cfg, keys, makeKeyCommand(p, *envFile), stdout)
		}
	case len(words) == 2 && words[0] == "delete":
		run = func(_ *config.ServerConfig, keys *recoverykeys.Store) error {
			if err := keys.Delete(words[1]); err != nil {
				return err
			}
			fmt.Fprintln(stdout, "The recovery key is deleted, and whoever signed in with it is signed out.")
			return nil
		}
	}
	if run == nil {
		flags.Usage()
		return 2
	}

	if *envFile != "" {
		files = []string{*envFile}
	}
	cfg, err := recoveryConfig(p, files)
	if err == nil {
		err = run(cfg, recoverykeys.New(cfg.GetAgentDataDir(), appagent.KeyOwner(cfg)))
	}
	return ended(p, flags, words, err, stderr)
}

// ended says why a command failed, if it did, and answers its exit code.
func ended(p Program, flags *flag.FlagSet, words []string, err error, stderr io.Writer) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0:
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) { // without the other advice around it
			err = pathErr
		}
		fmt.Fprintf(stderr, "This needs root: %v. Run it again with: %s\n", err, withSudo(p, flags, words))
	default:
		fmt.Fprintln(stderr, err)
	}
	return 1
}

// withSudo is the command that was typed, for root to run.
func withSudo(p Program, flags *flag.FlagSet, words []string) string {
	out := withRoot(p, flags.Name())
	flags.Visit(func(f *flag.Flag) {
		out = append(out, "--"+f.Name)
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
			out = append(out, shellWord(f.Value.String()))
		}
	})
	for _, w := range words {
		if strings.HasPrefix(w, "-") {
			out = append(out, "--")
		}
		out = append(out, shellWord(w))
	}
	return strings.Join(out, " ")
}

// shellWord quotes s where a shell would not take it as it is.
func shellWord(s string) string {
	special := func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_./:@%+,=", r)
	}
	if s != "" && !strings.ContainsFunc(s, special) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// recoveryConfig reads the first of files that is there and answers the
// settings of the connected server it describes. The .env in the current
// folder is not asked: nothing says that it is this server's. As with connect,
// which server that is comes from the file alone.
func recoveryConfig(p Program, files []string) (*config.ServerConfig, error) {
	s, file, err := firstSettings(files)
	if err != nil {
		return nil, err
	}
	here, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	s.useServiceFolder(p, here)
	if err := s.applyForKeys(here); err != nil {
		return nil, err
	}
	cfg := config.NewServerConfig("connected")
	// An agent's file is a connected server's, also when this is winterflow.
	p.Connected = p.Connected || samePath(file, agentEnvFile)
	if left, err := disconnected(cfg); err != nil {
		return nil, fmt.Errorf("Whether this server was disconnected from Winterflow cloud can't be checked: %w", err)
	} else if left {
		return nil, fmt.Errorf("This server was disconnected from Winterflow cloud (settings: %s), so it has no recovery keys. Sign in to it with your password.", file)
	}
	switch isConnected, err := connected(p, cfg); {
	case err != nil:
		return nil, fmt.Errorf("Whether this server is connected to Winterflow cloud can't be checked: %w", err)
	case !isConnected:
		return nil, fmt.Errorf("This server is not connected to Winterflow cloud (settings: %s), so it has no recovery keys. Sign in to it with your password.%s", file, otherSettings(files, file))
	}
	// Never made here: a wrong path would get a key that opens nothing.
	if err := folderThere("data", cfg.GetAgentDataDir(), file); err != nil {
		return nil, err
	}
	return cfg, nil
}

// firstSettings reads the first of files that is there, and answers its name.
func firstSettings(files []string) (*settings, string, error) {
	for _, name := range files {
		if _, err := os.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			if err := fsutil.Absent(name); err != nil {
				return nil, "", unreadable(name, err)
			}
			continue
		}
		s, err := findSettings(name)
		return s, name, err
	}
	return nil, "", fmt.Errorf("This server's settings are not there: %s. Name the file with --env-file.", strings.Join(files, ", "))
}

// otherSettings says which of files is there too, beside the one that was used.
func otherSettings(files []string, used string) string {
	other := ""
	for _, name := range files {
		if _, err := os.Lstat(name); err == nil && name != used {
			other = fmt.Sprintf(" There is %[1]s too: if this server runs with that one, run this again with --env-file %[1]s.", name)
		}
	}
	return other
}

// folderThere refuses a folder of the server that is not there. file is where
// its name is from.
func folderThere(what, dir, file string) error {
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.IsDir() {
		return fmt.Errorf("The server's %s folder %s (settings: %s) is not there.", what, dir, file)
	}
	return err
}

// useServiceFolder sets the folder that the service counts relative paths from,
// where that is known. here is the folder this runs in.
func (s *settings) useServiceFolder(p Program, here string) {
	shipEnv, shipData := shipService(p)
	switch dir := filepath.Dir(s.path); {
	case shipEnv != "" && samePath(dir, filepath.Dir(shipEnv)):
		s.base = shipData
	case samePath(dir, filepath.Dir(systemEnvFile)): // an installer's
		s.base = serviceDir
	case samePath(dir, here): // as ./.env, for connect
		s.base = here
	}
}

// applyForKeys makes the process see what recovery-key needs of the server as
// its service does. A file need not name the data folder: the service then has
// the default one. Nor the certificate's: the service then looks for it in the
// folder it runs in, where that is known here.
func (s *settings) applyForKeys(here string) error {
	values := map[string]string{}
	for _, name := range []string{"AGENT_DATA_DIR", "HUB_CERT_DIR"} {
		value := s.env[name]
		if value == "" && name == "AGENT_DATA_DIR" {
			value = config.DefaultAgentDataDir
			if _, ok := fullPath(value, s.base); !ok {
				return fmt.Errorf("%s doesn't set %s, so which server it is about can't be told. Add a line %s=... with what the service uses, and run this again.", s.path, name, name)
			}
		}
		if value == "" && name == "HUB_CERT_DIR" {
			value, _ = fullPath(".", s.base)
		}
		full, err := s.location(name, value, here)
		if err != nil {
			return err
		}
		values[name] = full
	}
	s.apply(values)
	// Where the local UI answers is the file's to say, too.
	// So is the server's id, which the service takes from there too.
	for _, name := range []string{"AGENT_ID", "WEB_PORT", "API_PORT", "WEB_LISTEN_ADDR", "API_LISTEN_ADDR", "WEB_TLS"} {
		_ = os.Setenv(name, s.env[name])
	}
	return nil
}

func makeKey(cfg *config.ServerConfig, keys *recoverykeys.Store, label string, stdout io.Writer) error {
	key, err := recoverykeys.Generate()
	if err != nil {
		return err
	}
	hash, _ := recoverykeys.Hash(key)
	req := command.RecoveryCreateRequest{ID: util.GenerateID(), Label: label, Hash: hash, MadeBy: "cli"}.Normalized()
	if err := req.Validate(); err != nil {
		return err
	}
	if err := keys.Create(recoverykeys.Key{ID: req.ID, Label: req.Label, Hash: req.Hash, MadeBy: req.MadeBy}); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Recovery key: %s\nLabel:        %s\n", key, req.Label)
	console := consoleInfo(cfg)
	for _, url := range console.URLs {
		fmt.Fprintf(stdout, "Address:      %s\n", url)
	}
	if console.Fingerprint != "" {
		fmt.Fprintf(stdout, "Certificate:  SHA-256 fingerprint %s\n", console.Fingerprint)
	}
	fmt.Fprintln(stdout, "\nSave the key now: this is the only time it is shown. It signs in once.")
	if !console.Enabled {
		fmt.Fprintln(stdout, uiOff+" The key works once it is on again.")
	}
	return nil
}

const uiOff = "This server's local UI is off (WEB_PORT=0)."

// listKeys prints the keys. makeOne is the command that makes one.
func listKeys(cfg *config.ServerConfig, keys *recoverykeys.Store, makeOne string, stdout io.Writer) error {
	all, err := keys.List()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Fprintf(stdout, "This server has no recovery keys. Make one with: %s\n", makeOne)
	} else {
		table := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "ID\tLABEL\tMADE BY\tCREATED\tSTATE")
		for _, k := range all {
			info := appagent.RecoveryKeyInfo(k)
			state := "not used"
			if info.UsedAt != nil {
				state = "used " + localTime(*info.UsedAt)
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", printable(info.ID), printable(info.Label), printable(info.MadeBy), localTime(info.CreatedAt), state)
		}
		if err := table.Flush(); err != nil {
			return err
		}
	}
	if !consoleInfo(cfg).Enabled {
		fmt.Fprintln(stdout, uiOff)
	}
	return nil
}

func localTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }

// printable replaces what a terminal would act on: the service user can write
// the file, and root reads it here.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

// consoleInfo is where the local UI is, as the settings say: nothing here asks
// the agent, which may not run.
func consoleInfo(cfg *config.ServerConfig) command.ConsoleInfo {
	if cfg.GetWebPort().Port == 0 {
		return command.ConsoleInfo{URLs: []string{}}
	}
	out := command.ConsoleInfo{Enabled: true, URLs: consoleURLs(cfg)}
	if !cfg.WebTLS() {
		return out
	}
	// The server makes its certificate when it starts. One that can't be read
	// is not worth failing for: the key is made already.
	if dir := cfg.GetHubCertDir(); dir != "" {
		out.Fingerprint, _ = cert.ConsoleFingerprint(dir)
	}
	return out
}

// consoleURLs are the addresses to open the local UI at.
func consoleURLs(cfg *config.ServerConfig) []string {
	scheme := "http"
	if cfg.WebTLS() {
		scheme = "https"
	}
	host, port, _ := net.SplitHostPort(cfg.GetWebListenAddr())
	return []string{consoleURL(scheme, host, port)}
}

// consoleURL is the address to open for a UI that listens on host; for every
// interface, the one this machine reaches others with.
func consoleURL(scheme, host, port string) string {
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		if host = sysinfo.ServerIP(); host == "" {
			host, _ = os.Hostname()
		}
		if host == "" {
			host = "localhost"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}
