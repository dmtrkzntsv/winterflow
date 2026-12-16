package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
)

const (
	// maxProblemID and maxProblemSection are server_problems' column sizes.
	maxProblemID      = 300
	maxProblemSection = 16
)

// ReconcileProblems makes serverID's open problems the errors and warnings
// of probs, in one transaction: a new one is inserted, one whose text,
// section or severity changed is updated in place, and one no longer in
// probs is deleted. Each insert or delete that changed a row writes one
// event, and those events are returned. It does nothing (applied false)
// unless the server exists, the stored settings have rev and the agent
// has settings_server. On Postgres the server row is held first (key
// share), as a server delete takes it first, then the rows checked are
// locked, so a capabilities report that turns the feature off either
// waits and then removes what this wrote, or is seen here.
func (r *Repo) ReconcileProblems(ctx context.Context, serverID, rev string, probs []command.Problem, now time.Time) (events []alert.Event, applied bool, err error) {
	want := r.usableProblems(serverID, probs)
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		events, applied = nil, false
		db := r.tx.Querier(ctx)
		if _, err := r.q.LockServerForProblems(ctx, db, serverID); errors.Is(err, sql.ErrNoRows) {
			return nil // the server is gone
		} else if err != nil {
			return err
		}
		lock, err := r.q.LockServerProblems(ctx, db, lockProblemsParams{ServerID: serverID, Feature: command.FeatureSettingsServer})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if r.afterLock != nil {
			r.afterLock()
		}
		var stored struct {
			Rev string `json:"rev"`
		}
		if err := json.Unmarshal([]byte(lock.Settings), &stored); err != nil {
			return fmt.Errorf("decode the settings of server %s: %w", serverID, err)
		}
		if !lock.IsEnabled || rev == "" || stored.Rev != rev {
			return nil
		}
		applied = true
		open, err := r.q.ListServerProblems(ctx, db, serverID)
		if err != nil {
			return err
		}
		entry := func(kind alert.EventKind, p problemRow) alert.Event {
			return alert.Event{
				ID: r.newID(), OrgID: lock.OrganizationID, ServerID: serverID, ServerName: lock.ServerName,
				TargetKind: alert.TargetServer, Metric: alert.ProblemMetric(p.Section), Kind: kind,
				Title: p.Message, Message: p.Message, Severity: p.Severity, CreatedAt: now,
			}
		}
		for _, p := range open {
			if _, ok := want[p.ProblemID]; ok {
				continue
			}
			n, err := r.q.DeleteServerProblem(ctx, db, deleteProblemParams{ServerID: serverID, ProblemID: p.ProblemID})
			if err != nil {
				return err
			}
			if n > 0 {
				events = append(events, entry(alert.EventResolved, p))
			}
		}
		known := make(map[string]problemRow, len(open))
		for _, p := range open {
			known[p.ProblemID] = p
		}
		for _, p := range probs {
			w, ok := want[p.ID]
			if !ok || w != p {
				continue // skipped, or a later copy of an id
			}
			row := problemRow{ServerID: serverID, ProblemID: p.ID, Section: p.Section, Severity: string(p.Severity),
				Message: p.Message, Since: stamp(now)}
			if old, ok := known[p.ID]; ok {
				if old.Section == row.Section && old.Severity == row.Severity && old.Message == row.Message {
					continue
				}
				if _, err := r.q.UpdateServerProblem(ctx, db, updateProblemParams{
					Section: row.Section, Severity: row.Severity, Message: row.Message, ServerID: serverID, ProblemID: p.ID,
				}); err != nil {
					return err
				}
				continue
			}
			n, err := r.q.InsertServerProblem(ctx, db, insertProblemParams(row))
			if err != nil {
				return err
			}
			if n > 0 {
				events = append(events, entry(alert.EventFired, row))
			}
		}
		for _, ev := range events {
			if err := r.insertEvent(ctx, ev); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return events, applied, nil
}

// usableProblems are the errors and warnings of probs by id, the first of
// an id kept. A problem the table cannot hold is left out and logged: one
// bad entry must not keep the others out.
func (r *Repo) usableProblems(serverID string, probs []command.Problem) map[string]command.Problem {
	out := make(map[string]command.Problem, len(probs))
	for _, p := range probs {
		switch p.Severity {
		case command.SeverityInfo:
			continue
		case command.SeverityError, command.SeverityWarning:
		default:
			r.log.Warn("alerts: a settings problem of unknown severity left out", "server_id", serverID, "problem_id", p.ID)
			continue
		}
		if p.ID == "" || len(p.ID) > maxProblemID || p.Section == "" || len(p.Section) > maxProblemSection ||
			strings.ContainsRune(p.ID+p.Section+p.Message, 0) || !utf8.ValidString(p.ID+p.Section+p.Message) {
			r.log.Warn("alerts: an unusable settings problem left out", "server_id", serverID, "problem_id", p.ID)
			continue
		}
		if _, ok := out[p.ID]; !ok {
			out[p.ID] = p
		}
	}
	return out
}
