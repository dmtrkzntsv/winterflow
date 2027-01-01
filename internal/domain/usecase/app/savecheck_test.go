package app

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/logger"
)

const (
	hereID    = "0d6f3c2e-1b7a-4c8e-9f00-000000000001" // on srv-1
	elseID    = "0d6f3c2e-1b7a-4c8e-9f00-000000000002" // on another server
	hiddenID  = "0d6f3c2e-1b7a-4c8e-9f00-000000000003" // on srv-1, missing
	unknownID = "0d6f3c2e-1b7a-4c8e-9f00-000000000004"
)

// missingRepo is a catalogRepo whose GetApp leaves the app hiddenID out.
type missingRepo struct{ catalogRepo }

func (r missingRepo) GetApp(_ context.Context, id string) (model.App, error) {
	if a, ok := r.byID[id]; ok && id != hiddenID {
		return a, nil
	}
	return model.App{}, model.ErrAppNotFound
}

func newBaseUseCase(features port.ServerFeatures) (*UseCase, *recordingDispatcher) {
	disp := &recordingDispatcher{}
	return NewUseCase(&Deps{
		CommandDispatcher: disp, Features: features,
		AppRepository: missingRepo{catalogRepo{byID: map[string]model.App{
			hereID: {ID: hereID, ServerID: "srv-1"}, hiddenID: {ID: hiddenID, ServerID: "srv-1"},
			elseID: {ID: elseID, ServerID: "srv-2", Name: "Shop"},
		}}},
		Log: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}),
	}), disp
}

var withBase = fakeFeatures{"srv-1": {command.FeatureAppBase: true}}

func saveWith(uc *UseCase, appID string, check SaveCheck) (string, error) {
	id, _, err := uc.SaveAppAssigned(context.Background(), "u", "srv-1", model.App{ID: appID, Name: "demo"},
		command.AppPayload{Config: []byte(`{}`)}, false, check, nil)
	return id, err
}

func TestEditNeedsABase(t *testing.T) {
	after := []string{"save-0001"}
	for _, c := range []struct {
		name     string
		features port.ServerFeatures
		appID    string
		check    SaveCheck
		refused  bool
	}{
		{"none", withBase, hereID, SaveCheck{SaveID: "save-0002"}, true},
		{"missing app", withBase, hiddenID, SaveCheck{}, true},
		{"base", withBase, hereID, SaveCheck{Base: "b1", SaveID: "save-0002"}, false},
		{"after", withBase, hereID, SaveCheck{SaveID: "save-0002", After: after}, false},
		{"unchecked", withBase, hereID, SaveCheck{Unchecked: true}, false},
		{"older agent", fakeFeatures{}, hereID, SaveCheck{}, false},
		{"app the API does not know", withBase, unknownID, SaveCheck{}, false},
		{"new app", withBase, "", SaveCheck{}, false},
	} {
		uc, disp := newBaseUseCase(c.features)
		_, err := saveWith(uc, c.appID, c.check)
		if c.refused {
			if !errors.Is(err, model.ErrConflict) || err.Error() != "Reload the page and try again." || len(disp.all) != 0 {
				t.Errorf("%s: err %v, %d sent", c.name, err, len(disp.all))
			}
			continue
		}
		if err != nil || len(disp.all) != 1 {
			t.Errorf("%s: err %v, %d sent", c.name, err, len(disp.all))
			continue
		}
		req := disp.last().Payload.(command.SaveAppRequest)
		got := SaveCheck{Base: req.Base, SaveID: req.SaveID, After: req.After, Unchecked: req.Unchecked}
		if !reflect.DeepEqual(got, c.check) || req.Create != (c.appID == "") {
			t.Errorf("%s: sent %+v, create %v", c.name, got, req.Create)
		}
	}
}

// A save of the API's own is compared with nothing, whatever it carries.
func TestUncheckedSaveSendsNothingElse(t *testing.T) {
	uc, disp := newBaseUseCase(withBase)
	if _, err := saveWith(uc, "", SaveCheck{Base: "b1", SaveID: "save-0002", After: []string{"save-0001"}, Unchecked: true}); err != nil {
		t.Fatal(err)
	}
	if r := disp.last().Payload.(command.SaveAppRequest); !r.Unchecked || r.Create || r.Base != "" || r.SaveID != "" || r.After != nil {
		t.Fatalf("sent %+v", r)
	}
}

