package contract_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"winterflow/internal/app/web/handler/alerts"
	"winterflow/internal/app/web/handler/monitoring"
	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/transport/bus"
)

// deadHook is a generic webhook on a closed local port: saving works, a
// send fails fast. Its path doubles as a secret the API must never echo.
const deadHook = "generic://127.0.0.1:9/hook-SECRETPATH?disabletls=yes"

// TestAlertChannelsNeverReturnURL: a channel's URL is stored encrypted and
// never comes back, not even inside a failed test's error.
func TestAlertChannelsNeverReturnURL(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)

	var ch alert.Channel
	owner.post(t, "/api/v1/alerts/save-channel", map[string]any{
		"name": "Ops", "url": deadHook, "fields": map[string]string{"ui_service": "webhook"},
		"is_default": true, "enabled": true,
	}).expect(t, http.StatusOK).data(t, &ch)
	if ch.ID == "" || ch.Service != "generic" || ch.Fields["ui_service"] != "webhook" || !ch.IsDefault {
		t.Fatalf("channel = %+v", ch)
	}
	list := owner.get(t, "/api/v1/alerts/get-channels", nil).expect(t, http.StatusOK)
	if strings.Contains(string(list.Body), "SECRETPATH") || strings.Contains(string(list.Body), "127.0.0.1") {
		t.Fatalf("URL leaked: %s", list.Body)
	}

	var res alerts.TestChannelResponse
	tested := owner.post(t, "/api/v1/alerts/test-channel", map[string]any{"id": ch.ID}).expect(t, http.StatusOK)
	tested.data(t, &res)
	if res.OK || res.Error == "" || strings.Contains(string(tested.Body), "SECRETPATH") {
		t.Fatalf("test result = %s", tested.Body)
	}
	var stored []alert.Channel
	owner.get(t, "/api/v1/alerts/get-channels", nil).expect(t, http.StatusOK).data(t, &stored)
	if len(stored) != 1 || stored[0].LastError == "" || strings.Contains(stored[0].LastError, "SECRETPATH") {
		t.Fatalf("last error = %+v", stored)
	}
	owner.post(t, "/api/v1/alerts/test-channel", map[string]any{"url": deadHook}).expect(t, http.StatusOK)
	owner.post(t, "/api/v1/alerts/test-channel", map[string]any{"url": "bogus://x"}).expect(t, http.StatusBadRequest)

	// An update without a url keeps the destination.
	var renamed alert.Channel
	owner.post(t, "/api/v1/alerts/save-channel", map[string]any{
		"id": ch.ID, "name": "Pager", "url": "", "fields": map[string]string{"ui_service": "ignored"},
		"is_default": false, "enabled": true,
	}).expect(t, http.StatusOK).data(t, &renamed)
	if renamed.Name != "Pager" || renamed.Service != "generic" || renamed.Fields["ui_service"] != "webhook" || renamed.IsDefault {
		t.Fatalf("renamed = %+v", renamed)
	}
	owner.post(t, "/api/v1/alerts/save-channel", map[string]any{"name": "No URL", "url": ""}).expect(t, http.StatusBadRequest)
	owner.post(t, "/api/v1/alerts/delete-channel", map[string]any{"id": ch.ID}).expect(t, http.StatusOK)
	owner.post(t, "/api/v1/alerts/delete-channel", map[string]any{"id": ch.ID}).expect(t, http.StatusBadRequest)
}

