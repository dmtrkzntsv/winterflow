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

	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/pkg/cert"
	"winterflow/pkg/fsutil"
)

// Exit codes.
const (
	ExitOK              = 0
	ExitError           = 1
	ExitGaveUp          = 2
	ExitAlreadyEnrolled = 3
)

const defaultURL = "https://api.winterflow.dev"

// maxTransient bounds consecutive transient failures of one call.
const maxTransient = 40

type options struct {
	url, certDir, envOut, hostname string
	// dataDir is the agent's AGENT_DATA_DIR: hub.json (the hub and the
	// trusted hub certificates) goes there, which also says that the server
	// is connected.
	dataDir string
	// newKey makes a new agent.key; yes does it without asking.
	newKey, yes bool
	// in is where the answer to a question is read, if it is a terminal.
	in        io.Reader
	terminal  bool
	pollEvery time.Duration
	sleep     func(context.Context, time.Duration)
	backoff   func(attempt int) time.Duration
	out       io.Writer
}

// Main runs the subcommand and returns the process exit code. dataDir is the
// agent's data directory when args name none.
func Main(args []string, dataDir string, stdout, stderr io.Writer) int {
	o := options{}
	fs := newFlags(&o, stderr)
	if err := fs.Parse(args); err != nil {
		return ExitError
	}
	if o.certDir == "" || o.envOut == "" {
		fmt.Fprintln(stderr, "enroll: --cert-dir and --env-out are required")
		return ExitError
	}
	if o.dataDir == "" {
		o.dataDir = dataDir
	}
	o.out, o.in, o.terminal = stdout, os.Stdin, term.IsTerminal(int(os.Stdin.Fd()))
	o.pollEvery = 3 * time.Second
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

func newFlags(o *options, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("enroll", flag.ContinueOnError)
	fs.SetOutput(stderr)
	host, _ := os.Hostname()
	fs.StringVar(&o.url, "url", defaultURL, "Winterflow API URL")
	fs.StringVar(&o.certDir, "cert-dir", "", "directory for agent.key, agent.crt and ca.crt (required)")
	fs.StringVar(&o.envOut, "env-out", "", "file receiving the agent's environment lines (required)")
	fs.StringVar(&o.hostname, "hostname", host, "name shown next to the code")
	fs.StringVar(&o.dataDir, "data-dir", "", "the agent's data directory (AGENT_DATA_DIR), receiving hub.json (default: the configured one)")
	fs.BoolVar(&o.newKey, "new-key", false, "make a new agent.key: the secrets stored on this server can't be read any more; the old key is kept as agent.key.old-<time>")
	fs.BoolVar(&o.yes, "yes", false, "don't ask before --new-key makes the new key")
	return fs
}

// Folders are the --cert-dir and the --data-dir that args give, "" for none.
// An error means that Main would refuse args or only print its help.
func Folders(args []string) (certDir, dataDir string, err error) {
	o := options{}
	err = newFlags(&o, io.Discard).Parse(args)
	return o.certDir, o.dataDir, err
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
	base, err := checkURL(o.url)
	if err != nil {
		return ExitError, err
	}
	certPath := filepath.Join(o.certDir, "agent.crt")
	// The certificate a standalone signed itself is no enrollment.
	if _, err := os.Stat(certPath); err == nil && !cert.SelfSigned(certPath) {
		fmt.Fprintf(o.out, "Already enrolled (%s exists); nothing changed.\n", certPath)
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
	if err := key.putBack(o); err != nil {
		return ExitError, err
	}
	csr, err := key.request(o.hostname)
	if err != nil {
		return ExitError, err
	}
	o.url = base
	c := newClient(base)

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
	hostRe     = regexp.MustCompile(`^[A-Za-z0-9.:-]+$`)
	serverIDRe = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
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
	if !serverIDRe.MatchString(serverID) {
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
	for _, dir := range []string{o.certDir, filepath.Dir(o.envOut)} {
		if err := fsutil.CheckWritable(dir); err != nil {
			return err
		}
	}
	return nil
}

func store(o options, st statusResult, key agentKey) error {
	if st.Certificate == "" || st.CACertificate == "" || st.ServerID == "" {
		return errors.New("the server returned an incomplete certificate")
	}
	keyPEM := key.fresh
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
	if err := writeFile(filepath.Join(o.certDir, "ca.crt"), []byte(st.CACertificate), 0o644); err != nil {
		return err
	}
	env := fmt.Sprintf("HUB_HOST=%s\nHUB_PORT=%s\nAGENT_ID=%s\nWINTERFLOW_API_URL=%s\n", host, port, st.ServerID, strings.TrimRight(o.url, "/"))
	if err := writeFile(o.envOut, []byte(env), 0o600); err != nil {
		return err
	}
	// The hub and the certificates the API trusts for it (atomic, 0600),
	// replacing any state of an earlier enrollment: the agent is pinned
	// (an empty set later trusts no hub) only when the set is not empty.
	if err := grpcagent.NewHubStore(o.dataDir).Reset(host, port, st.HubFingerprints); err != nil {
		return err
	}
	if key.fresh != nil {
		if err := installKey(key.path, key.fresh, o.newKey, time.Now()); err != nil {
			return err
		}
	}
	// The certificate goes last: its presence marks the agent as enrolled.
	return writeFile(filepath.Join(o.certDir, "agent.crt"), []byte(st.Certificate), 0o644)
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
