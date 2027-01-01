package app

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/pkg/crypto/cryptotest"
	"winterflow/pkg/logger"
)

const runID = "0d6f3c2e-1b7a-4c8e-9f00-123456789abc"

// fakeFeatures answers features per server: "srv-1" -> name -> enabled.
type fakeFeatures map[string]map[string]bool

func (f fakeFeatures) ServerHasFeature(_ context.Context, serverID, name string) (bool, error) {
	return f[serverID][name], nil
}

// fakeSettings is an in-memory port.ServerSettingsRepository.
type fakeSettings struct {
	rows map[string]command.SettingsResponse
	at   time.Time
}

func (f *fakeSettings) Put(_ context.Context, serverID string, s command.SettingsResponse) error {
	if f.rows == nil {
		f.rows = map[string]command.SettingsResponse{}
	}
	f.rows[serverID] = s
	return nil
}

func (f *fakeSettings) Get(_ context.Context, serverID string) (command.SettingsResponse, time.Time, bool, error) {
	s, ok := f.rows[serverID]
	return s, f.at, ok, nil
}

// answeringDispatcher records each dispatch and, when answer is set, runs
// its OnResult with answer's result, after its Check as the dispatcher
// runs it.
type answeringDispatcher struct {
	recordingDispatcher
	answer func(port.DispatchInput) *port.CommandResult
}

func (d *answeringDispatcher) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	id, err := d.recordingDispatcher.Dispatch(ctx, in)
	if d.answer != nil && in.OnResult != nil {
		if res := d.answer(in); res != nil {
			r := *res
			if in.Check != nil && r.Success {
				if err := in.Check(r.Payload); err != nil {
					r = port.CommandResult{Error: err.Error()}
				}
			}
			in.OnResult(r)
		}
	}
	return id, err
}

func newExecUseCase(d port.CommandDispatcher, f port.ServerFeatures, s port.ServerSettingsRepository) *UseCase {
	return NewUseCase(&Deps{
		CommandDispatcher: d, AppRepository: noopAppRepo{}, Features: f, ServerSettings: s,
		Log: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}),
	})
}

var bothFeatures = fakeFeatures{"srv-1": {command.FeatureExec: true, command.FeatureSettings: true}}

func TestRunCommandNeedsFeature(t *testing.T) {
	ctx := context.Background()
	req := command.ExecRequest{AppID: "app-1", RunID: runID, Command: "migrate", StartedBy: "ui:a@example.test"}
	for name, f := range map[string]port.ServerFeatures{
		"no features source": nil,
		"not reported":       fakeFeatures{},
		"reported off":       fakeFeatures{"srv-1": {command.FeatureExec: false}},
	} {
		disp := &recordingDispatcher{}
		if _, err := newExecUseCase(disp, f, nil).RunCommand(ctx, "u", "srv-1", req, nil); !errors.Is(err, ErrAgentTooOld) || !errors.Is(err, model.ErrRejected) {
			t.Errorf("%s: err = %v, want ErrAgentTooOld", name, err)
		}
		if len(disp.all) != 0 {
			t.Errorf("%s: %d dispatches", name, len(disp.all))
		}
	}
	disp := &recordingDispatcher{}
	uc := newExecUseCase(disp, bothFeatures, nil)
	if _, err := uc.RunCommand(ctx, "u", "srv-1", req, nil); err != nil {
		t.Fatal(err)
	}
	in := disp.last()
	if in.Type != command.TypeAppExec || in.UserID != "u" || in.Wait < 2*time.Minute || in.Payload.(command.ExecRequest).StartedBy != "ui:a@example.test" {
		t.Fatalf("dispatched %+v", in)
	}
	if _, err := uc.StopRun(ctx, "u", "srv-1", command.ExecStopRequest{AppID: "app-1", RunID: runID}, nil); err != nil {
		t.Fatal(err)
	}
	if in := disp.last(); in.Type != command.TypeExecStop || in.Wait < 3*time.Minute {
		t.Fatalf("stop dispatched %+v", in)
	}
	if _, err := uc.ListRuns(ctx, "u", "srv-1", "app-1", nil); err != nil || disp.last().Type != command.TypeExecList {
		t.Fatalf("list: %v, %+v", err, disp.last())
	}
	if _, err := uc.GetRun(ctx, "u", "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: runID, Offset: 10}); err != nil {
		t.Fatal(err)
	}
	if in := disp.last(); in.Type != command.TypeExecGet || in.OnResult != nil || in.Wait != 0 {
		t.Fatalf("get dispatched %+v", in)
	}
	// Every exec usecase is gated, not only the start.
	old := newExecUseCase(disp, fakeFeatures{}, nil)
	n := len(disp.all)
	if _, err := old.GetRun(ctx, "u", "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: runID}); !errors.Is(err, ErrAgentTooOld) {
		t.Errorf("get on an old agent: %v", err)
	}
	if _, err := old.StopRun(ctx, "u", "srv-1", command.ExecStopRequest{AppID: "app-1", RunID: runID}, nil); !errors.Is(err, ErrAgentTooOld) {
		t.Errorf("stop on an old agent: %v", err)
	}
	if _, err := old.ListRuns(ctx, "u", "srv-1", "app-1", nil); !errors.Is(err, ErrAgentTooOld) {
		t.Errorf("list on an old agent: %v", err)
	}
	if _, err := old.ReadRun(ctx, "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: runID}); !errors.Is(err, ErrAgentTooOld) {
		t.Errorf("read on an old agent: %v", err)
	}
	if len(disp.all) != n {
		t.Errorf("an old agent was sent %d commands", len(disp.all)-n)
	}
}