// TestAlertRuleRejectsForeignChannel: rules and overrides may only route
// to the org's own channels; kind and metric are fixed after creation.
func TestAlertRuleRejectsForeignChannel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)

	var defaults []alert.Rule
	owner.get(t, "/api/v1/alerts/get-rules", nil).expect(t, http.StatusOK).data(t, &defaults)
	if len(defaults) != len(alert.DefaultRules()) {
		t.Fatalf("defaults = %+v", defaults)
	}
	unknown := "00000000-0000-0000-0000-0000000000c1"
	owner.post(t, "/api/v1/alerts/save-rule", map[string]any{
		"target_kind": "server", "metric": "cpu", "threshold": 80, "duration_minutes": 5,
		"channel_ids": []string{unknown}, "enabled": true,
	}).expect(t, http.StatusBadRequest)

	var rule alert.Rule
	owner.post(t, "/api/v1/alerts/save-rule", map[string]any{
		"target_kind": "app", "metric": "disk", "threshold": 50, "duration_minutes": 5,
		"channel_ids": []string{}, "enabled": true,
	}).expect(t, http.StatusOK).data(t, &rule)
	if rule.ID == "" || rule.ChannelIDs == nil || len(rule.ChannelIDs) != 0 {
		t.Fatalf("rule = %+v", rule)
	}
	owner.post(t, "/api/v1/alerts/save-rule", map[string]any{
		"id": rule.ID, "target_kind": "app", "metric": "memory", "threshold": 50, "duration_minutes": 5, "enabled": true,
	}).expect(t, http.StatusBadRequest)
	var updated alert.Rule
	owner.post(t, "/api/v1/alerts/save-rule", map[string]any{
		"id": rule.ID, "target_kind": "app", "metric": "disk", "threshold": 75, "duration_minutes": 5,
		"channel_ids": nil, "enabled": false,
	}).expect(t, http.StatusOK).data(t, &updated)
	if updated.Threshold != 75 || updated.Enabled || updated.ChannelIDs != nil {
		t.Fatalf("updated = %+v", updated)
	}
	owner.post(t, "/api/v1/alerts/save-rule", map[string]any{
		"target_kind": "server", "metric": "cpu", "threshold": 120, "duration_minutes": 5,
	}).expect(t, http.StatusBadRequest)
	owner.post(t, "/api/v1/alerts/delete-rule", map[string]any{"id": rule.ID}).expect(t, http.StatusOK)
	owner.post(t, "/api/v1/alerts/delete-rule", map[string]any{"id": rule.ID}).expect(t, http.StatusBadRequest)
}

// TestAlertOverrides: per-target overrides for the server and one app.
func TestAlertOverrides(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)
	appID := "00000000-0000-0000-0000-0000000000a1"
	if err := e.deps.AppRepository.SaveApp(e.dbCtx(t), model.App{ID: appID, ServerID: sid, Name: "nextcloud"}); err != nil {
		t.Fatal(err)
	}
	var rules []alert.Rule
	owner.get(t, "/api/v1/alerts/get-rules", nil).expect(t, http.StatusOK).data(t, &rules)
	var cpu, appDown alert.Rule
	for _, r := range rules {
		switch {
		case r.TargetKind == alert.TargetServer && r.Metric == alert.MetricCPU:
			cpu = r
		case r.TargetKind == alert.TargetApp && r.Metric == alert.MetricDown:
			appDown = r
		}
	}

	var saved alert.Override
	owner.post(t, "/api/v1/alerts/save-override", map[string]any{
		"rule_id": cpu.ID, "server_id": sid, "app_id": "", "disabled": false, "threshold": 95,
		"duration_minutes": nil, "channel_ids": nil,
	}).expect(t, http.StatusOK).data(t, &saved)
	if saved.Threshold == nil || *saved.Threshold != 95 {
		t.Fatalf("saved = %+v", saved)
	}
	owner.post(t, "/api/v1/alerts/save-override", map[string]any{
		"rule_id": appDown.ID, "server_id": sid, "app_id": appID, "disabled": true,
	}).expect(t, http.StatusOK)
	// The app rule needs an app target; the down rule takes no threshold;
	// an app of no server is unknown.
	owner.post(t, "/api/v1/alerts/save-override", map[string]any{"rule_id": appDown.ID, "server_id": sid, "app_id": ""}).
		expect(t, http.StatusBadRequest)
	owner.post(t, "/api/v1/alerts/save-override", map[string]any{"rule_id": appDown.ID, "server_id": sid, "app_id": appID, "threshold": 3}).
		expect(t, http.StatusBadRequest)
	owner.post(t, "/api/v1/alerts/save-override", map[string]any{"rule_id": appDown.ID, "server_id": sid, "app_id": anApp}).
		expect(t, http.StatusBadRequest)

	var list []alert.Override
	owner.get(t, "/api/v1/alerts/get-overrides", url.Values{"server_id": {sid}}).expect(t, http.StatusOK).data(t, &list)
	if len(list) != 1 || list[0].RuleID != cpu.ID {
		t.Fatalf("server overrides = %+v", list)
	}
	owner.get(t, "/api/v1/alerts/get-overrides", url.Values{"server_id": {sid}, "app_id": {appID}}).
		expect(t, http.StatusOK).data(t, &list)
	if len(list) != 1 || !list[0].Disabled {
		t.Fatalf("app overrides = %+v", list)
	}
	owner.post(t, "/api/v1/alerts/delete-override", map[string]any{"rule_id": cpu.ID, "server_id": sid, "app_id": ""}).
		expect(t, http.StatusOK)
	owner.get(t, "/api/v1/alerts/get-overrides", url.Values{"server_id": {sid}}).expect(t, http.StatusOK).data(t, &list)
	if len(list) != 0 {
		t.Fatalf("after delete = %+v", list)
	}
}

