package agentauth

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"time"
)

// MaxSkew is how far a signed request's timestamp may be from the API's clock.
const MaxSkew = 5 * time.Minute

var (
	// ErrUnauthorized: a signed request does not verify against its server's
	// certificate, that certificate has expired, or there is no such server
	// (401). One text, so a stranger can't tell them apart.
	ErrUnauthorized = errors.New("signature does not verify")
	// ErrStaleRequest: the timestamp is more than MaxSkew off (400).
	ErrStaleRequest = errors.New("timestamp is more than 5 minutes off")
)

// CheckSigned checks a request an agent signed with its key: verify, which is
// given the PEM of the stored certificate, says whether the signature is good.
// Only its holder is told that the timestamp ts (Unix seconds) is off.
func CheckSigned(stored string, verify func(certPEM string) error, ts int64, now time.Time) error {
	certPEM := CertPEM(stored)
	if verify(certPEM) != nil || expired(certPEM, now) {
		return ErrUnauthorized
	}
	skew := int64(MaxSkew / time.Second)
	if ts < now.Unix()-skew || ts > now.Unix()+skew {
		return ErrStaleRequest
	}
	return nil
}

// expired reports whether the PEM certificate's NotAfter is before now (an
// unreadable one counts as expired).
func expired(certPEM string, now time.Time) bool {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return true
	}
	crt, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return true
	}
	return crt.NotAfter.Before(now)
}
