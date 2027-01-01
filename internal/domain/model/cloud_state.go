package model

import "time"

// The states of a server's connection to Winterflow cloud.
const (
	CloudConnected  = "connected"
	CloudConnecting = "connecting"
	// CloudRefused: the cloud does not know this server any more. Nothing is
	// tried again until the service restarts.
	CloudRefused = "refused"
	// CloudOff: what the server identifies itself with can't be used, so there
	// is nothing to connect with.
	CloudOff = "off"
)

// CloudState is how the connection to Winterflow cloud is, and since when.
type CloudState struct {
	State string
	Since time.Time
	// Reason is why it is refused or off and what to do about it, for people.
	Reason string
}
