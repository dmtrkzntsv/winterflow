package cert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"winterflow/pkg/agentsig"
	"winterflow/pkg/fsutil"
)

// The certificate of a connected server's local UI. It is made for that alone.
const (
	ConsoleKeyFile  = "console.key"
	ConsoleCertFile = "console.crt"

	// Apple refuses a certificate valid for more than 825 days, in some
	// browsers on a page without a way past it.
	consoleValidDays = 820
	// consoleRenewDays is how many days before its end it is made again.
	consoleRenewDays = 30

	maxConsoleFile = 64 << 10
)

// EnsureConsole answers the local UI's certificate in dir and the SHA-256
// fingerprint people compare (lower-case hex), and makes it, self-signed,
// where there is none that can be used: missing, damaged, for less than 30 more
// days, or a key and a certificate that don't belong together. A good key is
// used again. Anything else keeps the certificate, other addresses of this
// machine too, so that the fingerprint stays. Files that can't be read are an
// error: they may be fine. A certificate together with an error can be served:
// it could not be renewed but is still valid, or is not valid yet.
func EnsureConsole(dir string) (tls.Certificate, string, error) {
	return ensureConsole(dir, time.Now())
}

func ensureConsole(dir string, now time.Time) (tls.Certificate, string, error) {
	if dir == "" {
		return tls.Certificate{}, "", errors.New("local UI certificate: no folder is configured")
	}
	pair, key, err := loadConsole(dir, now)
	if err == nil && (pair == nil || now.AddDate(0, 0, consoleRenewDays).After(pair.Leaf.NotAfter)) {
		var renewed *tls.Certificate
		if renewed, err = makeConsole(dir, now, key); err == nil {
			pair = renewed
		}
	}
	if err == nil && now.Before(pair.Leaf.NotBefore) {
		// The clock is behind, more likely than not. A new one would cost
		// people the fingerprint they compared.
		err = fmt.Errorf("it is not valid before %s, so this server's clock may be wrong", pair.Leaf.NotBefore.UTC().Format("2006-01-02 15:04 MST"))
	}
	if err != nil {
		err = fmt.Errorf("local UI certificate: %w", err)
	}
	if pair == nil {
		return tls.Certificate{}, "", err
	}
	return *pair, fingerprintDER(pair.Certificate[0]), err
}

// ConsoleFingerprint is the fingerprint of the certificate in dir, "" when
// there is none. It makes nothing.
func ConsoleFingerprint(dir string) (string, error) {
	if dir == "" {
		return "", nil
	}
	data, err := readConsoleFile(filepath.Join(dir, ConsoleCertFile))
	if err != nil || data == nil {
		return "", err
	}
	return Fingerprint(string(data))
}

// loadConsole reads what dir has: the pair, nil when it can't be used, and the
// key, nil when that can't be either.
func loadConsole(dir string, now time.Time) (*tls.Certificate, *ecdsa.PrivateKey, error) {
	keyPEM, err := readConsoleFile(filepath.Join(dir, ConsoleKeyFile))
	if err != nil {
		return nil, nil, err
	}
	certPEM, err := readConsoleFile(filepath.Join(dir, ConsoleCertFile))
	if err != nil {
		return nil, nil, err
	}
	key, err := agentsig.ParseKey(keyPEM)
	if err != nil || key.Curve != elliptic.P256() || isAgentKey(dir, key) {
		return nil, nil, nil
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM) // also that they belong together
	if err != nil || now.After(pair.Leaf.NotAfter) {
		return nil, key, nil
	}
	return &pair, key, nil
}

// readConsoleFile answers nil for a file that is not there.
func readConsoleFile(path string) ([]byte, error) {
	f, err := fsutil.OpenRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxConsoleFile))
}

// isAgentKey reports whether key is agent.key, which every stored secret is
// encrypted to and which is used for nothing else.
func isAgentKey(dir string, key *ecdsa.PrivateKey) bool {
	data, err := readConsoleFile(filepath.Join(dir, AgentKeyFile))
	if err != nil {
		return false
	}
	agents, err := agentsig.ParseKey(data)
	return err == nil && agents.Equal(key)
}

// consoleTemp is what the files are called until they are complete.
const consoleTemp = ".console-*.tmp"

