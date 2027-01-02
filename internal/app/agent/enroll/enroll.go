// Package enroll implements the `enroll` command, also called `connect`:
// it asks for a certificate for the agent key (made when there is none), shows
// a code the user enters in the web app, and stores the certificate the API
// signs once the code is claimed.
package enroll

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/execrun"
	"winterflow/internal/infra/hubfile"
	"winterflow/internal/infra/recoverykeys"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"
)

// Exit codes.
const (
	ExitOK              = 0
	ExitError           = 1
	ExitGaveUp          = 2
	ExitAlreadyEnrolled = 3
)

// PollEvery is how often Run asks whether the code was claimed. A variable for
// the tests.
var PollEvery = 3 * time.Second

// maxTransient bounds consecutive transient failures of one call.
const maxTransient = 40

type options struct {
	url, certDir, hostname string
	// envOut receives the agent's environment lines, "" for nowhere.
	envOut string
	// dataDir is the agent's AGENT_DATA_DIR: hub.json (the hub and the
	// trusted hub certificates) goes there, which also says that the server
	// is connected.
	dataDir string
	// newKey makes a new agent.key; yes does it without asking.
	newKey, yes bool
	// reenroll goes on although the server is enrolled. What is there stays in
	// use until the new certificate is renamed over the old one.
	reenroll bool
	// connected, newOwner, database and before: see Command.
	connected, newOwner bool
	database            string
	before              func() error
	// in is where the answer to a question is read, if it is a terminal.
	in        io.Reader
	terminal  bool
	pollEvery time.Duration
	sleep     func(context.Context, time.Duration)
	backoff   func(attempt int) time.Duration
	out       io.Writer
}

// Command is one command line of enroll or connect.
type Command struct {
	URL, CertDir, DataDir string
	// EnvFile is the settings file to take the folders from, "" for the one
	// that is found.
	EnvFile string
	// Connected says that this is a connected server, which does not get
	// another identity unasked.
	Connected bool
	// Reenroll connects a server again that is connected already.
	Reenroll bool
	// NewOwner removes what the server knows of its earlier owner: Database,
	// the full path of its database, every copy of it, and the commands that
	// were run. Nothing may have the database open.
	NewOwner bool
	Database string
	// Before is called once the code was entered, before anything of the server
	// is changed; nil for nothing. Its error leaves the server as it was.
	Before func() error
	// NoRestartHint: whoever runs this starts the service itself.
	NoRestartHint bool

	o options
}

