package command

import (
	"encoding/json"
	"time"
)

// Cloudflare tunnel: the agent reports what its apps publish through it
// (the tunnel.state event, TunnelState); tunnel.set runs or removes the
// connector.

// FeatureTunnel is reported by an agent that serves tunnel.set and sends
// tunnel.state (amd64 and arm64 only).
const FeatureTunnel = "tunnel"

// TunnelSetWait is how long the API awaits tunnel.set; the agent bounds
// itself at 5 minutes.
const TunnelSetWait = 6 * time.Minute

// TunnelState.Container values: the connector's container.
const (
	TunnelContainerNone     = "none"
	TunnelContainerRunning  = "running"
	TunnelContainerStarting = "starting"
	TunnelContainerFailed   = "failed"
	// TunnelContainerUnmanaged: TunnelID's connector exists, but this agent
	// has no stored tunnel for it (it lost its state, or a removal failed).
	// The answer is tunnel.set with its token, or with Remove.
	TunnelContainerUnmanaged = "unmanaged"
)

// TunnelAck names a report: Epoch grows at every agent start, Seq counts
// within it.
type TunnelAck struct {
	Epoch int64 `json:"epoch"`
	Seq   int64 `json:"seq"`
}

// Before reports whether a names an older report than b.
func (a TunnelAck) Before(b TunnelAck) bool {
	if a.Epoch != b.Epoch {
		return a.Epoch < b.Epoch
	}
	return a.Seq < b.Seq
}

// TunnelSetRequest is the tunnel.set payload. TunnelID and Token (the tunnel
// token, ECIES ciphertext for the server's public key) run that tunnel; left
// out, the running one stays. Ack is the newest report that what Cloudflare
// now has was made from. Remove is a tunnel id whose connector and files are
// deleted.
type TunnelSetRequest struct {
	TunnelID string    `json:"tunnel_id,omitempty"`
	Token    string    `json:"token,omitempty"`
	Ack      TunnelAck `json:"ack"`
	Remove   string    `json:"remove,omitempty"`
}

// TunnelSetResponse is the (empty) tunnel.set result.
type TunnelSetResponse struct{}

// TunnelRoute is a tunnel hostname and the host port it leads to.
type TunnelRoute struct {
	Hostname string `json:"hostname"`
	Port     int    `json:"port"`
}

// TunnelApp is one app whose configuration was read, with all of its tunnel
// hostnames (none for an app that publishes nothing).
type TunnelApp struct {
	AppID  string        `json:"app_id"`
	Routes []TunnelRoute `json:"routes"`
}

// MarshalJSON keeps routes a list, never null.
func (a TunnelApp) MarshalJSON() ([]byte, error) {
	type plain TunnelApp
	if a.Routes == nil {
		a.Routes = []TunnelRoute{}
	}
	return json.Marshal(plain(a))
}

// TunnelState is the tunnel.state event. An app missing from Apps says
// nothing about it: it is never evidence of a removal.
type TunnelState struct {
	Epoch int64       `json:"epoch"`
	Seq   int64       `json:"seq"`
	Apps  []TunnelApp `json:"apps"`
	// Held are ports the agent still holds although no app publishes on them.
	Held        []int  `json:"held"`
	TunnelID    string `json:"tunnel_id"`
	Container   string `json:"container"`
	Connections int    `json:"connections"`
	// Serving are the hostnames in the configuration the connector applied.
	Serving []string `json:"serving"`
	Error   string   `json:"error"`
}