// TestAlertFiresFromMetrics: a sample above a 1-minute rule fires; the
// alert shows in the history, the firing list and the overview badge.
func TestAlertFiresFromMetrics(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)
	var rule alert.Rule
	owner.post(t, "/api/v1/alerts/save-rule", map[string]any{
		"target_kind": "server", "metric": "cpu", "threshold": 50, "duration_minutes": 1,
		"channel_ids": []string{}, "enabled": true,
	}).expect(t, http.StatusOK).data(t, &rule)

	cpu := 99.0
	body, err := json.Marshal(metrics.Sample{TS: time.Now().Unix(), Server: metrics.ServerSample{CPU: &cpu}})
	if err != nil {
		t.Fatal(err)
	}
	e.publishEvent(t, bus.EventMessage{ServerID: sid, Kind: bus.EventServerMetrics, Payload: body})

	var active []alerts.ActiveAlert
	eventually(t, func() bool {
		owner.get(t, "/api/v1/alerts/get-active", nil).expect(t, http.StatusOK).data(t, &active)
		return len(active) == 1
	})
	if a := active[0]; a.RuleID != rule.ID || a.Value != 99 || a.Threshold != 50 || a.ServerName == "" {
		t.Fatalf("active = %+v", a)
	}
	owner.get(t, "/api/v1/alerts/get-active", url.Values{"server_id": {sid}}).expect(t, http.StatusOK).data(t, &active)
	if len(active) != 1 {
		t.Fatalf("server filter = %+v", active)
	}
	owner.do(t, call{Method: http.MethodGet, Path: "/api/v1/alerts/get-active", Query: url.Values{"app_id": {anApp}}, Invalid: true}).
		expect(t, http.StatusBadRequest)

	var page alerts.EventsResponse
	owner.get(t, "/api/v1/alerts/get-events", url.Values{"server_id": {sid}, "limit": {"1"}}).
		expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 1 || page.Events[0].Kind != alert.EventFired || !strings.HasPrefix(page.Events[0].Title, "🔥") ||
		page.NextCursor == "" || page.Events[0].Deliveries == nil {
		t.Fatalf("history = %+v", page)
	}
	owner.get(t, "/api/v1/alerts/get-events", url.Values{"cursor": {page.NextCursor}}).expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 0 || page.NextCursor != "" {
		t.Fatalf("second page = %+v", page)
	}
	owner.get(t, "/api/v1/alerts/get-events", url.Values{"kind": {"resolved"}}).expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 0 {
		t.Fatalf("resolved filter = %+v", page)
	}
	owner.do(t, call{Method: http.MethodGet, Path: "/api/v1/alerts/get-events", Query: url.Values{"cursor": {"nope"}}, Invalid: true}).
		expect(t, http.StatusBadRequest)

	// Archiving moves the event out of the active history into the
	// archived one and back; all archives up to up_to only.
	owner.get(t, "/api/v1/alerts/get-events", nil).expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 1 || page.Active != 1 {
		t.Fatalf("history = %+v", page)
	}
	firedID := page.Events[0].ID
	if page.Events[0].ArchivedAt != nil {
		t.Fatalf("new event archived: %+v", page.Events[0])
	}
	var changed alerts.ArchiveResponse
	owner.post(t, "/api/v1/alerts/archive-events", map[string]any{"ids": []string{firedID, "unknown"}}).
		expect(t, http.StatusOK).data(t, &changed)
	if changed.Changed != 1 {
		t.Fatalf("archive = %+v", changed)
	}
	owner.get(t, "/api/v1/alerts/get-events", nil).expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 0 || page.Active != 0 {
		t.Fatalf("active after archive = %+v", page)
	}
	owner.get(t, "/api/v1/alerts/get-events", url.Values{"archived": {"true"}}).expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 1 || page.Events[0].ID != firedID || page.Events[0].ArchivedAt == nil {
		t.Fatalf("archived = %+v", page)
	}
	owner.get(t, "/api/v1/alerts/get-active", nil).expect(t, http.StatusOK).data(t, &active)
	if len(active) != 1 {
		t.Fatalf("archiving the event ended the alert: %+v", active)
	}
	owner.post(t, "/api/v1/alerts/restore-events", map[string]any{"ids": []string{firedID}}).
		expect(t, http.StatusOK).data(t, &changed)
	if changed.Changed != 1 {
		t.Fatalf("restore = %+v", changed)
	}
	owner.post(t, "/api/v1/alerts/archive-events", map[string]any{"all": true, "up_to": time.Now().Add(-time.Hour), "up_to_id": firedID}).
		expect(t, http.StatusOK).data(t, &changed)
	if changed.Changed != 0 {
		t.Fatalf("archive all before the event = %+v", changed)
	}
	owner.post(t, "/api/v1/alerts/archive-events", map[string]any{"all": true, "up_to": page.Events[0].CreatedAt, "up_to_id": firedID, "server_id": sid}).
		expect(t, http.StatusOK).data(t, &changed)
	if changed.Changed != 1 {
		t.Fatalf("archive all = %+v", changed)
	}
	owner.do(t, call{Method: http.MethodGet, Path: "/api/v1/alerts/get-events", Query: url.Values{"archived": {"maybe"}}, Invalid: true}).
		expect(t, http.StatusBadRequest)
	owner.do(t, call{Method: http.MethodPost, Path: "/api/v1/alerts/archive-events", Body: map[string]any{"all": true}}).
		expect(t, http.StatusBadRequest)
	tooMany := make([]string, 201)
	for i := range tooMany {
		tooMany[i] = "x"
	}
	for name, c := range map[string]call{
		"bad kind":         {Method: http.MethodPost, Path: "/api/v1/alerts/archive-events", Body: map[string]any{"all": true, "up_to": time.Now(), "up_to_id": firedID, "kind": "bogus"}},
		"server with ids":  {Method: http.MethodPost, Path: "/api/v1/alerts/archive-events", Body: map[string]any{"ids": []string{firedID}, "server_id": sid}},
		"no ids":           {Method: http.MethodPost, Path: "/api/v1/alerts/archive-events", Body: map[string]any{}},
		"too many ids":     {Method: http.MethodPost, Path: "/api/v1/alerts/archive-events", Body: map[string]any{"ids": tooMany}},
		"long id":          {Method: http.MethodPost, Path: "/api/v1/alerts/restore-events", Body: map[string]any{"ids": []string{strings.Repeat("x", 37)}}},
		"archive not JSON": {Method: http.MethodPost, Path: "/api/v1/alerts/archive-events", Body: "{"},
		"restore not JSON": {Method: http.MethodPost, Path: "/api/v1/alerts/restore-events", Body: "{"},
	} {
		c.Invalid = true
		if got := owner.do(t, c); got.Status != http.StatusBadRequest {
			t.Errorf("%s: status %d", name, got.Status)
		}
	}
	// Another organization's member changes nothing.
	mallory, _ := e.foreignClient(t)
	owner.post(t, "/api/v1/alerts/restore-events", map[string]any{"ids": []string{firedID}}).expect(t, http.StatusOK)
	mallory.post(t, "/api/v1/alerts/archive-events", map[string]any{"ids": []string{firedID}}).
		expect(t, http.StatusOK).data(t, &changed)
	if changed.Changed != 0 {
		t.Fatalf("foreign archive = %+v", changed)
	}

	var ov monitoring.OverviewResponse
	owner.get(t, "/api/v1/metrics/overview", nil).expect(t, http.StatusOK).data(t, &ov)
	if len(ov.Servers) != 1 || ov.Servers[0].AlertsFiring != 1 {
		t.Fatalf("overview = %+v", ov)
	}
}