// When nobody can say whether the edit needs a base, nothing is sent.
func TestEditFailsClosed(t *testing.T) {
	uc, disp := newBaseUseCase(withBase)
	uc.repo = catalogRepo{err: errors.New("database is closed")}
	if _, err := saveWith(uc, hereID, SaveCheck{}); err == nil || len(disp.all) != 0 {
		t.Fatalf("save: err %v, %d sent", err, len(disp.all))
	}
	if _, err := saveWith(uc, "", SaveCheck{NewAppID: unknownID}); err == nil || len(disp.all) != 0 {
		t.Fatalf("create: err %v, %d sent", err, len(disp.all))
	}
	if _, err := uc.RenameApp(context.Background(), "u", "srv-1", hereID, "n", ""); err == nil || len(disp.all) != 0 {
		t.Fatalf("rename: err %v, %d sent", err, len(disp.all))
	}
}

func TestRenameNeedsABase(t *testing.T) {
	rename := func(uc *UseCase, base string) error {
		_, err := uc.RenameApp(context.Background(), "u", "srv-1", hereID, "n", base)
		return err
	}
	uc, disp := newBaseUseCase(withBase)
	if err := rename(uc, ""); !errors.Is(err, ErrReloadPage) || len(disp.all) != 0 {
		t.Fatalf("without a base: %v, %d sent", err, len(disp.all))
	}
	if err := rename(uc, "b1"); err != nil || disp.last().Payload.(command.RenameAppRequest).Base != "b1" {
		t.Fatalf("with one: %v, %+v", err, disp.all)
	}
	uc, _ = newBaseUseCase(fakeFeatures{})
	if err := rename(uc, ""); err != nil {
		t.Fatalf("older agent: %v", err)
	}
}

func TestNewAppID(t *testing.T) {
	retry := []string{"save-0001"}
	var taken string
	for _, c := range []struct {
		name, appID string
		check       SaveCheck
		class       error
	}{
		{"new", "", SaveCheck{NewAppID: unknownID}, nil},
		{"sent again before the API knows it", "", SaveCheck{NewAppID: unknownID, After: retry}, nil},
		{"sent again", "", SaveCheck{NewAppID: hereID, After: retry}, nil},
		{"an app of this server", "", SaveCheck{NewAppID: hereID}, model.ErrConflict},
		{"another server's", "", SaveCheck{NewAppID: elseID}, model.ErrConflict},
		{"another server's, as a retry", "", SaveCheck{NewAppID: elseID, After: retry}, model.ErrConflict},
		{"missing", "", SaveCheck{NewAppID: hiddenID, After: retry}, model.ErrConflict},
		{"with an app id", hereID, SaveCheck{Base: "b1", NewAppID: unknownID}, model.ErrRejected},
		{"no uuid", "", SaveCheck{NewAppID: "my-app"}, model.ErrRejected},
		{"upper case", "", SaveCheck{NewAppID: strings.ToUpper(unknownID)}, model.ErrRejected},
		{"urn", "", SaveCheck{NewAppID: "urn:uuid:" + unknownID}, model.ErrRejected},
	} {
		for _, features := range []port.ServerFeatures{withBase, fakeFeatures{}} {
			uc, disp := newBaseUseCase(features)
			id, err := saveWith(uc, c.appID, c.check)
			if c.class != nil {
				if !errors.Is(err, c.class) || id != "" || len(disp.all) != 0 {
					t.Errorf("%s: id %q, err %v, %d sent", c.name, id, err, len(disp.all))
				}
				if c.class == model.ErrConflict {
					// One text: it must not say what the id belongs to.
					if taken == "" {
						taken = err.Error()
					}
					if err.Error() != taken {
						t.Errorf("%s: %q, want %q", c.name, err, taken)
					}
				}
				continue
			}
			if err != nil || id != c.check.NewAppID {
				t.Errorf("%s: id %q, err %v", c.name, id, err)
				continue
			}
			if r := disp.last().Payload.(command.SaveAppRequest); !r.Create || r.App.AppID != id || !reflect.DeepEqual(r.After, c.check.After) {
				t.Errorf("%s: sent %+v", c.name, r)
			}
		}
	}
}

