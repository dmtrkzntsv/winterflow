package agent

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
)

// identityLook is how often the files the server identifies itself with are
// looked for again while they can't be used: a disk may be mounted late.
const identityLook = 30 * time.Second

const (
	// RefusedReason is CloudState's after ErrRevoked.
	RefusedReason = "Winterflow cloud no longer accepts this server. Its apps and backups go on working. If this is a mistake, restart the Winterflow service to try again. If the server was removed in the cloud, run winterflow connect --reenroll on it (or the agent installer with --reenroll), then restart the Winterflow service."

	connectAgain = " Connect the server to Winterflow cloud again and restart the Winterflow service."
)

// CloudState is how the connection is. Run alone changes it.
func (a *Agent) CloudState() model.CloudState {
	a.cloudMu.Lock()
	defer a.cloudMu.Unlock()
	return a.cloud
}

// setCloud notes the state. Its time stays while the state does, whatever the
// reason. It reports whether anything changed.
func (a *Agent) setCloud(state, reason string, now time.Time) bool {
	a.cloudMu.Lock()
	defer a.cloudMu.Unlock()
	if a.cloud.State == state && a.cloud.Reason == reason {
		return false
	}
	if a.cloud.State != state {
		a.cloud.Since = now
	}
	a.cloud.State, a.cloud.Reason = state, reason
	return true
}

// identityProblem says for people why the server serverID can't identify itself
// to the cloud, "" when it can. It quotes neither paths nor what was read.
func identityProblem(cfg *config.ServerConfig, serverID string) string {
	selfSigned, err := cert.SelfSigned(cfg.GetAgentCertPath())
	switch {
	case errors.Is(err, fs.ErrNotExist), selfSigned: // one signed by itself is a standalone's
		// Connecting again would make a second server beside one whose disk is away.
		return "This server's certificate is missing, so it can't connect to Winterflow cloud. Check that the disk with its data is mounted. If it is, connect the server to Winterflow cloud again and restart the Winterflow service."
	case errors.Is(err, cert.ErrDamaged):
		return "This server's certificate is damaged, so it can't connect to Winterflow cloud." + connectAgain
	case err != nil:
		return "This server's certificate can't be read, so it can't connect to Winterflow cloud. Check who may read agent.crt."
	}
	pair, err := tls.LoadX509KeyPair(cfg.GetAgentCertPath(), cfg.GetAgentKeyPath())
	if err != nil {
		return "This server's key, agent.key, is missing, can't be read or is not the one of its certificate, so it can't connect to Winterflow cloud. Put the right key back."
	}
	ca, err := os.ReadFile(cfg.GetAgentCACertPath())
	if err != nil || !x509.NewCertPool().AppendCertsFromPEM(ca) {
		return "The certificate that Winterflow cloud is recognized by, ca.crt, is missing, can't be read or is damaged, so this server can't connect to it. Put the file back."
	}
	if serverID == "" {
		return "This server's certificate was not there when Winterflow started, maybe because its disk was mounted late. Restart the Winterflow service to connect."
	}
	if strings.TrimSpace(pair.Leaf.Subject.CommonName) != serverID {
		return "This server was connected to Winterflow cloud again. Restart the Winterflow service to use the new connection. If this stays after the restart, AGENT_ID in its settings file is an earlier one and has to go."
	}
	return ""
}
