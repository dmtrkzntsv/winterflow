package bootstrap

import (
	"context"
	"errors"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/alerting"
	"winterflow/internal/infra/alertrules"
	alertrepo "winterflow/internal/infra/db/repository/alert"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

const (
	// alertTakeTimeout bounds one write of the rules.
	alertTakeTimeout = 10 * time.Second
	// alertTakeRetryMax is the longest wait after a try that failed.
	alertTakeRetryMax = 10 * time.Minute
)

// Variables for the tests: the first wait after a try that failed, and the
// write.
var (
	alertTakeRetry    = 30 * time.Second
	replaceAlertRules = (*alertrepo.Repo).ReplaceRules
)

// wireLocalAlerts is wireAlerts for the local UI of a connected server. Alerts
// only show there: Winterflow cloud sends the notifications, so there is nothing
// here that could. Nor does it raise "server down", which a server
// can't say of itself.
func wireLocalAlerts(ctx context.Context, repo *alertrepo.Repo, history alerting.History, fan *statusFanout, log *logger.Logger) *alerting.Evaluator {
	startHourlyMaintenance(ctx, log, hourlyJob{name: "alert history: prune", run: func(ctx context.Context) error {
		_, err := repo.PruneEvents(ctx, time.Now())
		return err
	}})
	return newEvaluator(ctx, alerting.Config{Store: repo, History: history, Publish: fan.alert, NoServerDown: true, Log: log})
}

// cloudRules is the alert repository where the rules are the cloud's: an
// organization without any gets no default ones.
type cloudRules struct{ port.AlertRepository }

func (cloudRules) SeedDefaults(context.Context) (int, error) { return 0, nil }

// followAlertRules makes the database's alert rules those that the cloud last
// sent this server, now and after each change, until ctx is done. The database
// may be a standalone's, a restored copy, or from an earlier connection, so the
// file counts and not what is there. While the file can't be read, or the rules
// can't be stored, the ones that are there stay and it is tried again; the local
// UI runs meanwhile. Another server's are gone by then (takeOver).
func followAlertRules(ctx context.Context, repo *alertrepo.Repo, store *alertrules.Store, serverID string, log *logger.Logger) {
	changed := make(chan struct{}, 1)
	if store != nil {
		// Before the first read, so that no change is missed.
		store.OnChange(func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
	}
	first, replace := alertTakeRetry, replaceAlertRules
	take := func() error {
		ctx, cancel := context.WithTimeout(ctx, alertTakeTimeout)
		defer cancel()
		snap, err := alertRulesFor(store, serverID)
		if err != nil {
			// No default rules come in their place, whatever the server is later.
			return errors.Join(err, repo.NeverSeed(ctx))
		}
		return replace(repo, ctx, serverID, snap.Rules, snap.Overrides)
	}
	err := take()
	guard.Go(ctx, func() {
		wait, said := first, ""
		for {
			var again <-chan time.Time
			if err != nil && ctx.Err() == nil {
				if err.Error() != said { // not each time
					said = err.Error()
					log.Warn("alerts: take the rules from Winterflow cloud failed; those of before stay, and it is tried again", "error", err)
				}
				again = time.After(wait)
				wait = min(wait*2, alertTakeRetryMax)
			} else {
				wait, said = first, ""
			}
			select {
			case <-ctx.Done():
				return
			case <-changed:
			case <-again:
			}
			err = take()
		}
	})
}

// alertRulesFor reads the rules for serverID; there are none without a file or
// with one of an earlier connection.
func alertRulesFor(store *alertrules.Store, serverID string) (command.AlertsSyncRequest, error) {
	if store == nil {
		return command.AlertsSyncRequest{}, nil
	}
	snap, ok, err := store.Read()
	if err != nil || !ok || snap.ServerID != serverID {
		return command.AlertsSyncRequest{}, err
	}
	return snap, nil
}

// alertRulesSent reports whether the cloud ever sent rules for serverID, an
// empty list included. A file that can't be read was sent.
func alertRulesSent(store *alertrules.Store, serverID string) bool {
	if store == nil {
		return false
	}
	snap, ok, err := store.Read()
	return err != nil || (ok && snap.ServerID == serverID)
}
