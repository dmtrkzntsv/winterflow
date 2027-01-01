package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

func TestRecoveryKeys(t *testing.T) {
	ctx := context.Background()
	hash := strings.Repeat("5e", 32)
	key := command.RecoveryCreateRequest{ID: "0d6f3c2e", Label: " laptop ", Hash: hash, MadeBy: "a@example.test"}
	calls := func(uc *UseCase, key command.RecoveryCreateRequest, id string) map[string]func() (string, error) {
		return map[string]func() (string, error){
			"list":   func() (string, error) { return uc.ListRecoveryKeys(ctx, "u", "srv-1") },
			"create": func() (string, error) { return uc.CreateRecoveryKey(ctx, "u", "srv-1", key) },
			"delete": func() (string, error) { return uc.DeleteRecoveryKey(ctx, "u", "srv-1", id) },
		}
	}

	disp := &recordingDispatcher{}
	for name, call := range calls(newExecUseCase(disp, bothFeatures, nil), key, key.ID) {
		if _, err := call(); !errors.Is(err, ErrAgentTooOld) {
			t.Errorf("%s without the feature: %v", name, err)
		}
	}
	uc := newExecUseCase(disp, fakeFeatures{"srv-1": {command.FeatureRecoveryKeys: true}}, nil)
	bad := key
	bad.Hash = strings.ToUpper(hash)
	for name, call := range calls(uc, bad, "x") {
		if name == "list" {
			continue
		}
		if _, err := call(); !errors.Is(err, model.ErrRejected) || strings.Contains(strings.ToLower(err.Error()), "5e5e") {
			t.Errorf("bad %s: %v", name, err)
		}
	}
	if len(disp.all) != 0 {
		t.Fatalf("%d refused commands were sent", len(disp.all))
	}

	want := key
	want.Label = "laptop"
	for name, payload := range map[string]any{
		"list": command.RecoveryListRequest{}, "create": want, "delete": command.RecoveryDeleteRequest{ID: key.ID},
	} {
		reqID, err := calls(uc, key, key.ID)[name]()
		in := disp.last()
		if err != nil || reqID != "req-recovery."+name || in.AgentID != "srv-1" || in.UserID != "u" || in.Payload != payload {
			t.Errorf("%s: %q, %v, sent %+v", name, reqID, err, in)
		}
	}
}
