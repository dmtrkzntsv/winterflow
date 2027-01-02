// Package agentleave takes a server out of the cloud when its agent asks for
// it: the server was disconnected on the box. The cloud keeps its history and
// does nothing with it any more.
package agentleave

import (
	"context"
	"errors"
	"fmt"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/usecase/agentauth"
	"winterflow/pkg/agentsig"
	"winterflow/pkg/logger"
)

// tellTimeout bounds telling the hubs and the browsers.
const tellTimeout = 10 * time.Second

// Servers is the slice of port.ServerRepository the usecase uses.
type Servers interface {
	LeaveCertificate(ctx context.Context, serverID string) (string, error)
	DisconnectServer(ctx context.Context, serverID string) (first bool, err error)
	GetServerUserIDs(ctx context.Context, serverID string) ([]string, error)
}

var _ Servers = port.ServerRepository(nil)

// Cache remembers something live of each server (the status cache, the newest
// host samples).
type Cache interface{ Forget(serverID string) }

// Waker is the Cloudflare reconciler, which then takes down what the server
// published.
type Waker interface{ Wake() }

// Publisher delivers one SSE notification to a user.
type Publisher interface {
	Publish(userID string, n model.Notification)
}

type Deps struct {
	Servers       Servers
	Revoker       port.Revoker
	Caches        []Cache
	Publishing    Waker
	Notifications Publisher
	Log           *logger.Logger
}

type UseCase struct {
	d   Deps
	now func() time.Time
}

func New(d Deps) *UseCase { return &UseCase{d: d, now: time.Now} }

// Disconnect verifies the agent's signature over (serverID, ts, nonce), made
// for this purpose only, and marks the server as disconnected: its certificate
// is revoked, its stream closed, its publications taken down. A repeat
// succeeds too, with the certificate revoked the first time, and tells the
// hubs again. agentauth.ErrUnauthorized and agentauth.ErrStaleRequest change
// nothing.
func (u *UseCase) Disconnect(ctx context.Context, serverID string, ts int64, nonce, sig string) error {
	stored, err := u.d.Servers.LeaveCertificate(ctx, serverID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return agentauth.ErrUnauthorized
		}
		return fmt.Errorf("read certificate: %w", err)
	}
	if err := agentauth.CheckSigned(stored, func(certPEM string) error {
		return agentsig.VerifyDisconnect(certPEM, serverID, ts, nonce, sig)
	}, ts, u.now()); err != nil {
		return err
	}
	first, err := u.d.Servers.DisconnectServer(ctx, serverID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) { // removed meanwhile
			return agentauth.ErrUnauthorized
		}
		return fmt.Errorf("disconnect: %w", err)
	}
	u.d.Log.Info("server disconnected from the cloud", "server_id", serverID, "first", first)
	u.tell(ctx, serverID)
	return nil
}

// tell lets the rest of the cloud know. The server has left already, so a
// request that ended meanwhile stops nothing and a failure is only logged:
// the hubs' check at the next connection refuses the agent anyway.
func (u *UseCase) tell(ctx context.Context, serverID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tellTimeout)
	defer cancel()
	if err := u.d.Revoker.Revoke(ctx, serverID); err != nil {
		u.d.Log.Error("revoke the disconnected server", "server_id", serverID, "error", err)
	}
	for _, c := range u.d.Caches {
		c.Forget(serverID)
	}
	u.d.Publishing.Wake()
	users, err := u.d.Servers.GetServerUserIDs(ctx, serverID)
	if err != nil {
		u.d.Log.Warn("tell the organization of a disconnected server", "server_id", serverID, "error", err)
		return
	}
	for _, id := range users {
		u.d.Notifications.Publish(id, model.Notification{Type: model.NotificationServerSettings,
			Payload: model.ServerSettingsPayload{ServerID: serverID}, Timestamp: u.now()})
	}
}
