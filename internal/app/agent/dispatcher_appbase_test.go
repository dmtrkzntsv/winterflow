package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/grpc/proto"
)

func TestDispatcherChecksSaves(t *testing.T) {
	if !Features(false)[command.FeatureAppBase] {
		t.Fatal("app_base is not reported")
	}
	d := newTestDispatcher(t)
	// send answers the refusal's text, "" when the command went through.
	send := func(typ command.Type, in, out any) string {
		t.Helper()
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		resp := d.Dispatch(context.Background(), envelope(string(typ), raw))
		if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
			return resp.Base.Detail
		}
		if err := json.Unmarshal(resp.Payload, out); err != nil {
			t.Fatal(err)
		}
		return ""
	}
	save := func(name string, in command.SaveAppRequest) string {
		t.Helper()
		in.Draft = true // no Docker here
		in.App = command.AppPayload{AppID: "a1", Config: []byte(`{"name":"` + name + `","files":[{"filename":"compose.yml"}]}`),
			Files: []command.ContentItem{{Name: "compose.yml", Content: []byte("services: {}\n")}}}
		return send(command.TypeAppSave, in, &command.SaveAppResponse{})
	}
	get := func() (got command.GetAppResponse) {
		t.Helper()
		if msg := send(command.TypeAppGet, command.GetAppRequest{AppID: "a1"}, &got); msg != "" {
			t.Fatal(msg)
		}
		return got
	}
	ok := func(what, msg string) {
		t.Helper()
		if msg != "" {
			t.Fatalf("%s: %s", what, msg)
		}
	}

	ok("create", save("one", command.SaveAppRequest{Create: true, SaveID: "save-0001"}))
	if msg := save("one", command.SaveAppRequest{Create: true, SaveID: "save-0002"}); msg != "This app was already created. Open it to change it." {
		t.Fatalf("created twice: %q", msg)
	}
	base := get().Base
	ok("with base", save("two", command.SaveAppRequest{Base: base, SaveID: "save-0002"}))
	if msg := save("three", command.SaveAppRequest{Base: base, SaveID: "save-0003"}); msg != command.StaleAppText {
		t.Fatalf("stale: %q", msg)
	}
	ok("retried", save("three", command.SaveAppRequest{Base: base, SaveID: "save-0003", After: []string{"save-0002"}}))
	ok("unchecked", save("four", command.SaveAppRequest{Unchecked: true}))
	ok("old control plane", save("five", command.SaveAppRequest{}))
	if msg := save("six", command.SaveAppRequest{SaveID: "../x"}); !strings.Contains(msg, "The save id is not valid.") {
		t.Fatalf("save id: %q", msg)
	}

	if msg := send(command.TypeAppRename, command.RenameAppRequest{AppID: "a1", Name: "x", Base: base}, nil); msg != command.StaleAppText {
		t.Fatalf("stale rename: %q", msg)
	}
	var renamed command.RenameAppResponse
	ok("rename", send(command.TypeAppRename, command.RenameAppRequest{AppID: "a1", Name: "x", Base: get().Base}, &renamed))
	if renamed.Base == "" || renamed.Base != get().Base {
		t.Fatalf("rename answered %q", renamed.Base)
	}
}
