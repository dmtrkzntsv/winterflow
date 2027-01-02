package cert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"winterflow/pkg/fsutil"
)

// File names of the agent's identity (match the config getters
// GetAgentKeyFilename / GetAgentCertFilename).
const (
	AgentKeyFile  = "agent.key"
	AgentCertFile = "agent.crt"

	agentIdentityValidityYears = 10
)

// EnsureAgentIdentity makes dir hold an agent identity for serverID: a P-256
// agent.key (0600) and a certificate with CN = serverID. A matching pair
// already there (key and certificate belong together, CN = serverID) is kept
// as is, whoever signed it: the agent's secrets are encrypted to that key.
// A key without a certificate for it (missing, damaged, another key's) gets a
// new one, self-signed (client auth, 10 years); only without a key is that
// made too. Each file is written by a rename of a temp file beside it. A key
// that can't be used, and a matching pair whose CN is another id, are errors:
// agent.key is what every stored secret is encrypted to, so it is never
// replaced. It returns the certificate PEM and whether it made the certificate.
func EnsureAgentIdentity(dir, serverID string) ([]byte, bool, error) {
	if dir == "" {
		return nil, false, fmt.Errorf("agent identity: directory is not configured")
	}
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return nil, false, fmt.Errorf("agent identity: server id is required")
	}
	if cn, certPEM, ok := loadAgentIdentity(dir); ok {
		if cn != serverID {
			return nil, false, fmt.Errorf("agent identity: %s holds the identity of %q, not %q; refusing to replace the key (stored secrets are encrypted to it)", dir, cn, serverID)
		}
		return certPEM, false, nil
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, fmt.Errorf("create agent identity directory: %w", err)
	}
	key, err := ensureAgentKey(filepath.Join(dir, AgentKeyFile))
	if err != nil {
		return nil, false, err
	}
	certPEM, err := selfSign(dir, serverID, key)
	return certPEM, err == nil, err
}

// RenewAgentIdentity makes dir's agent.crt a self-signed one for serverID and
// the agent.key that is there, as a standalone's is. Without a key that can be
// used it fails: unlike EnsureAgentIdentity it never makes one. One that is
// self-signed already stays.
func RenewAgentIdentity(dir, serverID string) error {
	if serverID = strings.TrimSpace(serverID); serverID == "" {
		return errors.New("agent identity: server id is required")
	}
	path := filepath.Join(dir, AgentKeyFile)
	key, err := loadECPrivateKey(path)
	if err != nil {
		return fmt.Errorf("agent identity: %s can't be used: %w", path, err)
	}
	if cn, _, ok := loadAgentIdentity(dir); ok && cn == serverID {
		if self, err := SelfSigned(filepath.Join(dir, AgentCertFile)); err == nil && self {
			return nil
		}
	}
	_, err = selfSign(dir, serverID, key)
	return err
}

// TryAgentIdentity makes what RenewAgentIdentity would write, in memory only.
func TryAgentIdentity(dir, serverID string) error {
	path := filepath.Join(dir, AgentKeyFile)
	key, err := loadECPrivateKey(path)
	if err != nil {
		return fmt.Errorf("agent identity: %s can't be used: %w", path, err)
	}
	_, err = newSelfSigned(serverID, key)
	return err
}

// selfSign writes dir's agent.crt for key and answers its PEM.
func selfSign(dir, serverID string, key *ecdsa.PrivateKey) ([]byte, error) {
	certPEM, err := newSelfSigned(serverID, key)
	if err != nil {
		return nil, err
	}
	if err := fsutil.WriteFileOwned(filepath.Join(dir, AgentCertFile), certPEM, 0o600, "."+AgentCertFile+".tmp*"); err != nil {
		return nil, err
	}
	return certPEM, nil
}

// newSelfSigned is the PEM of a certificate for key, signed with it.
func newSelfSigned(serverID string, key *ecdsa.PrivateKey) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generate serial number: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: serverID},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(agentIdentityValidityYears, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("create agent certificate: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// ensureAgentKey reads the key at path, and makes it only where nothing is.
func ensureAgentKey(path string) (*ecdsa.PrivateKey, error) {
	// Lstat: a link whose disk is not mounted is a key too.
	if _, err := os.Lstat(path); err == nil {
		key, err := loadECPrivateKey(path)
		if err != nil {
			return nil, fmt.Errorf("agent identity: %s can't be used and is not replaced, since stored secrets are encrypted to it; put a copy of it back: %w", path, err)
		}
		return key, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("agent identity: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate agent key: %w", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal agent key: %w", err)
	}
	tmp := path + ".new"
	defer os.Remove(tmp) // gone once it has its name
	if err := writeFileAtomic(tmp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return nil, err
	}
	if err := fsutil.MoveNew(tmp, path); err != nil {
		return nil, fmt.Errorf("write agent key: %w", err)
	}
	return key, nil
}

// AgentIdentityID returns the CN of the agent identity in dir when its key
// and certificate belong together.
func AgentIdentityID(dir string) (string, bool) {
	cn, _, ok := loadAgentIdentity(dir)
	return cn, ok
}

// loadAgentIdentity reads dir's agent.key and agent.crt and reports the
// certificate's CN and PEM when the key is a P-256 key whose public half is
// the certificate's and the CN is set.
func loadAgentIdentity(dir string) (string, []byte, bool) {
	if dir == "" {
		return "", nil, false
	}
	key, err := loadECPrivateKey(filepath.Join(dir, AgentKeyFile))
	if err != nil {
		return "", nil, false
	}
	c, certPEM, err := loadCertificate(filepath.Join(dir, AgentCertFile))
	if err != nil {
		return "", nil, false
	}
	pub, ok := c.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) || c.Subject.CommonName == "" {
		return "", nil, false
	}
	return c.Subject.CommonName, certPEM, true
}
