package alert

import (
	"context"
	"fmt"

	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
)

// ReplaceRules makes the rules of serverID's organization, and the overrides for
// that server, those that Winterflow cloud sent, in one transaction. Rules are
// changed in place, so that a firing alert stays the same one; with a rule that
// is gone its alerts go too, and the history stays. What this release can't
// evaluate is left out. It also marks every organization as having had the
// default rules: nobody may get them later, when the server is a standalone.
func (r *Repo) ReplaceRules(ctx context.Context, serverID string, rules []command.AlertRuleCopy, overrides []command.AlertOverrideCopy) error {
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		if err := r.NeverSeed(ctx); err != nil {
			return err
		}
		orgID, err := r.ServerOrgID(ctx, serverID)
		if err != nil {
			return fmt.Errorf("the organization of server %s: %w", serverID, err)
		}
		kept, err := r.replaceRules(ctx, orgID, rules)
		if err != nil {
			return err
		}
		return r.replaceOverrides(ctx, serverID, kept, overrides)
	})
}

// NeverSeed marks every organization as having had the default rules, so that
// SeedDefaults adds none.
func (r *Repo) NeverSeed(ctx context.Context) error {
	db := r.tx.Querier(ctx)
	orgs, err := r.q.ListUnseededOrganizationIDs(ctx, db)
	if err != nil {
		return err
	}
	for _, id := range orgs {
		if _, err := r.q.MarkAlertDefaultsSeeded(ctx, db, id); err != nil {
			return err
		}
	}
	return nil
}

// replaceRules answers the ids of the rules there are now.
func (r *Repo) replaceRules(ctx context.Context, orgID string, rules []command.AlertRuleCopy) (map[string]bool, error) {
	db := r.tx.Querier(ctx)
	list, err := r.ListRules(ctx, orgID)
	if err != nil {
		return nil, err
	}
	old := make(map[string]alert.Rule, len(list))
	for _, rule := range list {
		old[rule.ID] = rule
	}
	kept := make(map[string]bool, len(rules))
	var added []alert.Rule
	for _, c := range rules {
		if _, known := alert.Lookup(c.TargetKind, c.Metric); !known {
			continue
		}
		rule := alert.Rule{ID: c.ID, OrgID: orgID, TargetKind: c.TargetKind, Metric: c.Metric, Threshold: c.Threshold,
			DurationMinutes: c.DurationMinutes, Enabled: c.Enabled, CreatedAt: c.CreatedAt}
		was, exists := old[c.ID]
		if !exists || was.TargetKind != rule.TargetKind || was.Metric != rule.Metric {
			added = append(added, rule) // under an id that had another metric too
			continue
		}
		kept[c.ID] = true
		if _, err := r.q.UpdateAlertRule(ctx, db, updateRuleParams{
			Threshold: rule.Threshold, DurationMinutes: int64(rule.DurationMinutes), Enabled: rule.Enabled,
			OrganizationID: orgID, RuleID: rule.ID,
		}); err != nil {
			return nil, err
		}
	}
	for id := range old {
		if kept[id] {
			continue
		}
		if _, err := r.q.DeleteAlertRule(ctx, db, deleteRuleParams{OrganizationID: orgID, RuleID: id}); err != nil {
			return nil, err
		}
	}
	for _, rule := range added {
		if err := r.insertRule(ctx, rule); err != nil {
			return nil, err
		}
		kept[rule.ID] = true
	}
	return kept, nil
}

func (r *Repo) replaceOverrides(ctx context.Context, serverID string, rules map[string]bool, overrides []command.AlertOverrideCopy) error {
	db := r.tx.Querier(ctx)
	old, err := r.ServerOverrides(ctx, serverID)
	if err != nil {
		return err
	}
	for _, o := range old {
		if _, err := r.q.DeleteAlertOverride(ctx, db, deleteOvrParams{RuleID: o.RuleID, ServerID: o.ServerID, AppID: o.AppID}); err != nil {
			return err
		}
	}
	for _, o := range overrides {
		if !rules[o.RuleID] {
			continue
		}
		if err := r.upsertOverride(ctx, alert.Override{RuleID: o.RuleID, ServerID: serverID, AppID: o.AppID,
			Disabled: o.Disabled, Threshold: o.Threshold, DurationMinutes: o.DurationMinutes}); err != nil {
			return err
		}
	}
	return nil
}
