package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/transport/grpc/proto"
)

// changingIngress changes the lists while the domains are read.
type changingIngress struct {
	fakeIngress
	orch *dockercompose.Repository
}

func (f *changingIngress) ListDomains(ctx context.Context) ([]command.Domain, error) {
	f.orch.IndexChanged()
	return f.fakeIngress.ListDomains(ctx)
}

// A list carries the revision from before it was read: a change meanwhile
// shows as a newer one.
func TestListCarriesRevReadBefore(t *testing.T) {
	d := newTestDispatcher(t)
	d.ingress = &changingIngress{orch: d.orch}
	before := d.orch.IndexRev()
	var domains command.ListDomainsResponse
	resp := dispatchJSON(t, d, command.TypeDomainList, command.ListDomainsRequest{})
	if err := json.Unmarshal(resp.Payload, &domains); err != nil || domains.IndexRev == nil {
		t.Fatalf("domain.list = %+v %s", resp.Base, resp.Payload)
	}
	if *domains.IndexRev != before || !before.Before(d.orch.IndexRev()) {
		t.Fatalf("rev = %+v, before the read %+v, after %+v", *domains.IndexRev, before, d.orch.IndexRev())
	}
	for _, typ := range []command.Type{command.TypeAppsList, command.TypeStorageList} {
		var got struct {
			IndexRev *command.IndexRev `json:"index_rev"`
		}
		resp := dispatchJSON(t, d, typ, struct{}{})
		if err := json.Unmarshal(resp.Payload, &got); err != nil || got.IndexRev == nil || *got.IndexRev != d.orch.IndexRev() {
			t.Fatalf("%s = %+v %s", typ, resp.Base, resp.Payload)
		}
	}
}

// An older API takes an app the list does not name for deleted.
func TestUnreadableAppsNeedPartial(t *testing.T) {
	d := newTestDispatcher(t)
	for app, config := range map[string]string{"app-1": `{"name":"a"}`, "app-2": `{"name":`} {
		dir := filepath.Join(os.Getenv("AGENT_DATA_DIR"), "apps-data", app, ".winterflow")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resp := dispatchJSON(t, d, command.TypeAppsList, struct{}{})
	if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || !strings.Contains(resp.Base.Detail, "app-2") || strings.Contains(resp.Base.Detail, "app-1") {
		t.Fatalf("without partial = %+v %s", resp.Base, resp.Payload)
	}
	resp = dispatchJSON(t, d, command.TypeAppsList, command.ListAppsRequest{Partial: true})
	var got command.ListAppsResponse
	if err := json.Unmarshal(resp.Payload, &got); err != nil || len(got.Apps) != 1 || got.Apps[0].ID != "app-1" || !slices.Equal(got.Unreadable, []string{"app-2"}) {
		t.Fatalf("with partial = %+v %s", resp.Base, resp.Payload)
	}
}

// An older API gets the domains and storages it always got.
func TestUnreadableDomainsAndStoragesNeedPartial(t *testing.T) {
	d := newTestDispatcher(t)
	d.ingress = &fakeIngress{unreadable: []string{"a.example.com"}}
	dir := filepath.Join(os.Getenv("AGENT_DATA_DIR"), "storages")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disk.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		typ            command.Type
		plain, partial any
		want           string
	}{
		{command.TypeDomainList, command.ListDomainsRequest{}, command.ListDomainsRequest{Partial: true}, "a.example.com"},
		{command.TypeStorageList, command.ListStoragesRequest{}, command.ListStoragesRequest{Partial: true}, "disk"},
	} {
		resp := dispatchJSON(t, d, tc.typ, tc.plain)
		if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS || strings.Contains(string(resp.Payload), "unreadable") {
			t.Fatalf("%s without partial = %+v %s", tc.typ, resp.Base, resp.Payload)
		}
		resp = dispatchJSON(t, d, tc.typ, tc.partial)
		var got struct {
			Unreadable []string          `json:"unreadable"`
			IndexRev   *command.IndexRev `json:"index_rev"`
		}
		if err := json.Unmarshal(resp.Payload, &got); err != nil || !slices.Equal(got.Unreadable, []string{tc.want}) || got.IndexRev == nil {
			t.Fatalf("%s with partial = %+v %s", tc.typ, resp.Base, resp.Payload)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "No Name.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	resp := dispatchJSON(t, d, command.TypeStorageList, command.ListStoragesRequest{Partial: true})
	var got command.ListStoragesResponse
	if err := json.Unmarshal(resp.Payload, &got); err != nil || !slices.Equal(got.Unreadable, []string{"disk"}) {
		t.Fatalf("with a stray file = %+v %s", resp.Base, resp.Payload)
	}
}

func TestDomainChangesMoveTheRevision(t *testing.T) {
	d := newTestDispatcher(t)
	ing := &fakeIngress{}
	d.ingress = ing
	for typ, payload := range map[command.Type]any{
		command.TypeDomainCreate: command.CreateDomainRequest{Name: "a.example.com", TLS: model.DomainTLSOff},
		command.TypeDomainDelete: command.DeleteDomainRequest{Name: "a.example.com"},
	} {
		before := d.orch.IndexRev()
		if resp := dispatchJSON(t, d, typ, payload); resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
			t.Fatalf("%s = %+v", typ, resp.Base)
		}
		if !before.Before(d.orch.IndexRev()) {
			t.Errorf("%s: the revision did not move", typ)
		}
	}
}

// A delete that fails keeps the app, and with it what is known of its backups.
func TestFailedDeleteKeepsTheBackups(t *testing.T) {
	d := newTestDispatcher(t)
	b := &fakeBackups{}
	d.SetBackups(b)
	t.Setenv("PATH", t.TempDir()) // no docker
	if err := os.MkdirAll(filepath.Join(os.Getenv("AGENT_DATA_DIR"), "apps-data", "app-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	payload, _ := json.Marshal(command.DeleteAppRequest{AppID: "app-1"})
	resp := d.Dispatch(ctx, envelope(string(command.TypeAppDelete), payload))
	if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || !slices.Equal(b.deletes, []string{"app-1", "gone: false"}) {
		t.Fatalf("delete = %+v, %v", resp.Base, b.deletes)
	}
}

func TestDeleteStopsNoBackupWithoutTheAppsFolder(t *testing.T) {
	d := newTestDispatcher(t)
	b := &fakeBackups{}
	d.SetBackups(b)
	if err := os.RemoveAll(filepath.Join(os.Getenv("AGENT_DATA_DIR"), "apps-data")); err != nil {
		t.Fatal(err)
	}
	resp := dispatchJSON(t, d, command.TypeAppDelete, command.DeleteAppRequest{AppID: "app-1"})
	if resp.Base.Detail != dockercompose.ErrAppsFolderMissing.Error() || len(b.deletes) != 0 {
		t.Fatalf("delete = %+v, %v", resp.Base, b.deletes)
	}
}