func TestRunCommandValidates(t *testing.T) {
	ctx := context.Background()
	disp := &recordingDispatcher{}
	uc := newExecUseCase(disp, bothFeatures, nil)
	for name, req := range map[string]command.ExecRequest{
		"no run id":    {AppID: "app-1", Command: "migrate"},
		"path run id":  {AppID: "app-1", RunID: "../x", Command: "migrate"},
		"path app id":  {AppID: "../x", RunID: runID, Command: "migrate"},
		"no command":   {AppID: "app-1", RunID: runID},
		"empty argv":   {AppID: "app-1", RunID: runID, Service: "app"},
		"bad timeout":  {AppID: "app-1", RunID: runID, Command: "migrate", TimeoutSeconds: -1},
		"both kinds":   {AppID: "app-1", RunID: runID, Command: "migrate", Service: "app", Argv: []string{"ls"}},
		"raw + params": {AppID: "app-1", RunID: runID, Service: "app", Argv: []string{"ls"}, Params: map[string]string{"a": "b"}},
	} {
		if _, err := uc.RunCommand(ctx, "u", "srv-1", req, nil); !errors.Is(err, model.ErrRejected) || errors.Is(err, ErrAgentTooOld) {
			t.Errorf("%s: err = %v, want a rejection", name, err)
		}
	}
	if _, err := uc.GetRun(ctx, "u", "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: runID, Offset: -1}); !errors.Is(err, model.ErrRejected) {
		t.Errorf("negative offset: %v", err)
	}
	if _, err := uc.StopRun(ctx, "u", "srv-1", command.ExecStopRequest{AppID: "app-1", RunID: "short"}, nil); !errors.Is(err, model.ErrRejected) {
		t.Errorf("short run id: %v", err)
	}
	if _, err := uc.ListRuns(ctx, "u", "srv-1", "a/b", nil); !errors.Is(err, model.ErrRejected) {
		t.Errorf("bad app id: %v", err)
	}
	if len(disp.all) != 0 {
		t.Fatalf("%d dispatches for invalid requests", len(disp.all))
	}
}

