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
	"time"

	"winterflow/pkg/fsutil"
)

// The certificate of a connected server's local UI. It is made for that alone.
const (
	ConsoleKeyFile  = "console.key"
	ConsoleCertFile = "console.crt"

	consoleValidityYears = 10
	maxConsoleFile       = 64 << 10
)

// EnsureConsole answers the local UI's certificate in dir and the SHA-256
// fingerprint people compare (lower-case hex), and makes it, self-signed,
// where there is none that can be used: missing, damaged, expired, or a key and
// a certificate that don't belong together. Anything else keeps it, other
// addresses of this machine too, so that the fingerprint stays. Files that
// can't be read are an error: they may be fine.
func EnsureConsole(dir string) (tls.Certificate, string, error) {
	return ensureConsole(dir, time.Now())
}

func ensureConsole(dir string, now time.Time) (tls.Certificate, string, error) {
	if dir == "" {
		return tls.Certificate{}, "", errors.New("local UI certificate: no folder is configured")
	}
	pair, ok, err := loadConsole(dir, now)
	if err == nil && !ok {
		pair, err = makeConsole(dir, now)
	}
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("local UI certificate: %w", err)
	}
	return pair, fingerprintDER(pair.Certificate[0]), nil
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

// loadConsole reads the pair in dir; not ok is one to make again.
func loadConsole(dir string, now time.Time) (pair tls.Certificate, ok bool, err error) {
	keyPEM, err := readConsoleFile(filepath.Join(dir, ConsoleKeyFile))
	if err != nil {
		return pair, false, err
	}
	certPEM, err := readConsoleFile(filepath.Join(dir, ConsoleCertFile))
	if err != nil {
		return pair, false, err
	}
	pair, err = tls.X509KeyPair(certPEM, keyPEM) // also that they belong together
	// One that is not valid yet means that the clock is behind.
	if err != nil || now.After(pair.Leaf.NotAfter) || isAgentKey(dir, pair.Leaf) {
		return tls.Certificate{}, false, nil
	}
	return pair, true, nil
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

// isAgentKey reports whether c is for agent.key, which every stored secret is
// encrypted to and which is used for nothing else.
func isAgentKey(dir string, c *x509.Certificate) bool {
	key, err := loadECPrivateKey(filepath.Join(dir, AgentKeyFile))
	return err == nil && key.PublicKey.Equal(c.PublicKey)
}

func makeConsole(dir string, now time.Time) (tls.Certificate, error) {
	none := tls.Certificate{}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return none, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return none, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return none, err
	}
	hostname, _ := os.Hostname()
	var addrs []string
	if all, err := net.InterfaceAddrs(); err == nil {
		for _, a := range all {
			addrs = append(addrs, a.String())
		}
	}
	dns, ips := consoleNames(hostname, addrs)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Winterflow local UI"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(consoleValidityYears, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dns,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return none, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return none, err
	}

	if err := fsutil.MkdirAll(dir, 0o700); err != nil {
		return none, err
	}
	// The old certificate goes first and the new one comes last, so a crash
	// leaves a key without a certificate, which the next start makes again, and
	// never the fingerprint of a certificate that is not in use.
	certPath := filepath.Join(dir, ConsoleCertFile)
	if err := os.Remove(certPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return none, err
	}
	fsutil.SyncDir(dir)
	if err := fsutil.WriteFileOwned(filepath.Join(dir, ConsoleKeyFile), keyPEM, 0o600, ".console-*.tmp"); err != nil {
		return none, err
	}
	if err := fsutil.WriteFileOwned(certPath, certPEM, 0o644, ".console-*.tmp"); err != nil {
		return none, err
	}
	return pair, nil
}

// certName is what a certificate can hold as a host name.
var certName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,251}[A-Za-z0-9])?$`)

// consoleNames are the names the certificate is for: localhost, this machine's
// name and its addresses (as net.Addr prints them). Link-local ones are left
// out: a browser can't open them.
func consoleNames(hostname string, addrs []string) ([]string, []net.IP) {
	dns := []string{"localhost"}
	if certName.MatchString(hostname) && hostname != "localhost" {
		dns = append(dns, hostname)
	}
	ips := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	for _, a := range addrs {
		ip, _, err := net.ParseCIDR(a)
		if err != nil || ip.IsLinkLocalUnicast() || slices.ContainsFunc(ips, ip.Equal) {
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
