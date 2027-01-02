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
	"syscall"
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
	wantErr(t, "unknown after", checkedSave(r, command.SaveAppRequest{App: filePayload("c"), Base: old, SaveID: save2, After: []string{save3}}), command.StaleAppText)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("c"), Base: old, SaveID: save2, After: []string{save1}})
	if got := textOf(t, r); got != "c" {
		t.Fatalf("text = %q", got)
	}
	// Changed since: the last save alone is not enough.
	if err := r.RenameApp(context.Background(), "app-1", "other"); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "renamed since", checkedSave(r, command.SaveAppRequest{App: filePayload("d"), Base: old, SaveID: save3, After: []string{save2}}), command.StaleAppText)
}

func TestDelayedOlderSaveRefused(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	saveOK(t, r, command.SaveAppRequest{App: filePayload("newer"), Base: old, SaveID: save2, After: []string{save1}})
	wantErr(t, "older", checkedSave(r, command.SaveAppRequest{App: filePayload("older"), Base: old, SaveID: save1}), command.StaleAppText)
	wantErr(t, "older, second", checkedSave(r, command.SaveAppRequest{App: filePayload("older"), Base: old, SaveID: save2, After: []string{save1}}), command.StaleAppText)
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
		"after": {App: filePayload("x"), After: []string{save1}, SaveID: save2},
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
	var listedAtDown *bool
	r.runCompose = func(context.Context, string, []string) error {
		ids, _ := r.readDeletedApps()
		listed := slices.Contains(ids, "app-1")
		listedAtDown = &listed
		return nil
	}
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil {
		t.Fatal(err)
	}
	if listedAtDown == nil || !*listedAtDown {
		t.Fatal("the app was stopped for its deletion before its id was kept")
	}
	info, err := os.Stat(r.deletedAppsPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("list: %v, %v", info, err)
	}
	r = newTestRepoIn(t)
	calls := recordCompose(r)
	for _, after := range [][]string{nil, {save1}} {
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
	wantErr(t, "after another", checkedSave(r, command.SaveAppRequest{App: filePayload("b"), Create: true, SaveID: save2, After: []string{save3}}), createdText)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b"), Create: true, SaveID: save2, After: []string{save1}})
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
	wantErr(t, "changed", checkedSave(r, command.SaveAppRequest{App: filePayload("c"), Create: true, SaveID: save3, After: []string{save2}}), createdText)

	// The first one never arrived.
	p := filePayload("x")
	p.AppID = "app-2"
	saveOK(t, r, command.SaveAppRequest{App: p, Create: true, SaveID: save2, After: []string{save1}})
	// What a crash left of a first create is listed as no app, and is none.
	p.AppID = "app-3"
	if err := os.MkdirAll(filepath.Join(r.appDataDir("app-3"), sourceDirRel), 0o755); err != nil {
		t.Fatal(err)
	}
	saveOK(t, r, command.SaveAppRequest{App: p, Create: true, SaveID: save2, After: []string{save1}})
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

// failListWrites has the next writes of the list of deleted apps fail, one for
// each error that is not nil.
func failListWrites(t *testing.T, errs ...error) {
	was := writeDeletedApps
	writeDeletedApps = func(path string, data []byte, perm fs.FileMode, pattern string) error {
		if len(errs) > 0 {
			err := errs[0]
			errs = errs[1:]
			if err != nil {
				return &fs.PathError{Op: "write", Path: path, Err: err}
			}
		}
		return was(path, data, perm, pattern)
	}
	t.Cleanup(func() { writeDeletedApps = was })
}

// On a full disk an app can be deleted, which is how one makes room. Its id is
// kept once it is gone.
func TestDeleteOnAFullDisk(t *testing.T) {
	for name, c := range map[string]struct {
		errs   []error
		goes   bool
		listed []string
		warns  int
	}{
		"full":           {[]error{syscall.ENOSPC}, true, []string{"app-1"}, 0},
		"over the quota": {[]error{syscall.EDQUOT}, true, []string{"app-1"}, 0},
		"still full":     {[]error{syscall.ENOSPC, syscall.ENOSPC}, true, nil, 1},
		"broken later":   {[]error{syscall.ENOSPC, syscall.EIO}, true, nil, 1},
		"broken":         {[]error{syscall.EIO}, false, nil, 0},
		"read-only":      {[]error{syscall.EROFS}, false, nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := baseRepo(t)
			calls := recordCompose(r)
			saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
			*calls = nil
			failListWrites(t, c.errs...)
			res, err := r.DeleteApp(context.Background(), "app-1", false, false)
			if (err == nil) != c.goes || r.appExists("app-1") == c.goes || (len(*calls) > 0) != c.goes {
				t.Fatalf("err = %v, calls %v", err, *calls)
			}
			if ids, err := r.readDeletedApps(); err != nil || !slices.Equal(ids, c.listed) {
				t.Errorf("ids = %v, %v", ids, err)
			}
			if len(res.Warnings) != c.warns {
				t.Errorf("warnings = %q", res.Warnings)
			}
			for _, w := range res.Warnings {
				if strings.Contains(w, r.cfg.GetAgentDataDir()) {
					t.Errorf("the path is in %q", w)
				}
			}
		})
	}
}

// One that fails then leaves the id as any other does: not on the list while
// the app is whole, and on it with a part gone.
func TestFailedDeleteOnAFullDisk(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may remove anything")
	}
	for _, whole := range []bool{true, false} {
		r, _ := baseRepo(t)
		saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
		git := filepath.Join(r.appDataDir("app-1"), ".git")
		var dirs []string
		_ = filepath.WalkDir(git, func(path string, d fs.DirEntry, _ error) error {
			if d.IsDir() && (whole || !strings.Contains(path, "refs")) {
				dirs = append(dirs, path)
			}
			return nil
		})
		chmod := func(mode os.FileMode) {
			for _, d := range dirs {
				_ = os.Chmod(d, mode)
			}
		}
		chmod(0o500)
		t.Cleanup(func() { chmod(0o700) })
		failListWrites(t, syscall.ENOSPC)
		if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err == nil {
			t.Fatal("the delete went through")
		}
		var want []string
		if !whole {
			want = []string{"app-1"}
		}
		if ids, err := r.readDeletedApps(); err != nil || !slices.Equal(ids, want) {
			t.Errorf("whole %v: ids = %v, %v", whole, ids, err)
		}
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

// A delete whose context ends while the containers are stopped leaves the app as
// it is, to be saved or deleted again: they may still run.
func TestInterruptedDeleteKeepsTheApp(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	compose := r.runCompose
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.runCompose = func(ctx context.Context, dir string, args []string) error {
		if slices.Contains(args, "down") {
			cancel()
			return ctx.Err()
		}
		return compose(ctx, dir, args)
	}
	res, err := r.DeleteApp(ctx, "app-1", true, true)
	if !errors.Is(err, context.Canceled) || res.VolumesDeleted || res.BackupsDeleted {
		t.Errorf("delete = %+v, %v; want it interrupted", res, err)
	}
	if !r.appExists("app-1") {
		t.Fatal("the app is gone")
	}
	if links, err := os.ReadDir(r.cfg.GetAppsDir()); err != nil || len(links) != 1 {
		t.Errorf("its link is gone: %v, %v", links, err)
	}
	if ids, err := r.readDeletedApps(); err != nil || len(ids) != 0 {
		t.Errorf("deleted apps = %v, %v", ids, err)
	}
	r.runCompose = compose
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil || r.appExists("app-1") {
		t.Errorf("deleted again: %v", err)
	}
}

// A docker that hangs holds neither the app nor its delete for good, and the
// delete does not go on without it.
func TestDeleteGivesUpOnDocker(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	compose := r.runCompose
	r.deleteBound = 50 * time.Millisecond
	r.runCompose = func(ctx context.Context, _ string, _ []string) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("nobody gave up")
		}
	}
	res, err := r.DeleteApp(context.Background(), "app-1", true, true)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "within 50ms") || res.VolumesDeleted || res.BackupsDeleted {
		t.Errorf("delete = %+v, %v; want it given up", res, err)
	}
	if !r.appExists("app-1") {
		t.Fatal("the app is gone")
	}
	if ids, err := r.readDeletedApps(); err != nil || len(ids) != 0 {
		t.Errorf("deleted apps = %v, %v", ids, err)
	}
	r.runCompose = compose
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})
}

