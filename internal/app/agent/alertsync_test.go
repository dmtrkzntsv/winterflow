package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/alertrules"
	"winterflow/internal/infra/transport/grpc/proto"
)

func TestAlertsSyncNotFromTheLocalUI(t *testing.T) {
	d := newTestDispatcher(t)
	store := alertrules.New(t.TempDir())
	d.SetAlertRules(store)
	req := func(rev string) *proto.RequestEnvelope {
		return &proto.RequestEnvelope{Base: &proto.BaseMessage{AgentId: "srv-1"}, RequestId: "r", Type: string(command.TypeAlertsSync),
			Payload: []byte(`{"revision":` + rev + `,"server_id":"srv-1","rules":[{"id":"r1","target_kind":"server","metric":"cpu"}]}`)}
	}
	resp := NewLocalRunner(d).Dispatch(context.Background(), req("3"))
	if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || resp.Base.Detail != "This is managed in Winterflow cloud." {
		t.Fatalf("from the local UI: %+v", resp.Base)
	}
	if _, ok, err := store.Read(); ok || err != nil {
		t.Fatalf("the local UI stored rules (%v)", err)
	}
	// From the cloud: each answer names the revision the server holds.
	for _, rev := range []string{"3", "2"} {
		resp := d.Dispatch(context.Background(), req(rev))
		var out command.AlertsSyncResponse
		if err := json.Unmarshal(resp.Payload, &out); err != nil || resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS || out.Revision != 3 {
			t.Fatalf("revision %s: %+v, %+v, %v", rev, resp.Base, out, err)
		}
	}
}

func TestAlertsSyncWithoutAStore(t *testing.T) {
	resp := newTestDispatcher(t).Dispatch(context.Background(), &proto.RequestEnvelope{Type: string(command.TypeAlertsSync), Payload: []byte(`{"revision":1,"server_id":"srv-1"}`)})
	if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		t.Fatal("answered success")
	}
}

type statusOf struct {
	resp command.GetAppsStatusResponse
	err  error
}

func (f statusOf) StatusReport(context.Context) (command.GetAppsStatusResponse, error) {
	return f.resp, f.err
}

func TestWithAlertsRevision(t *testing.T) {
	store := alertrules.New(t.TempDir())
	id := "srv-1"
	src := WithAlertsRevision(statusOf{resp: command.GetAppsStatusResponse{Apps: []command.AppStatus{{AppID: "a1"}}}}, store, func() string { return id })
	report := func() int64 {
		t.Helper()
		resp, err := src.StatusReport(context.Background())
		if err != nil || len(resp.Apps) != 1 || resp.AlertsRevision == nil {
			t.Fatalf("report = %+v, %v", resp, err)
		}
		return *resp.AlertsRevision
	}
	if got := report(); got != 0 { // 0, not absent: the API sends the rules then
		t.Fatalf("without rules = %d", got)
	}
	if _, err := store.Apply(command.AlertsSyncRequest{Revision: 5, ServerID: "srv-1"}); err != nil {
		t.Fatal(err)
	}
	if got := report(); got != 5 {
		t.Fatalf("revision = %d", got)
	}
	id = "srv-2" // the server was connected again
	if got := report(); got != 0 {
		t.Fatalf("another server's revision is reported: %d", got)
	}
	bad := errors.New("docker is down")
	if _, err := WithAlertsRevision(statusOf{err: bad}, store, func() string { return id }).StatusReport(context.Background()); !errors.Is(err, bad) {
		t.Fatalf("error = %v", err)
	}
}
