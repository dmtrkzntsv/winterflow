package web

import (
	"context"
	"net/http"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
)

type lastDispatch struct{ in port.DispatchInput }

func (d *lastDispatch) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	d.in = in
	return "req-1", nil
}

// The account behind the recovery keys has no address, and its id says nothing
// to anybody who reads the run's record here or in the cloud.
func TestConsoleRunAuthor(t *testing.T) {
	c := newConsole(t, nil)
	if _, err := c.deps.ServerRepository.SaveCapabilities(context.Background(), consoleServer, nil, map[string]bool{command.FeatureExec: true}); err != nil {
		t.Fatal(err)
	}
	sent := &lastDispatch{}
	c.deps.CommandDispatcher = sent
	c.http = NewConsoleServer(context.Background(), c.deps).Handler
	rec := c.do("POST", "/api/v1/app/exec/run", `{"server_id":"`+consoleServer+`","app_id":"a1","run_id":"0d6f3c2e-1b7a","command":"migrate"}`, c.signedIn(t))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("run = %d %s", rec.Code, rec.Body)
	}
	if got := sent.in.Payload.(command.ExecRequest); got.StartedBy != "ui:recovery key" || got.StartedByUser != "" {
		t.Errorf("started by %q, %q", got.StartedBy, got.StartedByUser)
	}
}
