package app

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/port"
)

var serverFeatures = fakeFeatures{"srv-1": {command.FeatureExec: true, command.FeatureSettings: true, command.FeatureSettingsServer: true}}

// The server sections need an agent that knows them; exec alone does not.
func TestSaveNeedsSettingsServer(t *testing.T) {
	ctx := context.Background()
	disp := &recordingDispatcher{}
	uc := newExecUseCase(disp, bothFeatures, &fakeSettings{})
	backups := command.BackupSettingsInput{RetentionDays: 30}
	exec := command.DefaultExecSettings()
	for _, req := range []command.SettingsSaveRequest{
		{Backups: &backups},
		{Exec: &exec, Backups: &backups},
	} {
		if _, err := uc.SaveSettings(ctx, "u", "srv-1", req); !errors.Is(err, ErrAgentTooOld) {
			t.Fatalf("%+v without settings_server: %v", req, err)
		}
	}
	if len(disp.all) != 0 {
		t.Fatalf("%d dispatches", len(disp.all))
	}

	// Out of range is refused before the feature is looked at.
	bad := command.BackupSettingsInput{RetentionDays: -1}
	if _, err := newExecUseCase(disp, serverFeatures, nil).SaveSettings(ctx, "u", "srv-1",
		command.SettingsSaveRequest{Backups: &bad}); err == nil || errors.Is(err, ErrAgentTooOld) {
		t.Fatalf("retention -1: %v", err)
	}
	// An agent with the feature gets the save, with the check on its answer.
	if _, err := newExecUseCase(disp, serverFeatures, nil).SaveSettings(ctx, "u", "srv-1",
		command.SettingsSaveRequest{Backups: &backups, Bases: map[string]string{"backups": "b1"}}); err != nil {
		t.Fatal(err)
	}
	in := disp.last()
	if in.Type != command.TypeSettingsSave || in.Check == nil {
		t.Fatalf("dispatched %+v", in)
	}
	if req := in.Payload.(command.SettingsSaveRequest); req.Bases["backups"] != "b1" || req.Backups.RetentionDays != 30 {
		t.Fatalf("payload %+v", req)
	}
}

// An agent with only the settings feature still saves exec, and its answer
// (no rev, exec alone) is stored.
func TestExecSaveStillWorksOnOlderAgent(t *testing.T) {
	ctx := context.Background()
	old := command.SettingsResponse{Settings: command.Settings{Exec: command.ExecSettings{TimeoutSeconds: 60, OutputBytes: 1 << 20, PerApp: 2, PerServer: 10}}}
	payload, _ := json.Marshal(old)
	disp := &answeringDispatcher{answer: func(port.DispatchInput) *port.CommandResult {
		return &port.CommandResult{Success: true, Payload: payload}
	}}
	repo := &fakeSettings{}
	uc := newExecUseCase(disp, bothFeatures, repo)
	exec := old.Settings.Exec
	if _, err := uc.SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{Exec: &exec}); err != nil {
		t.Fatal(err)
	}
	if disp.last().Check != nil {
		t.Fatal("an exec save checks the answer")
	}
	if !reflect.DeepEqual(repo.rows["srv-1"], old) {
		t.Fatalf("stored %+v, want %+v", repo.rows["srv-1"], old)
	}
}

// A save of the server sections answered without rev (an agent that
// ignored them) fails and changes nothing; exec alone still succeeds.
func TestAnswerWithoutRevFails(t *testing.T) {
	ctx := context.Background()
	stored := command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}, Rev: "abc"}
	repo := &fakeSettings{rows: map[string]command.SettingsResponse{"srv-1": stored}}
	payload, _ := json.Marshal(command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}})
	var seen []port.CommandResult
	disp := &answeringDispatcher{answer: func(port.DispatchInput) *port.CommandResult {
		return &port.CommandResult{Success: true, Payload: payload}
	}}
	uc := newExecUseCase(observing{disp, &seen}, serverFeatures, repo)

	ingress := command.IngressSettingsInput(command.DefaultIngressSettings())
	if _, err := uc.SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{Ingress: &ingress}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Success || seen[0].Error != ErrAgentTooOld.Error() || seen[0].Payload != nil {
		t.Fatalf("the caller saw %+v", seen)
	}
	if !reflect.DeepEqual(repo.rows["srv-1"], stored) {
		t.Fatalf("the row changed: %+v", repo.rows["srv-1"])
	}

	exec := command.DefaultExecSettings()
	if _, err := uc.SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{Exec: &exec}); err != nil {
		t.Fatal(err)
	}
	if !seen[1].Success || repo.rows["srv-1"].Rev != "" {
		t.Fatalf("exec alone: %+v, row %+v", seen[1], repo.rows["srv-1"])
	}

	// An answer with rev is stored.
	withRev := command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings(),
		Ingress: &command.IngressSettings{RateLimitRPS: 50, RateLimitBurst: 100, TrustedProxies: []string{}}}}.WithRev()
	payload, _ = json.Marshal(withRev)
	if _, err := uc.SaveSettings(ctx, "u", "srv-1", command.SettingsSaveRequest{Ingress: &ingress}); err != nil {
		t.Fatal(err)
	}
	if !seen[2].Success || !reflect.DeepEqual(repo.rows["srv-1"], withRev) {
		t.Fatalf("with rev: %+v, row %+v", seen[2], repo.rows["srv-1"])
	}
}

// observing wraps a dispatcher and appends every result the caller's
// OnResult sees, after the use case's own hook.
type observing struct {
	port.CommandDispatcher
	seen *[]port.CommandResult
}

func (o observing) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	own := in.OnResult
	in.OnResult = func(res port.CommandResult) {
		if own != nil {
			own(res)
		}
		*o.seen = append(*o.seen, res)
	}
	return o.CommandDispatcher.Dispatch(ctx, in)
}
