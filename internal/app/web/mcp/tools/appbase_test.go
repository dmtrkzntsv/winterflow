package tools_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/transport/codec"
)

const baseApp = "0195f000-0000-7000-8000-000000000001"

// comparing gives u's server the app baseApp and an agent that compares an
// edit with what it was based on.
func (e *env) comparing(t *testing.T, u user) {
	t.Helper()
	ctx := dbtest.Ctx(t)
	if _, err := e.deps.ServerRepository.SaveCapabilities(ctx, u.serverID, nil, map[string]bool{command.FeatureAppBase: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.deps.AppRepository.SaveApp(ctx, model.App{ID: baseApp, ServerID: u.serverID, Name: "web", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// TestEditNeedsBase: an edit of an app the server has carries the base
// get_app answered; without one the answer says where to get it, and nothing
// is sent.
func TestEditNeedsBase(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.comparing(t, alice)
	e.agent.on(command.TypeAppGet, func(json.RawMessage) reply {
		return reply{Payload: command.GetAppResponse{App: command.AppPayload{AppID: baseApp, Config: []byte(`{}`)}, Base: "b1"}}
	})
	saves, renames := make(chan command.SaveAppRequest, 4), make(chan command.RenameAppRequest, 4)
	e.agent.on(command.TypeAppSave, func(raw json.RawMessage) reply {
		var in command.SaveAppRequest
		_ = codec.DecodePayload(raw, &in)
		saves <- in
		return reply{Payload: command.SaveAppResponse{AppID: in.App.AppID, Revision: "rev-1"}}
	})
	e.agent.on(command.TypeAppRename, func(raw json.RawMessage) reply {
		var in command.RenameAppRequest
		_ = codec.DecodePayload(raw, &in)
		renames <- in
		return reply{Payload: command.RenameAppResponse{AppID: in.AppID, Name: in.Name, Base: "b3"}}
	})
	s := e.session(t, alice)
	args := func(base string) map[string]any {
		a := map[string]any{"server_id": alice.serverID, "app_id": baseApp, "name": "web",
			"files": []map[string]any{{"name": "compose.yml", "content": compose}}}
		if base != "" {
			a["base"] = base
		}
		return a
	}
	for _, tool := range []string{"save_app", "rename_app"} {
		a := args("")
		if tool == "rename_app" {
			delete(a, "files")
		}
		text, isErr := call(t, s, tool, a)
		if !isErr || !strings.Contains(text, "call get_app and pass its base to "+tool) || strings.Contains(text, "Reload") {
			t.Fatalf("%s without a base = %q (isError %v)", tool, text, isErr)
		}
	}
	if n := e.agent.total(); n != 0 {
		t.Fatalf("the agent received %d commands", n)
	}

	var got struct {
		Base string `json:"base"`
	}
	ok(t, s, "get_app", map[string]any{"server_id": alice.serverID, "app_id": baseApp}, &got)
	if got.Base != "b1" {
		t.Fatalf("get_app's base = %q", got.Base)
	}
	var out map[string]any
	ok(t, s, "save_app", args(got.Base), &out)
	if in := <-saves; in.Base != "b1" || in.Create || in.Unchecked {
		t.Fatalf("the agent got %+v", in)
	}
	ok(t, s, "rename_app", map[string]any{"server_id": alice.serverID, "app_id": baseApp, "name": "shop", "base": "b2"}, &out)
	if in := <-renames; in.Base != "b2" {
		t.Fatalf("the agent got %+v", in)
	}

	// A new app needs none, and one sent without an id is a slip.
	a := args("b1")
	delete(a, "app_id")
	if text, isErr := call(t, s, "save_app", a); !isErr || !strings.Contains(text, "send its app_id") {
		t.Fatalf("save_app with a base and no app_id = %q (isError %v)", text, isErr)
	}
	delete(a, "base")
	ok(t, s, "save_app", a, &out)
	if in := <-saves; !in.Create || in.App.AppID == "" {
		t.Fatalf("a create sent %+v", in)
	}
}

// TestFailedEditSaysReadAgain: after a failed save or rename the base may be
// old, so the answer, and get_command_result's, point at get_app.
func TestFailedEditSaysReadAgain(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.comparing(t, alice)
	s := e.session(t, alice)
	save := map[string]any{"server_id": alice.serverID, "app_id": baseApp, "name": "web", "base": "b1",
		"files": []map[string]any{{"name": "compose.yml", "content": compose}}}
	rename := map[string]any{"server_id": alice.serverID, "app_id": baseApp, "name": "web", "base": "b1"}

	for _, msg := range []string{command.StaleAppText, "docker compose up: port is already allocated"} {
		fails := func(json.RawMessage) reply { return reply{Err: msg} }
		e.agent.on(command.TypeAppSave, fails)
		e.agent.on(command.TypeAppRename, fails)
		for tool, args := range map[string]map[string]any{"save_app": save, "rename_app": rename} {
			text, isErr := call(t, s, tool, args)
			if !isErr || !strings.Contains(text, "call get_app again") || strings.Contains(text, "Reload") {
				t.Errorf("%s after %q = %q (isError %v)", tool, msg, text, isErr)
			}
		}
	}

	e.agent.delay(command.TypeAppSave, wait+700*time.Millisecond)
	var running struct {
		Status    string `json:"status"`
		RequestID string `json:"request_id"`
	}
	ok(t, s, "save_app", save, &running)
	if running.Status != "running" {
		t.Fatalf("slow save = %+v", running)
	}
	text, isErr := call(t, s, "get_command_result", map[string]any{"request_id": running.RequestID})
	if !isErr || !strings.Contains(text, "already allocated") || !strings.Contains(text, "call get_app with the app_id save_app answered") ||
		!strings.Contains(text, "leave base out only if the server has no such app") {
		t.Fatalf("get_command_result = %q (isError %v)", text, isErr)
	}
}

// TestMissingBaseKeepsTheSecretRequest: the refusal comes before the request
// is used.
func TestMissingBaseKeepsTheSecretRequest(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.comparing(t, alice)
	s := e.session(t, alice)
	asked, raw := askSecrets(t, e, alice, map[string]any{"app_id": baseApp, "names": []string{"API_KEY"}})
	e.submit(t, alice, raw, map[string]string{"API_KEY": "k"})
	args := map[string]any{"server_id": alice.serverID, "app_id": baseApp, "name": "web", "secrets_from": asked.RequestID,
		"files": []map[string]any{{"name": "compose.yml", "content": secretCompose}}}
	if text, isErr := call(t, s, "save_app", args); !isErr || !strings.Contains(text, "call get_app") {
		t.Fatalf("save_app without a base = %q (isError %v)", text, isErr)
	}
	if st := secretStatus(t, e, alice, asked.RequestID); st != "submitted" {
		t.Fatalf("the request is %s", st)
	}
	args["base"] = "b1"
	var out map[string]any
	ok(t, s, "save_app", args, &out)
}