// removeConsoleTemps removes what a crash while writing left behind, which may
// be a key.
func removeConsoleTemps(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if ok, _ := filepath.Match(consoleTemp, e.Name()); ok {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// makeConsole makes a certificate for key, which is the one in dir, or for a
// new one when that is nil.
func makeConsole(dir string, now time.Time, key *ecdsa.PrivateKey) (*tls.Certificate, error) {
	newKey := key == nil
	if newKey {
		var err error
		if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			return nil, err
		}
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	hostname, _ := os.Hostname()
	dns, ips := consoleNames(hostname, interfaceAddrs())
	from := now.Add(-time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Winterflow local UI"},
		NotBefore:             from,
		NotAfter:              from.Add(consoleValidDays * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dns,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}

	if err := fsutil.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	removeConsoleTemps(dir)
	certPath := filepath.Join(dir, ConsoleCertFile)
	if newKey {
		// The old certificate goes first and the new one comes last, so a crash
		// leaves a key without a certificate, which the next start makes, and
		// never the fingerprint of a certificate that is not in use.
		if err := os.Remove(certPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		fsutil.SyncDir(dir)
		if err := fsutil.WriteFileOwned(filepath.Join(dir, ConsoleKeyFile), keyPEM, 0o600, consoleTemp); err != nil {
			return nil, err
		}
	}
	if err := fsutil.WriteFileOwned(certPath, certPEM, 0o644, consoleTemp); err != nil {
		return nil, err
	}
	return &pair, nil
}

// certName is what a certificate can hold as a host name.
var certName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,251}[A-Za-z0-9])?$`)

// containerLink is a network interface Docker makes for containers. A bridge
// somebody made for the LAN, such as br0 or br-lan, is not one.
var containerLink = regexp.MustCompile(`^(docker.*|br-[0-9a-f]{12}|veth.*)$`)

// linkAddr is an address (as net.Addr prints it) of a network interface.
type linkAddr struct{ link, addr string }

func interfaceAddrs() []linkAddr {
	var out []linkAddr
	links, _ := net.Interfaces()
	for _, l := range links {
		addrs, _ := l.Addrs()
		for _, a := range addrs {
			out = append(out, linkAddr{l.Name, a.String()})
		}
	}
	return out
}

// consoleNames are the names the certificate is for: localhost, this machine's
// name and its addresses. Nobody opens the page at a link-local address or at
// the one containers have for this machine, and everybody can read the names.
func consoleNames(hostname string, addrs []linkAddr) ([]string, []net.IP) {
	dns := []string{"localhost"}
	if certName.MatchString(hostname) && hostname != "localhost" {
		dns = append(dns, hostname)
	}
	ips := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	for _, a := range addrs {
		ip, _, err := net.ParseCIDR(a.addr)
		if err != nil || containerLink.MatchString(a.link) || ip.IsLinkLocalUnicast() || slices.ContainsFunc(ips, ip.Equal) {
			continue
		}
		ips = append(ips, ip)
	}
	return dns, ips
}

func fingerprintDER(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

const (
	// ConsoleLook is how often a running server looks at its certificate, and
	// consoleRetry how often while it has none to serve.
	ConsoleLook  = 24 * time.Hour
	consoleRetry = time.Minute
)

// Console is the local UI's certificate while the server runs. Each use looks
// whether it has to be renewed, at most once a day; Look does so without one.
type Console struct {
	dir    string
	report func(error)
	now    func() time.Time

	looking sync.Mutex // one look at a time

	mu     sync.Mutex
	pair   *tls.Certificate
	looked time.Time
}

// NewConsole starts with EnsureConsole's certificate, and fails only when
// there is none to serve. report hears the outcome of every look, nil when all
// is well; while an old certificate is valid it is served whatever went wrong.
func NewConsole(dir string, report func(error)) (*Console, error) {
	return newConsole(dir, report, time.Now)
}

func newConsole(dir string, report func(error), now func() time.Time) (*Console, error) {
	c := &Console{dir: dir, report: report, now: now}
	c.looked = now().Round(0)
	if err := c.look(c.looked); c.pair == nil {
		return nil, err
	}
	return c, nil
}

// Look looks now. Call it about once a day (ConsoleLook) while the UI runs, so
// that a renewal and its trouble don't wait for the first visitor.
func (c *Console) Look() {
	now := c.now().Round(0)
	c.mu.Lock()
	c.looked = now
	c.mu.Unlock()
	_ = c.look(now) // reported
}

// GetCertificate is tls.Config's.
func (c *Console) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if pair := c.current(); pair != nil {
		return pair, nil
	}
	return nil, errors.New("the local UI's certificate has expired and could not be renewed")
}

// Fingerprint is that of the certificate served, "" when there is none.
func (c *Console) Fingerprint() string {
	if pair := c.current(); pair != nil {
		return fingerprintDER(pair.Certificate[0])
	}
	return ""
}

func (c *Console) current() *tls.Certificate {
	now := c.now().Round(0) // by the clock: a machine may have slept
	c.mu.Lock()
	wait := ConsoleLook
	if c.valid(now) == nil {
		wait = consoleRetry
	}
	since := now.Sub(c.looked)
	due := since >= wait || since < 0
	if due {
		c.looked = now // the others go on with what there is
	}
	c.mu.Unlock()
	if due {
		_ = c.look(now) // reported
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valid(now)
}

// valid is the pair unless it has expired. The caller holds mu.
func (c *Console) valid(now time.Time) *tls.Certificate {
	if c.pair == nil || now.After(c.pair.Leaf.NotAfter) {
		return nil
	}
	return c.pair
}

func (c *Console) look(now time.Time) error {
	c.looking.Lock()
	defer c.looking.Unlock()
	pair, _, err := ensureConsole(c.dir, now)
	if pair.Leaf != nil {
		c.mu.Lock()
		c.pair = &pair
		c.mu.Unlock()
	}
	c.report(err)
	return err
}