func TestReadRunAwaitsWithoutUser(t *testing.T) {
	ctx := context.Background()
	want := command.ExecGetResponse{Run: command.Run{RunID: runID, Status: command.RunRunning}, Output: "hello\n", NextOffset: 6}
	disp := &answeringDispatcher{answer: func(in port.DispatchInput) *port.CommandResult {
		raw, _ := json.Marshal(want)
		return &port.CommandResult{Success: true, Payload: raw}
	}}
	uc := newExecUseCase(disp, bothFeatures, nil)
	got, err := uc.ReadRun(ctx, "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: runID})
	if err != nil || got.Output != want.Output || got.NextOffset != 6 || got.Run.RunID != runID {
		t.Fatalf("ReadRun = %+v, %v", got, err)
	}
	if in := disp.last(); in.UserID != "" || in.Type != command.TypeExecGet {
		t.Fatalf("dispatched %+v, want exec.get for no user", in)
	}

}

// TestReadRunAgentFailureRejected: the agent's failure is model.Rejected
// with the agent's text unchanged.
func TestReadRunAgentFailureRejected(t *testing.T) {
	disp := &answeringDispatcher{answer: func(port.DispatchInput) *port.CommandResult {
		return &port.CommandResult{Error: "no run " + runID}
	}}
	uc := newExecUseCase(disp, bothFeatures, nil)
	_, err := uc.ReadRun(context.Background(), "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: runID})
	if !errors.Is(err, model.ErrRejected) || err.Error() != "no run "+runID || errors.Is(err, ErrNoAnswer) {
		t.Fatalf("agent error: %v", err)
	}
}

// TestReadRunNoAnswer: no answer within the bound is ErrNoAnswer, not a
// rejection.
func TestReadRunNoAnswer(t *testing.T) {
	uc := newExecUseCase(&answeringDispatcher{}, bothFeatures, nil)
	uc.readRunWait = 20 * time.Millisecond
	start := time.Now()
	_, err := uc.ReadRun(context.Background(), "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: runID})
	if !errors.Is(err, ErrNoAnswer) || errors.Is(err, model.ErrRejected) {
		t.Fatalf("no answer: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the wait was not bounded")
	}
}

// failingDispatcher cannot dispatch.
type failingDispatcher struct{ err error }

func (d failingDispatcher) Dispatch(context.Context, port.DispatchInput) (string, error) {
	return "", d.err
}

// TestReadRunDispatchErrorInternal: a dispatch failure stays an internal
// error: neither a rejection nor ErrNoAnswer.
func TestReadRunDispatchErrorInternal(t *testing.T) {
	boom := errors.New("redis: connection refused")
	uc := newExecUseCase(failingDispatcher{err: boom}, bothFeatures, nil)
	_, err := uc.ReadRun(context.Background(), "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: runID})
	if !errors.Is(err, boom) || errors.Is(err, model.ErrRejected) || errors.Is(err, ErrNoAnswer) {
		t.Fatalf("dispatch error: %v", err)
	}
}

func TestSaveSettingsValidates(t *testing.T) {
	ctx := context.Background()
	disp := &recordingDispatcher{}
	uc := newExecUseCase(disp, bothFeatures, &fakeSettings{})
	bad := command.DefaultExecSettings()
	bad.PerApp = 0
	if _, err := uc.SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{Exec: &bad}); !errors.Is(err, model.ErrRejected) {
		t.Fatalf("per_app 0: %v", err)
	}
	if _, err := uc.SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{}); !errors.Is(err, model.ErrRejected) {
		t.Fatalf("no exec section: %v", err)
	}
	good := command.DefaultExecSettings()
	if _, err := newExecUseCase(disp, fakeFeatures{"srv-1": {command.FeatureExec: true}}, nil).
		SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{Exec: &good}); !errors.Is(err, ErrAgentTooOld) {
		t.Fatalf("without the settings feature: %v", err)
	}
	if len(disp.all) != 0 {
		t.Fatalf("%d dispatches", len(disp.all))
	}
	if _, err := uc.SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{Exec: &good}); err != nil {
		t.Fatal(err)
	}
	if in := disp.last(); in.Type != command.TypeSettingsSave || in.UserID != "u" {
		t.Fatalf("dispatched %+v", in)
	}
}

