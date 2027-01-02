package command

import (
	"errors"
	"fmt"
	"time"

	"winterflow/internal/domain/alert"
)

// FeatureAlertsSync marks a connected server that keeps its organization's
// alert rules (alerts.sync) and reports their revision.
const FeatureAlertsSync = "alerts_sync"

// AlertsSyncRequest is alerts.sync: every alert rule of the organization and
// the overrides for the target server and its apps, at Revision. The agent
// stores it as its snapshot, unless it holds a newer one for the same server.
// The notification channels stay with the API: nothing here names one or says
// that there are any.
type AlertsSyncRequest struct {
	Revision  int64               `json:"revision"`
	ServerID  string              `json:"server_id"`
	Rules     []AlertRuleCopy     `json:"rules"`
	Overrides []AlertOverrideCopy `json:"overrides"`
}

// AlertRuleCopy is what a server needs of an alert.Rule to evaluate it. Its
// fields are listed here, and filled in one by one, so that a field the rule
// gets later doesn't leave the API by itself.
type AlertRuleCopy struct {
	ID              string           `json:"id"`
	TargetKind      alert.TargetKind `json:"target_kind"`
	Metric          alert.Metric     `json:"metric"`
	Threshold       float64          `json:"threshold"`
	DurationMinutes int              `json:"duration_minutes"`
	Enabled         bool             `json:"enabled"`
	CreatedAt       time.Time        `json:"created_at"`
}

// AlertOverrideCopy is an alert.Override for the snapshot's server (AppID "")
// or one of its apps, filled in like AlertRuleCopy.
type AlertOverrideCopy struct {
	RuleID          string   `json:"rule_id"`
	AppID           string   `json:"app_id"`
	Disabled        bool     `json:"disabled"`
	Threshold       *float64 `json:"threshold"`
	DurationMinutes *int     `json:"duration_minutes"`
}

// Validate refuses a snapshot that could not be stored as rules and overrides.
// It takes a metric this agent doesn't know: a newer API may have one, and the
// other rules are still good.
func (r AlertsSyncRequest) Validate() error {
	if r.Revision < 1 {
		return fmt.Errorf("invalid revision %d", r.Revision)
	}
	if r.ServerID == "" {
		return errors.New("server_id is required")
	}
	rules := make(map[string]bool, len(r.Rules))
	for _, rule := range r.Rules {
		if rule.ID == "" {
			return errors.New("a rule without an id")
		}
		if rules[rule.ID] {
			return fmt.Errorf("duplicate rule %s", rule.ID)
		}
		rules[rule.ID] = true
	}
	seen := make(map[[2]string]bool, len(r.Overrides))
	for _, o := range r.Overrides {
		if !rules[o.RuleID] {
			return fmt.Errorf("an override of the unknown rule %q", o.RuleID)
		}
		k := [2]string{o.RuleID, o.AppID}
		if seen[k] {
			return fmt.Errorf("duplicate override of rule %s", o.RuleID)
		}
		seen[k] = true
	}
	return nil
}

// AlertsSyncResponse reports the revision the agent now holds.
type AlertsSyncResponse struct {
	Revision int64 `json:"revision"`
}
