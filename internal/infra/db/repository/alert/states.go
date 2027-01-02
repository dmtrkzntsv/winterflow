package alert

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/model"
)

// Fire moves k to firing and, if this call made the transition, appends
// ev in the same transaction. won is false when k was already firing
// (another API replica got there first, or a replay). A server that is gone or
// left the cloud fires nothing: model.ErrNotFound.
func (r *Repo) Fire(ctx context.Context, k alert.Key, value, threshold float64, ev alert.Event) (won bool, err error) {
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		if err := r.holdServer(ctx, k.ServerID); err != nil {
			return err
		}
		n, err := r.q.FireAlertState(ctx, r.tx.Querier(ctx), fireParams{
			RuleID: k.RuleID, ServerID: k.ServerID, AppID: k.AppID,
			Since: stamp(ev.CreatedAt), Value: value, Threshold: threshold,
		})
		if err != nil || n == 0 {
			return err
		}
		won = true
		return r.insertEvent(ctx, ev)
	})
	return won, err
}

// Resolve moves k from firing to ok and, if this call made the
// transition, appends ev in the same transaction. model.ErrNotFound as Fire.
func (r *Repo) Resolve(ctx context.Context, k alert.Key, value float64, ev alert.Event) (won bool, err error) {
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		if err := r.holdServer(ctx, k.ServerID); err != nil {
			return err
		}
		n, err := r.q.ResolveAlertState(ctx, r.tx.Querier(ctx), resolveParams{
			Since: stamp(ev.CreatedAt), Value: value, RuleID: k.RuleID, ServerID: k.ServerID, AppID: k.AppID,
		})
		if err != nil || n == 0 {
			return err
		}
		won = true
		return r.insertEvent(ctx, ev)
	})
	return won, err
}

// holdServer keeps the server's row as it is until ctx's transaction ends. It
// comes first in every transition: a disconnect and a delete hold that row
// before they touch the alerts, so neither can wait for a transition that waits
// for it. model.ErrNotFound when the server is gone or left the cloud.
func (r *Repo) holdServer(ctx context.Context, serverID string) error {
	_, err := r.q.LockServerForProblems(ctx, r.tx.Querier(ctx), serverID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	return err
}

// ClearState forgets k's state without an event (the rule or override was
// disabled while firing).
func (r *Repo) ClearState(ctx context.Context, k alert.Key) error {
	return r.q.DeleteAlertState(ctx, r.tx.Querier(ctx), deleteStateParam{RuleID: k.RuleID, ServerID: k.ServerID, AppID: k.AppID})
}

// ClearServerStates drops serverID's firing states without an event (its
// monitoring was switched off): those of every metric but down, or with
// appDiskOnly those of its apps' disk. The metric is its rule's.
func (r *Repo) ClearServerStates(ctx context.Context, serverID string, appDiskOnly bool) error {
	if appDiskOnly {
		return r.q.ClearServerAppDiskAlertStates(ctx, r.tx.Querier(ctx), serverID)
	}
	return r.q.ClearServerAlertStates(ctx, r.tx.Querier(ctx), serverID)
}

// FiringStates returns every firing (rule, target) with its rule's kind and
// metric: the evaluator's state after a restart.
func (r *Repo) FiringStates(ctx context.Context) ([]alert.StateRow, error) {
	rows, err := r.q.ListFiringAlertStates(ctx, r.tx.Querier(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]alert.StateRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, alert.StateRow{
			Key:        alert.Key{RuleID: row.RuleID, Target: alert.Target{ServerID: row.ServerID, AppID: row.AppID}},
			TargetKind: alert.TargetKind(row.TargetKind), Metric: alert.Metric(row.Metric), State: alert.StateFiring,
			Since: utc(row.Since), Value: row.Value, Threshold: row.Threshold,
		})
	}
	return out, nil
}

// ListActive returns an org's firing alerts of enabled rules with their
// target names and its servers' open settings problems, newest first.
func (r *Repo) ListActive(ctx context.Context, orgID string) ([]alert.Active, error) {
	rows, err := r.q.ListOrgFiringAlertStates(ctx, r.tx.Querier(ctx), orgID)
	if err != nil {
		return nil, err
	}
	probs, err := r.q.ListOrgServerProblems(ctx, r.tx.Querier(ctx), orgID)
	if err != nil {
		return nil, err
	}
	out := make([]alert.Active, 0, len(rows)+len(probs))
	for _, row := range rows {
		out = append(out, alert.Active{
			RuleID: row.RuleID, TargetKind: alert.TargetKind(row.TargetKind), Metric: alert.Metric(row.Metric),
			ServerID: row.ServerID, AppID: row.AppID, Since: utc(row.Since), Value: row.Value, Threshold: row.Threshold,
			ServerName: row.ServerName, AppName: row.AppName,
		})
	}
	for _, p := range probs {
		out = append(out, alert.Active{
			TargetKind: alert.TargetServer, Metric: alert.ProblemMetric(p.Section), ServerID: p.ServerID,
			Since: utc(p.Since), ServerName: p.ServerName, ProblemID: p.ProblemID, Severity: p.Severity, Title: p.Message,
		})
	}
	// Both lists are newest first; a stable sort keeps each one's order
	// within a second.
	slices.SortStableFunc(out, func(a, b alert.Active) int { return b.Since.Compare(a.Since) })
	return out, nil
}

// CountFiring returns the number of firing alerts of enabled rules and
// open settings problems of severity error per server (servers without
// any are absent).
func (r *Repo) CountFiring(ctx context.Context) (map[string]int, error) {
	rows, err := r.q.CountFiringAlertsByServer(ctx, r.tx.Querier(ctx))
	if err != nil {
		return nil, err
	}
	errs, err := r.q.CountServerProblemErrors(ctx, r.tx.Querier(ctx))
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows)+len(errs))
	for _, row := range rows {
		out[row.ServerID] += int(row.Firing)
	}
	for _, row := range errs {
		out[row.ServerID] += int(row.Errors)
	}
	return out, nil
}

// Directory returns every server and app id with its name and owner: the
// evaluator's targets.
func (r *Repo) Directory(ctx context.Context) (alert.Directory, error) {
	servers, err := r.q.ListAlertDirectoryServers(ctx, r.tx.Querier(ctx))
	if err != nil {
		return alert.Directory{}, err
	}
	apps, err := r.q.ListAlertDirectoryApps(ctx, r.tx.Querier(ctx))
	if err != nil {
		return alert.Directory{}, err
	}
	d := alert.Directory{
		Servers: make(map[string]alert.ServerRef, len(servers)),
		Apps:    make(map[string]alert.AppRef, len(apps)),
	}
	for _, s := range servers {
		d.Servers[s.ServerID] = alert.ServerRef{ID: s.ServerID, OrgID: s.OrganizationID, Name: s.Name}
	}
	for _, a := range apps {
		d.Apps[a.AppID] = alert.AppRef{ID: a.AppID, ServerID: a.ServerID, Name: a.Name}
	}
	return d, nil
}
