package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/backup/recipe"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/pkg/crypto/cryptotest"
)

const (
	save1 = "save-0001"
	save2 = "save-0002"
	save3 = "save-0003"
)

// baseRepo is a repository without Docker; fail makes every compose up fail.
func baseRepo(t *testing.T) (r *Repository, fail *bool) {
	t.Helper()
	r, _ = newSecretRepo(t)
	return r, fakeUp(r)
}

func fakeUp(r *Repository) *bool {
	fail := false
	r.probePort = func(string, int, string) error { return nil }
	r.runCompose = func(_ context.Context, _ string, args []string) error {
		if fail && slices.Contains(args, "up") {
			return errors.New("no such image")
		}
		return nil
	}
	return &fail
}

// filePayload is app-1 with one plain file besides its compose file.
func filePayload(text string) command.AppPayload {
	return command.AppPayload{
		AppID:  "app-1",
		Config: []byte(`{"name":"demo","files":[{"filename":"compose.yml"},{"filename":"a.txt"}],"variables":[]}`),
		Files: []command.ContentItem{
			{Name: "compose.yml", Content: []byte("services: {}\n")}, {Name: "a.txt", Content: []byte(text)},
		},
	}
}

func checkedSave(r *Repository, in command.SaveAppRequest) error {
	_, _, err := r.SaveAppChecked(context.Background(), in)
	return err
}

func saveOK(t *testing.T, r *Repository, in command.SaveAppRequest) {
	t.Helper()
	if err := checkedSave(r, in); err != nil {
		t.Fatal(err)
	}
}

func baseOf(t *testing.T, r *Repository, appID string) string {
	t.Helper()
	got, err := r.GetApp(context.Background(), appID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Base) != 64 {
		t.Fatalf("base = %q", got.Base)
	}
	return got.Base
}

func textOf(t *testing.T, r *Repository) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.appDataDir("app-1"), "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func headOf(t *testing.T, r *Repository, appID string) string {
	t.Helper()
	h, err := gitHead(r.appDataDir(appID))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func wantErr(t *testing.T, what string, err error, text string) {
	t.Helper()
	if err == nil || err.Error() != text {
		t.Fatalf("%s: err = %v, want %q", what, err, text)
	}
}

const (
	goneText    = "This app no longer exists."
	createdText = "This app was already created. Open it to change it."
)