// TestSettingsProblemsInInbox: an agent's settings errors and warnings are
// Inbox entries of its organization: open ones in get-active, their start
// and end in get-events, each as an alert event on the stream. Info stays
// out, and another organization sees none of it.
func TestSettingsProblemsInInbox(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)
	e.seedServerSettings(t, sid)
	foreign := e.foreignServer(t)
	mallory := e.newClient()
	mallory.login(t, "mallory@other.test", "password")
	mallory.subscribe(t)

	announce := func(a command.SettingsResponse) {
		t.Helper()
		e.agent.on(command.TypeSettingsGet, func(json.RawMessage) reply { return reply{Payload: a} })
		payload, err := json.Marshal(command.AgentSettingsEvent{Rev: a.Rev, Metrics: true, DiskScan: true})
		if err != nil {
			t.Fatal(err)
		}
		e.publishEvent(t, bus.EventMessage{ServerID: sid, Kind: bus.EventAgentSettings, Payload: payload})
	}
	notice := func(kind alert.EventKind) func(event) bool {
		return func(ev event) bool {
			var n alert.Notice
			return ev.Type == model.NotificationAlert && json.Unmarshal(ev.Payload, &n) == nil &&
				n.Kind == kind && n.ServerID == sid && n.Metric == "settings.ingress"
		}
	}
	down := command.Problem{ID: "ingress.running", Section: "ingress", Key: "enabled", Severity: command.SeverityError,
		Message: "Ingress isn't running: port 80 or 443 is already taken by another program."}
	unused := command.Problem{ID: "env.unused", Section: "file", Severity: command.SeverityInfo, Message: "Some env lines are no longer used."}
	settings := command.Settings{Exec: command.DefaultExecSettings()}

	announce(command.SettingsResponse{Settings: settings, Problems: []command.Problem{down, unused}}.WithRev())
	fired := awaitEvent(t, owner, "the problem's alert event", notice(alert.EventFired))
	var n alert.Notice
	if err := json.Unmarshal(fired.Payload, &n); err != nil || n.Title != down.Message || n.Severity != "error" || n.RuleID != "" {
		t.Fatalf("notice = %+v, %v", n, err)
	}

	var active []alerts.ActiveAlert
	owner.get(t, "/api/v1/alerts/get-active", url.Values{"server_id": {sid}}).expect(t, http.StatusOK).data(t, &active)
	if len(active) != 1 {
		t.Fatalf("active = %+v", active)
	}
	if a := active[0]; a.ProblemID != down.ID || a.Title != down.Message || a.Severity != "error" || a.RuleID != "" ||
		a.Metric != "settings.ingress" || a.ServerName == "" || a.Since.IsZero() {
		t.Fatalf("active = %+v", a)
	}
	var page alerts.EventsResponse
	owner.get(t, "/api/v1/alerts/get-events", url.Values{"server_id": {sid}, "kind": {"fired"}}).
		expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 1 || page.Events[0].RuleID != "" || page.Events[0].Title != down.Message || page.Events[0].Severity != "error" {
		t.Fatalf("fired = %+v", page)
	}
	owner.get(t, "/api/v1/alerts/get-events", url.Values{"server_id": {sid}, "kind": {"resolved"}}).
		expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 0 {
		t.Fatalf("resolved before the end = %+v", page)
	}
	var ov monitoring.OverviewResponse
	owner.get(t, "/api/v1/metrics/overview", nil).expect(t, http.StatusOK).data(t, &ov)
	if len(ov.Servers) != 1 || ov.Servers[0].AlertsFiring != 1 {
		t.Fatalf("overview = %+v", ov)
	}

	// Another organization: nothing unfiltered, and its own server's
	// filter is all it may ask for.
	mallory.get(t, "/api/v1/alerts/get-active", nil).expect(t, http.StatusOK).data(t, &active)
	if len(active) != 0 {
		t.Fatalf("mallory's active = %+v", active)
	}
	mallory.get(t, "/api/v1/alerts/get-events", nil).expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 0 {
		t.Fatalf("mallory's history = %+v", page)
	}
	mallory.get(t, "/api/v1/alerts/get-active", url.Values{"server_id": {foreign}}).expect(t, http.StatusOK).data(t, &active)
	if len(active) != 0 {
		t.Fatalf("mallory's server = %+v", active)
	}
	mallory.get(t, "/api/v1/metrics/overview", nil).expect(t, http.StatusOK).data(t, &ov)
	if len(ov.Servers) != 1 || ov.Servers[0].AlertsFiring != 0 {
		t.Fatalf("mallory's overview = %+v", ov)
	}

	// The problem clears: a resolved entry follows.
	announce(command.SettingsResponse{Settings: settings, Problems: []command.Problem{unused}}.WithRev())
	awaitEvent(t, owner, "the problem's resolved event", notice(alert.EventResolved))
	owner.get(t, "/api/v1/alerts/get-active", nil).expect(t, http.StatusOK).data(t, &active)
	if len(active) != 0 {
		t.Fatalf("active after the end = %+v", active)
	}
	owner.get(t, "/api/v1/alerts/get-events", url.Values{"server_id": {sid}, "kind": {"resolved"}}).
		expect(t, http.StatusOK).data(t, &page)
	if len(page.Events) != 1 || page.Events[0].Title != down.Message {
		t.Fatalf("resolved = %+v", page)
	}
	mallory.stream.mu.Lock()
	defer mallory.stream.mu.Unlock()
	for _, ev := range mallory.stream.events {
		if ev.Type == model.NotificationAlert {
			t.Fatalf("mallory heard %s", ev.Raw)
		}
	}
}

