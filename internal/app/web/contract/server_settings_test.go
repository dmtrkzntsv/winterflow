package contract_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"winterflow/internal/app/web/handler/server"
	"winterflow/internal/domain/command"
	appuc "winterflow/internal/domain/usecase/app"
)

// seedServerSettings records that serverID's agent knows the server
// settings sections too.
func (e *env) seedServerSettings(t *testing.T, serverID string) {
	t.Helper()
	if _, err := e.deps.ServerRepository.SaveCapabilities(e.dbCtx(t), serverID, nil, map[string]bool{
		command.FeatureExec: true, command.FeatureSettings: true, command.FeatureSettingsServer: true, "ingress": false,
	}); err != nil {
		t.Fatal(err)
	}
}

// Valid server sections, as a save sends them.
var (
	backupsBody    = map[string]any{"retention_days": 30}
	monitoringBody = map[string]any{"enabled": true, "disk_interval_minutes": 15}
	portsBody      = map[string]any{"low": 21000, "high": 21999}
	ingressBody    = map[string]any{"enabled": true, "acme_email": "ops@example.com", "rate_limit_rps": 2.5,
		"rate_limit_burst": 10, "trusted_proxies": []string{"10.0.0.0/8"}}
)

func TestServerSettingsSections(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)

	read := func() (server.GetSettingsResponse, map[string]json.RawMessage) {
		t.Helper()
		var out server.GetSettingsResponse
		var raw map[string]json.RawMessage
		r := owner.get(t, "/api/v1/server/get-settings", sq(sid)).expect(t, http.StatusOK)
		r.data(t, &out)
		r.data(t, &raw)
		return out, raw
	}
	save := func(section string, body any) command.SettingsResponse {
		t.Helper()
		var res command.SettingsResponse
		owner.succeed(t, post("/api/v1/server/update-settings", map[string]any{"server_id": sid, section: body,
			"bases": map[string]string{section: "base-" + section}}), &res)
		return res
	}

	t.Run("an agent without settings_server is told to update", func(t *testing.T) {
		e.seedFeatures(t, sid)
		r := owner.post(t, "/api/v1/server/update-settings", map[string]any{"server_id": sid, "backups": backupsBody}).
			expect(t, http.StatusBadRequest)
		if !strings.Contains(string(r.Body), "update the server's agent") {
			t.Fatalf("body = %s", r.Body)
		}
		if n := len(e.agent.seen(command.TypeSettingsSave)); n != 0 {
			t.Fatalf("%d saves reached the agent", n)
		}
	})
	e.seedServerSettings(t, sid)

	t.Run("before any report: no server section, no state", func(t *testing.T) {
		got, raw := read()
		if got.Settings.Backups != nil || got.Settings.Ingress != nil || got.Ingress != nil || got.Monitoring != nil {
			t.Fatalf("settings = %+v", got)
		}
		if string(raw["problems"]) != "[]" || string(raw["bases"]) != "{}" || string(raw["ingress"]) != "null" {
			t.Fatalf("raw = %v", raw)
		}
		var sections map[string]json.RawMessage
		if err := json.Unmarshal(raw["settings"], &sections); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"backups", "monitoring", "ports", "ingress"} {
			if _, ok := sections[k]; ok {
				t.Fatalf("unreported %s present: %s", k, raw["settings"])
			}
		}
	})

	t.Run("backups", func(t *testing.T) {
		res := save("backups", backupsBody)
		if res.Rev == "" || res.Settings.Backups == nil || res.Settings.Backups.RetentionDays != 30 {
			t.Fatalf("result = %+v", res)
		}
		in := decode[command.SettingsSaveRequest](e.agent.seen(command.TypeSettingsSave)[0].Payload)
		if in.Bases["backups"] != "base-backups" || in.Backups.RetentionDays != 30 {
			t.Fatalf("the agent got %+v", in)
		}
		got, _ := read()
		if got.Settings.Backups == nil || *got.Settings.Backups != (command.BackupSettings{RetentionDays: 30}) ||
			got.Bases["backups"] != "base-backups" || got.UpdatedAt == nil {
			t.Fatalf("copy = %+v", got)
		}
	})
	t.Run("monitoring", func(t *testing.T) {
		save("monitoring", monitoringBody)
		got, _ := read()
		want := command.MonitoringSettings{Enabled: true, DiskIntervalMinutes: 15}
		if got.Settings.Monitoring == nil || *got.Settings.Monitoring != want ||
			got.Monitoring == nil || !got.Monitoring.Metrics || !got.Monitoring.DiskScan {
			t.Fatalf("copy = %+v", got)
		}
	})
	t.Run("ports", func(t *testing.T) {
		save("ports", portsBody)
		got, _ := read()
		if got.Settings.Ports == nil || *got.Settings.Ports != (command.PortSettings{Low: 21000, High: 21999}) {
			t.Fatalf("copy = %+v", got)
		}
	})
	t.Run("ingress, and the ingress feature follows what runs", func(t *testing.T) {
		save("ingress", ingressBody)
		got, _ := read()
		want := command.IngressSettings{Enabled: true, ACMEEmail: "ops@example.com", RateLimitRPS: 2.5,
			RateLimitBurst: 10, TrustedProxies: []string{"10.0.0.0/8"}}
		if got.Settings.Ingress == nil || !reflect.DeepEqual(*got.Settings.Ingress, want) ||
			got.Ingress == nil || !got.Ingress.Running || len(got.Problems) != 1 || got.Problems[0].ID != "ingress.port" {
			t.Fatalf("copy = %+v", got)
		}
		if !ingressFeature(t, owner, sid) {
			t.Fatal("get-servers: ingress off while it runs")
		}
		off := map[string]any{"enabled": false, "acme_email": "", "rate_limit_rps": 50, "rate_limit_burst": 100, "trusted_proxies": []string{}}
		save("ingress", off)
		if ingressFeature(t, owner, sid) {
			t.Fatal("get-servers: ingress on after it stopped")
		}
	})

	t.Run("an answer without rev fails and is not stored", func(t *testing.T) {
		before, _ := read()
		e.agent.on(command.TypeSettingsSave, func(json.RawMessage) reply {
			return reply{Payload: command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}}}
		})
		owner.failWith(t, post("/api/v1/server/update-settings", map[string]any{"server_id": sid, "backups": backupsBody}),
			appuc.ErrAgentTooOld.Error())
		if after, _ := read(); !reflect.DeepEqual(after, before) {
			t.Fatalf("the copy changed: %+v, was %+v", after, before)
		}
		// exec alone still succeeds with that answer, and it is stored.
		owner.succeed(t, post("/api/v1/server/update-settings", map[string]any{"server_id": sid, "exec": execLimits}), nil)
		if after, _ := read(); after.Settings.Backups != nil || after.Settings.Exec != command.DefaultExecSettings() {
			t.Fatalf("the exec answer was not stored: %+v", after)
		}
	})
}

