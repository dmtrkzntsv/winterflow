package port

import (
	"context"
	"winterflow/internal/domain/dto"
	"winterflow/internal/domain/model"
)

type ServerRepository interface {
	GetServers(ctx context.Context, userID string) ([]model.Server, error)
	RegisterServer(ctx context.Context, dto dto.ServerRegistrationDTO) error

	// ClaimServer consumes a pending registration identified by its code and
	// materializes a Server (plus its certificate) owned by the given
	// organization. Returns model.ErrInvalidRegistrationCode or
	// model.ErrRegistrationCodeExpired on a bad/stale code.
	ClaimServer(ctx context.Context, dto dto.ClaimServerDTO) (model.Server, error)

	// PendingRegistrationCode returns the code of the most recent unclaimed
	// registration. Used by standalone auto-claim, where there is one embedded
	// agent and no code to type.
	PendingRegistrationCode(ctx context.Context) (string, bool, error)

	// HasAnyServer reports whether any server has been claimed.
	HasAnyServer(ctx context.Context) (bool, error)

	// ClearPendingRegistrations removes all unclaimed registrations.
	ClearPendingRegistrations(ctx context.Context) error

	// DeleteServer removes a server and everything that belongs to it
	// (certificates, apps, capabilities, storages, variables, metrics...).
	DeleteServer(ctx context.Context, serverID string) error

	// TouchLastSeen records that a server reported in (durable info).
	TouchLastSeen(ctx context.Context, serverID string) error

	// SaveCapabilities upserts a server's capabilities and features;
	// features is the agent's whole report (a feature absent from it is
	// disabled). Without settings_server the server's settings problems
	// are removed; removedProblems is whether there were any.
	SaveCapabilities(ctx context.Context, serverID string, capabilities map[string]string, features map[string]bool) (removedProblems bool, err error)

	// GetServerUserIDs returns the user ids of every member of the org that
	// owns the server (recipients of unsolicited status notifications).
	GetServerUserIDs(ctx context.Context, serverID string) ([]string, error)

	// GetCapability returns a single capability value for a server. ok is false
	// if the server has no such capability recorded.
	GetCapability(ctx context.Context, serverID, name string) (value string, ok bool, err error)

	// ServerInOrg reports whether the server belongs to orgID (unknown:
	// false, no error).
	ServerInOrg(ctx context.Context, serverID, orgID string) (bool, error)

	// ServerHub returns the hub the server is assigned to: "" when it has
	// none, model.ErrNotFound when there is no such server and
	// model.ErrServerDisconnected when it left the cloud.
	ServerHub(ctx context.Context, serverID string) (string, error)

	// SetServerHub moves the server to toHubID only while it is still on
	// fromHubID ("" for none); it returns the hub the server is on
	// afterwards (another replica's choice when that one moved it first).
	// model.ErrNotFound when there is no such server, and
	// model.ErrServerDisconnected when it left the cloud.
	SetServerHub(ctx context.Context, serverID, fromHubID, toHubID string) (string, error)

	// ActiveServerCertificate returns the server's newest active certificate
	// as stored (PEM, or base64 of it); model.ErrNotFound when it has none.
	ActiveServerCertificate(ctx context.Context, serverID string) (string, error)

	// LeaveCertificate returns the certificate that a server's disconnect
	// request is checked against, as stored: the active one or, once the
	// server left the cloud, its newest. model.ErrNotFound when there is no
	// such server, when it has no certificate and for an id no server has.
	LeaveCertificate(ctx context.Context, serverID string) (string, error)

	// DisconnectServer marks the server as having left the cloud and revokes
	// its certificates: nothing acts on it any more, while its history stays.
	// first is false when it had left before. model.ErrNotFound when there is
	// no such server.
	DisconnectServer(ctx context.Context, serverID string) (first bool, err error)

	// CountServersByHub returns how many servers each hub carries, without
	// those that left the cloud.
	CountServersByHub(ctx context.Context) (map[string]int, error)

	ServerOwnership
	ServerFeatures
}

// ServerFeatures answers one agent-reported feature flag by server id: no
// row, or a disabled one, is false with a nil error.
type ServerFeatures interface {
	ServerHasFeature(ctx context.Context, serverID, name string) (bool, error)
}

// ServerOwnership answers whether a server belongs to one of a user's
// organizations: the narrow slice of ServerRepository that callers needing
// only the authorization check depend on.
type ServerOwnership interface {
	// UserOwnsServer reports whether the server belongs to one of the user's
	// organizations. Every server-addressed API operation must pass this check
	// before dispatching — server ids alone are not authorization.
	UserOwnsServer(ctx context.Context, userID, serverID string) (bool, error)
}

// Revoker tells the control plane that a server's agent must no longer be
// served (the hubs drop its stream and refuse reconnects). Nil where there
// are no hubs (standalone).
type Revoker interface {
	Revoke(ctx context.Context, serverID string) error
}
