package dockercompose

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

func TestEpochGrows(t *testing.T) {
	r := newTestRepo(t)
	path := filepath.Join(r.cfg.GetAgentDataDir(), "index-epoch")
	kept := func() string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	now := time.UnixMilli(1_800_000_000_000)
	_ = os.Remove(path)
	if got := nextIndexEpoch(path, now, r.log); got != now.UnixMilli() || kept() != "1800000000000" {
		t.Fatalf("first epoch = %d, kept %s", got, kept())
	}
	// The clock ran back at boot.
	if got := nextIndexEpoch(path, now.Add(-time.Hour), r.log); got != now.UnixMilli()+1 || kept() != "1800000000001" {
		t.Fatalf("epoch with the clock back = %d, kept %s", got, kept())
	}
	if got := nextIndexEpoch(path, now.Add(time.Hour), r.log); got != now.Add(time.Hour).UnixMilli() {
		t.Fatalf("epoch with the clock right = %d", got)
	}
	if a, b := r.IndexRev(), restart(r).IndexRev(); !a.Before(b) {
		t.Fatalf("a restart's revision %+v is not after %+v", b, a)
	}
	if err := os.WriteFile(path, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := nextIndexEpoch(path, now, r.log); got != now.UnixMilli() {
		t.Fatalf("epoch after an unreadable one = %d", got)
	}
}

func TestIndexRevOrder(t *testing.T) {
	for _, c := range []struct {
		a, b command.IndexRev
		want bool
	}{
		{command.IndexRev{Epoch: 1, Seq: 9}, command.IndexRev{Epoch: 2}, true},
		{command.IndexRev{Epoch: 2}, command.IndexRev{Epoch: 1, Seq: 9}, false},
		{command.IndexRev{Epoch: 1, Seq: 1}, command.IndexRev{Epoch: 1, Seq: 2}, true},
		{command.IndexRev{Epoch: 1, Seq: 1}, command.IndexRev{Epoch: 1, Seq: 1}, false},
	} {
		if got := c.a.Before(c.b); got != c.want {
			t.Errorf("%+v before %+v = %v", c.a, c.b, got)
		}
	}
}

func TestIndexChangesCoalesce(t *testing.T) {
	r := newTestRepo(t)
	r.IndexChanged()
	r.IndexChanged()
	if got := r.IndexRev().Seq; got != 2 {
		t.Fatalf("seq = %d", got)
	}
	<-r.IndexChanges()
	select {
	case <-r.IndexChanges():
		t.Fatal("two nudges")
	default:
	}
}

func TestIndexRevBumps(t *testing.T) {
	ctx := context.Background()
	r := newTestRepo(t)
	recordCompose(r)
	(&fakeComposeHooks{}).install(r)
	r.probePort = func(string, int, string) error { return nil }
	// git for the upstream, no docker.
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	bin := t.TempDir()
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	disk := t.TempDir()

	// step runs one change and checks whether the revision moved.
	step := func(name string, moves bool, fn func() error) {
		t.Helper()
		before := r.IndexRev()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if after := r.IndexRev(); before.Before(after) != moves || after.Epoch != before.Epoch {
			t.Fatalf("%s: %+v -> %+v, want a move: %v", name, before, after, moves)
		}
	}
	var first string
	step("save", true, func() (err error) {
		first, err = r.SaveApp(ctx, exposePayload("app-1", exposeCompose, ""))
		return err
	})
	step("draft", true, func() error { _, err := r.SaveAppDraft(ctx, exposePayload("app-1", exposeCompose, "")); return err })
	step("rename", true, func() error { return r.RenameApp(ctx, "app-1", "other") })
	step("rollback", true, func() error { _, err := r.Rollback(ctx, "app-1", first); return err })
	step("backups", true, func() error { _, err := r.UpdateBackups(ctx, "app-1", nil, ""); return err })
	step("start", false, func() error { return r.StartApp(ctx, "app-1") })
	step("restart", false, func() error { return r.RestartApp(ctx, "app-1") })
	step("stop", false, func() error { return r.StopApp(ctx, "app-1") })
	step("update", false, func() error { return r.UpdateApp(ctx, "app-1") })
	step("list", false, func() error { _, _, err := r.ListApps(ctx); return err })
	step("git save", true, func() error { _, err := r.SaveApp(ctx, sourcePayload(up, "")); return err })
	step("source update without news", false, func() error { return r.UpdateApp(ctx, "git-app") })
	commit("compose.yml", "services: {}\n# new\n")
	step("source update", true, func() error { return r.UpdateApp(ctx, "git-app") })
	commit("compose.yml", "services: {}\n# newer\n")
	step("source poll", true, func() error { r.RefreshDueSources(ctx); return nil })
	step("storage save", true, func() error { _, err := r.SaveStorage(ctx, localStorage("disk", disk), true); return err })
	step("storage test", false, func() error { _, err := r.TestStorage(ctx, localStorage("disk", disk)); return err })
	step("storage delete", true, func() error { return r.DeleteStorage(ctx, "disk") })
	step("delete", true, func() error { _, err := r.DeleteApp(ctx, "app-1", false, false); return err })
}

// A save that fails after its files were written leaves the revision moved:
// a list read meanwhile may have shown them.
func TestIndexRevBumpsOnAFailedSave(t *testing.T) {
	r := newTestRepo(t)
	before := r.IndexRev()
	p := exposePayload("app-1", "services: {}\nx-winterflow: {nonsense: 1}\n", "")
	if _, err := r.SaveApp(context.Background(), p); err == nil {
		t.Fatal("the save went through")
	}
	if !before.Before(r.IndexRev()) {
		t.Fatal("the revision did not move")
	}
}

// The nudge comes once the change can be read.
func TestIndexRevMovesAfterTheChange(t *testing.T) {
	r := newTestRepo(t)
	recordCompose(r)
	seen := make(chan []model.App, 1)
	go func() {
		<-r.IndexChanges()
		apps, _, _ := r.ListApps(context.Background())
		seen <- apps
	}()
	if _, err := r.SaveAppDraft(context.Background(), exposePayload("app-1", exposeCompose, "")); err != nil {
		t.Fatal(err)
	}
	if apps := <-seen; len(apps) != 1 || apps[0].Version != "1" {
		t.Fatalf("apps at the nudge = %+v", apps)
	}
}