// The id of an app that an earlier delete left whole, in a crash before anything
// was removed, goes off the list with the next delete that fails too. That of an
// app that is gone, or of which a part is, stays.
func TestInterruptedDeleteAgain(t *testing.T) {
	listed := func(t *testing.T, r *Repository) []string {
		t.Helper()
		ids, err := r.readDeletedApps()
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	crashed := func(t *testing.T) *Repository {
		t.Helper()
		r, _ := baseRepo(t)
		saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
		saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})
		if _, err := r.addDeletedApp("app-1"); err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Run("whole", func(t *testing.T) {
		r := crashed(t)
		interruptDelete(t, r)
		if ids := listed(t, r); len(ids) != 0 {
			t.Errorf("deleted apps = %v", ids)
		}
		saveOK(t, r, command.SaveAppRequest{App: filePayload("c")})
	})
	t.Run("a part gone", func(t *testing.T) {
		r := crashed(t)
		if err := os.RemoveAll(filepath.Join(r.appDataDir("app-1"), ".git", "objects")); err != nil {
			t.Fatal(err)
		}
		interruptDelete(t, r)
		if ids := listed(t, r); !slices.Equal(ids, []string{"app-1"}) {
			t.Errorf("deleted apps = %v", ids)
		}
	})
	t.Run("gone", func(t *testing.T) {
		r := crashed(t)
		if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil {
			t.Fatal(err)
		}
		interruptDelete(t, r)
		if ids := listed(t, r); !slices.Equal(ids, []string{"app-1"}) {
			t.Errorf("deleted apps = %v", ids)
		}
	})
}