func TestSaveStaleBase(t *testing.T) {
	r, _ := baseRepo(t)
	up, commit := newUpstream(t)
	pinned := commit("compose.yml", "services: {}\n")
	p := sourcePayload(up, "")
	saveOK(t, r, command.SaveAppRequest{App: p})
	old := baseOf(t, r, p.AppID)
	if _, err := r.RenameAppChecked(context.Background(), p.AppID, "other", old); err != nil {
		t.Fatal(err)
	}
	commit("compose.yml", "services: {}\n# news\n")
	dir, head, rev := r.appDataDir(p.AppID), headOf(t, r, p.AppID), r.IndexRev()
	config, _ := os.ReadFile(filepath.Join(dir, configRel))

	err := checkedSave(r, command.SaveAppRequest{App: p, Base: old, SaveID: save1})
	wantErr(t, "stale", err, command.StaleAppText)
	if !errors.Is(err, ErrStaleApp) {
		t.Fatalf("err = %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, configRel))
	if string(after) != string(config) || headOf(t, r, p.AppID) != head || r.IndexRev() != rev {
		t.Fatal("a refused save changed the app")
	}
	if _, err := os.Stat(filepath.Join(dir, lastSaveRel)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused save was recorded: %v", err)
	}
	// Not even a fetch: the clone still knows the old upstream only.
	if lock, _ := readSourceLock(dir); lock.SHA != pinned {
		t.Fatalf("lock = %s", lock.SHA)
	}
	ref, _ := os.ReadFile(filepath.Join(dir, sourceDirRel, ".git/refs/remotes/origin/master"))
	if strings.TrimSpace(string(ref)) != pinned {
		t.Fatalf("fetched: %s", ref)
	}
	// The current base is accepted.
	saveOK(t, r, command.SaveAppRequest{App: p, Base: baseOf(t, r, p.AppID), SaveID: save1})
}

const baseCompose = `services:
  app:
    image: nginx
    volumes: [data:/data]
volumes:
  data: {}
x-winterflow:
  expose:
    - { container: app, port: 8080 }
  backups:
    - { name: db, type: sqlite, volume: data, path: db.sqlite }
`

func TestBaseIgnoresBackupsPortsAndSource(t *testing.T) {
	ctx := context.Background()
	r, pub := newSecretRepo(t)
	fakeUp(r)
	secret := func(s string) []byte { return []byte(cryptotest.Encrypt(t, pub, s)) }
	first, second, token := secret("one"), secret("two"), secret("t")
	cfg := func(name, extra string) []byte {
		return []byte(`{"name":"` + name + `","files":[{"filename":"compose.yml","is_encrypted":false},{"filename":"a.txt","is_encrypted":false},{"filename":"key","is_encrypted":true}],` +
			`"variables":[{"name":"A","is_encrypted":false},{"name":"B","is_encrypted":false},{"name":"PASS","is_encrypted":true}]` + extra + `}`)
	}
	payload := func() command.AppPayload {
		return command.AppPayload{AppID: "app-1", Config: cfg("demo", `,"ports":{}`),
			Files: []command.ContentItem{{Name: "compose.yml", Content: []byte(baseCompose)}, {Name: "a.txt", Content: []byte("a")},
				{Name: "key", Encrypted: true, Content: first}},
			Variables: []command.ContentItem{{Name: "A", Content: []byte("1")}, {Name: "B", Content: []byte("2")},
				{Name: "PASS", Encrypted: true, Content: first}},
		}
	}
	saveOK(t, r, command.SaveAppRequest{App: payload()})
	base := baseOf(t, r, "app-1")
	same := func(what string) {
		t.Helper()
		if got := baseOf(t, r, "app-1"); got != base {
			t.Fatalf("%s changed the base", what)
		}
	}
	same("a second read")
	if p, _ := r.readPorts(r.appDataDir("app-1")); len(p) != 1 {
		t.Fatalf("no port allocated: %v", p) // else the next step shows nothing
	}
	// Another port for the same entry.
	if err := r.writePorts(r.appDataDir("app-1"), map[string]model.PortAllocation{"app:8080/http": {Host: 29876}}); err != nil {
		t.Fatal(err)
	}
	same("another allocated port")
	if _, err := r.UpdateBackups(ctx, "app-1", []recipe.BackupConfig{{Name: "db", Every: "12h"}}, ""); err != nil {
		t.Fatal(err)
	}
	if o, _ := r.readOverrides(r.appDataDir("app-1")); len(o) != 1 {
		t.Fatalf("no backup settings stored: %v", o)
	}
	same("a backup update")
	if err := r.StartApp(ctx, "app-1"); err != nil {
		t.Fatal(err)
	}
	same("a deploy")

	// The same content in another order and formatting, its secrets as
	// placeholders.
	p := payload()
	p.Config = []byte(`{ "variables": [ {"is_encrypted":true,"name":"PASS"}, {"name":"B","is_encrypted":false}, {"name":"A","is_encrypted":false} ],
		"files": [ {"filename":"key","is_encrypted":true}, {"filename":"a.txt","is_encrypted":false}, {"filename":"compose.yml","is_encrypted":false} ], "ports": {}, "name": "demo" }`)
	slices.Reverse(p.Files)
	slices.Reverse(p.Variables)
	p.Files[0].Content, p.Variables[0].Content = []byte(command.EncryptedPlaceholder), []byte(command.EncryptedPlaceholder)
	saveOK(t, r, command.SaveAppRequest{App: p})
	same("another order")

	// Every edit changes it.
	for name, edit := range map[string]func(p *command.AppPayload){
		"name": func(p *command.AppPayload) { p.Config = cfg("other", `,"ports":{}`) },
		"pin": func(p *command.AppPayload) {
			p.Config = cfg("demo", `,"ports":{"app:8080/http":{"host":31005,"pinned":true}}`)
		},
		"ingress":      func(p *command.AppPayload) { p.Config = cfg("demo", `,"ingress":{"domains":[],"redirects":[]}`) },
		"file":         func(p *command.AppPayload) { p.Files[1].Content = []byte("b") },
		"variable":     func(p *command.AppPayload) { p.Variables[0].Content = []byte("3") },
		"space":        func(p *command.AppPayload) { p.Variables[0].Content = []byte("1 ") },
		"swap":         func(p *command.AppPayload) { p.Variables[0].Name, p.Variables[1].Name = "B", "A" },
		"secret":       func(p *command.AppPayload) { p.Variables[2].Content = second },
		"secret file":  func(p *command.AppPayload) { p.Files[2].Content = second },
		"source token": func(p *command.AppPayload) { p.Source = &command.SourcePayload{Token: token} },
	} {
		p := payload()
		edit(&p)
		saveOK(t, r, command.SaveAppRequest{App: p})
		if baseOf(t, r, "app-1") == base {
			t.Errorf("%s: the base did not change", name)
		}
		saveOK(t, r, command.SaveAppRequest{App: payload()})
		same("putting back the " + name)
	}

	// A source poll.
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	saveOK(t, r, command.SaveAppRequest{App: sourcePayload(up, "")})
	git := baseOf(t, r, "git-app")
	commit("compose.yml", "services: {}\n# news\n")
	if updated := r.RefreshDueSources(ctx); len(updated) != 1 {
		t.Fatalf("polled: %v", updated)
	}
	if baseOf(t, r, "git-app") != git {
		t.Fatal("a source poll changed the base")
	}
}

func TestRetryAfterFailedDeploy(t *testing.T) {
	r, fail := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	*fail = true
	if err := checkedSave(r, command.SaveAppRequest{App: filePayload("b"), Base: old, SaveID: save1}); err == nil || errors.Is(err, ErrStaleApp) {
		t.Fatalf("the deploy did not fail: %v", err)
	}
	info, err := os.Stat(filepath.Join(r.appDataDir("app-1"), lastSaveRel))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("record: %v, %v", info, err)
	}
	*fail = false
	wantErr(t, "no after", checkedSave(r, command.SaveAppRequest{App: filePayload("c"), Base: old, SaveID: save2}), command.StaleAppText)
	wantErr(t, "unknown after", checkedSave(r, command.SaveAppRequest{App: filePayload("c"), Base: old, SaveID: save2, After: save3}), command.StaleAppText)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("c"), Base: old, SaveID: save2, After: save1})
	if got := textOf(t, r); got != "c" {
		t.Fatalf("text = %q", got)
	}
	// Changed since: the last save alone is not enough.
	if err := r.RenameApp(context.Background(), "app-1", "other"); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "renamed since", checkedSave(r, command.SaveAppRequest{App: filePayload("d"), Base: old, SaveID: save3, After: save2}), command.StaleAppText)
}