// ingressFeature is get-servers' features.ingress of serverID.
func ingressFeature(t *testing.T, c *client, serverID string) bool {
	t.Helper()
	var out server.GetServersResponse
	c.get(t, "/api/v1/server/get-servers", nil).expect(t, http.StatusOK).data(t, &out)
	for _, s := range out.Servers {
		if s.ID == serverID {
			return s.Features["ingress"]
		}
	}
	t.Fatalf("server %s not listed", serverID)
	return false
}

// A body the agent would refuse is a 400 before anything is sent, also
// with a valid section beside the bad one.
func TestServerSettingsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner := e.claim(t)
	sid := owner.serverID(t)
	e.seedServerSettings(t, sid)

	with := func(kv ...any) map[string]any {
		m := map[string]any{"server_id": sid}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	without := func(section map[string]any, key string) map[string]any {
		out := map[string]any{}
		for k, v := range section {
			if k != key {
				out[k] = v
			}
		}
		return out
	}
	set := func(section map[string]any, key string, v any) map[string]any {
		out := without(section, key)
		out[key] = v
		return out
	}
	cases := map[string]any{
		"empty":                   with(),
		"unknown section":         with("nope", map[string]any{}),
		"unknown key":             with("backups", set(backupsBody, "x", 1)),
		"missing key":             with("ingress", without(ingressBody, "enabled")),
		"null key":                with("monitoring", set(monitoringBody, "enabled", nil)),
		"null section":            with("ports", nil),
		"retention out of range":  with("backups", set(backupsBody, "retention_days", -1)),
		"ports reversed":          with("ports", set(portsBody, "low", 30000)),
		"interval out of range":   with("monitoring", set(monitoringBody, "disk_interval_minutes", 2)),
		"email with braces":       with("ingress", set(ingressBody, "acme_email", "{env.HOME}@example.com")),
		"bad proxy":               with("ingress", set(ingressBody, "trusted_proxies", []string{"nope"})),
		"exec out of range":       with("exec", set(execLimits, "per_app", 0)),
		"wrong type":              with("ports", set(portsBody, "low", "1")),
		"trailing data":           `{"server_id":"` + sid + `","backups":{"retention_days":30}} {}`,
		"not an object":           `[]`,
		"missing key beside good": with("backups", backupsBody, "ingress", without(ingressBody, "trusted_proxies")),
		"unknown key beside good": with("ports", portsBody, "monitoring", set(monitoringBody, "extra", true)),
		"out of range beside good": with("monitoring", monitoringBody,
			"ingress", set(ingressBody, "rate_limit_burst", 0)),
		"bad section beside exec": with("exec", execLimits, "backups", set(backupsBody, "retention_days", 99999)),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			owner.do(t, call{Method: http.MethodPost, Path: "/api/v1/server/update-settings", Body: body, Invalid: true}).
				expect(t, http.StatusBadRequest)
		})
	}
	if n := len(e.agent.seen(command.TypeSettingsSave)); n != 0 {
		t.Fatalf("%d refused saves reached the agent", n)
	}

	t.Run("another org's server is 403", func(t *testing.T) {
		foreign := e.foreignServer(t)
		owner.post(t, "/api/v1/server/update-settings", map[string]any{"server_id": foreign, "backups": backupsBody}).
			expect(t, http.StatusForbidden)
		owner.get(t, "/api/v1/server/get-settings", sq(foreign)).expect(t, http.StatusForbidden)
		if n := len(e.agent.seen(command.TypeSettingsSave)); n != 0 {
			t.Fatalf("%d saves reached the agent", n)
		}
	})
}