func TestSettingsResultMirrors(t *testing.T) {
	ctx := context.Background()
	saved := command.Settings{Exec: command.DefaultExecSettings()}
	saved.Exec.PerApp = 7
	answer := &port.CommandResult{Success: true}
	answer.Payload, _ = json.Marshal(command.SettingsResponse{Settings: saved, Warning: "values clamped"})
	disp := &answeringDispatcher{answer: func(port.DispatchInput) *port.CommandResult { return answer }}
	repo := &fakeSettings{at: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)}
	uc := newExecUseCase(disp, bothFeatures, repo)

	// Never reported: the exec defaults, no other section and no time.
	got, at, err := uc.CachedSettings(ctx, "srv-1")
	if err != nil || at != nil || !reflect.DeepEqual(got, command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}}) {
		t.Fatalf("before a report: %+v, %v, %v", got, at, err)
	}
	exec := saved.Exec
	if _, err := uc.SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{Exec: &exec}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(repo.rows["srv-1"].Settings, saved) {
		t.Fatalf("mirror = %+v, want %+v", repo.rows["srv-1"], saved)
	}
	got, at, err = uc.CachedSettings(ctx, "srv-1")
	if err != nil || at == nil || !at.Equal(repo.at) || !reflect.DeepEqual(got.Settings, saved) {
		t.Fatalf("after a report: %+v, %v, %v", got, at, err)
	}

	// settings.get (the sync) mirrors too, and is not feature-gated.
	saved.Exec.PerApp = 3
	answer.Payload, _ = json.Marshal(command.SettingsResponse{Settings: saved})
	if _, err := newExecUseCase(disp, nil, repo).SyncSettings(ctx, "", "srv-1"); err != nil {
		t.Fatal(err)
	}
	if disp.last().Type != command.TypeSettingsGet || repo.rows["srv-1"].Settings.Exec.PerApp != 3 {
		t.Fatalf("sync: %+v, mirror %+v", disp.last(), repo.rows["srv-1"])
	}

	// A failure writes nothing.
	*answer = port.CommandResult{Error: "fake agent: unsupported command type settings.get"}
	if _, err := uc.SyncSettings(ctx, "", "srv-1"); err != nil {
		t.Fatal(err)
	}
	if repo.rows["srv-1"].Settings.Exec.PerApp != 3 {
		t.Fatalf("a failed answer changed the mirror: %+v", repo.rows["srv-1"])
	}
}

const commandsCompose = `services:
  app:
    image: nginx
x-winterflow:
  commands:
    migrate:
      service: app
      argv: [php, artisan, migrate]
`

func TestCheckSaveRefusesCommandsOnOldAgent(t *testing.T) {
	ctx := context.Background()
	payload := func(compose string) command.AppPayload {
		return command.AppPayload{Config: []byte(`{}`), Files: []command.ContentItem{{Name: "compose.yml", Content: []byte(compose)}}}
	}
	old := newExecUseCase(&recordingDispatcher{}, fakeFeatures{}, nil)
	if _, err := old.CheckSave(ctx, "srv-1", model.App{Name: "demo"}, payload(commandsCompose), false, SaveCheck{}); !errors.Is(err, ErrAgentTooOld) {
		t.Fatalf("commands on an old agent: %v", err)
	}
	// Without commands an old agent is fine.
	if _, err := old.CheckSave(ctx, "srv-1", model.App{Name: "demo"}, payload("services:\n  app:\n    image: nginx\n"), false, SaveCheck{}); err != nil {
		t.Fatalf("no commands: %v", err)
	}
	if _, err := newExecUseCase(&recordingDispatcher{}, bothFeatures, nil).CheckSave(ctx, "srv-1", model.App{Name: "demo"}, payload(commandsCompose), false, SaveCheck{}); err != nil {
		t.Fatalf("commands on a current agent: %v", err)
	}
	// No features source skips the gate.
	if _, err := newExecUseCase(&recordingDispatcher{}, nil, nil).CheckSave(ctx, "srv-1", model.App{Name: "demo"}, payload(commandsCompose), false, SaveCheck{}); err != nil {
		t.Fatalf("without a features source: %v", err)
	}
}

const envCommandCompose = `services:
  app:
    image: nginx
x-winterflow:
  commands:
    reset:
      service: app
      argv: [./cli, reset]
      env:
        NEW_PASSWORD: "{password}"
      parameters:
        password: { required: true, secret: true }
`

