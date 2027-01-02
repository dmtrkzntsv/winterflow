package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/dto"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/backend"
	"winterflow/internal/infra/db/dbtest"
	apprepo "winterflow/internal/infra/db/repository/app"
	"winterflow/internal/infra/db/repository/cloudflare"
	"winterflow/internal/infra/db/repository/serversettings"
	"winterflow/internal/infra/db/types"
)

var (
	org1, org2       = dbtest.ID(1), dbtest.ID(2)
	srv1, srv2       = dbtest.ID(11), dbtest.ID(12)
	alice, bob, eve  = dbtest.ID(21), dbtest.ID(22), dbtest.ID(23)
	pendingSrv, cert = dbtest.ID(31), dbtest.ID(32)
)

func newRepo(t *testing.T) (*Repo, *db.DB) {
	t.Helper()
	d := dbtest.Open(t)
	r, err := New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	return r, d
}

func mustServers(t *testing.T, r *Repo, userID string) []model.Server {
	t.Helper()
	got, err := r.GetServers(dbtest.Ctx(t), userID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func mustPending(t *testing.T, r *Repo) (string, bool) {
	t.Helper()
	code, ok, err := r.PendingRegistrationCode(dbtest.Ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	return code, ok
}

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "mysql", dbtest.Log); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

func TestGetServerUserIDsReturnsOrgMembers(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.SeedMember(t, d, alice, org1)
	dbtest.SeedMember(t, d, bob, org1)
	dbtest.SeedMember(t, d, eve, org2)

	got, err := repo.GetServerUserIDs(dbtest.Ctx(t), srv1)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if len(got) != 2 || got[0] != alice || got[1] != bob {
		t.Fatalf("want [alice bob], got %v", got)
	}
}

func TestGetOrgUserIDsReturnsOrgMembers(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.SeedMember(t, d, alice, org1)
	dbtest.SeedMember(t, d, bob, org1)
	dbtest.SeedMember(t, d, eve, org2)

	got, err := repo.GetOrgUserIDs(dbtest.Ctx(t), org1)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if len(got) != 2 || got[0] != alice || got[1] != bob {
		t.Fatalf("want [alice bob], got %v", got)
	}
	if got, err := repo.GetOrgUserIDs(dbtest.Ctx(t), dbtest.ID(99)); err != nil || len(got) != 0 {
		t.Fatalf("unknown org: want empty, got %v, %v", got, err)
	}
}

func TestGetServerUserIDsUnknownServerIsEmpty(t *testing.T) {
	repo, _ := newRepo(t)
	got, err := repo.GetServerUserIDs(dbtest.Ctx(t), srv1)
	if err != nil || len(got) != 0 {
		t.Fatalf("want empty, got %v, %v", got, err)
	}
}

func TestGetServersIncludesCapabilitiesAndFeatures(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.SeedMember(t, d, alice, org1)
	if _, err := repo.SaveCapabilities(ctx, srv1,
		map[string]string{"server_ip": "203.0.113.7", "system_cpu_cores": "8"}, map[string]bool{"ingress": true}); err != nil {
		t.Fatal(err)
	}
	// Upsert: a second report replaces values.
	if _, err := repo.SaveCapabilities(ctx, srv1, map[string]string{"system_cpu_cores": "4"}, map[string]bool{"ingress": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveCapabilities(ctx, srv2, map[string]string{"server_ip": "198.51.100.1"}, nil); err != nil {
		t.Fatal(err)
	}

	servers, err := repo.GetServers(ctx, alice)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 1 || servers[0].ID != srv1 || servers[0].OrganizationID != org1 || servers[0].LastSeenAt != nil {
		t.Fatalf("servers = %+v", servers)
	}
	caps := servers[0].Capabilities
	if len(caps) != 2 || caps[0].Name != "server_ip" || caps[0].Value != "203.0.113.7" || caps[1].Name != "system_cpu_cores" || caps[1].Value != "4" {
		t.Fatalf("capabilities = %+v", caps)
	}
	if enabled, ok := servers[0].Features["ingress"]; !ok || enabled {
		t.Fatalf("features = %v", servers[0].Features)
	}
	// The JSON the handler sends must expose name/value in lower case.
	raw, err := json.Marshal(servers[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"name":"server_ip"`) || !strings.Contains(string(raw), `"value":"203.0.113.7"`) {
		t.Fatalf("serialized server = %s", raw)
	}
}

// For an agent that knows the server settings, the ingress feature is
// whether its ingress runs, from the stored settings; without the feature
// or a stored state it is what the agent registered with.
func TestIngressFeatureFollowsSettings(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.SeedMember(t, d, alice, org1)
	settings, err := serversettings.New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	put := func(serverID string, running bool) {
		t.Helper()
		if err := settings.Put(ctx, serverID, command.SettingsResponse{
			Settings: command.Settings{Exec: command.DefaultExecSettings()},
			Ingress:  &command.IngressStatus{Running: running, HTTPPort: 80, HTTPSPort: 443},
		}); err != nil {
			t.Fatal(err)
		}
	}
	ingress := func() (bool, bool) {
		t.Helper()
		servers := mustServers(t, repo, alice)
		if len(servers) != 2 {
			t.Fatalf("servers = %+v", servers)
		}
		for _, s := range servers {
			if s.ID == srv1 {
				v, ok := s.Features["ingress"]
				return v, ok
			}
		}
		t.Fatalf("servers = %+v", servers)
		return false, false
	}
	// Another server of the org has settings_server, so the settings are
	// read; another org's server is not listed.
	srv3 := dbtest.ID(13)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', ?)`,
		srv3, org1, types.NewDateTime())
	for _, s := range []string{srv2, srv3} {
		if _, err := repo.SaveCapabilities(ctx, s, nil, map[string]bool{command.FeatureSettingsServer: true}); err != nil {
			t.Fatal(err)
		}
		put(s, true)
	}

	// No settings_server: the registration's value, whatever the row says.
	if _, err := repo.SaveCapabilities(ctx, srv1, nil, map[string]bool{"ingress": true}); err != nil {
		t.Fatal(err)
	}
	put(srv1, false)
	if v, ok := ingress(); !ok || !v {
		t.Fatalf("without settings_server: ingress %v, %v", v, ok)
	}

	// settings_server but no row: the registration's value.
	dbtest.Exec(t, d, `DELETE FROM server_settings WHERE server_id = ?`, srv1)
	if _, err := repo.SaveCapabilities(ctx, srv1, nil, map[string]bool{"ingress": false, command.FeatureSettingsServer: true}); err != nil {
		t.Fatal(err)
	}
	if v, ok := ingress(); !ok || v {
		t.Fatalf("without a row: ingress %v, %v", v, ok)
	}

	// With a row: what runs, as it changes.
	put(srv1, true)
	if v, ok := ingress(); !ok || !v {
		t.Fatalf("running: ingress %v, %v", v, ok)
	}
	put(srv1, false)
	if v, ok := ingress(); !ok || v {
		t.Fatalf("stopped: ingress %v, %v", v, ok)
	}
}

// The settings list holds the rows of the user's organizations only.
func TestSettingsListStaysInTheOrganization(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.SeedMember(t, d, alice, org1)
	dbtest.SeedMember(t, d, eve, org2)
	settings, err := serversettings.New(d.Tx, d.Driver)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{srv1, srv2} {
		if err := settings.Put(ctx, s, command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}}); err != nil {
			t.Fatal(err)
		}
	}
	for user, want := range map[string]string{alice: srv1, eve: srv2} {
		rows, err := repo.q.ListServerSettingsByUser(ctx, d.Tx.Querier(ctx), user)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ServerID != want {
			t.Fatalf("user %s reads %+v, want only %s", user, rows, want)
		}
	}
	rows, err := repo.q.ListServerSettingsByUser(ctx, d.Tx.Querier(ctx), dbtest.ID(29))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("a user of no organization reads %+v", rows)
	}
}

// A capabilities report is the agent's whole feature list: a feature it no
// longer reports reads disabled, one it still reports stays enabled.
func TestSaveCapabilitiesClearsMissingFeatures(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	has := func(name string) bool {
		t.Helper()
		ok, err := repo.ServerHasFeature(ctx, srv1, name)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if has("exec") {
		t.Fatal("a feature never reported reads enabled")
	}
	if _, err := repo.SaveCapabilities(ctx, srv1, nil, map[string]bool{"exec": true, "settings": true}); err != nil {
		t.Fatal(err)
	}
	if !has("exec") || !has("settings") {
		t.Fatal("reported features read disabled")
	}
	if _, err := repo.SaveCapabilities(ctx, srv1, nil, map[string]bool{"settings": true}); err != nil {
		t.Fatal(err)
	}
	if has("exec") || !has("settings") {
		t.Fatalf("after a report without exec: exec %v, settings %v", has("exec"), has("settings"))
	}
	if _, err := repo.SaveCapabilities(ctx, srv1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if has("settings") {
		t.Fatal("a report of no features left settings enabled")
	}
}

// A server with no capabilities or features reports nil for both, so the
// JSON omits them (omitempty), as before.
func TestGetServersWithoutCapabilitiesOmitsThem(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedMember(t, d, alice, org1)
	servers, err := repo.GetServers(dbtest.Ctx(t), alice)
	if err != nil || len(servers) != 1 {
		t.Fatalf("servers = %+v, %v", servers, err)
	}
	if servers[0].Capabilities != nil || servers[0].Features != nil {
		t.Fatalf("want nil capabilities/features, got %+v", servers[0])
	}
	if servers := mustServers(t, repo, eve); len(servers) != 0 {
		t.Fatalf("non-member sees %+v", servers)
	}
}

func TestOwnershipAndPresence(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	if has, err := repo.HasAnyServer(ctx); err != nil || has {
		t.Fatalf("HasAnyServer on empty = %v, %v", has, err)
	}
	if _, ok, err := repo.FirstServerID(ctx); ok || err != nil {
		t.Fatalf("FirstServerID on empty = %v, %v", ok, err)
	}
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedMember(t, d, alice, org1)
	dbtest.SeedOrg(t, d, org2)
	dbtest.SeedMember(t, d, eve, org2)

	if has, err := repo.HasAnyServer(ctx); !has || err != nil {
		t.Fatalf("HasAnyServer = %v, %v with a server", has, err)
	}
	if id, ok, err := repo.FirstServerID(ctx); id != srv1 || !ok || err != nil {
		t.Fatalf("FirstServerID = %q, %v, %v", id, ok, err)
	}
	for _, c := range []struct {
		user, server string
		want         bool
	}{{alice, srv1, true}, {eve, srv1, false}, {alice, srv2, false}} {
		if got, err := repo.UserOwnsServer(ctx, c.user, c.server); got != c.want || err != nil {
			t.Errorf("UserOwnsServer(%s, %s) = %v, %v", c.user, c.server, got, err)
		}
	}
	for _, c := range []struct {
		server, org string
		want        bool
	}{{srv1, org1, true}, {srv1, org2, false}, {srv2, org1, false}} {
		if got, err := repo.ServerInOrg(ctx, c.server, c.org); got != c.want || err != nil {
			t.Errorf("ServerInOrg(%s, %s) = %v, %v", c.server, c.org, got, err)
		}
	}
}

func TestTouchLastSeenAndGetCapability(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedMember(t, d, alice, org1)
	if err := repo.TouchLastSeen(ctx, srv1); err != nil {
		t.Fatal(err)
	}
	if err := repo.TouchLastSeen(ctx, srv2); err != nil {
		t.Fatalf("unknown server: %v", err)
	}
	servers := mustServers(t, repo, alice)
	if len(servers) != 1 || servers[0].LastSeenAt == nil || time.Since(*servers[0].LastSeenAt) > time.Minute || servers[0].LastSeenAt.Location() != time.UTC {
		t.Fatalf("last_seen = %v", servers[0].LastSeenAt)
	}
	if _, ok, err := repo.GetCapability(ctx, srv1, "public_key"); ok || err != nil {
		t.Fatalf("missing capability = %v, %v", ok, err)
	}
	if _, err := repo.SaveCapabilities(ctx, srv1, map[string]string{"public_key": "BASE64"}, nil); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := repo.GetCapability(ctx, srv1, "public_key"); v != "BASE64" || !ok || err != nil {
		t.Fatalf("GetCapability = %q, %v, %v", v, ok, err)
	}
}

func register(t *testing.T, repo *Repo, code string, expires time.Time) {
	t.Helper()
	if err := repo.RegisterServer(dbtest.Ctx(t), dto.ServerRegistrationDTO{
		ServerID: pendingSrv, CertificateID: cert, Hostname: "box", Code: code,
		ExpiresAt: expires, Certificate: []byte("PEM"), CertificateExpiresAt: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterAndClaimServer(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedOrg(t, d, org1)
	dbtest.SeedMember(t, d, alice, org1)

	if _, ok, err := repo.PendingRegistrationCode(ctx); ok || err != nil {
		t.Fatalf("pending on empty = %v, %v", ok, err)
	}
	register(t, repo, "111111", time.Now().Add(time.Hour))
	// Registering the same server again replaces its registration.
	register(t, repo, "222222", time.Now().Add(time.Hour))
	if code, ok, err := repo.PendingRegistrationCode(ctx); code != "222222" || !ok || err != nil {
		t.Fatalf("pending = %q, %v, %v", code, ok, err)
	}
	if got := dbtest.QueryString(t, d, `SELECT certificate FROM server_registrations`); got != base64.StdEncoding.EncodeToString([]byte("PEM")) {
		t.Fatalf("stored certificate = %q", got)
	}

	if _, err := repo.ClaimServer(ctx, dto.ClaimServerDTO{Code: "111111", OrganizationID: org1}); !errors.Is(err, model.ErrInvalidRegistrationCode) {
		t.Fatalf("replaced code: err = %v", err)
	}
	srv, err := repo.ClaimServer(ctx, dto.ClaimServerDTO{Code: "222222", OrganizationID: org1})
	if err != nil {
		t.Fatal(err)
	}
	if srv.ID != pendingSrv || srv.OrganizationID != org1 || srv.Name != "box" || srv.CreatedAt.IsZero() || srv.Capabilities != nil {
		t.Fatalf("claimed = %+v", srv)
	}
	if owns, err := repo.UserOwnsServer(ctx, alice, pendingSrv); !owns || err != nil {
		t.Fatalf("claimed server not owned by the org: %v, %v", owns, err)
	}
	if got := dbtest.QueryString(t, d, `SELECT certificate FROM server_certificates WHERE certificate_id = ?`, cert); got != base64.StdEncoding.EncodeToString([]byte("PEM")) {
		t.Fatalf("certificate = %q", got)
	}
	if _, ok := mustPending(t, repo); ok {
		t.Fatal("registration survived the claim")
	}
}

func TestClaimServerRejectsExpiredCode(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedOrg(t, d, org1)
	register(t, repo, "333333", time.Now().Add(-time.Minute))
	if _, err := repo.ClaimServer(dbtest.Ctx(t), dto.ClaimServerDTO{Code: "333333", OrganizationID: org1}); !errors.Is(err, model.ErrRegistrationCodeExpired) {
		t.Fatalf("err = %v, want ErrRegistrationCodeExpired", err)
	}
}

// A claim that fails half-way (the certificate id is already taken, after
// the server row went in) rolls back: no server, registration kept.
func TestClaimServerIsAtomic(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.Exec(t, d, `INSERT INTO server_certificates (certificate_id, server_id, certificate, expires_at, created_at)
		VALUES (?, ?, 'x', '2030-01-01 00:00:00', '2026-01-01 00:00:00')`, cert, srv1)
	register(t, repo, "444444", time.Now().Add(time.Hour))
	if _, err := repo.ClaimServer(ctx, dto.ClaimServerDTO{Code: "444444", OrganizationID: org1}); err == nil {
		t.Fatal("claim with a taken certificate id succeeded")
	}
	if n := dbtest.QueryString(t, d, `SELECT CAST(count(*) AS TEXT) FROM servers WHERE server_id = ?`, pendingSrv); n != "0" {
		t.Fatal("the server row survived the failed claim")
	}
	if code, ok := mustPending(t, repo); code != "444444" || !ok {
		t.Fatal("failed claim consumed the registration")
	}
}

func TestClearPendingRegistrations(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	register(t, repo, "555555", time.Now().Add(time.Hour))
	if err := repo.ClearPendingRegistrations(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := mustPending(t, repo); ok {
		t.Fatal("registration survived ClearPendingRegistrations")
	}
}

// Replacing a registration is atomic: when the new insert is rejected (its
// code belongs to another server's registration) the delete of the server's
// previous registration rolls back with it.
func TestRegisterServerIsAtomic(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	register(t, repo, "666666", time.Now().Add(time.Hour))
	other := dto.ServerRegistrationDTO{
		ServerID: dbtest.ID(41), CertificateID: dbtest.ID(42), Hostname: "other", Code: "777777",
		ExpiresAt: time.Now().Add(time.Hour), Certificate: []byte("PEM"), CertificateExpiresAt: time.Now().Add(24 * time.Hour),
	}
	if err := repo.RegisterServer(ctx, other); err != nil {
		t.Fatal(err)
	}

	clash := other
	clash.ServerID = pendingSrv // replaces 666666 ...
	if err := repo.RegisterServer(ctx, clash); err == nil {
		t.Fatal("registration with another server's code succeeded") // ... but 777777 is taken
	}
	if got := dbtest.QueryString(t, d, `SELECT code FROM server_registrations WHERE server_id = ?`, pendingSrv); got != "666666" {
		t.Fatalf("previous registration lost after the failed replace, code = %q", got)
	}
}

func TestServerHub(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.Exec(t, d, `UPDATE servers SET hub_id = ? WHERE server_id = ?`, "hub-01.winterflow.dev", srv1)

	if got, err := repo.ServerHub(ctx, srv1); err != nil || got != "hub-01.winterflow.dev" {
		t.Fatalf("assigned: %q, %v", got, err)
	}
	if got, err := repo.ServerHub(ctx, srv2); err != nil || got != "" {
		t.Fatalf("no hub: want empty, got %q, %v", got, err)
	}
	if _, err := repo.ServerHub(ctx, dbtest.ID(99)); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown server: want ErrNotFound, got %v", err)
	}
}

func TestSetServerHubIsConditional(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.Exec(t, d, `UPDATE servers SET hub_id = ? WHERE server_id = ?`, "hub-01", srv1)

	if got, err := repo.SetServerHub(ctx, srv1, "hub-01", "hub-02"); err != nil || got != "hub-02" {
		t.Fatalf("move: %q, %v", got, err)
	}
	// A second mover that read hub-01 loses and learns where it went.
	if got, err := repo.SetServerHub(ctx, srv1, "hub-01", "hub-03"); err != nil || got != "hub-02" {
		t.Fatalf("lost race: %q, %v", got, err)
	}
	if got, _ := repo.ServerHub(ctx, srv1); got != "hub-02" {
		t.Fatalf("stored hub = %q", got)
	}
	// A server without a hub moves from "".
	if got, err := repo.SetServerHub(ctx, srv2, "", "hub-02"); err != nil || got != "hub-02" {
		t.Fatalf("from none: %q, %v", got, err)
	}
	if _, err := repo.SetServerHub(ctx, dbtest.ID(99), "", "hub-02"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown server: want ErrNotFound, got %v", err)
	}
}

func TestCountServersByHub(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	if got, err := repo.CountServersByHub(ctx); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v, %v", got, err)
	}
	for i, hub := range []string{"hub-01", "hub-01", "hub-02", ""} {
		id := dbtest.ID(40 + i)
		dbtest.SeedServer(t, d, dbtest.ID(50+i), id)
		if hub != "" {
			dbtest.Exec(t, d, `UPDATE servers SET hub_id = ? WHERE server_id = ?`, hub, id)
		}
	}
	got, err := repo.CountServersByHub(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["hub-01"] != 2 || got["hub-02"] != 1 {
		t.Fatalf("counts = %v", got)
	}
}

func countRows(t *testing.T, d *db.DB, table, serverID string) string {
	t.Helper()
	return dbtest.QueryString(t, d, `SELECT count(*) FROM `+table+` WHERE server_id = ?`, serverID)
}

func TestDeleteServerCascades(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	app1, app2 := dbtest.ID(41), dbtest.ID(42)
	dbtest.SeedApp(t, d, app1, srv1, "one")
	dbtest.SeedApp(t, d, app2, srv2, "two")
	for _, s := range []string{srv1, srv2} {
		if _, err := repo.SaveCapabilities(ctx, s, map[string]string{"k": "v"}, map[string]bool{"f": true}); err != nil {
			t.Fatal(err)
		}
	}
	dbtest.Exec(t, d, `INSERT INTO app_domains (domain, app_id, server_id, kind, ssl, upstream_port, target, code, updated_at)
		VALUES ('a.example.com', ?, ?, 'ingress', false, 0, '', 0, '2026-01-01 00:00:00')`, app1, srv1)
	dbtest.Exec(t, d, `INSERT INTO agent_enrollments (enrollment_id, poll_secret_hash, csr, hostname, codes_issued, state, server_id)
		VALUES (?, 'h', 'c', 'box', 1, 'claimed', ?)`, dbtest.ID(51), srv1)

	if err := repo.DeleteServer(ctx, srv1); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"servers", "server_capabilities", "server_features", "apps", "app_domains", "agent_enrollments"} {
		if got := countRows(t, d, table, srv1); got != "0" {
			t.Errorf("%s still has %s rows of the deleted server", table, got)
		}
	}
	// The other server is untouched.
	for _, table := range []string{"servers", "server_capabilities", "apps"} {
		if got := countRows(t, d, table, srv2); got == "0" {
			t.Errorf("%s lost the other server's rows", table)
		}
	}
	// Unknown id is a no-op.
	if err := repo.DeleteServer(ctx, dbtest.ID(99)); err != nil {
		t.Fatal(err)
	}
}

// A server deleted while a capabilities report holds its feature rows
// waits for the report; neither deadlocks against the other. Postgres only.
func TestSaveCapabilitiesDuringServerDelete(t *testing.T) {
	repo, d := newRepo(t)
	if d.Driver != backend.Postgres {
		t.Skip("needs concurrent transactions (Postgres)")
	}
	dbtest.SeedServer(t, d, org1, srv1)
	if _, err := repo.SaveCapabilities(dbtest.Ctx(t), srv1, map[string]string{"k": "v"}, map[string]bool{"f": true}); err != nil {
		t.Fatal(err)
	}
	locked, release := make(chan struct{}), make(chan struct{})
	repo.afterDisable = func() {
		close(locked)
		<-release
	}
	saved := make(chan error, 1)
	go func() {
		_, err := repo.SaveCapabilities(context.Background(), srv1, map[string]string{"k": "w"}, map[string]bool{"f": true})
		saved <- err
	}()
	<-locked
	repo.afterDisable = nil
	deleted := make(chan error, 1)
	go func() { deleted <- repo.DeleteServer(context.Background(), srv1) }()
	select {
	case err := <-deleted:
		close(release)
		t.Fatalf("the delete did not wait for the report (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-saved; err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete: %v", err)
	}
	for _, table := range []string{"servers", "server_capabilities", "server_features"} {
		if got := countRows(t, d, table, srv1); got != "0" {
			t.Errorf("%s still has %s rows of the deleted server", table, got)
		}
	}
}

// A report for a server that is gone writes nothing and fails, as it did
// when the foreign keys refused it.
func TestSaveCapabilitiesUnknownServer(t *testing.T) {
	repo, d := newRepo(t)
	_, err := repo.SaveCapabilities(dbtest.Ctx(t), srv1, map[string]string{"k": "v"}, map[string]bool{"f": true})
	if !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	for _, table := range []string{"server_capabilities", "server_features"} {
		if got := countRows(t, d, table, srv1); got != "0" {
			t.Errorf("%s has %s rows", table, got)
		}
	}
}

func TestActiveServerCertificate(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedOrg(t, d, org1)
	dbtest.SeedMember(t, d, alice, org1)
	register(t, repo, "111111", time.Now().Add(time.Hour))

	if _, err := repo.ActiveServerCertificate(ctx, pendingSrv); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unclaimed: err = %v", err)
	}
	if _, err := repo.ClaimServer(ctx, dto.ClaimServerDTO{Code: "111111", OrganizationID: org1}); err != nil {
		t.Fatal(err)
	}
	got, err := repo.ActiveServerCertificate(ctx, pendingSrv)
	if err != nil || got != base64.StdEncoding.EncodeToString([]byte("PEM")) {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestDeleteServerMarksClaims(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	for _, s := range [][2]string{{org1, srv1}, {org2, srv2}} {
		dbtest.Exec(t, d, `INSERT INTO cloudflare_tunnels (server_id, org_id, tunnel_id) VALUES (?, ?, 't')`, s[1], s[0])
		dbtest.Exec(t, d, `INSERT INTO cloudflare_hostnames (org_id, hostname, server_id, app_id, claimed_at, updated_at)
			VALUES (?, 'a.example.com', ?, 'x', '2026-12-23 00:00:00', '2026-12-23 00:00:00')`, s[0], s[1])
	}
	if err := repo.DeleteServer(ctx, srv1); err != nil {
		t.Fatal(err)
	}
	// The rows outlive the server: the worker still has to clean up.
	for serverID, want := range map[string]string{srv1: "1 1 t", srv2: "0 0 t"} {
		got := dbtest.QueryString(t, d, `SELECT CAST((SELECT count(*) FROM cloudflare_hostnames AS h WHERE h.server_id = t.server_id AND h.removing = TRUE) AS TEXT)
			|| ' ' || CAST(t.want_rev AS TEXT) || ' ' || t.tunnel_id FROM cloudflare_tunnels AS t WHERE t.server_id = ?`, serverID)
		if got != want {
			t.Errorf("%s = %q, want %q", serverID, got, want)
		}
	}
	// A tunnel without claims is the worker's too.
	dbtest.Exec(t, d, `DELETE FROM cloudflare_hostnames`)
	if err := repo.DeleteServer(ctx, srv2); err != nil {
		t.Fatal(err)
	}
	if got := dbtest.QueryString(t, d, `SELECT CAST(want_rev AS TEXT) FROM cloudflare_tunnels WHERE server_id = ?`, srv2); got != "1" {
		t.Fatalf("want_rev = %s", got)
	}
}

// A server deleted while its app is deleted, its agent reports and a save
// claims a hostname: nothing deadlocks (Postgres), and no claim is left that
// nobody would remove.
func TestDeleteServerDuringClaims(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedOrg(t, d, org1)
	apps, err := apprepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := cloudflare.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		srv, app := dbtest.ID(1000+i), dbtest.ID(2000+i)
		dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', '2026-12-23 00:00:00')`, srv, org1)
		dbtest.SeedApp(t, d, app, srv, "a")
		host := func(prefix string) string { return prefix + strings.TrimLeft(srv[24:], "0") + ".example.com" }
		claim := func(name string) error {
			_, err := claims.Claim(ctx, model.CloudflareHostname{OrgID: org1, Hostname: name, ServerID: srv, AppID: app}, time.Now())
			if errors.Is(err, model.ErrNotFound) {
				return nil // the server is gone
			}
			return err
		}
		if err := claim(host("a")); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, fn := range []func() error{
			func() error { return repo.DeleteServer(ctx, srv) },
			func() error { return apps.DeleteApp(ctx, srv, app) },
			func() error { return claim(host("b")) },
			func() error {
				_, err := claims.ApplyReport(ctx, org1, srv, command.TunnelState{Epoch: 1, Seq: 1,
					Apps: []command.TunnelApp{{AppID: app, Routes: []command.TunnelRoute{{Hostname: host("a"), Port: 20001}}}}}, time.Now())
				return err
			},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := fn(); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if n := dbtest.QueryString(t, d, `SELECT CAST(count(*) AS TEXT) FROM cloudflare_hostnames WHERE server_id = ? AND removing = FALSE`, srv); n != "0" {
			t.Fatalf("round %d: %s claims of a deleted server are not being removed", i, n)
		}
	}
}

// Postgres compares a server id as uuid, so another spelling of it deletes
// the server too: the tables that hold it as text follow. On SQLite such an
// id names no server.
func TestDeleteServerOtherSpelling(t *testing.T) {
	const srv = "0a1b2c3d-0000-7000-8000-00000000abcd"
	for _, id := range []string{strings.ToUpper(srv), "{" + srv + "}"} {
		repo, d := newRepo(t)
		dbtest.SeedServer(t, d, org1, srv)
		dbtest.Exec(t, d, `INSERT INTO cloudflare_tunnels (server_id, org_id) VALUES (?, ?)`, srv, org1)
		dbtest.Exec(t, d, `INSERT INTO cloudflare_hostnames (org_id, hostname, server_id, app_id, claimed_at, updated_at)
			VALUES (?, 'a.example.com', ?, 'x', '2026-12-23 00:00:00', '2026-12-23 00:00:00')`, org1, srv)
		dbtest.Exec(t, d, `INSERT INTO app_domains (domain, app_id, server_id, kind, updated_at) VALUES ('a.example.com', ?, ?, 'route', '2026-12-23 00:00:00')`, dbtest.ID(41), srv)
		dbtest.Exec(t, d, `INSERT INTO agent_enrollments (enrollment_id, poll_secret_hash, csr, hostname, codes_issued, state, server_id)
			VALUES (?, 'h', 'c', 'box', 1, 'claimed', ?)`, dbtest.ID(51), srv)
		if err := repo.DeleteServer(dbtest.Ctx(t), id); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{
			"servers": countRows(t, d, "servers", srv), "app_domains": countRows(t, d, "app_domains", srv),
			"agent_enrollments": countRows(t, d, "agent_enrollments", srv),
			"removing":          countRows(t, d, "(SELECT * FROM cloudflare_hostnames WHERE removing = TRUE) AS h", srv),
			"want_rev":          dbtest.QueryString(t, d, `SELECT CAST(want_rev AS TEXT) FROM cloudflare_tunnels`),
		}
		want := map[string]string{"servers": "1", "app_domains": "1", "agent_enrollments": "1", "removing": "0", "want_rev": "0"}
		if d.Driver == backend.Postgres {
			want = map[string]string{"servers": "0", "app_domains": "0", "agent_enrollments": "0", "removing": "1", "want_rev": "1"}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", id, got, want)
		}
	}
}

// A disconnect ends everything that could act on the server and keeps what
// was recorded about it.
func TestDisconnectServer(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.SeedServer(t, d, org2, srv2)
	dbtest.SeedMember(t, d, alice, org1)
	dbtest.SeedApp(t, d, dbtest.ID(41), srv1, "one")
	dbtest.Exec(t, d, `UPDATE servers SET hub_id = 'hub-01'`)
	for i, s := range []struct{ org, srv string }{{org1, srv1}, {org2, srv2}} {
		rule := dbtest.ID(60 + i)
		dbtest.Exec(t, d, `INSERT INTO server_certificates (certificate_id, server_id, certificate, is_active, expires_at, created_at)
			VALUES (?, ?, 'CERT', TRUE, '2030-01-01 00:00:00', '2026-01-01 00:00:00')`, dbtest.ID(70+i), s.srv)
		dbtest.Exec(t, d, `INSERT INTO alert_rules (rule_id, organization_id, target_kind, metric, duration_minutes, created_at)
			VALUES (?, ?, 'server', 'down', 1, '2026-01-01 00:00:00')`, rule, s.org)
		dbtest.Exec(t, d, `INSERT INTO alert_states (rule_id, server_id, state, since) VALUES (?, ?, 'firing', '2026-01-01 00:00:00')`, rule, s.srv)
		dbtest.Exec(t, d, `INSERT INTO alert_events (event_id, organization_id, rule_id, server_id, target_kind, metric, kind, title, message, created_at)
			VALUES (?, ?, ?, ?, 'server', 'down', 'fired', 't', 'm', '2026-01-01 00:00:00')`, dbtest.ID(80+i), s.org, rule, s.srv)
		dbtest.Exec(t, d, `INSERT INTO server_problems (server_id, problem_id, section, severity, message, since)
			VALUES (?, 'ingress.running', 'ingress', 'error', 'm', '2026-01-01 00:00:00')`, s.srv)
		dbtest.Exec(t, d, `INSERT INTO cloudflare_tunnels (server_id, org_id, tunnel_id) VALUES (?, ?, 't')`, s.srv, s.org)
		dbtest.Exec(t, d, `INSERT INTO cloudflare_hostnames (org_id, hostname, server_id, app_id, claimed_at, updated_at)
			VALUES (?, 'a.example.com', ?, 'x', '2026-12-23 00:00:00', '2026-12-23 00:00:00')`, s.org, s.srv)
	}
	dbtest.Exec(t, d, `INSERT INTO templates (id, source, org_id, name, latest_revision, created_by, created_at, updated_at)
		VALUES (?, 'org', ?, 'shop', 1, 'u', '2026-01-01 00:00:00', '2026-01-01 00:00:00')`, dbtest.ID(90), org1)
	dbtest.SeedApp(t, d, dbtest.ID(42), srv2, "two")
	for i, s := range []struct{ srv, state, app string }{{srv1, "pending", dbtest.ID(41)}, {srv1, "created", dbtest.ID(43)},
		{srv1, "deleted", dbtest.ID(44)}, {srv2, "created", dbtest.ID(42)}} {
		dbtest.Exec(t, d, `INSERT INTO template_instances (id, org_id, instance_key, name, app_id, server_id, template_id, revision, params,
			secret_names, hosts, backups, request_hash, state, last_error, created_at, updated_at)
			VALUES (?, ?, ?, 'n', ?, ?, ?, 1, '{}', '[]', '[]', '{}', 'h', ?, 'e', '2026-01-01 00:00:00', '2026-01-01 00:00:00')`,
			dbtest.ID(91+i), org1, s.srv+s.state, s.app, s.srv, dbtest.ID(90), s.state)
	}
	for _, s := range []struct{ srv, app string }{{srv1, dbtest.ID(41)}, {srv2, dbtest.ID(42)}} {
		dbtest.Exec(t, d, `INSERT INTO command_runs (server_id, app_id, run_id, command, service, argv, argv_truncated, run_user, workdir,
			variables, status, started_at, timeout_seconds, output_bytes, truncated, output_lost, error, started_by, started_by_user)
			VALUES (?, ?, 'run-0001', '', 'web', '[]', FALSE, '', '', '[]', 'running', 1000, 60, 0, FALSE, FALSE, '', 'ui:x', '')`, s.srv, s.app)
	}
	if got, err := repo.LeaveCertificate(ctx, srv1); err != nil || got != "CERT" {
		t.Fatalf("connected: %q, %v", got, err)
	}

	before := time.Now().Add(-time.Second)
	if first, err := repo.DisconnectServer(ctx, srv1); err != nil || !first {
		t.Fatalf("disconnect = %v, %v", first, err)
	}
	servers := mustServers(t, repo, alice)
	if len(servers) != 1 || servers[0].DisconnectedAt == nil || servers[0].DisconnectedAt.Before(before.Truncate(time.Second)) {
		t.Fatalf("servers = %+v", servers)
	}
	for table, want := range map[string]string{
		"apps": "1", "alert_events": "1", "server_certificates": "1",
		"alert_states": "0", "server_problems": "0",
		"(SELECT * FROM cloudflare_hostnames WHERE removing = TRUE) AS h":                                                           "1",
		"(SELECT * FROM server_certificates WHERE is_active = TRUE) AS c":                                                           "0",
		"(SELECT * FROM template_instances WHERE state = 'unlinked' AND last_error = '') AS i":                                      "2",
		"(SELECT * FROM template_instances WHERE state = 'deleted') AS i":                                                           "1",
		"(SELECT * FROM command_runs WHERE status = 'lost' AND ended_at > 1000 AND error LIKE 'the server was disconnected%') AS r": "1",
	} {
		if got := countRows(t, d, table, srv1); got != want {
			t.Errorf("%s has %s rows, want %s", table, got, want)
		}
	}
	// The other server is untouched.
	for _, table := range []string{"alert_states", "server_problems",
		"(SELECT * FROM cloudflare_hostnames WHERE removing = FALSE) AS h",
		"(SELECT * FROM server_certificates WHERE is_active = TRUE) AS c",
		"(SELECT * FROM template_instances WHERE state = 'created') AS i",
		"(SELECT * FROM command_runs WHERE status = 'running' AND ended_at IS NULL) AS r",
		"(SELECT * FROM servers WHERE disconnected_at IS NULL) AS s"} {
		if got := countRows(t, d, table, srv2); got != "1" {
			t.Errorf("%s of the other server = %s", table, got)
		}
	}
	if _, err := repo.ServerHub(ctx, srv1); !errors.Is(err, model.ErrServerDisconnected) {
		t.Errorf("hub of a disconnected server: %v", err)
	}
	if _, err := repo.SetServerHub(ctx, srv1, "hub-01", "hub-02"); !errors.Is(err, model.ErrServerDisconnected) {
		t.Errorf("a disconnected server moved: %v", err)
	}
	if got, err := repo.CountServersByHub(ctx); err != nil || got["hub-01"] != 1 {
		t.Errorf("counts = %v, %v", got, err)
	}
	if _, err := repo.SaveCapabilities(ctx, srv1, map[string]string{"k": "late"}, nil); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("a late report was stored: %v", err)
	}

	if err := repo.TouchLastSeen(ctx, srv1); err != nil {
		t.Error(err)
	}
	if got := countRows(t, d, "(SELECT * FROM servers WHERE last_seen IS NOT NULL) AS s", srv1); got != "0" {
		t.Error("a late report changed when the server was last seen")
	}

	// Again: the certificate still proves who asks, and the time stays.
	if got, err := repo.LeaveCertificate(ctx, srv1); err != nil || got != "CERT" {
		t.Fatalf("disconnected: %q, %v", got, err)
	}
	dbtest.Exec(t, d, `UPDATE servers SET disconnected_at = '2026-05-05 05:05:05' WHERE server_id = ?`, srv1)
	if first, err := repo.DisconnectServer(ctx, srv1); err != nil || first {
		t.Fatalf("again = %v, %v", first, err)
	}
	if got := mustServers(t, repo, alice)[0].DisconnectedAt; got.Format("2006-01-02") != "2026-05-05" {
		t.Errorf("disconnected_at moved to %v", got)
	}
	// And it can be removed.
	if err := repo.DeleteServer(ctx, srv1); err != nil || countRows(t, d, "servers", srv1) != "0" {
		t.Fatalf("delete: %v", err)
	}
}

// Whoever asks learns nothing from an id that can't name a server, in
// Postgres' eyes malformed or not.
func TestLeaveCertificateUnknown(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedServer(t, d, org1, srv1) // without a certificate
	for _, id := range []string{srv1, dbtest.ID(99), "", "nope", "a\x00b", "\xff", "{" + srv1 + "}"} {
		if got, err := repo.LeaveCertificate(dbtest.Ctx(t), id); !errors.Is(err, model.ErrNotFound) {
			t.Errorf("%q: %q, %v", id, got, err)
		}
	}
	if _, err := repo.DisconnectServer(dbtest.Ctx(t), dbtest.ID(99)); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("unknown server: %v", err)
	}
}

// A replaced certificate is worth nothing while the server is connected.
func TestLeaveCertificateIsTheActiveOne(t *testing.T) {
	repo, d := newRepo(t)
	dbtest.SeedServer(t, d, org1, srv1)
	dbtest.Exec(t, d, `INSERT INTO server_certificates (certificate_id, server_id, certificate, is_active, expires_at, created_at)
		VALUES (?, ?, 'OLD', FALSE, '2030-01-01 00:00:00', '2026-02-01 00:00:00'), (?, ?, 'LIVE', TRUE, '2030-01-01 00:00:00', '2026-01-01 00:00:00')`,
		dbtest.ID(70), srv1, dbtest.ID(71), srv1)
	if got, err := repo.LeaveCertificate(dbtest.Ctx(t), srv1); err != nil || got != "LIVE" {
		t.Fatalf("%q, %v", got, err)
	}
}