// Parse reads the command line of a program whose settings file names the
// folders (fromSettings), or of one that must be given them. An error, which
// --help is too, has been written to stderr.
func Parse(args []string, fromSettings bool, stderr io.Writer) (Command, error) {
	var c Command
	fs := flag.NewFlagSet("enroll", flag.ContinueOnError)
	fs.SetOutput(stderr)
	host, _ := os.Hostname()
	folder, envOut := " (required)", " (required)"
	if !fromSettings {
		fs.StringVar(&c.Database, "database", "", "the agent's database `file`, which --new-owner removes (required with it)")
	}
	if fromSettings {
		folder, envOut = " (default, and only choice: the one in the settings file)", ""
		fs.Func("env-file", "the settings `file` of the service to connect (default: the installed service's, or ./.env)", func(v string) error {
			if v == "" { // an unset variable in a script
				return errors.New("no file named")
			}
			c.EnvFile = v
			return nil
		})
		fs.BoolVar(&c.NoRestartHint, "no-restart-hint", false, "don't say that the service has to be restarted (for an installer that does it)")
	}
	fs.StringVar(&c.URL, "url", config.DefaultWinterflowAPIURL, "Winterflow API URL")
	fs.StringVar(&c.CertDir, "cert-dir", "", "directory for agent.key, agent.crt and ca.crt"+folder)
	fs.StringVar(&c.DataDir, "data-dir", "", "the agent's data directory (AGENT_DATA_DIR), receiving hub.json"+folder)
	fs.StringVar(&c.o.envOut, "env-out", "", "file receiving the agent's environment lines"+envOut)
	fs.StringVar(&c.o.hostname, "hostname", host, "name shown next to the code")
	fs.BoolVar(&c.Reenroll, "reenroll", false, "connect a server again that was removed in Winterflow: once the code is entered it gets a new certificate, and its recovery keys and the sign-ins to its local UI are removed; its history and agent.key stay")
	fs.BoolVar(&c.NewOwner, "new-owner", false, "with --reenroll, for a server that somebody else takes over: also remove its database with all its history and copies, and the output of its commands; the service has to be stopped; the apps, their files and their secrets stay")
	fs.BoolVar(&c.o.newKey, "new-key", false, "make a new agent.key: the secrets stored on this server can't be read any more; the old key is kept as agent.key.old-<time>")
	fs.BoolVar(&c.o.yes, "yes", false, "don't ask before --new-key makes the new key")
	err := fs.Parse(args)
	if err != nil {
		return c, err
	}
	switch {
	case fs.NArg() > 0: // the flags after it were not read
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case !fromSettings && (c.CertDir == "" || c.DataDir == "" || c.o.envOut == ""):
		err = errors.New("--cert-dir, --data-dir and --env-out are required")
	case c.NewOwner && !c.Reenroll:
		err = errors.New("--new-owner removes what the earlier owner of a connected server left, so it needs --reenroll too")
	case !fromSettings && c.NewOwner && c.Database == "":
		err = errors.New("--new-owner needs --database with the full path of the agent's database: the file in DATABASE_URL, or else winterflow.sqlite in the agent's data directory")
	default:
		c.URL, err = checkURL(c.URL)
	}
	if err != nil {
		fmt.Fprintln(stderr, "enroll:", err)
	}
	return c, err
}

// Run enrolls and returns the process exit code.
func (c Command) Run(stdout, stderr io.Writer) int {
	o := c.o
	o.url, o.certDir, o.dataDir = c.URL, c.CertDir, c.DataDir
	o.connected, o.reenroll = c.Connected, c.Reenroll
	o.newOwner, o.database, o.before = c.NewOwner, c.Database, c.Before
	o.out, o.in, o.terminal = stdout, os.Stdin, term.IsTerminal(int(os.Stdin.Fd()))
	o.pollEvery = PollEvery
	o.sleep = ctxSleep
	o.backoff = func(n int) time.Duration {
		d := time.Duration(1<<min(n, 5)) * time.Second
		return min(d, 30*time.Second)
	}
	ctx, cancel := signalContext()
	defer cancel()
	code, err := run(ctx, o)
	if err != nil {
		fmt.Fprintln(stderr, "enroll:", err)
	}
	return code
}

func checkURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid URL %q", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid URL %q", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		h := u.Hostname()
		ip := net.ParseIP(h)
		if h != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("the API URL must be https (http is allowed only for loopback)")
		}
	default:
		return "", fmt.Errorf("invalid URL %q", raw)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func run(ctx context.Context, o options) (int, error) {
	certPath := filepath.Join(o.certDir, "agent.crt")
	// The certificate a standalone signed itself is no enrollment.
	selfSigned, err := cert.SelfSigned(certPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := fsutil.Absent(certPath); err != nil {
			return ExitError, err
		}
	case errors.Is(err, cert.ErrDamaged) && o.connected && !o.reenroll:
		return ExitError, fmt.Errorf("%s is damaged, so this server can't be identified any more. To get a new certificate, remove the server in Winterflow and run this again with --reenroll. The apps and the key stay.", certPath)
	case errors.Is(err, cert.ErrDamaged): // nobody knows this server by it
	case err != nil:
		return ExitError, err
	case !selfSigned && !o.reenroll:
		fmt.Fprintf(o.out, "Already enrolled (%s exists); nothing changed.\nIf this server was removed in Winterflow, run this again with --reenroll to connect it again.\n", certPath)
		return ExitAlreadyEnrolled, nil
	}
	key, err := chooseKey(ctx, o)
	if err != nil {
		return ExitError, err
	}
	// A code can be claimed only once, so find out now what can't be written.
	if err := checkFolders(o); err != nil {
		return ExitError, err
	}
	if !o.reenroll { // else the key in use stays until the certificate goes too
		if err := key.putBack(o); err != nil {
			return ExitError, err
		}
	}
	csr, err := key.request(o.hostname)
	if err != nil {
		return ExitError, err
	}
	c := newClient(o.url)

	var res codeResult
	if err := withRetry(ctx, o, func() (err error) { res, err = c.start(ctx, csr, o.hostname); return }); err != nil {
		return failure(o, err)
	}
	printCode(o.out, res)

	for {
		select {
		case <-ctx.Done():
			return ExitError, ctx.Err()
		default:
		}
		o.sleep(ctx, o.pollEvery)
		var st statusResult
		if err := withRetry(ctx, o, func() (err error) { st, err = c.status(ctx, res.PollSecret); return }); err != nil {
			return failure(o, err)
		}
		switch st.State {
		case "pending":
		case "expired":
			var next codeResult
			if err := withRetry(ctx, o, func() (err error) { next, err = c.refresh(ctx, res.PollSecret); return }); err != nil {
				return failure(o, err)
			}
			next.PollSecret = res.PollSecret
			res = next
			printCode(o.out, res)
		case "failed":
			return gaveUp(o)
		case "uncollected":
			fmt.Fprintln(o.out, "This server was added but the certificate wasn't collected in time. Remove it in Winterflow and run the installer again.")
			return ExitError, nil
		case "claimed":
			if err := store(o, st, key); err != nil {
				return ExitError, err
			}
			fmt.Fprintf(o.out, "Connected as %s\n", st.ServerID)
			return ExitOK, nil
		default:
			return ExitError, fmt.Errorf("unexpected enrollment state %q", st.State)
		}
	}
}

func gaveUp(o options) (int, error) {
	fmt.Fprintln(o.out, "No code was entered. Run the installer again to get a new one.")
	return ExitGaveUp, nil
}

func failure(o options, err error) (int, error) {
	if errors.Is(err, errNoCodes) {
		return gaveUp(o)
	}
	return ExitError, err
}

// withRetry retries transient failures with backoff; other errors return.
func withRetry(ctx context.Context, o options, fn func() error) error {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil || !errors.Is(err, errTransient) {
			return err
		}
		if attempt >= maxTransient {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		o.sleep(ctx, o.backoff(attempt))
	}
}

func printCode(w io.Writer, r codeResult) {
	mins := int(time.Until(r.ExpiresAt).Round(time.Minute) / time.Minute)
	if mins < 1 {
		mins = 1
	}
	line := "+------------------------------------------+"
	info := "  Valid for " + plural(mins, "minute", "minutes") + ", " + plural(r.CodesLeft, "code", "codes") + " left"
	fmt.Fprintf(w, "\n%s\n|  Enter this code in Winterflow:  %-8s|\n|%-42s|\n%s\n\n", line, r.Code, info, line)
}