// interruptDelete has a delete of app-1 end while its containers are stopped.
func interruptDelete(t *testing.T, r *Repository) {
	t.Helper()
	compose := r.runCompose
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.runCompose = func(ctx context.Context, _ string, _ []string) error { cancel(); return ctx.Err() }
	defer func() { r.runCompose = compose }()
	if !r.appExists("app-1") {
		cancel() // nothing runs compose for it
	}
	if _, err := r.DeleteApp(ctx, "app-1", false, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("delete = %v, want it interrupted", err)
	}
}

// A delete on a full disk that is cut short before it removes anything: a whole
// app stays and can be saved, also by the agent's next start, and one that an
// earlier delete removed a part of is on the list, as soon as that can be
// written.
func TestInterruptedDeleteOnAFullDisk(t *testing.T) {
	full := syscall.ENOSPC
	for name, c := range map[string]struct {
		part   bool
		errs   []error // of the writes of the list
		listed []string
	}{
		"whole, full":                         {false, []error{full, full}, nil},
		"whole, room meanwhile":               {false, []error{full}, nil},
		"a part gone, full":                   {true, []error{full, full}, nil},
		"a part gone, room meanwhile":         {true, []error{full}, []string{"app-1"}},
		"a part gone, room before the delete": {true, nil, []string{"app-1"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := baseRepo(t)
			saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
			if c.part { // what a delete removes first
				if err := os.RemoveAll(filepath.Join(r.appDataDir("app-1"), ".git")); err != nil {
					t.Fatal(err)
				}
			}
			failListWrites(t, c.errs...)
			interruptDelete(t, r)
			if !r.appExists("app-1") {
				t.Fatal("the app is gone")
			}
			next := newTestRepoIn(t)
			fakeUp(next)
			if ids, err := next.readDeletedApps(); err != nil || !slices.Equal(ids, c.listed) {
				t.Errorf("deleted apps = %v, %v; want %v", ids, err, c.listed)
			}
			if c.listed != nil {
				wantErr(t, "late save", checkedSave(next, command.SaveAppRequest{App: filePayload("b")}), goneText)
			} else if !c.part {
				saveOK(t, next, command.SaveAppRequest{App: filePayload("b")})
			}
			if _, err := next.DeleteApp(context.Background(), "app-1", false, false); err != nil || next.appExists("app-1") {
				t.Fatalf("deleted again: %v", err)
			}
			wantErr(t, "late save", checkedSave(next, command.SaveAppRequest{App: filePayload("b"), Create: true}), goneText)
		})
	}
}

