package command

import (
	"strings"
	"testing"
)

func TestAlertsSyncValidate(t *testing.T) {
	ok := func() AlertsSyncRequest {
		return AlertsSyncRequest{Revision: 1, ServerID: "srv-1",
			Rules:     []AlertRuleCopy{{ID: "r1", TargetKind: "app", Metric: "cpu"}, {ID: "r2", TargetKind: "server", Metric: "of a newer release"}},
			Overrides: []AlertOverrideCopy{{RuleID: "r1", AppID: "a1"}, {RuleID: "r1", AppID: "a2"}}}
	}
	if err := ok().Validate(); err != nil {
		t.Fatal(err)
	}
	for want, change := range map[string]func(*AlertsSyncRequest){
		"invalid revision 0":      func(r *AlertsSyncRequest) { r.Revision = 0 },
		"server_id is required":   func(r *AlertsSyncRequest) { r.ServerID = "" },
		"a rule without an id":    func(r *AlertsSyncRequest) { r.Rules[0].ID = "" },
		"duplicate rule r1":       func(r *AlertsSyncRequest) { r.Rules[1].ID = "r1" },
		"override of the unknown": func(r *AlertsSyncRequest) { r.Overrides[0].RuleID = "r9" },
		"duplicate override":      func(r *AlertsSyncRequest) { r.Overrides[1].AppID = "a1" },
	} {
		r := ok()
		change(&r)
		if err := r.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}