// A compose file whose commands take env or secrets needs exec_env too: an
// agent with exec alone refuses those keys, less clearly.
func TestCheckSaveExecEnv(t *testing.T) {
	ctx := context.Background()
	payload := func(compose string) command.AppPayload {
		return command.AppPayload{Config: []byte(`{}`), Files: []command.ContentItem{{Name: "compose.yml", Content: []byte(compose)}}}
	}
	if _, err := newExecUseCase(&recordingDispatcher{}, bothFeatures, nil).
		CheckSave(ctx, "srv-1", model.App{Name: "demo"}, payload(envCommandCompose), false, SaveCheck{}); !errors.Is(err, ErrAgentTooOld) {
		t.Fatalf("env command without exec_env: %v", err)
	}
	// Plain commands need only exec.
	if _, err := newExecUseCase(&recordingDispatcher{}, bothFeatures, nil).
		CheckSave(ctx, "srv-1", model.App{Name: "demo"}, payload(commandsCompose), false, SaveCheck{}); err != nil {
		t.Fatalf("plain command: %v", err)
	}
	withEnv := fakeFeatures{"srv-1": {command.FeatureExec: true, command.FeatureExecEnv: true}}
	if _, err := newExecUseCase(&recordingDispatcher{}, withEnv, nil).
		CheckSave(ctx, "srv-1", model.App{Name: "demo"}, payload(envCommandCompose), false, SaveCheck{}); err != nil {
		t.Fatalf("env command with exec_env: %v", err)
	}
	// exec_env alone is not enough.
	envOnly := fakeFeatures{"srv-1": {command.FeatureExecEnv: true}}
	if _, err := newExecUseCase(&recordingDispatcher{}, envOnly, nil).
		CheckSave(ctx, "srv-1", model.App{Name: "demo"}, payload(envCommandCompose), false, SaveCheck{}); !errors.Is(err, ErrAgentTooOld) {
		t.Fatalf("env command without exec: %v", err)
	}
}

// TestRunCommandGated: before runs once every check passed, right before
// the dispatch; a refusal ahead of it never calls it, and its error sends
// nothing.
func TestRunCommandGated(t *testing.T) {
	ctx := context.Background()
	ct := cryptotest.Ciphertext(t, "s3cret")
	withSecret := command.ExecRequest{AppID: "app-1", RunID: runID, Service: "web", Argv: []string{"env"},
		Env: []command.ExecEnv{{Name: "PASS", Value: ct, Secret: true}}}
	withEnv := fakeFeatures{"srv-1": {command.FeatureExec: true, command.FeatureExecEnv: true}}
	calls := 0
	before := func(context.Context) error { calls++; return nil }
	for name, c := range map[string]struct {
		f   fakeFeatures
		req command.ExecRequest
	}{
		"bad request":      {withEnv, command.ExecRequest{AppID: "app-1", RunID: "x", Service: "web", Argv: []string{"env"}}},
		"no exec_env":      {bothFeatures, withSecret},
		"no exec at all":   {fakeFeatures{}, withSecret},
		"env beside a cmd": {withEnv, command.ExecRequest{AppID: "app-1", RunID: runID, Command: "migrate", Env: withSecret.Env}},
	} {
		disp := &recordingDispatcher{}
		if _, err := newExecUseCase(disp, c.f, nil).RunCommandGated(ctx, "u", "srv-1", c.req, nil, before); err == nil {
			t.Errorf("%s: no error", name)
		}
		if calls != 0 || len(disp.all) != 0 {
			t.Fatalf("%s: before called %d times, %d dispatches", name, calls, len(disp.all))
		}
	}
	disp := &recordingDispatcher{}
	uc := newExecUseCase(disp, withEnv, nil)
	gateErr := model.Rejected("in use")
	if _, err := uc.RunCommandGated(ctx, "u", "srv-1", withSecret, nil, func(context.Context) error {
		calls++
		return gateErr
	}); !errors.Is(err, gateErr) || calls != 1 || len(disp.all) != 0 {
		t.Fatalf("a failing gate: %v, %d calls, %d dispatches", err, calls, len(disp.all))
	}
	if _, err := uc.RunCommandGated(ctx, "u", "srv-1", withSecret, nil, func(context.Context) error {
		if len(disp.all) != 0 {
			t.Error("the gate ran after the dispatch")
		}
		calls++
		return nil
	}); err != nil || calls != 2 || len(disp.all) != 1 {
		t.Fatalf("a passing gate: %v, %d calls, %d dispatches", err, calls, len(disp.all))
	}
	if got := disp.last().Payload.(command.ExecRequest); len(got.Env) != 1 || got.Env[0].Value != ct {
		t.Fatalf("dispatched %+v", got)
	}
	// RunCommand is the gate-less form.
	if _, err := uc.RunCommand(ctx, "u", "srv-1", withSecret, nil); err != nil || len(disp.all) != 2 {
		t.Fatalf("RunCommand: %v, %d dispatches", err, len(disp.all))
	}
}
