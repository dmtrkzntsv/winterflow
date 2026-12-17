package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"winterflow/internal/domain/alert"
	"winterflow/internal/infra/db/types"
)

const (
	// EventRetention is how long history is kept.
	EventRetention = 90 * 24 * time.Hour
	// EventsPerOrg caps an org's history. ListOversizedAlertOrganizations
	// (query/*/alerts.sql) repeats this literal: keep them in step.
	EventsPerOrg = 2000
	// MaxEventsPage bounds one history page.
	MaxEventsPage = 200
)

// noRule is the rule_id of an event without a rule (a settings problem's):
// rule_id is a UUID column on Postgres. Callers see "".
const noRule = "00000000-0000-0000-0000-000000000000"

// farFuture starts the first history page.
var farFuture = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

func (r *Repo) insertEvent(ctx context.Context, ev alert.Event) error {
	ruleID := ev.RuleID
	if ruleID == "" {
		ruleID = noRule
	}
	return r.q.InsertAlertEvent(ctx, r.tx.Querier(ctx), insertEventParam{
		EventID: ev.ID, OrganizationID: ev.OrgID, RuleID: ruleID, ServerID: ev.ServerID, AppID: ev.AppID,
		ServerName: ev.ServerName, AppName: ev.AppName, TargetKind: string(ev.TargetKind), Metric: string(ev.Metric),
		Kind: string(ev.Kind), Value: ev.Value, Threshold: ev.Threshold, Title: ev.Title, Message: ev.Message,
		Severity: ev.Severity, CreatedAt: stamp(ev.CreatedAt),
	})
}

// ListEvents returns one history page, newest first. A zero BeforeAt
// starts at the newest event; Limit is clamped to 1..MaxEventsPage.
func (r *Repo) ListEvents(ctx context.Context, q alert.EventQuery) ([]alert.Event, error) {
	before := farFuture
	if !q.BeforeAt.IsZero() {
		before = q.BeforeAt
	}
	limit := min(max(q.Limit, 1), MaxEventsPage)
	rows, err := r.q.ListAlertEvents(ctx, r.tx.Querier(ctx), listEventsParams{
		OrganizationID: q.OrgID, ServerID: q.ServerID, AppID: q.AppID, RuleID: q.RuleID, Kind: string(q.Kind),
		Archived: q.Archived, BeforeAt: stamp(before), BeforeID: q.BeforeID, RowLimit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]alert.Event, 0, len(rows))
	for _, row := range rows {
		ev := alert.Event{
			ID: row.EventID, OrgID: row.OrganizationID, RuleID: row.RuleID, ServerID: row.ServerID, AppID: row.AppID,
			ServerName: row.ServerName, AppName: row.AppName, TargetKind: alert.TargetKind(row.TargetKind),
			Metric: alert.Metric(row.Metric), Kind: alert.EventKind(row.Kind), Value: row.Value, Threshold: row.Threshold,
			Title: row.Title, Message: row.Message, Severity: row.Severity, Deliveries: []alert.Delivery{},
			CreatedAt: utc(row.CreatedAt),
		}
		if ev.RuleID == noRule {
			ev.RuleID = ""
		}
		if row.ArchivedAt != nil {
			at := utc(*row.ArchivedAt)
			ev.ArchivedAt = &at
		}
		if err := json.Unmarshal([]byte(row.Deliveries), &ev.Deliveries); err != nil {
			r.log.Warn("alerts: undecodable deliveries", "event_id", row.EventID, "error", err)
			ev.Deliveries = []alert.Delivery{}
		}
		out = append(out, ev)
	}
	return out, nil
}

// SetArchived archives (archived) or restores the org's events with these
// ids at at, in one transaction, and reports how many changed: an id of
// another org's event, an unknown one or one already in that state counts
// for nothing. The ids are updated sorted and once each, so two batches
// lock their rows in the same order.
func (r *Repo) SetArchived(ctx context.Context, orgID string, ids []string, archived bool, at time.Time) (int, error) {
	var when *types.DateTime
	if archived {
		ts := stamp(at)
		when = &ts
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	total := 0
	err := r.tx.WithTx(ctx, func(ctx context.Context) error {
		total = 0
		for _, id := range ids {
			n, err := r.q.SetAlertEventArchived(ctx, r.tx.Querier(ctx), setArchivedParam{
				ArchivedAt: when, OrganizationID: orgID, EventID: id,
			})
			if err != nil {
				return err
			}
			total += int(n)
		}
		return nil
	})
	return total, err
}

// ArchiveAll archives the org's active events up to (upTo, upToID) in the
// history's order (of one server when serverID is set, of one kind when kind
// is, never a missing app's) at at, and reports how many.
func (r *Repo) ArchiveAll(ctx context.Context, orgID, serverID string, kind alert.EventKind, upTo time.Time, upToID string, at time.Time) (int, error) {
	ts := stamp(at)
	n, err := r.q.ArchiveAlertEvents(ctx, r.tx.Querier(ctx), archiveAllParams{
		ArchivedAt: &ts, OrganizationID: orgID, UpTo: stamp(upTo), UpToID: upToID, ServerID: serverID, Kind: string(kind),
	})
	return int(n), err
}

// CountActive counts the org's active events the history lists (every
// server's, never a missing app's).
func (r *Repo) CountActive(ctx context.Context, orgID string) (int, error) {
	n, err := r.q.CountActiveAlertEvents(ctx, r.tx.Querier(ctx), orgID)
	return int(n), err
}

// SetDeliveries records an event's per-channel outcomes.
func (r *Repo) SetDeliveries(ctx context.Context, eventID string, ds []alert.Delivery) error {
	if ds == nil {
		ds = []alert.Delivery{}
	}
	b, err := json.Marshal(ds)
	if err != nil {
		return err
	}
	return r.q.SetAlertEventDeliveries(ctx, r.tx.Querier(ctx), deliveriesParams{Deliveries: string(b), EventID: eventID})
}

// PruneEvents deletes history older than EventRetention, then trims every
// org past EventsPerOrg to its newest EventsPerOrg; it reports the rows
// deleted.
func (r *Repo) PruneEvents(ctx context.Context, now time.Time) (int64, error) {
	total, err := r.q.DeleteAlertEventsBefore(ctx, r.tx.Querier(ctx), stamp(now.Add(-EventRetention)))
	if err != nil {
		return 0, err
	}
	orgs, err := r.q.ListOversizedAlertOrganizations(ctx, r.tx.Querier(ctx))
	if err != nil {
		return total, err
	}
	for _, orgID := range orgs {
		cut, err := r.q.GetAlertEventTrimCutoff(ctx, r.tx.Querier(ctx), cutoffParams{OrganizationID: orgID, Keep: EventsPerOrg})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return total, err
		}
		n, err := r.q.DeleteAlertEventsUpTo(ctx, r.tx.Querier(ctx), deleteUpToParams{
			OrganizationID: orgID, CutoffAt: cut.CreatedAt, CutoffID: cut.EventID,
		})
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}