var (
	hostRe = regexp.MustCompile(`^[A-Za-z0-9.:-]+$`)
	// fingerprintRe is a hub certificate fingerprint: hex SHA-256.
	fingerprintRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// checkServerValues refuses hub host, port and server id values that are not
// plain: they end up in an environment file read by systemd.
func checkServerValues(host, port, serverID string) error {
	if !hostRe.MatchString(host) {
		return fmt.Errorf("invalid hub host %q", host)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || port != strconv.Itoa(n) {
		return fmt.Errorf("invalid hub port %q", port)
	}
	if !hubfile.ValidServerID(serverID) {
		return fmt.Errorf("invalid server id %q", serverID)
	}
	return nil
}

// checkFolders makes the folders store writes in, where they are missing, and
// checks that it can.
func checkFolders(o options) error {
	if err := grpcagent.NewHubStore(o.dataDir).CheckWritable(); err != nil {
		return err
	}
	if err := fsutil.MkdirAll(o.certDir, 0o755); err != nil {
		return err
	}
	if o.envOut != "" {
		if err := fsutil.CheckWritable(filepath.Dir(o.envOut)); err != nil {
			return err
		}
	}
	if err := fsutil.CheckWritable(o.certDir); err != nil {
		return err
	}
	if o.newOwner {
		if err := checkDatabase(o.database); err != nil {
			return fmt.Errorf("%w. Without the right file, the earlier owner's history can't be removed, so nothing was changed", err)
		}
		if err := checkClosed(o); err != nil {
			return err
		}
	}
	return recoverykeys.New(o.dataDir, recoverykeys.Of("")).CheckClear()
}

// checkClosed refuses databases that a program has open: one that runs goes on
// writing to a file that was removed. Releases that take no lock are noticed by
// nothing else.
func checkClosed(o options) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, path := range []string{o.database, filepath.Join(o.dataDir, bootstrap.ConsoleDBFile)} {
		used, err := localdb.InUse(ctx, path)
		if err != nil {
			return fmt.Errorf("Whether a program uses the database %s can't be checked, so nothing was changed: %w", path, err)
		}
		if used {
			return fmt.Errorf("Another program has the database %s open, maybe a Winterflow of an older release that is still running. Nothing was changed. Stop it, then run this again.", path)
		}
	}
	return nil
}

// checkDatabase refuses a path that is not the database's, or whose folder can't
// be written: the file is removed once the code is entered.
func checkDatabase(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("the full path of this server's database isn't known")
	}
	if err := fsutil.Absent(path); err != nil {
		return err
	}
	if dir, err := os.Stat(path); err == nil && dir.IsDir() {
		return fmt.Errorf("%s is a folder and not a database", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fsutil.CheckWritable(filepath.Dir(path)) // copies of it may be there
	}
	if err != nil {
		return err
	}
	f, err := fsutil.OpenRegular(real)
	if err != nil {
		return err
	}
	defer f.Close()
	const magic = "SQLite format 3\x00"
	head := make([]byte, len(magic))
	// A damaged one may have lost its head, but has another owner's rows.
	if n, err := io.ReadFull(f, head); n > 0 && string(head[:n]) != magic[:n] {
		return fmt.Errorf("%s is not a database of Winterflow, or a damaged one. If it is this server's, remove it yourself and run this again", path)
	} else if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	return fsutil.CheckWritable(filepath.Dir(real))
}

func store(o options, st statusResult, key agentKey) error {
	if st.Certificate == "" || st.CACertificate == "" || st.ServerID == "" {
		return errors.New("the server returned an incomplete certificate")
	}
	keyPEM := key.fresh
	if keyPEM == nil && o.reenroll && key.kept != nil {
		keyPEM = key.kept.pem // put back below
	}
	if keyPEM == nil {
		var err error
		if keyPEM, err = os.ReadFile(key.path); err != nil {
			return err
		}
	}
	if _, err := tls.X509KeyPair([]byte(st.Certificate), keyPEM); err != nil {
		return fmt.Errorf("the returned certificate does not match this agent's key: %w", err)
	}
	if err := verifyChain(st.Certificate, st.CACertificate); err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(st.HubAddr)
	if err != nil {
		return fmt.Errorf("invalid hub address %q: %w", st.HubAddr, err)
	}
	if err := checkServerValues(host, port, st.ServerID); err != nil {
		return err
	}
	for _, fp := range st.HubFingerprints {
		if !fingerprintRe.MatchString(strings.ToLower(fp)) {
			return fmt.Errorf("invalid hub certificate fingerprint %q", fp)
		}
	}
	if o.before != nil {
		if err := o.before(); err != nil {
			return fmt.Errorf("%s. This server was not connected. Remove it in Winterflow and run this again", strings.TrimSuffix(err.Error(), "."))
		}
	}
	// What opened the server for the people of an earlier connection goes
	// before anything of the new one is there, wherever a crash cuts this. Not
	// earlier: until the code is entered the old connection is the only one.
	switch err := recoverykeys.New(o.dataDir, recoverykeys.Of("")).Clear(); {
	case errors.Is(err, recoverykeys.ErrBusy):
		return errors.New("the recovery keys of an earlier connection are in use by another program, so they can't be removed and this server was not connected. Wait a moment, remove the server in Winterflow and run this again")
	case err != nil:
		return fmt.Errorf("the recovery keys of an earlier connection can't be removed, so this server was not connected: %s. Remove recovery-keys.json from %s yourself, remove the server in Winterflow and run this again", strings.TrimSuffix(err.Error(), "."), o.dataDir)
	}
	if o.newOwner {
		if err := forgetOwner(o); err != nil {
			return fmt.Errorf("the earlier owner's history can't be removed, so this server was not connected: %s. Remove that file yourself, remove the server in Winterflow and run this again", strings.TrimSuffix(err.Error(), "."))
		}
	}
	err = storeNew(o, st, key, host, port)
	if err != nil && o.reenroll { // the old certificate would stop a plain run
		err = fmt.Errorf("%w. This server was not connected. Remove it in Winterflow and run this again with --reenroll", err)
	}
	return err
}

// storeNew writes what belongs to the new connection.
func storeNew(o options, st statusResult, key agentKey, host, port string) error {
	if err := writeFile(filepath.Join(o.certDir, "ca.crt"), []byte(st.CACertificate), 0o644); err != nil {
		return err
	}
	env := fmt.Sprintf("HUB_HOST=%s\nHUB_PORT=%s\nAGENT_ID=%s\nWINTERFLOW_API_URL=%s\n", host, port, st.ServerID, o.url)
	if o.envOut != "" {
		if err := writeFile(o.envOut, []byte(env), 0o600); err != nil {
			return err
		}
	}
	// The hub and the certificates the API trusts for it (atomic, 0600),
	// replacing any state of an earlier enrollment: the agent is pinned
	// (an empty set later trusts no hub) only when the set is not empty. The
	// server's id is there for when its certificate is lost. Cut off before the
	// certificate below, the server has the new id, or with an old certificate
	// still the old one, and no recovery key of either.
	if err := grpcagent.NewHubStore(o.dataDir).Reset(host, port, st.ServerID, st.HubFingerprints); err != nil {
		return err
	}
	if o.reenroll {
		if err := key.putBack(o); err != nil {
			return err
		}
	}
	if key.fresh != nil {
		if err := installKey(key.path, key.fresh, o.newKey, time.Now()); err != nil {
			return err
		}
	}
	// The certificate goes last: its presence marks the agent as enrolled.
	return writeFile(filepath.Join(o.certDir, "agent.crt"), []byte(st.Certificate), 0o644)
}

// forgetOwner removes what this server recorded for its earlier owner: the
// database, the local UI's of an older release, every copy of both and the
// commands' output.
func forgetOwner(o options) error {
	for _, path := range []string{o.database, filepath.Join(o.dataDir, bootstrap.ConsoleDBFile)} {
		if err := localdb.Remove(path); err != nil {
			return err
		}
	}
	return os.RemoveAll(filepath.Join(o.dataDir, execrun.Dir))
}

// verifyChain checks the agent certificate chains to the returned CA for
// client authentication.
func verifyChain(certPEM, caPEM string) error {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return errors.New("the returned certificate is not PEM")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("the returned certificate is invalid: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(caPEM)) {
		return errors.New("the returned CA certificate is invalid")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("the returned certificate does not chain to the returned CA: %w", err)
	}
	return nil
}

// writeFile writes to a temp name beside path and renames it into place.
func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".enroll-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := matchOwner(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, os.Interrupt)
}

// ctxSleep waits d or until ctx ends.
func ctxSleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}