// TestAlertRulesReachTheAgent: what the alert routes change goes to a server
// whose agent keeps the rules, without the channels; an agent without the
// feature is sent nothing.
func TestAlertRulesReachTheAgent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)
	var ch alert.Channel
	owner.post(t, "/api/v1/alerts/save-channel", map[string]any{"name": "Night pager", "url": deadHook, "enabled": true}).
		expect(t, http.StatusOK).data(t, &ch)
	save := map[string]any{"target_kind": "server", "metric": "cpu", "threshold": 77, "duration_minutes": 5,
		"channel_ids": []string{ch.ID}, "enabled": true}
	owner.post(t, "/api/v1/alerts/save-rule", save).expect(t, http.StatusOK)
	if n := len(e.agent.seen(command.TypeAlertsSync)); n != 0 {
		t.Fatalf("%d snapshots sent to an agent without the feature", n)
	}

	if _, err := e.deps.ServerRepository.SaveCapabilities(e.dbCtx(t), sid, nil, map[string]bool{command.FeatureAlertsSync: true}); err != nil {
		t.Fatal(err)
	}
	var rule alert.Rule
	save["threshold"] = 78
	owner.post(t, "/api/v1/alerts/save-rule", save).expect(t, http.StatusOK).data(t, &rule)
	last := func() (command.AlertsSyncRequest, string) {
		seen := e.agent.seen(command.TypeAlertsSync)
		if len(seen) == 0 {
			return command.AlertsSyncRequest{}, ""
		}
		raw := seen[len(seen)-1].Payload
		return decode[command.AlertsSyncRequest](raw), string(raw)
	}
	eventually(t, func() bool {
		got, _ := last()
		return slices.ContainsFunc(got.Rules, func(r command.AlertRuleCopy) bool { return r.ID == rule.ID && r.Threshold == 78 })
	})
	got, raw := last()
	if got.ServerID != sid || strings.Contains(raw, "SECRETPATH") || strings.Contains(raw, "Night pager") || strings.Contains(raw, ch.ID) {
		t.Fatalf("snapshot = %s", raw)
	}
	owner.post(t, "/api/v1/alerts/save-override", map[string]any{"rule_id": rule.ID, "server_id": sid, "disabled": true}).expect(t, http.StatusOK)
	eventually(t, func() bool {
		now, _ := last()
		return now.Revision > got.Revision && slices.ContainsFunc(now.Overrides, func(o command.AlertOverrideCopy) bool { return o.RuleID == rule.ID && o.Disabled })
	})

	// The wiring of the events: an agent that comes online is sent the rules,
	// and so is one whose report has another revision, but not one that is
	// up to date.
	sent := func() int { return len(e.agent.seen(command.TypeAlertsSync)) }
	n := sent()
	e.publishEvent(t, bus.EventMessage{ServerID: sid, Kind: bus.EventCapabilities, Payload: []byte(`{"capabilities":{},"features":{"alerts_sync":true}}`)})
	eventually(t, func() bool { return sent() == n+1 })
	now, _ := last()
	for _, held := range []int64{now.Revision, 0} {
		raw, err := json.Marshal(command.GetAppsStatusResponse{AlertsRevision: &held})
		if err != nil {
			t.Fatal(err)
		}
		e.publishEvent(t, bus.EventMessage{ServerID: sid, Kind: bus.EventAppsStatus, Payload: raw})
	}
	eventually(t, func() bool { return sent() == n+2 })
	if again, _ := last(); again.Revision != now.Revision {
		t.Fatalf("sent revision %d for the report, want %d", again.Revision, now.Revision)
	}
}
