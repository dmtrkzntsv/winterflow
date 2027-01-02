package agent

import (
	"context"
	"errors"
	"fmt"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/alertrules"
)

// errNoAlertRules answers alerts.sync on a server that isn't connected to the
// cloud: its alert rules are in its own database.
var errNoAlertRules = errors.New("alert rules are not synced to this server")

// SetAlertRules wires alerts.sync (on a connected server, before the first
// command can arrive); without it alerts.sync answers an error.
func (d *Dispatcher) SetAlertRules(s *alertrules.Store) { d.alertRules = s }

// syncAlerts stores an alerts.sync snapshot and answers the revision the server
// then holds: a newer one when this one was late.
func (d *Dispatcher) syncAlerts(_ context.Context, in command.AlertsSyncRequest) (command.AlertsSyncResponse, error) {
	if d.alertRules == nil {
		return command.AlertsSyncResponse{}, errNoAlertRules
	}
	stored, err := d.alertRules.Apply(in)
	if err != nil {
		return command.AlertsSyncResponse{}, fmt.Errorf("store the alert rules: %w", err)
	}
	rev := d.alertRules.Revision(in.ServerID)
	if !stored {
		d.log.Info("ignored older alert rules", "revision", in.Revision, "stored", rev)
	}
	return command.AlertsSyncResponse{Revision: rev}, nil
}

// WithAlertsRevision is src with the revision of the alert rules this server
// holds, which makes the API send them again when they are not its latest.
// serverID is the server's own id: rules kept from an earlier connection count
// as none.
func WithAlertsRevision(src StatusSource, rules *alertrules.Store, serverID func() string) StatusSource {
	return alertsSource{src: src, rules: rules, serverID: serverID}
}

type alertsSource struct {
	src      StatusSource
	rules    *alertrules.Store
	serverID func() string
}

func (a alertsSource) StatusReport(ctx context.Context) (command.GetAppsStatusResponse, error) {
	resp, err := a.src.StatusReport(ctx)
	if err != nil {
		return command.GetAppsStatusResponse{}, err
	}
	rev := a.rules.Revision(a.serverID())
	resp.AlertsRevision = &rev
	return resp, nil
}