func TestDelayedOlderSaveRefused(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	saveOK(t, r, command.SaveAppRequest{App: filePayload("newer"), Base: old, SaveID: save2, After: save1})
	wantErr(t, "older", checkedSave(r, command.SaveAppRequest{App: filePayload("older"), Base: old, SaveID: save1}), command.StaleAppText)
	if got := textOf(t, r); got != "newer" {
		t.Fatalf("text = %q", got)
	}
}

func TestOtherEditorRefusedAfterFailedDeploy(t *testing.T) {
	r, fail := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	*fail = true
	if err := checkedSave(r, command.SaveAppRequest{App: filePayload("mine"), Base: old, SaveID: save1}); err == nil {
		t.Fatal("the deploy did not fail")
	}
	*fail = false
	wantErr(t, "other editor", checkedSave(r, command.SaveAppRequest{App: filePayload("other"), Base: old, SaveID: save3}), command.StaleAppText)
	if got := textOf(t, r); got != "mine" {
		t.Fatalf("text = %q", got)
	}
}

func TestSaveWithoutBase(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	first := headOf(t, r, "app-1")
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})

	if err := r.requireBase("app-1"); err != nil {
		t.Fatal(err)
	}
	refused := func(r *Repository, when string) {
		t.Helper()
		err := checkedSave(r, command.SaveAppRequest{App: filePayload("x")})
		if err == nil || !strings.Contains(err.Error(), "Update the control plane") {
			t.Fatalf("%s: %v", when, err)
		}
	}
	refused(r, "marked")
	saveOK(t, r, command.SaveAppRequest{App: filePayload("c"), Base: baseOf(t, r, "app-1"), SaveID: save1})
	refused(r, "after a checked save")
	saveOK(t, r, command.SaveAppRequest{App: filePayload("d"), Unchecked: true})
	refused(r, "after an unchecked save")
	if _, err := r.Rollback(context.Background(), "app-1", first); err != nil {
		t.Fatal(err)
	}
	refused(r, "after a rollback")
	r = newTestRepoIn(t)
	fakeUp(r)
	refused(r, "after a restart")
	// Another app is saved as before.
	other := filePayload("x")
	other.AppID = "app-2"
	saveOK(t, r, command.SaveAppRequest{App: other})
	// Both files stay out of the history, and a refused save leaves them.
	dir := r.appDataDir("app-1")
	bad := filePayload("x")
	bad.Files[0].Content = []byte("services: {}\nx-winterflow: {nonsense: 1}\n")
	if err := checkedSave(r, command.SaveAppRequest{App: bad, Unchecked: true}); err == nil {
		t.Fatal("an invalid block was saved")
	}
	for _, rel := range []string{lastSaveRel, baseRequiredRel} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Errorf("%s: %v", rel, err)
		}
		if tracked(t, dir, rel) {
			t.Errorf("%s was committed", rel)
		}
	}
	// The mark is never made for an app that is not there.
	if err := r.requireBase("ghost"); err == nil || r.appExists("ghost") {
		t.Fatalf("mark of a missing app: %v", err)
	}
}

