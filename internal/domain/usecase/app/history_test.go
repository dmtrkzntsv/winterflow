package app

import (
	"context"
	"errors"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/pkg/crypto/cryptotest"
	"winterflow/pkg/logger"
)

func TestRunCommandEnvNeedsFeature(t *testing.T) {
	ctx := context.Background()
	cipher := cryptotest.Ciphertext(t, "hunter2")
	raw := command.ExecRequest{AppID: "app-1", RunID: runID, Service: "web", Argv: []string{"env"}, StartedBy: "ui:a@example.test"}
	withEnv := raw
	withEnv.Env = []command.ExecEnv{{Name: "MODE", Value: "fast"}}
	declared := command.ExecRequest{AppID: "app-1", RunID: runID, Command: "reset", StartedBy: "ui:a@example.test",
		Secrets: map[string]string{"password": cipher}}
	execOnly := fakeFeatures{"srv-1": {command.FeatureExec: true}}
	both := fakeFeatures{"srv-1": {command.FeatureExec: true, command.FeatureExecEnv: true}}

	for name, req := range map[string]command.ExecRequest{"env": withEnv, "secrets": declared} {
		disp := &recordingDispatcher{}
		if _, err := newExecUseCase(disp, execOnly, nil).RunCommand(ctx, "u", "srv-1", req, nil); !errors.Is(err, ErrAgentTooOld) {
			t.Errorf("%s on an agent without exec_env: err = %v", name, err)
		}
		if len(disp.all) != 0 {
			t.Errorf("%s: dispatched to an agent without exec_env", name)
		}
		disp = &recordingDispatcher{}
		if _, err := newExecUseCase(disp, both, nil).RunCommand(ctx, "u", "srv-1", req, nil); err != nil || len(disp.all) != 1 {
			t.Errorf("%s on an agent with exec_env: err = %v, %d dispatched", name, err, len(disp.all))
		}
	}
	disp := &recordingDispatcher{}
	if _, err := newExecUseCase(disp, execOnly, nil).RunCommand(ctx, "u", "srv-1", raw, nil); err != nil || len(disp.all) != 1 {
		t.Fatalf("a run without env needs no exec_env: %v", err)
	}
}

// fakeRunHistory answers ListRuns with what it was given and keeps the
// filter.
type fakeRunHistory struct {
	port.CommandRunRepository
	got  port.CommandRunFilter
	runs []port.CommandRun
	next string
	err  error
}

func (f *fakeRunHistory) ListRuns(_ context.Context, filter port.CommandRunFilter) ([]port.CommandRun, string, error) {
	f.got = filter
	return f.runs, f.next, f.err
}

func TestListRunHistory(t *testing.T) {
	ctx := context.Background()
	repo := &fakeRunHistory{runs: []port.CommandRun{{ServerID: "srv-1", Run: command.Run{RunID: runID}}}, next: "c2"}
	uc := NewUseCase(&Deps{AppRepository: noopAppRepo{}, CommandRuns: repo,
		Log: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})})
	f := port.CommandRunFilter{UserID: "u", ServerID: "srv-1", AppID: "app-1", Live: true, Cursor: "c1", Limit: 10}
	runs, next, err := uc.ListRunHistory(ctx, f)
	if err != nil || len(runs) != 1 || next != "c2" || repo.got != f {
		t.Fatalf("ListRunHistory = %v, %q, %v; filter %+v", runs, next, err, repo.got)
	}

	// An empty page is a list, never null.
	repo.runs, repo.next = nil, ""
	if runs, _, err := uc.ListRunHistory(ctx, f); err != nil || runs == nil {
		t.Fatalf("empty page = %#v, %v", runs, err)
	}

	repo.err = model.Rejected("invalid cursor")
	if _, _, err := uc.ListRunHistory(ctx, f); !errors.Is(err, model.ErrRejected) {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := uc.ListRunHistory(ctx, port.CommandRunFilter{ServerID: "srv-1"}); err == nil {
		t.Fatal("a filter without a user was answered")
	}
	none := NewUseCase(&Deps{AppRepository: noopAppRepo{}})
	if _, _, err := none.ListRunHistory(ctx, f); err == nil {
		t.Fatal("answered without a history")
	}
}
