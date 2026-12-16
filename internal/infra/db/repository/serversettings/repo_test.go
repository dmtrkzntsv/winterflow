package serversettings

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/db/dbtest"
)

var (
	org1 = dbtest.ID(1)
	srv1 = dbtest.ID(11)
)

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "mysql"); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

func TestServerSettingsPutGet(t *testing.T) {
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, org1, srv1)
	repo, err := New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx := dbtest.Ctx(t)

	if _, _, ok, err := repo.Get(ctx, srv1); ok || err != nil {
		t.Fatalf("before any put: ok %v, %v", ok, err)
	}
	first := command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}}
	if err := repo.Put(ctx, srv1, first); err != nil {
		t.Fatal(err)
	}
	second := first
	second.Settings.Exec.PerApp = 9
	before := time.Now().Add(-time.Minute)
	if err := repo.Put(ctx, srv1, second); err != nil {
		t.Fatal(err)
	}
	got, at, ok, err := repo.Get(ctx, srv1)
	if err != nil || !ok || !reflect.DeepEqual(got, second) {
		t.Fatalf("get = %+v, %v, %v; want %+v", got, ok, err, second)
	}
	if at.Before(before) || at.After(time.Now().Add(time.Minute)) {
		t.Fatalf("updated_at %s is not now", at)
	}
	if _, _, ok, err := repo.Get(ctx, dbtest.ID(99)); ok || err != nil {
		t.Fatalf("unknown server: ok %v, %v", ok, err)
	}

	// Deleting the server deletes its row.
	dbtest.Exec(t, d, `DELETE FROM servers WHERE server_id = ?`, srv1)
	if _, _, ok, err := repo.Get(ctx, srv1); ok || err != nil {
		t.Fatalf("after the server's delete: ok %v, %v", ok, err)
	}
}

// fullAnswer is an answer of an agent that knows the server sections.
func fullAnswer() command.SettingsResponse {
	backups := command.BackupSettings{RetentionDays: 30}
	monitoring := command.MonitoringSettings{Enabled: true, DiskIntervalMinutes: 15}
	ports := command.PortSettings{Low: 21000, High: 21999}
	ingress := command.IngressSettings{Enabled: true, ACMEEmail: "ops@example.com", RateLimitRPS: 2.5,
		RateLimitBurst: 10, TrustedProxies: []string{"10.0.0.0/8"}}
	return command.SettingsResponse{
		Settings: command.Settings{Exec: command.DefaultExecSettings(), Backups: &backups,
			Monitoring: &monitoring, Ports: &ports, Ingress: &ingress},
		Problems: []command.Problem{{ID: "ingress.port", Section: "ingress", Key: "enabled",
			Severity: command.SeverityError, Message: "Port 80 is taken."}},
		Bases:      map[string]string{"backups": "b1", "ingress": "i1"},
		Ingress:    &command.IngressStatus{Running: false, HTTPPort: 80, HTTPSPort: 443},
		Monitoring: &command.MonitoringStatus{Metrics: true, DiskScan: false},
	}.WithRev()
}

// The whole answer is stored and read back; the row stays flat, the
// sections at the top level and the running state beside them.
func TestRowRoundTrip(t *testing.T) {
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, org1, srv1)
	repo, err := New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx := dbtest.Ctx(t)
	want := fullAnswer()
	if err := repo.Put(ctx, srv1, want); err != nil {
		t.Fatal(err)
	}
	got, _, ok, err := repo.Get(ctx, srv1)
	if err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("get = %+v, %v, %v; want %+v", got, ok, err, want)
	}

	var raw string
	if err := d.SQL.QueryRowContext(ctx, dbtest.Rebind(d.Driver, `SELECT settings FROM server_settings WHERE server_id = ?`), srv1).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"exec", "backups", "monitoring", "ports", "ingress", "problems", "bases", "rev", "ingress_status", "monitoring_status"} {
		if _, ok := row[k]; !ok {
			t.Errorf("the row has no %s: %s", k, raw)
		}
	}
	var section map[string]any
	if err := json.Unmarshal(row["ingress"], &section); err != nil || section["acme_email"] != "ops@example.com" {
		t.Fatalf("ingress in the row is not the section: %s", row["ingress"])
	}
	if running, ok := IngressRunning(raw); !ok || running {
		t.Fatalf("IngressRunning = %v, %v", running, ok)
	}
}

// A row written before the server sections (or by an older replica) reads
// with those sections and the running state absent, never as zeros.
func TestOldRowReads(t *testing.T) {
	d := dbtest.Open(t)
	dbtest.SeedServer(t, d, org1, srv1)
	repo, err := New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx := dbtest.Ctx(t)
	if err := repo.Put(ctx, srv1, command.SettingsResponse{}); err != nil {
		t.Fatal(err)
	}
	old := `{"exec":{"timeout_seconds":600,"output_bytes":1048576,"per_app":3,"per_server":20}}`
	dbtest.Exec(t, d, `UPDATE server_settings SET settings = ? WHERE server_id = ?`, old, srv1)

	got, _, ok, err := repo.Get(ctx, srv1)
	want := command.SettingsResponse{Settings: command.Settings{Exec: command.ExecSettings{
		TimeoutSeconds: 600, OutputBytes: 1 << 20, PerApp: 3, PerServer: 20}}}
	if err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("get = %+v, %v, %v; want %+v", got, ok, err, want)
	}
	if _, ok := IngressRunning(old); ok {
		t.Fatal("an old row reports an ingress state")
	}
}
