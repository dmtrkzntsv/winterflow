package cert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"

	"winterflow/pkg/agentsig"
)

func loadECPrivateKey(path string) (*ecdsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read private key: %w", err)
	}

	key, err := agentsig.ParseKey(data)
	if err != nil {
		return nil, fmt.Errorf("parse EC private key: %w", err)
	}

	if key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("private key must be generated with prime256v1")
	}

	return key, nil
}

// ErrDamaged: the file was read, but there is no certificate in it.
var ErrDamaged = errors.New("damaged certificate")

// SelfSigned reports whether the certificate at path is signed with its own
// key, as the one a standalone makes is. One from an enrollment never is.
// The error is ErrDamaged for a file without a certificate in it.
func SelfSigned(path string) (bool, error) {
	c, _, err := loadCertificate(path)
	return err == nil && c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) == nil, err
}

// IsFor reports whether the certificate at path is for the key pub.
func IsFor(path string, pub *ecdsa.PublicKey) (bool, error) {
	c, _, err := loadCertificate(path)
	return err == nil && pub.Equal(c.PublicKey), err
}

func loadCertificate(path string) (*x509.Certificate, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read certificate: %w", err)
	}

	block, _ := pem.Decode(data)
	if block == nil {
		return nil, nil, fmt.Errorf("%w: no PEM", ErrDamaged)
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrDamaged, err)
	}

	return cert, data, nil
}
