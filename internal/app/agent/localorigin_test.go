package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/logger"
)

// A delete from the local UI that is refused has not stopped the app's backups:
// forgetting them comes before the delete.
func TestRefusedLocalDeleteKeepsTheBackups(t *testing.T) {
	for name, c := range map[string]struct{ config, want string }{
		"instance":   {`{"name":"demo","instance":{"key":"k"}}`, "Change this in Winterflow cloud."},
		"unreadable": {`null`, "The app's configuration can't be read, so the app can't be changed in the local UI."},
	} {
		t.Run(name, func(t *testing.T) {
			d := newTestDispatcher(t)
			fb := &fakeBackups{}
			d.SetBackups(fb)
			path := filepath.Join(os.Getenv("AGENT_DATA_DIR"), "apps-data", "app-1", ".winterflow", "config.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(c.config), 0o644); err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(command.DeleteAppRequest{AppID: "app-1"})
			resp := NewLocalRunner(d).Dispatch(context.Background(), envelope(string(command.TypeAppDelete), payload))
			if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || resp.Base.Detail != c.want {
				t.Errorf("answer %+v, want %q", resp.Base, c.want)
			}
			if len(fb.forgets) != 0 {
				t.Errorf("the backups of %v were forgotten", fb.forgets)
			}
			if _, err := os.Stat(path); err != nil {
				t.Error(err)
			}
		})
	}
}

// A restore runs on the scheduler, which knows nothing of who asked: what the
// local UI may not restore is refused before, and who asked is logged.
func TestLocalRestoreIsCheckedFirst(t *testing.T) {
	d := newTestDispatcher(t)
	var out bytes.Buffer
	d.log = &logger.Logger{Logger: slog.New(slog.NewTextHandler(&out, nil))}
	fb := &fakeBackups{}
	d.SetBackups(fb)
	payload, _ := json.Marshal(command.RestoreBackupRequest{AppID: "app-1", Backup: "db", Point: "20261011T120000Z-manual"})
	req := envelope(string(command.TypeBackupRestore), payload)
	if resp := NewLocalRunner(d).Dispatch(context.Background(), req); !strings.Contains(resp.Base.Detail, "app-1 not found") || len(fb.restores) != 0 {
		t.Errorf("local: %+v, restores %v", resp.Base, fb.restores)
	}
	if !strings.Contains(out.String(), "action=restore origin=local") {
		t.Errorf("log: %s", out.String())
	}
	out.Reset()
	d.Dispatch(context.Background(), req)
	if len(fb.restores) != 1 || strings.Contains(out.String(), "origin=local") {
		t.Errorf("cloud: restores %v, log %s", fb.restores, out.String())
	}
}

// Who asked reaches every change of an app through its handler: each one is
// refused for an app made from a template, or whose configuration can't be read.
func TestLocalChangesAreRefusedThroughTheirHandlers(t *testing.T) {
	const owned = "Change this in Winterflow cloud."
	const unreadable = "The app's configuration can't be read, so the app can't be changed in the local UI."
	app := command.AppPayload{AppID: "app-1", Config: []byte(`{"name":"demo","files":[{"filename":"compose.yml"}]}`),
		Files: []command.ContentItem{{Name: "compose.yml", Content: []byte("services: {}\n")}}}
	changes := []struct {
		typ      command.Type
		req      any
		instance string // the answer for an app made from a template; "" is not tried
	}{
		{command.TypeAppSave, command.SaveAppRequest{App: app, Draft: true}, owned},
		{command.TypeAppRename, command.RenameAppRequest{AppID: "app-1", Name: "other"}, owned},
		{command.TypeAppRollback, command.RollbackAppRequest{AppID: "app-1", Hash: strings.Repeat("ab", 20)}, owned},
		{command.TypeAppDelete, command.DeleteAppRequest{AppID: "app-1"}, owned},
		{command.TypeAppControl, command.ControlAppRequest{AppID: "app-1", Action: command.ControlUpdate}, owned},
		{command.TypeBackupUpdate, command.UpdateBackupsRequest{AppID: "app-1"}, ""},
	}
	d := newTestDispatcher(t)
	path := filepath.Join(os.Getenv("AGENT_DATA_DIR"), "apps-data", "app-1", ".winterflow", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		for config, want := range map[string]string{`{"name":"demo","instance":{"key":"k"}}`: c.instance, `null`: unreadable} {
			if want == "" {
				continue
			}
			if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(c.req)
			resp := NewLocalRunner(d).Dispatch(context.Background(), envelope(string(c.typ), payload))
			if resp.Base.ResponseCode == proto.ResponseCode_RESPONSE_CODE_SUCCESS || resp.Base.Detail != want {
				t.Errorf("%s of %s: %+v, want %q", c.typ, config, resp.Base, want)
			}
		}
	}

	// One that is allowed says in the history where it was made.
	app.AppID = "app-2"
	payload, _ := json.Marshal(command.SaveAppRequest{App: app, Draft: true, Create: true, SaveID: "save-0001"})
	if resp := NewLocalRunner(d).Dispatch(context.Background(), envelope(string(command.TypeAppSave), payload)); resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS {
		t.Fatalf("save: %+v", resp.Base)
	}
	revisions, _, err := d.orch.Revisions(context.Background(), "app-2")
	if err != nil || len(revisions) != 1 || revisions[0].Subject != "save demo (local UI)" {
		t.Errorf("history %+v, %v", revisions, err)
	}
}
