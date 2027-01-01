package dockercompose

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"

	"winterflow/internal/domain/command"
)

// restart is a new repository over r's folders, as the next agent start.
func restart(r *Repository) *Repository { return NewRepository(r.cfg, r.log) }

// readMarkFiles is the ids in the two marks, "" for one that isn't there.
func readMarkFiles(t *testing.T, r *Repository) (beside, inside string) {
	t.Helper()
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	return read(filepath.Join(r.cfg.GetHubCertDir(), "apps-folder.mark")), read(filepath.Join(r.cfg.GetAppsDataDir(), ".mark"))
}

// putApp writes an app's folder with the config given, without a commit.
func putApp(t *testing.T, r *Repository, appID, config string) {
	t.Helper()
	dir := filepath.Join(r.appDataDir(appID), ".winterflow")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
}

// unmount replaces the apps folder by an empty one, as a mount point whose
// disk is not there; the returned func brings the disk back.
func unmount(t *testing.T, r *Repository) (mount func()) {
	t.Helper()
	dir := r.cfg.GetAppsDataDir()
	if err := os.Rename(dir, dir+".disk"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".disk", dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAppsFolderMarkFirstStart(t *testing.T) {
	r := newTestRepo(t)
	beside, inside := readMarkFiles(t, r)
	if len(beside) < 32 || beside != inside {
		t.Fatalf("marks = %q and %q, want one random id", beside, inside)
	}
	apps, unreadable, err := r.ListApps(context.Background())
	if err != nil || len(apps) != 0 || len(unreadable) != 0 {
		t.Fatalf("a new server's list = %v %v %v", apps, unreadable, err)
	}
	if b, i := readMarkFiles(t, restart(r)); b != beside || i != inside {
		t.Fatalf("the next start changed the marks: %q %q", b, i)
	}
}

func TestUpgradeMarksExistingApps(t *testing.T) {
	data := t.TempDir()
	t.Setenv("AGENT_DATA_DIR", data)
	dir := filepath.Join(data, "apps-data", "app-1", ".winterflow")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"name":"a"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	r := newTestRepoIn(t)
	if beside, inside := readMarkFiles(t, r); beside == "" || beside != inside {
		t.Fatalf("marks = %q and %q", beside, inside)
	}
}

// An upgrade with the apps' disk not mounted: the links in apps/ say that
// there are apps, so the empty folder is not taken for the good one.
func TestUpgradeDoesNotMarkAnEmptyFolderWithAppLinks(t *testing.T) {
	data := t.TempDir()
	t.Setenv("AGENT_DATA_DIR", data)
	if err := os.MkdirAll(filepath.Join(data, "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../apps-data/app-1", filepath.Join(data, "apps", "a")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	r := newTestRepoIn(t)
	if beside, inside := readMarkFiles(t, r); beside != "" || inside != "" {
		t.Fatalf("marks = %q and %q, want none", beside, inside)
	}
	// Nor after a list, which as before finds no app.
	for range 2 {
		if apps, _, err := r.ListApps(context.Background()); err != nil || len(apps) != 0 {
			t.Fatalf("list = %v %v", apps, err)
		}
	}
	if beside, inside := readMarkFiles(t, r); beside != "" || inside != "" {
		t.Fatalf("marks after a list = %q and %q, want none", beside, inside)
	}
	// The disk is there: both marks, without a restart.
	putApp(t, r, "app-1", `{"name":"a"}`)
	if _, _, err := r.ListApps(context.Background()); err != nil {
		t.Fatal(err)
	}
	if beside, inside := readMarkFiles(t, r); beside == "" || beside != inside {
		t.Fatalf("marks with the disk = %q and %q", beside, inside)
	}
}

// An apps folder with its mark and no first mark (the certificate folder was
// removed, as an uninstall beside a standalone does) gives its id back.
func TestAppsFolderMarkComesBackBesideTheCertificate(t *testing.T) {
	r := newTestRepo(t)
	want, _ := readMarkFiles(t, r)
	if err := os.RemoveAll(r.cfg.GetHubCertDir()); err != nil {
		t.Fatal(err)
	}
	if beside, inside := readMarkFiles(t, restart(r)); beside != want || inside != want {
		t.Fatalf("marks = %q and %q, want %q", beside, inside, want)
	}
}

// Where the first mark can't be written the agent works as before the marks.
func TestAppsFolderWithoutAPlaceForTheMark(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, certs := range map[string]string{"not writable": filepath.Join(blocked, "certs"), "not set": ""} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AGENT_DATA_DIR", t.TempDir())
			t.Setenv("HUB_CERT_DIR", certs)
			r := restart(newTestRepoIn(t))
			if _, err := r.saveWithoutDeploy(exposePayload("app-1", exposeCompose, "")); err != nil {
				t.Fatal(err)
			}
			if apps, _, err := r.ListApps(context.Background()); err != nil || len(apps) != 1 {
				t.Fatalf("list = %v %v", apps, err)
			}
		})
	}
}

// assertAppsFolderLost checks a list and a save in the error state.
func assertAppsFolderLost(t *testing.T, r *Repository) {
	t.Helper()
	if _, _, err := r.ListApps(context.Background()); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("list: %v", err)
	}
	if _, err := r.saveWithoutDeploy(exposePayload("app-9", exposeCompose, "")); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("save: %v", err)
	}
}

