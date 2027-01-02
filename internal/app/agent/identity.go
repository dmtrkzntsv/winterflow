package agent

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"strings"
	"sync"

	"winterflow/internal/infra/hubfile"
	"winterflow/pkg/config"
)

// ConnectedServerID is the id a connected server was enrolled under: AGENT_ID,
// which the agent's installer writes to the env file, else the certificate's
// name, else the id that enrolling put in hub.json, else "". It never makes one
// up, nor reads the one that earlier releases made and kept as agent-id: the
// cloud knows no server by that.
func ConnectedServerID(cfg *config.ServerConfig) string {
	if id := strings.TrimSpace(os.Getenv("AGENT_ID")); id != "" {
		return id
	}
	if id := certCommonName(cfg.GetAgentCertPath()); id != "" {
		return id
	}
	return hubfile.EnrolledServerID(cfg.GetAgentDataDir())
}

// KeyOwner answers the server id that recovery keys are made and accepted
// under, "" while none is known. The first one known stays for good: what a
// process makes after the server was connected again is still for the earlier
// connection. Unlike in ConnectedServerID the certificate goes first, since an
// AGENT_ID line can be a leftover of the earlier one. hub.json goes last: when
// connecting again was cut off, it is ahead of the certificate.
func KeyOwner(cfg *config.ServerConfig) func() string {
	var mu sync.Mutex
	var id string
	owner := func() string {
		mu.Lock()
		defer mu.Unlock()
		if id == "" {
			id = certCommonName(cfg.GetAgentCertPath())
		}
		if id == "" {
			id = strings.TrimSpace(os.Getenv("AGENT_ID"))
		}
		if id == "" {
			id = hubfile.EnrolledServerID(cfg.GetAgentDataDir())
		}
		return id
	}
	owner()
	return owner
}

// SameConnection answers what says whether the certificate is still the one of
// the server id that owner answers. Without a readable certificate it may be.
func SameConnection(cfg *config.ServerConfig, owner func() string) func() bool {
	return func() bool {
		name := certCommonName(cfg.GetAgentCertPath())
		return name == "" || name == owner()
	}
}

// CertifiedOwner reports whether the certificate itself names the server id that
// owner answers, which AGENT_ID alone, maybe a leftover, or hub.json does not
// prove.
func CertifiedOwner(cfg *config.ServerConfig, owner func() string) bool {
	name := certCommonName(cfg.GetAgentCertPath())
	return name != "" && name == owner()
}

// certCommonName reads the CommonName from a PEM certificate, "" on any
// failure (missing file, unparseable, empty CN).
func certCommonName(certPath string) string {
	raw, err := os.ReadFile(certPath)
	if err != nil {
		return ""
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return ""
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(cert.Subject.CommonName)
}
