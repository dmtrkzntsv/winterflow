package dockercompose

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"testing"

	"winterflow/internal/domain/command"
)

// With the apps folder gone (a disk no longer mounted), no command makes
// it again: a save refuses, and every other one finds no app.
func TestNoCommandRecreatesTheAppsFolder(t *testing.T) {
	r := newTestRepo(t)
	recordCompose(r)
	r.probePort = func(string, int, string) error { return nil }
	hash, err := r.saveWithoutDeploy(exposePayload("app-1", exposeCompose, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(r.cfg.GetAppsDataDir()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"save":     func() error { _, err := r.SaveApp(ctx, exposePayload("app-1", exposeCompose, "")); return err },
		"draft":    func() error { _, err := r.SaveAppDraft(ctx, exposePayload("app-2", exposeCompose, "")); return err },
		"start":    func() error { return r.StartApp(ctx, "app-1") },
		"stop":     func() error { return r.StopApp(ctx, "app-1") },
		"restart":  func() error { return r.RestartApp(ctx, "app-1") },
		"update":   func() error { return r.UpdateApp(ctx, "app-1") },
		"rollback": func() error { _, err := r.Rollback(ctx, "app-1", hash); return err },
		"rename":   func() error { return r.RenameApp(ctx, "app-1", "other") },
		"backups":  func() error { _, err := r.UpdateBackups(ctx, "app-1", nil, ""); return err },
		"reload":   func() error { _, _, err := r.ReloadSharedVars(ctx, "app-1"); return err },
		"restore": func() error {
			_, err := r.RestoreBackup(ctx, RestoreJob{AppID: "app-1", Backup: "db", Point: "x"})
			return err
		},
		"get":     func() error { _, err := r.GetApp(ctx, "app-1"); return err },
		"logs":    func() error { _, err := r.GetLogs(ctx, command.GetLogsRequest{AppID: "app-1"}); return err },
		"sources": func() error { r.RefreshDueSources(ctx); return nil },
		"status":  func() error { _, err := r.StatusReport(ctx); return err },
		"delete":  func() error { _, err := r.DeleteApp(ctx, "app-1", false, false); return err },
	} {
		_ = call()
		if _, err := os.Stat(r.cfg.GetAppsDataDir()); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s made the apps folder again: %v", name, err)
		}
	}
	if _, err := r.SaveApp(ctx, exposePayload("app-1", exposeCompose, "")); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("save: %v", err)
	}
}