func TestListAppsMissingFolder(t *testing.T) {
	r := newTestRepo(t)
	dir := r.cfg.GetAppsDataDir()
	if err := os.Rename(dir, dir+".disk"); err != nil {
		t.Fatal(err)
	}
	for name, repo := range map[string]*Repository{"running": r, "restarted": restart(r)} {
		assertAppsFolderLost(t, repo)
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: the folder was made again: %v", name, err)
		}
	}
}

func TestListAppsUnmarkedEmptyFolder(t *testing.T) {
	r := newTestRepo(t)
	mustSave(t, r, "app-1", exposeCompose, "")
	mount := unmount(t, r)
	// What a mount point can hold without being the apps folder: the root of
	// a fresh disk, and a bind source Docker made for a container it started.
	for _, d := range []string{"lost+found", "app-1/data"} {
		if err := os.MkdirAll(filepath.Join(r.cfg.GetAppsDataDir(), d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	again := restart(r)
	assertAppsFolderLost(t, r)
	assertAppsFolderLost(t, again)
	if _, inside := readMarkFiles(t, again); inside != "" {
		t.Fatalf("the empty folder was marked: %q", inside)
	}
	mount()
	for name, repo := range map[string]*Repository{"running": r, "restarted": again} {
		apps, unreadable, err := repo.ListApps(context.Background())
		if err != nil || len(apps) != 1 || len(unreadable) != 0 {
			t.Fatalf("%s with the disk back: %v %v %v", name, apps, unreadable, err)
		}
	}
}

func TestUnmarkedFolderWithAppsIsMarkedAgain(t *testing.T) {
	r := newTestRepo(t)
	mustSave(t, r, "app-1", exposeCompose, "")
	mark := filepath.Join(r.cfg.GetAppsDataDir(), ".mark")
	for name, spoil := range map[string]func() error{
		"gone":          func() error { return os.Remove(mark) },
		"another's":     func() error { return os.WriteFile(mark, []byte("another"), 0o644) },
		"cut by a stop": func() error { return os.WriteFile(mark, nil, 0o644) },
	} {
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		apps, _, err := restart(r).ListApps(context.Background())
		if err != nil || len(apps) != 1 {
			t.Fatalf("%s: list = %v %v", name, apps, err)
		}
		if beside, inside := readMarkFiles(t, r); len(beside) < 32 || beside != inside {
			t.Fatalf("%s: marks = %q and %q", name, beside, inside)
		}
	}
}

// A new server marks its folder, then the apps' disk is mounted over it. With
// that disk gone again the folder below shows, marked and empty: its mark is
// not the apps' one.
func TestMarkedFolderBelowTheAppsDisk(t *testing.T) {
	r := newTestRepo(t)
	dir := r.cfg.GetAppsDataDir()
	below := dir + ".below"
	if err := os.Rename(dir, below); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	putApp(t, r, "app-1", `{"name":"a"}`)
	r = restart(r)
	if err := r.CheckAppsFolder(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+".disk"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(below, dir); err != nil {
		t.Fatal(err)
	}
	assertAppsFolderLost(t, r)
	assertAppsFolderLost(t, restart(r))
}

// A delete that could remove only a part leaves the app in the list, to be
// deleted again, or nothing the list names.
func TestListAppsAfterAPartialDelete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may remove anything")
	}
	for part, left := range map[string]int{".git/objects": 1, "data": 0} {
		t.Run(part, func(t *testing.T) {
			r := newTestRepo(t)
			mustSave(t, r, "app-1", exposeCompose, "")
			locked := filepath.Join(r.appDataDir("app-1"), part)
			if err := os.MkdirAll(filepath.Join(locked, "zz"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(locked, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
			if _, err := r.removeAppDir("app-1"); err == nil {
				t.Fatal("the delete went through")
			}
			apps, unreadable, err := r.ListApps(context.Background())
			if err != nil || len(apps) != left || len(unreadable) != 0 {
				t.Fatalf("list = %v %v %v, want %d apps", apps, unreadable, err, left)
			}
		})
	}
}

func TestListAppsNamesUnreadable(t *testing.T) {
	r := newTestRepo(t)
	mustSave(t, r, "app-1", exposeCompose, "")
	mustSave(t, r, "app-2", exposeCompose, "")
	mustSave(t, r, "app-3", exposeCompose, "")
	link := func() bool {
		links, err := os.ReadDir(r.cfg.GetAppsDir())
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(links, func(e os.DirEntry) bool {
			return appIDFromLink(r.cfg.GetAppsDir(), e.Name(), "apps-data") == "app-2"
		})
	}
	if !link() {
		t.Fatal("no link to app-2")
	}
	putApp(t, r, "app-2", `{"name":`)
	// Committed once, its configuration is gone: an app all the same.
	if err := os.Remove(filepath.Join(r.appDataDir("app-3"), configRel)); err != nil {
		t.Fatal(err)
	}
	// No apps: a save that has not written its configuration yet, and what
	// is there beside the apps.
	for _, d := range []string{"app-new/source", ".trash", "lost+found"} {
		if err := os.MkdirAll(filepath.Join(r.cfg.GetAppsDataDir(), d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	apps, unreadable, err := r.ListApps(context.Background())
	if err != nil || len(apps) != 1 || apps[0].ID != "app-1" || !slices.Equal(unreadable, []string{"app-2", "app-3"}) {
		t.Fatalf("list = %+v %v %v", apps, unreadable, err)
	}
	if !link() {
		t.Fatal("the link to the unreadable app was removed")
	}
}

// With the apps' disk not mounted nothing takes the apps for gone where that
// would last, and everything picks up again once it is back.
func TestLostAppsFolderIsNotNoApps(t *testing.T) {
	ctx := context.Background()
	r := newTestRepo(t)
	recordCompose(r)
	r.probePort = func(string, int, string) error { return nil }
	mustSave(t, r, "app-1", strings.ReplaceAll(strings.ReplaceAll(exposeCompose, "  app:", "  web:"), "container: app", "container: web"), viaIngress("a.example.com"))
	disk := t.TempDir()
	if err := r.storages.Save(localStorage("disk", disk), nil); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-1000 * 24 * time.Hour)
	putObject(t, disk, "app-1/"+DeletedMarkerName, `{}`, old)
	putObject(t, disk, "app-1/db/old.bin", "x", old)
	if err := os.MkdirAll(filepath.Dir(r.restoreMarkPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.restoreMarkPath(), []byte(`[{"app":"app-1","backup":"db"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	mount := unmount(t, r)
	r = restart(r)
	recordCompose(r)
	r.Settings().Init(noEnv)
	r.probePort = func(string, int, string) error { return nil }
	back := make(chan struct{}, 8)
	r.OnAppsFolderBack(func() { back <- struct{}{} })

	if apps, complete := r.TunnelApps(); complete || len(apps) != 0 {
		t.Fatalf("tunnel report = %v, complete %v", apps, complete)
	}
	if r.AppGone("app-1") {
		t.Fatal("the app reads as gone")
	}
	if _, err := r.BackupPlan(); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("backup plan: %v", err)
	}
	if err := r.DeleteStorage(ctx, "disk"); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("delete storage: %v", err)
	}
	if _, err := r.DeleteApp(ctx, "app-1", false, true); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("delete app: %v", err)
	}
	if _, err := r.ListOrphans(ctx, "disk"); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("orphans: %v", err)
	}
	if _, err := r.DeleteOrphan(ctx, "disk", "app-1"); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("delete orphan: %v", err)
	}
	if p := r.SweepDeleted(ctx); len(p) != 1 || !strings.Contains(p[0], ErrAppsFolderMissing.Error()) {
		t.Fatalf("sweep = %v", p)
	}
	if _, err := os.Stat(filepath.Join(disk, "app-1/db/old.bin")); err != nil {
		t.Fatalf("the sweep deleted a copy: %v", err)
	}
	if m := r.InterruptedRestores(); len(m) != 1 {
		t.Fatalf("interrupted restores = %v", m)
	}
	r.ensurePortIndex()
	r.RecomputeStale()
	if r.portIndex != nil || r.staleReady {
		t.Fatal("an index of no apps was kept")
	}

	before := r.IndexRev()
	mount()
	if plan, err := r.BackupPlan(); err != nil {
		t.Fatalf("backup plan with the disk back: %v %v", plan, err)
	}
	select {
	case <-back:
	case <-time.After(5 * time.Second):
		t.Fatal("nobody was told that the folder is back")
	}
	if !before.Before(r.IndexRev()) {
		t.Fatal("the revision did not move")
	}
	after := r.IndexRev()
	if apps, complete := r.TunnelApps(); !complete || len(apps) != 1 {
		t.Fatalf("tunnel report with the disk back = %v, complete %v", apps, complete)
	}
	if r.portIndex == nil {
		t.Fatal("no port index with the disk back")
	}
	if r.IndexRev() != after || len(back) != 0 {
		t.Fatal("the folder came back twice")
	}
}

// A folder that came back before anybody could be told is told of then.
func TestAppsFolderBackBeforeTheHook(t *testing.T) {
	r := newTestRepo(t)
	mustSave(t, r, "app-1", exposeCompose, "")
	mount := unmount(t, r)
	r = restart(r)
	mount()
	if err := r.CheckAppsFolder(); err != nil {
		t.Fatal(err)
	}
	back := make(chan struct{})
	r.OnAppsFolderBack(func() { close(back) })
	select {
	case <-back:
	case <-time.After(5 * time.Second):
		t.Fatal("not told")
	}
}

// The status report goes on without the apps folder: it is the agent's pulse
// and carries the revision.
func TestStatusReportWithoutTheAppsFolder(t *testing.T) {
	r := newTestRepo(t)
	mustSave(t, r, "app-1", exposeCompose, "")
	unmount(t, r)
	t.Setenv("PATH", t.TempDir()) // no docker
	got, err := r.StatusReport(context.Background())
	if err != nil || len(got.Apps) != 0 || got.IndexRev == nil || *got.IndexRev != r.IndexRev() {
		t.Fatalf("report = %+v %v", got, err)
	}
}

func TestVolumesAreNoOrphansWithoutTheAppsFolder(t *testing.T) {
	r := newTestRepo(t)
	unmount(t, r)
	vols := []command.Volume{{Name: "v", AppID: "app-1"}}
	annotateVolumes(vols, nil, r.appMayExist())
	if vols[0].Orphan {
		t.Fatal("the volume reads as an orphan")
	}
}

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

// With the first mark there but no longer replaceable, the folder gets that
// mark's id: a new one would leave two ids, and the server in the error state
// once its last app is deleted.
func TestFolderTakesTheFirstMarkThatCannotBeReplaced(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	for name, spoil := range map[string]func(mark string) error{
		"gone":      os.Remove,
		"another's": func(mark string) error { return os.WriteFile(mark, []byte("another"), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			recordCompose(r)
			mustSave(t, r, "app-1", exposeCompose, "")
			want, _ := readMarkFiles(t, r)
			if err := spoil(filepath.Join(r.cfg.GetAppsDataDir(), ".mark")); err != nil {
				t.Fatal(err)
			}
			certs := r.cfg.GetHubCertDir()
			if err := os.Chmod(certs, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(certs, 0o755) })
			r = restart(r)
			if beside, inside := readMarkFiles(t, r); beside != want || inside != want {
				t.Fatalf("marks = %q and %q, want %q", beside, inside, want)
			}
			if _, err := r.removeAppDir("app-1"); err != nil {
				t.Fatal(err)
			}
			if apps, _, err := r.ListApps(context.Background()); err != nil || len(apps) != 0 {
				t.Fatalf("list without the last app = %v %v", apps, err)
			}
		})
	}
}

// The data folder is made as before the epoch was kept in it.
func TestDataFolderMode(t *testing.T) {
	root := t.TempDir()
	like := filepath.Join(root, "like")
	if err := os.Mkdir(like, 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(like)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(root, "data")
	t.Setenv("AGENT_DATA_DIR", data)
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	newTestRepoIn(t)
	got, err := os.Stat(data)
	if err != nil || got.Mode() != want.Mode() {
		t.Fatalf("data folder = %v %v, want %v", got.Mode(), err, want.Mode())
	}
}

// An app without a configuration whose repository does not read may have one.
func TestListAppsNamesAnUnreadableRepository(t *testing.T) {
	r := newTestRepo(t)
	mustSave(t, r, "app-1", exposeCompose, "")
	dir := r.appDataDir("app-1")
	if err := os.Remove(filepath.Join(dir, configRel)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[core\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A first save in progress: a repository without a commit.
	fresh := r.appDataDir("app-new")
	if err := os.Mkdir(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := git.PlainInit(fresh, false); err != nil {
		t.Fatal(err)
	}
	apps, unreadable, err := r.ListApps(context.Background())
	if err != nil || len(apps) != 0 || !slices.Equal(unreadable, []string{"app-1"}) {
		t.Fatalf("list = %v %v %v", apps, unreadable, err)
	}
}

// Any error reading the folder, not only a missing one, says so.
func TestBackupPlanOfAnUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may read anything")
	}
	r := newTestRepo(t)
	dir := r.cfg.GetAppsDataDir()
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := r.BackupPlan(); !errors.Is(err, ErrNoBackupPlan) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("plan: %v", err)
	}
}

func TestReloadWithoutTheAppsFolder(t *testing.T) {
	r := newTestRepo(t)
	mustSave(t, r, "app-1", exposeCompose, "")
	unmount(t, r)
	if _, skipped, err := r.ReloadSharedVars(context.Background(), "app-1"); skipped || !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("reload: skipped %v, %v", skipped, err)
	}
}

// The apps' disk goes away while a sweep runs: nothing more is deleted.
func TestSweepStopsWhenTheAppsFolderGoes(t *testing.T) {
	b := newBackupRepo(t)
	old := b.clock.Add(-300 * 24 * time.Hour)
	for _, app := range []string{"gone-1", "gone-2"} {
		putObject(t, b.disk, app+"/.deleted", `{"deleted_at":"`+old.Format(time.RFC3339)+`"}`, old)
		putObject(t, b.disk, app+"/db/x.bin", "x", old)
	}
	deleted := b.fail(failingStore{failDelete: func(keys []string) error {
		if keys[0] == "gone-1/.deleted" { // the first folder is done
			unmount(t, b.Repository)
		}
		return nil
	}})
	problems := b.SweepDeleted(context.Background())
	if len(problems) != 1 || !strings.Contains(problems[0], ErrAppsFolderMissing.Error()) {
		t.Fatalf("problems = %v", problems)
	}
	if !slices.Equal(*deleted, []string{"gone-1/db/x.bin", "gone-1/.deleted"}) {
		t.Fatalf("deleted = %v", *deleted)
	}
}