// An app from before the two files: its next save lists them in .gitignore.
func TestSaveIgnoresTheBaseFiles(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	path := filepath.Join(r.appDataDir("app-1"), gitignoreRel)
	if err := os.WriteFile(path, []byte(".env.secrets\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})
	raw, _ := os.ReadFile(path)
	for _, rel := range []string{lastSaveRel, baseRequiredRel} {
		if !strings.Contains(string(raw), rel+"\n") {
			t.Errorf(".gitignore lacks %s: %q", rel, raw)
		}
	}
}

func TestRenameStaleBase(t *testing.T) {
	ctx := context.Background()
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	next, err := r.RenameAppChecked(ctx, "app-1", "one", old)
	if err != nil || next == old || next != baseOf(t, r, "app-1") {
		t.Fatalf("base = %q, %v", next, err)
	}
	head := headOf(t, r, "app-1")
	_, err = r.RenameAppChecked(ctx, "app-1", "two", old)
	wantErr(t, "stale", err, command.StaleAppText)
	if got := r.appName(r.appDataDir("app-1"), "app-1"); got != "one" || headOf(t, r, "app-1") != head {
		t.Fatalf("a refused rename changed the app: %s", got)
	}
	// The answered base is good for the save that follows.
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b"), Base: next, SaveID: save1})
	// An older control plane sends none.
	if err := r.RenameApp(ctx, "app-1", "three"); err != nil {
		t.Fatal(err)
	}
	_, err = r.RenameAppChecked(ctx, "ghost", "x", old)
	wantErr(t, "missing app", err, goneText)
}

func TestLateEditOfDeletedApp(t *testing.T) {
	r, _ := baseRepo(t)
	calls := recordCompose(r)
	// Never here (or removed by hand), so only the folder says so.
	for name, in := range map[string]command.SaveAppRequest{
		"base":  {App: filePayload("x"), Base: strings.Repeat("0", 64), SaveID: save1},
		"after": {App: filePayload("x"), After: save1, SaveID: save2},
	} {
		wantErr(t, name, checkedSave(r, in), goneText)
		if r.appExists("app-1") || len(*calls) != 0 {
			t.Fatalf("%s: a late edit brought the app back: %v", name, *calls)
		}
	}
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil {
		t.Fatal(err)
	}
	*calls = nil
	for name, in := range map[string]command.SaveAppRequest{
		"base":      {App: filePayload("x"), Base: old, SaveID: save1},
		"no base":   {App: filePayload("x")},
		"unchecked": {App: filePayload("x"), Unchecked: true},
		"create":    {App: filePayload("x"), Create: true, SaveID: save1},
	} {
		wantErr(t, "deleted, "+name, checkedSave(r, in), goneText)
		if r.appExists("app-1") || len(*calls) != 0 {
			t.Fatalf("%s: a late edit brought the app back: %v", name, *calls)
		}
	}
	// A missing apps folder is no deleted app.
	if err := os.RemoveAll(r.cfg.GetAppsDataDir()); err != nil {
		t.Fatal(err)
	}
	if err := checkedSave(r, command.SaveAppRequest{App: filePayload("x"), Base: old}); !errors.Is(err, ErrAppsFolderMissing) {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateRetryAfterDelete(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a"), Create: true, SaveID: save1})
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(r.deletedAppsPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("list: %v, %v", info, err)
	}
	r = newTestRepoIn(t)
	calls := recordCompose(r)
	for _, after := range []string{"", save1} {
		err := checkedSave(r, command.SaveAppRequest{App: filePayload("b"), Create: true, SaveID: save2, After: after})
		wantErr(t, "retry", err, goneText)
	}
	if r.appExists("app-1") || len(*calls) != 0 {
		t.Fatalf("a retry made the app again: %v", *calls)
	}
}

func TestCreateTwice(t *testing.T) {
	r, fail := baseRepo(t)
	*fail = true
	if err := checkedSave(r, command.SaveAppRequest{App: filePayload("a"), Create: true, SaveID: save1}); err == nil {
		t.Fatal("the deploy did not fail")
	}
	*fail = false
	wantErr(t, "again", checkedSave(r, command.SaveAppRequest{App: filePayload("b"), Create: true, SaveID: save2}), createdText)
	wantErr(t, "after another", checkedSave(r, command.SaveAppRequest{App: filePayload("b"), Create: true, SaveID: save2, After: save3}), createdText)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b"), Create: true, SaveID: save2, After: save1})
	if got := textOf(t, r); got != "b" {
		t.Fatalf("text = %q", got)
	}
	apps, _, err := r.ListApps(context.Background())
	if err != nil || len(apps) != 1 {
		t.Fatalf("apps = %v, %v", apps, err)
	}
	// Changed since its last save.
	if err := r.RenameApp(context.Background(), "app-1", "other"); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "changed", checkedSave(r, command.SaveAppRequest{App: filePayload("c"), Create: true, SaveID: save3, After: save2}), createdText)

	// The first one never arrived.
	p := filePayload("x")
	p.AppID = "app-2"
	saveOK(t, r, command.SaveAppRequest{App: p, Create: true, SaveID: save2, After: save1})
	// What a crash left of a first create is listed as no app, and is none.
	p.AppID = "app-3"
	if err := os.MkdirAll(filepath.Join(r.appDataDir("app-3"), sourceDirRel), 0o755); err != nil {
		t.Fatal(err)
	}
	saveOK(t, r, command.SaveAppRequest{App: p, Create: true, SaveID: save2, After: save1})
}

func TestDeletedAppsList(t *testing.T) {
	r, _ := baseRepo(t)
	calls := recordCompose(r)
	// Deletes at the same time keep each other's ids.
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if _, err := r.addDeletedApp(fmt.Sprintf("app-%d", i)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	ids, err := r.readDeletedApps()
	if err != nil || len(ids) != 20 {
		t.Fatalf("ids = %v, %v", ids, err)
	}
	// The newest 1000 stay.
	many := make([]string, maxDeletedApps)
	for i := range many {
		many[i] = fmt.Sprintf("old-%d", i)
	}
	raw, _ := json.Marshal(many)
	if err := os.WriteFile(r.deletedAppsPath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if added, err := r.addDeletedApp("new"); err != nil || !added {
		t.Fatal(added, err)
	}
	if added, err := r.addDeletedApp("new"); err != nil || added {
		t.Fatal("added twice", err)
	}
	ids, _ = r.readDeletedApps()
	if len(ids) != maxDeletedApps || ids[0] != "old-1" || ids[len(ids)-1] != "new" {
		t.Fatalf("%d ids, %s..%s", len(ids), ids[0], ids[len(ids)-1])
	}
	// One that does not read: no app is made or deleted, others are saved.
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	if err := os.WriteFile(r.deletedAppsPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filePayload("x")
	p.AppID = "app-new"
	if err := checkedSave(r, command.SaveAppRequest{App: p, Create: true}); err == nil || !strings.Contains(err.Error(), deletedAppsName) || r.appExists("app-new") {
		t.Fatalf("create: %v", err)
	}
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})
	*calls = nil
	if _, err := r.DeleteApp(context.Background(), "app-1", true, false); err == nil || !r.appExists("app-1") || len(*calls) != 0 {
		t.Fatalf("delete: %v, %v", err, *calls)
	}
	if raw, _ := os.ReadFile(r.deletedAppsPath()); string(raw) != "{" {
		t.Fatalf("the broken list was replaced: %s", raw)
	}
}

func TestFailedDeleteTakesTheIDOut(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may remove anything")
	}
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	// Nothing in the app's folder can be removed.
	git := filepath.Join(r.appDataDir("app-1"), ".git")
	var dirs []string
	_ = filepath.WalkDir(git, func(path string, d fs.DirEntry, _ error) error {
		if d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	chmod := func(mode os.FileMode) {
		for _, d := range dirs {
			if err := os.Chmod(d, mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	chmod(0o500)
	t.Cleanup(func() { chmod(0o700) })
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err == nil {
		t.Fatal("the delete went through")
	}
	if ids, err := r.readDeletedApps(); err != nil || len(ids) != 0 {
		t.Fatalf("ids = %v, %v", ids, err)
	}
	// With a part gone the id stays, and the delete can be repeated.
	if err := os.Chmod(filepath.Join(git, "refs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(git, "refs", "heads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err == nil {
		t.Fatal("the delete went through")
	}
	if ids, _ := r.readDeletedApps(); !slices.Equal(ids, []string{"app-1"}) {
		t.Fatalf("ids = %v", ids)
	}
	dirs = slices.DeleteFunc(dirs, func(d string) bool { _, err := os.Stat(d); return err != nil })
	chmod(0o700)
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil || r.appExists("app-1") {
		t.Fatalf("repeated delete: %v", err)
	}
	dirs = nil
}

func TestGetAppReadsOneState(t *testing.T) {
	r, _ := baseRepo(t)
	payload := func(v string) command.AppPayload {
		p := filePayload(v)
		p.Config = []byte(strings.Replace(string(p.Config), "demo", v, 1))
		return p
	}
	saveOK(t, r, command.SaveAppRequest{App: payload("old")})
	oldBase := baseOf(t, r, "app-1")

	unlock, err := r.lockApp(context.Background(), "app-1")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan command.GetAppResponse, 1)
	go func() {
		resp, _ := r.GetApp(context.Background(), "app-1")
		got <- resp
	}()
	select {
	case <-got:
		t.Fatal("app.get read while the app's files were being written")
	case <-time.After(50 * time.Millisecond):
	}
	saved := make(chan error, 1)
	go func() { saved <- checkedSave(r, command.SaveAppRequest{App: payload("new")}) }()
	time.Sleep(20 * time.Millisecond)
	unlock()
	resp := <-got
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	newBase := baseOf(t, r, "app-1")
	var cfg struct{ Name string }
	_ = json.Unmarshal(resp.App.Config, &cfg)
	text := ""
	for _, f := range resp.App.Files {
		if f.Name == "a.txt" {
			text = string(f.Content)
		}
	}
	want := map[string]string{"old": oldBase, "new": newBase}[cfg.Name]
	if text != cfg.Name || want == "" || resp.Base != want {
		t.Fatalf("name %q, text %q, base %s", cfg.Name, text, resp.Base)
	}
}

func TestGitSaveOffline(t *testing.T) {
	r, _ := baseRepo(t)
	up, commit := newUpstream(t)
	pinned := commit("compose.yml", "services: {}\n")
	saveOK(t, r, command.SaveAppRequest{App: sourcePayload(up, "")})
	dir := r.appDataDir("git-app")
	commit("compose.yml", "services: {}\n# news\n")
	if err := os.Rename(up, up+".away"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(up+".away", up) })

	p := sourcePayload(up, "")
	p.Config = []byte(strings.Replace(string(p.Config), "git app", "renamed", 1))
	_, warnings, err := r.SaveAppChecked(context.Background(), command.SaveAppRequest{App: p, Base: baseOf(t, r, "git-app"), SaveID: save1})
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], pinned[:8]) || strings.Contains(warnings[0], up) {
		t.Fatalf("warnings = %q, %v", warnings, err)
	}
	if lock, _ := readSourceLock(dir); lock.SHA != pinned || r.appName(dir, "") != "renamed" {
		t.Fatalf("lock = %s", lock.SHA)
	}
	head := headOf(t, r, "git-app")

	for name, edit := range map[string]func(s string) string{
		"branch":     func(s string) string { return strings.Replace(s, `"branch":"master"`, `"branch":"next"`, 1) },
		"repository": func(s string) string { return strings.Replace(s, up, up+"2", 1) },
	} {
		p := sourcePayload(up, "")
		p.Config = []byte(edit(string(p.Config)))
		if err := checkedSave(r, command.SaveAppRequest{App: p}); err == nil {
			t.Fatalf("a changed %s was saved offline", name)
		}
	}
	// A new app, and one whose clone is gone, have nothing to go on with.
	p = sourcePayload(up, "")
	p.AppID = "git-new"
	if err := checkedSave(r, command.SaveAppRequest{App: p}); err == nil || r.appExists("git-new") {
		t.Fatalf("a new app was saved offline: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(dir, sourceDirRel)); err != nil {
		t.Fatal(err)
	}
	if err := checkedSave(r, command.SaveAppRequest{App: sourcePayload(up, "")}); err == nil {
		t.Fatal("saved without the source")
	}
	if headOf(t, r, "git-app") != head {
		t.Fatal("a refused save was committed")
	}
}