// The folder of an app of which a part is gone can't be removed either, and its
// id was not kept then: the next delete that fails keeps it.
func TestFailedDeleteOfAPartlyDeletedApp(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may remove anything")
	}
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	stuck := filepath.Join(r.appDataDir("app-1"), "data")
	writeFileT(t, stuck, "live.db", "live")
	chmodT(t, stuck, 0o500)
	failListWrites(t, syscall.ENOSPC, syscall.ENOSPC)
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err == nil {
		t.Fatal("the delete went through")
	}
	if ids, err := r.readDeletedApps(); err != nil || len(ids) != 0 {
		t.Fatalf("ids = %v, %v", ids, err)
	}
	interruptDelete(t, r) // with room again
	if ids, err := r.readDeletedApps(); err != nil || !slices.Equal(ids, []string{"app-1"}) {
		t.Errorf("ids = %v, %v", ids, err)
	}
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

// A delete that overtakes the create: the app's folder was never made.
func TestCreateAfterDeleteOfMissingApp(t *testing.T) {
	r, _ := baseRepo(t)
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "late create", checkedSave(r, command.SaveAppRequest{App: filePayload("a"), Create: true, SaveID: save1}), goneText)
	if r.appExists("app-1") {
		t.Fatal("the app was made")
	}
}

// What became of the saves in between does not matter: each later one names
// all of them, and nobody else changed the app.
func TestRetryAfterARetryThatDidNotCommit(t *testing.T) {
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	invalid := filePayload("b")
	invalid.Files[0].Content = []byte("services: {}\nx-winterflow: {nonsense: 1}\n")
	pinned := exposePayload("app-1", exposeCompose, `"ports":{"app:8080/http":{"host":31005,"pinned":true}}`)
	fetch := sourcePayload(up+"-gone", "")
	fetch.AppID = "app-1"
	refused := func(p command.AppPayload) func(*testing.T, *Repository, func(command.AppPayload) error) {
		return func(t *testing.T, _ *Repository, send func(command.AppPayload) error) {
			if err := send(p); err == nil || errors.Is(err, ErrStaleApp) || errors.Is(err, errAppCreated) {
				t.Fatalf("second save: %v", err)
			}
		}
	}
	for name, second := range map[string]func(*testing.T, *Repository, func(command.AppPayload) error){
		"invalid block": refused(invalid),
		"taken pin":     refused(pinned),
		"failed fetch":  refused(fetch),
		"lost":          func(*testing.T, *Repository, func(command.AppPayload) error) {},
		"busy": func(t *testing.T, r *Repository, send func(command.AppPayload) error) {
			defer r.lockAppOp("app-1")()
			r.busyWait = 20 * time.Millisecond
			if err := send(filePayload("two")); !errors.Is(err, ErrAppBusy) {
				t.Fatalf("second save: %v, want ErrAppBusy", err)
			}
			r.busyWait = 0
		},
	} {
		for _, create := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, create %v", name, create), func(t *testing.T) {
				r, fail := baseRepo(t)
				other := exposePayload("other", exposeCompose, `"ports":{"app:8080/http":{"host":31005,"pinned":true}}`)
				saveOK(t, r, command.SaveAppRequest{App: other})
				in := command.SaveAppRequest{Create: create}
				if !create {
					saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
					in.Base = baseOf(t, r, "app-1")
				}
				send := func(p command.AppPayload, id string, after ...string) error {
					in.App, in.SaveID, in.After = p, id, after
					return checkedSave(r, in)
				}
				*fail = true
				if err := send(filePayload("one"), save1); err == nil {
					t.Fatal("the deploy did not fail")
				}
				*fail = false
				second(t, r, func(p command.AppPayload) error { return send(p, save2, save1) })
				if err := send(filePayload("three"), save3, save1, save2); err != nil {
					t.Fatalf("third save: %v", err)
				}
				// The second one was only late.
				if err := send(filePayload("two"), save2, save1); !errors.Is(err, ErrStaleApp) && !errors.Is(err, errAppCreated) {
					t.Fatalf("late second save: %v", err)
				}
				if got := textOf(t, r); got != "three" {
					t.Fatalf("text = %q", got)
				}
			})
		}
	}
}