// An instance's app that was never confirmed is in no catalog yet.
func TestNewAppIDOfAnInstanceIsRefused(t *testing.T) {
	uc, disp := newBaseUseCase(withBase)
	uc.instances = &fakeLinks{live: map[string]string{"srv-1/" + unknownID: "Shop"}}
	if _, err := saveWith(uc, "", SaveCheck{NewAppID: unknownID}); !errors.Is(err, model.ErrManagedByTemplate) || len(disp.all) != 0 {
		t.Fatalf("err %v, %d sent", err, len(disp.all))
	}
}

func TestSaveIDsAreCheckedBeforeClaiming(t *testing.T) {
	many := make([]string, command.MaxSaveAfter+1)
	for i := range many {
		many[i] = "save-0001"
	}
	for name, check := range map[string]SaveCheck{
		"save_id": {SaveID: "no"}, "after": {After: []string{"a b c d e f"}}, "too many": {After: many}, "new_app_id": {NewAppID: "x"},
	} {
		uc, f := newTunnelUseCase()
		_, _, err := uc.SaveAppGated(context.Background(), "u", "srv-1", model.App{Name: "demo"},
			command.AppPayload{Config: []byte(tunnelConfig)}, false, check, nil, nil)
		if !errors.Is(err, model.ErrRejected) || len(f.calls) != 0 {
			t.Errorf("%s: err %v, calls %q", name, err, f.calls)
		}
	}
}

// The addresses a save leaves out lose their grace once it went through: not
// when it is sent, refused or lost.
func TestRefusedSaveKeepsEarlierGrace(t *testing.T) {
	for _, config := range []string{tunnelConfig, `{"name":"demo"}`} {
		kept := "[]"
		if config == tunnelConfig {
			kept = "[blog.example.com]"
		}
		for name, c := range map[string]struct {
			res  port.CommandResult
			want []string
		}{
			"refused":    {port.CommandResult{Error: command.StaleAppText}, nil},
			"lost":       {port.CommandResult{Error: bus.ErrDeliveryFailed}, nil},
			"saved":      {port.CommandResult{Success: true}, []string{"grace srv-1 app-1 " + kept}},
			"unreadable": {port.CommandResult{Success: true, Payload: []byte("{")}, []string{"grace srv-1 app-1 " + kept}},
		} {
			uc, f := newTunnelUseCase()
			if _, err := saveTunnel(uc, config, false, nil); err != nil {
				t.Fatal(err)
			}
			for _, call := range f.calls {
				if strings.HasPrefix(call, "grace ") {
					t.Errorf("%s: the grace ended before the answer: %q", name, f.calls)
				}
			}
			f.calls = nil
			f.sent.OnResult(c.res)
			t.Run(name, func(t *testing.T) { f.want(t, c.want...) })
		}
	}
}

// The form of a new app sends its create again under the same id, and the
// first one may still be under way: no failure of either ends a grace.
func TestRefusedCreateUnderAChosenIDKeepsTheGrace(t *testing.T) {
	broken := errors.New("redis is down")
	for _, id := range []string{hereID, unknownID} {
		for _, failing := range []string{"gate", "send", "agent"} {
			uc, f := newTunnelUseCase()
			uc.repo = missingRepo{catalogRepo{byID: map[string]model.App{hereID: {ID: hereID, ServerID: "srv-1"}}}}
			var gate func(context.Context) error
			switch failing {
			case "gate":
				gate = func(context.Context) error { return broken }
			case "send":
				f.sendErr = broken
			}
			_, _, err := uc.SaveAppGated(context.Background(), "u", "srv-1", model.App{Name: "demo"},
				command.AppPayload{Config: []byte(tunnelConfig)}, false, SaveCheck{NewAppID: id, After: []string{"save-0001"}}, nil, gate)
			if failing == "agent" && err == nil {
				f.sent.OnResult(port.CommandResult{Error: "refused"})
			} else if !errors.Is(err, broken) {
				t.Fatalf("%s: err = %v", failing, err)
			}
			if slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "grace ") }) {
				t.Errorf("app %s, %s: calls = %q", id, failing, f.calls)
			}
		}
	}
}
