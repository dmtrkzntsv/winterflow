package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/alert"
)

// What changes a rule, and everything about the channels, is the cloud's: there
// may even be channels here, of the standalone this was.
func TestConsoleRuleWritesAre404(t *testing.T) {
	c := newConsole(t, nil)
	in := c.signedIn(t)
	for _, name := range []string{
		"POST save-rule", "POST delete-rule", "POST save-override", "POST delete-override",
		"GET get-channels", "POST save-channel", "POST delete-channel", "POST test-channel",
	} {
		method, route, _ := strings.Cut(name, " ")
		if rec := c.do(method, "/api/v1/alerts/"+route, "{}", in); !cloudOnly(rec) {
			t.Errorf("%s = %d %s, want 404 and who manages it", name, rec.Code, rec.Body)
		}
	}
}

// The alerts can be read and archived. Reading the rules makes none.
func TestConsoleAlerts(t *testing.T) {
	c := newConsole(t, nil)
	in := c.signedIn(t)
	ctx := context.Background()
	org, err := c.deps.AlertRepository.ServerOrgID(ctx, consoleServer)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(method, path, body string, into any) {
		t.Helper()
		rec := c.do(method, "/api/v1/alerts/"+path, body, in)
		var answer struct{ Data json.RawMessage }
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
		if err := json.Unmarshal(answer.Data, into); err != nil {
			t.Fatal(err)
		}
	}
	var rules []alert.Rule
	if ok(http.MethodGet, "get-rules", "", &rules); len(rules) != 0 {
		t.Errorf("rules %+v, want none", rules)
	}
	rule, err := c.deps.AlertRepository.CreateRule(ctx, alert.Rule{OrgID: org, TargetKind: alert.TargetServer, Metric: alert.MetricCPU, Threshold: 90, DurationMinutes: 5, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ev := alert.Event{ID: "e1", OrgID: org, RuleID: rule.ID, ServerID: consoleServer, TargetKind: alert.TargetServer, Metric: alert.MetricCPU,
		Kind: alert.EventFired, Title: "CPU", CreatedAt: time.Now()}
	if won, err := c.deps.AlertRepository.Fire(ctx, alert.Key{RuleID: rule.ID, Target: alert.Target{ServerID: consoleServer}}, 97, 90, ev); !won || err != nil {
		t.Fatal(won, err)
	}
	var active []alert.Active
	if ok(http.MethodGet, "get-active?server_id="+consoleServer, "", &active); len(active) != 1 {
		t.Errorf("active %+v, want one", active)
	}
	var overrides []alert.Override
	ok(http.MethodGet, "get-overrides?server_id="+consoleServer, "", &overrides)
	inbox := func(want int) {
		t.Helper()
		var page struct {
			Events []alert.Event
			Active int
		}
		if ok(http.MethodGet, "get-events", "", &page); len(page.Events) != want || page.Active != want {
			t.Errorf("Inbox %+v, want %d", page, want)
		}
	}
	inbox(1)
	var changed struct{ Changed int }
	if ok(http.MethodPost, "archive-events", `{"ids":["e1"]}`, &changed); changed.Changed != 1 {
		t.Errorf("archived %d", changed.Changed)
	}
	inbox(0)
	if ok(http.MethodPost, "restore-events", `{"ids":["e1"]}`, &changed); changed.Changed != 1 {
		t.Errorf("restored %d", changed.Changed)
	}
	inbox(1)

	const other = "22222222-2222-7222-8222-222222222222"
	for path, body := range map[string]string{
		"get-active?server_id=" + other: "", "get-events?server_id=" + other: "", "get-overrides?server_id=" + other: "",
		"archive-events": `{"all":true,"up_to":"2030-01-01T00:00:00Z","up_to_id":"e1","server_id":"` + other + `"}`,
	} {
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		if rec := c.do(method, "/api/v1/alerts/"+path, body, in); rec.Code != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", path, rec.Code)
		}
	}
}