// A save that is refused is not recorded: another editor's record stays.
func TestRefusedSaveKeepsAnotherEditorsRecord(t *testing.T) {
	r, fail := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	*fail = true
	if err := checkedSave(r, command.SaveAppRequest{App: filePayload("mine"), Base: old, SaveID: save1}); err == nil {
		t.Fatal("the deploy did not fail")
	}
	*fail = false
	bad := filePayload("x")
	bad.Files[0].Content = []byte("services: {}\nx-winterflow: {nonsense: 1}\n")
	if err := checkedSave(r, command.SaveAppRequest{App: bad, Base: baseOf(t, r, "app-1"), SaveID: "other-001"}); err == nil {
		t.Fatal("an invalid block was saved")
	}
	saveOK(t, r, command.SaveAppRequest{App: filePayload("mine too"), Base: old, SaveID: save2, After: []string{save1}})
}

// A newer save put the content back, so the older ones' base fits again.
func TestDelayedOlderSaveRefusedAfterARevert(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	saveOK(t, r, command.SaveAppRequest{App: filePayload("b"), Base: old, SaveID: save2, After: []string{save1}})
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a"), Base: old, SaveID: save3, After: []string{save1, save2}})
	if baseOf(t, r, "app-1") != old {
		t.Fatal("the revert changed the base")
	}
	wantErr(t, "older", checkedSave(r, command.SaveAppRequest{App: filePayload("older"), Base: old, SaveID: save1}), command.StaleAppText)
	wantErr(t, "older, second", checkedSave(r, command.SaveAppRequest{App: filePayload("older"), Base: old, SaveID: save2, After: []string{save1}}), command.StaleAppText)
	wantErr(t, "older create", checkedSave(r, command.SaveAppRequest{App: filePayload("older"), Create: true, SaveID: save1}), createdText)
	if got := textOf(t, r); got != "a" {
		t.Fatalf("text = %q", got)
	}
}

