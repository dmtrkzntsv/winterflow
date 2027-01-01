package agent

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"strings"

	"winterflow/pkg/config"
)

// ConnectedServerID is the id a connected server was enrolled under: AGENT_ID,
// which enrolling writes to the env file, else the certificate's name, else
// "". It never makes one up, nor reads the one that earlier releases made and
// kept as agent-id: the cloud knows no server by that.
func ConnectedServerID(cfg *config.ServerConfig) string {
	if id := strings.TrimSpace(os.Getenv("AGENT_ID")); id != "" {
		return id
	}
	return certCommonName(cfg.GetAgentCertPath())
}

// SameConnection answers what says whether the certificate is still the one of
// the server id known now. Without a readable certificate it may be.
func SameConnection(cfg *config.ServerConfig) func() bool {
	id := ConnectedServerID(cfg)
	return func() bool {
		name := certCommonName(cfg.GetAgentCertPath())
		return name == "" || name == id
	}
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
