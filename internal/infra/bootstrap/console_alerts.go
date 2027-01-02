package bootstrap

import (
	"context"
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
	// alertTakeRetryMax is the longest wait after a write that failed.
	alertTakeRetryMax = 10 * time.Minute
)

// Variables for the tests: the first wait after a write that failed, and the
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
// file counts and not what is there. A write that fails is tried again; the local
// UI runs meanwhile.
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
	take := func() error {
		snap := alertRulesFor(store, serverID, log)
		ctx, cancel := context.WithTimeout(ctx, alertTakeTimeout)
		defer cancel()
		return replaceAlertRules(repo, ctx, serverID, snap.Rules, snap.Overrides)
	}
	err := take()
	guard.Go(ctx, func() {
		wait := alertTakeRetry
		for {
			var again <-chan time.Time
			if err != nil && ctx.Err() == nil {
				log.Warn("alerts: store the rules from Winterflow cloud failed; trying again", "error", err, "wait", wait)
				again = time.After(wait)
				wait = min(wait*2, alertTakeRetryMax)
			} else {
				wait = alertTakeRetry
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

// alertRulesFor reads the rules for serverID; there are none without a file, with
// one of an earlier connection, or with one that can't be read, which the cloud
// replaces as soon as it hears of it.
func alertRulesFor(store *alertrules.Store, serverID string, log *logger.Logger) command.AlertsSyncRequest {
	if store == nil {
		return command.AlertsSyncRequest{}
	}
	snap, ok, err := store.Read()
	if err != nil {
		log.Warn("alerts: there are no rules here until Winterflow cloud sends them again", "error", err)
	}
	if !ok || snap.ServerID != serverID {
		return command.AlertsSyncRequest{}
	}
	return snap
}