// A save that fails while it writes or commits leaves the app as it was, its
// ports too.
func TestFailedWriteIsUndone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	r, _ := baseRepo(t)
	first := exposePayload("app-1", exposeCompose, `"ports":{"app:8080/http":{"host":31005,"pinned":true}}`)
	saveOK(t, r, command.SaveAppRequest{App: first})
	old, dir := baseOf(t, r, "app-1"), r.appDataDir("app-1")
	next := exposePayload("app-1", exposeCompose, `"ports":{"app:8080/http":{"host":31006,"pinned":true}}`)

	// A file below another file can't be written; the others are by then.
	broken := next
	broken.Files = append(slices.Clone(next.Files), command.ContentItem{Name: "compose.yml/x", Content: []byte("x")})
	if err := checkedSave(r, command.SaveAppRequest{App: broken, Base: old, SaveID: save1}); err == nil || !strings.Contains(err.Error(), "write app store") {
		t.Fatalf("err = %v", err)
	}
	if baseOf(t, r, "app-1") != old {
		t.Fatal("a failed write changed the app")
	}

	objects := func(mode os.FileMode) {
		_ = filepath.WalkDir(filepath.Join(dir, ".git", "objects"), func(path string, d fs.DirEntry, _ error) error {
			if d.IsDir() {
				return os.Chmod(path, mode)
			}
			return nil
		})
	}
	objects(0o500)
	t.Cleanup(func() { objects(0o700) })
	if err := checkedSave(r, command.SaveAppRequest{App: next, Base: old, SaveID: save1}); err == nil || !strings.Contains(err.Error(), "commit") {
		t.Fatalf("err = %v", err)
	}
	if baseOf(t, r, "app-1") != old {
		t.Fatal("a failed commit changed the app")
	}
	if got := r.portIndex[31005]; got.appID != "app-1" || r.portIndex[31006].appID != "" {
		t.Fatalf("port index: %v", r.portIndex)
	}
	objects(0o700)
	saveOK(t, r, command.SaveAppRequest{App: next, Base: old, SaveID: save2, After: []string{save1}})
	if r.portIndex[31006].appID != "app-1" {
		t.Fatalf("port index: %v", r.portIndex)
	}
}

func TestGetAppGivesUpWhenBusy(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	r.busyWait = 20 * time.Millisecond
	unlock, err := r.lockApp(context.Background(), "app-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := r.GetApp(context.Background(), "app-1"); !errors.Is(err, ErrAppBusy) {
		t.Fatalf("err = %v, want ErrAppBusy", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.GetApp(ctx, "app-1"); errors.Is(err, ErrAppBusy) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

// A refused save that put a folder where the app has a file leaves the file.
func TestUndoBringsBackAFileReplacedByAFolder(t *testing.T) {
	r, _ := baseRepo(t)
	saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
	old := baseOf(t, r, "app-1")
	p := filePayload("b")
	p.Files[0].Content = []byte("services: {}\nx-winterflow: {nonsense: 1}\n")
	for i := range p.Files {
		if p.Files[i].Name == "a.txt" {
			p.Files[i].Name = "a.txt/b/c"
		}
	}
	p.Config = []byte(strings.ReplaceAll(string(p.Config), "a.txt", "a.txt/b/c"))
	if err := checkedSave(r, command.SaveAppRequest{App: p, Base: old}); err == nil {
		t.Fatal("an invalid block was saved")
	}
	if got := textOf(t, r); got != "a" || baseOf(t, r, "app-1") != old {
		t.Fatalf("text = %q", got)
	}
}

// A delete that is cut short keeps the app, but docker may have removed some of
// its volumes by then. The answer says so, and only when they were to go.
func TestCutShortDeleteNamesTheVolumes(t *testing.T) {
	const gone = "Some of its volumes, and the data in them, may already be gone."
	for name, interrupted := range map[string]bool{"time limit": false, "interrupted": true} {
		for _, volumes := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, volumes %v", name, volumes), func(t *testing.T) {
				r, _ := baseRepo(t)
				saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if !interrupted {
					r.deleteBound = 50 * time.Millisecond
				}
				r.runCompose = func(ctx context.Context, _ string, _ []string) error {
					if interrupted {
						cancel()
					}
					<-ctx.Done()
					return ctx.Err()
				}
				_, err := r.DeleteApp(ctx, "app-1", volumes, false)
				if err == nil || strings.Contains(err.Error(), gone) != volumes {
					t.Errorf("delete = %v", err)
				}
			})
		}
	}
}
