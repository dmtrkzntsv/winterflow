// Package cloudstate tells the local UI of a server connected to Winterflow
// cloud how that connection is.
package cloudstate

import (
	"net/http"
	"time"

	"winterflow/internal/app/web/api"
	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/model"
)

// Path is served by the local UI of a connected server alone.
const Path = "/api/v1/console/get-cloud-state"

// Handler reads the state; whoever runs the connection owns it.
type Handler struct {
	state     func() model.CloudState
	rulesSent func() bool
}

// NewHandler takes what tells of the connection, and whether the cloud sent the
// server's alert rules; both nil where there is no connection.
func NewHandler(state func() model.CloudState, rulesSent func() bool) *Handler {
	return &Handler{state: state, rulesSent: rulesSent}
}

// CloudStateResponse is the data of GET /api/v1/console/get-cloud-state.
type CloudStateResponse struct {
	State string    `json:"state" enum:"connected,connecting,refused,off" description:"refused: the cloud does not know this server any more, and nothing is tried again until it is connected again and its service restarts. off: what the server identifies itself with can't be used."`
	Since time.Time `json:"since" description:"When the state last changed."`
	// Reason is empty while the state needs nobody.
	Reason string `json:"reason" description:"Why it is refused or off and what to do about it, for people; else empty."`
	// AlertRulesSent tells an empty list of rules that was sent from none.
	AlertRulesSent bool `json:"alert_rules_sent" description:"Whether Winterflow cloud ever sent this server's alert rules; the list it sent may be empty."`
}

func (h *Handler) Routes(api.Guards) []api.Route {
	return []api.Route{{
		Method: http.MethodGet, Path: Path, Handler: h.Get, Auth: api.User,
		Summary: "How the server's connection to Winterflow cloud is", Tag: "system",
		Description: "Only the local UI of a server connected to Winterflow cloud serves this; anywhere else, where there is no such connection, it is a 404. " +
			"Whatever the state, the apps, the backups and the local UI go on working.",
		Response: CloudStateResponse{}, Errors: []int{http.StatusNotFound},
	}}
}

func (h *Handler) Get(w http.ResponseWriter, _ *http.Request) {
	if h.state == nil { // nobody gave it a connection to tell of
		webutil.ErrorStatus(w, http.StatusNotFound, "This server's connection to Winterflow cloud is not known.")
		return
	}
	s := h.state()
	webutil.Success(w, "cloud state", CloudStateResponse{State: s.State, Since: s.Since.UTC(), Reason: s.Reason,
		AlertRulesSent: h.rulesSent != nil && h.rulesSent()})
}