// The generated request schema requires every key of a server section,
// refuses null in each and refuses unknown keys.
func TestServerSettingsSchemaRequiresEveryKey(t *testing.T) {
	loadSpec(t)
	sections := map[string]map[string]any{
		"BackupSettingsInput":     backupsBody,
		"MonitoringSettingsInput": monitoringBody,
		"PortSettingsInput":       portsBody,
		"IngressSettingsInput":    ingressBody,
	}
	for component, body := range sections {
		full, _ := json.Marshal(body)
		if err := checkSchema(component, full); err != nil {
			t.Fatalf("a whole section: %v", err)
		}
		for key := range body {
			part := map[string]any{}
			for k, v := range body {
				if k != key {
					part[k] = v
				}
			}
			raw, _ := json.Marshal(part)
			if checkSchema(component, raw) == nil {
				t.Errorf("%s accepts a body without %s", component, key)
			}
			part[key] = nil
			raw, _ = json.Marshal(part)
			if checkSchema(component, raw) == nil {
				t.Errorf("%s accepts %s: null", component, key)
			}
		}
		extra := map[string]any{"unknown": 1}
		for k, v := range body {
			extra[k] = v
		}
		raw, _ := json.Marshal(extra)
		if checkSchema(component, raw) == nil {
			t.Errorf("%s accepts an unknown key", component)
		}
	}
	// The request names them.
	op := specDoc.Paths.Find("/api/v1/server/update-settings").Post
	props := op.RequestBody.Value.Content.Get("application/json").Schema.Value.Properties
	for name, component := range map[string]string{"backups": "BackupSettingsInput", "monitoring": "MonitoringSettingsInput",
		"ports": "PortSettingsInput", "ingress": "IngressSettingsInput"} {
		if p := props[name]; p == nil || p.Ref != "#/components/schemas/"+component {
			t.Errorf("update-settings %s = %+v, want $ref %s", name, p, component)
		}
	}
}
