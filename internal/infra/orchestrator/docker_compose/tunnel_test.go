package dockercompose

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
)

const tunnelCompose = `services:
  web:
    image: nginx
  admin:
    image: nginx
x-winterflow:
  expose:
    - { container: web, port: 8080 }
`

const adminCompose = `services:
  web:
    image: nginx
  admin:
    image: nginx
x-winterflow:
  expose:
    - { container: admin, port: 9000 }
`

// viaIngress publishes hostname through the tunnel from web:8080.
func viaIngress(hostname string) string {
	return `"ingress":{"domains":[{"domain":"` + hostname + `","expose":"web:8080","ssl":false,"via":"cloudflare"}],"redirects":[]}`
}

func mustSave(t *testing.T, r *Repository, appID, compose, extra string) {
	t.Helper()
	if _, err := r.saveWithoutDeploy(exposePayload(appID, compose, extra)); err != nil {
		t.Fatal(err)
	}
}

// fakeConnectorDocker answers the connector's docker calls: labels is the inspect
// answer's label JSON ("" for no container), image the container's, fail an
// error per verb ("image rm" for that one), tags the RepoTags of another image
// than the pinned one.
type fakeConnectorDocker struct {
	labels string
	image  string
	tags   string
	info   string
	fail   map[string]error
	calls  [][]string
}

func (f *fakeConnectorDocker) run(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)
	verb := args[0]
	if verb == "image" && args[1] == "rm" {
		return nil, f.fail["image rm"]
	}
	if verb == "image" && args[len(args)-1] != ConnectorImage {
		return []byte(cmp.Or(f.tags, "null") + "\n"), nil
	}
	if err := f.fail[verb]; err != nil {
		return nil, err
	}
	switch verb {
	case "container":
		if f.labels == "" {
			return nil, errors.New("exit status 1: Error response from daemon: No such container: " + connectorName)
		}
		return []byte("c0ffee " + cmp.Or(f.image, ConnectorImage) + " " + f.labels + "\n"), nil
	case "info":
		return []byte(f.info), nil
	}
	return nil, nil
}

func (f *fakeConnectorDocker) verbs() (out []string) {
	for _, c := range f.calls {
		out = append(out, c[0])
	}
	return out
}

func connectorRepo(t *testing.T, f *fakeConnectorDocker) *Repository {
	t.Helper()
	r := newTestRepo(t)
	r.connectorDocker = f.run
	return r
}

var testSpec = ConnectorSpec{TunnelID: "t-1", TokenFile: "/data/tunnel/token", UID: 1000, GID: 1001, MetricsPort: 40123}

func TestConnectorArgs(t *testing.T) {
	want := []string{"run", "-d", "--name", "winterflow-cloudflared", "--restart", "unless-stopped",
		"--network", "host", "--userns", "host", "--user", "1000:1001", "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--memory", "256m", "--pids-limit", "256",
		"--log-opt", "max-size=5m", "--log-opt", "max-file=2",
		"--label", "dev.winterflow.tunnel=t-1",
		"-v", "/data/tunnel/token:/token:ro", "-e", "TUNNEL_TOKEN_FILE=/token",
		"cloudflare/cloudflared:2026.12.2@sha256:1984c699f48667554b8249e4f4953bf3d217ec20a9f6974a3770fb79712087e4",
		"tunnel", "--no-autoupdate", "--metrics", "127.0.0.1:40123", "run"}
	if got := connectorArgs(testSpec); !slices.Equal(got, want) {
		t.Fatalf("args =\n%q\nwant\n%q", got, want)
	}
}

func TestForeignContainerIsLeftAlone(t *testing.T) {
	for _, labels := range []string{`{}`, `null`, `{"note":"a,dev.winterflow.tunnel=t-1"}`} {
		for name, op := range map[string]func(*Repository) error{
			"start":  func(r *Repository) error { return r.StartConnector(context.Background(), testSpec) },
			"resume": func(r *Repository) error { return r.ResumeConnector(context.Background()) },
			"remove": func(r *Repository) error { return r.RemoveConnector(context.Background(), "t-1") },
		} {
			f := &fakeConnectorDocker{labels: labels}
			if err := op(connectorRepo(t, f)); !errors.Is(err, ErrForeignContainer) {
				t.Errorf("%s with labels %s: %v", name, labels, err)
			}
			for _, v := range f.verbs() {
				if v != "info" && v != "container" {
					t.Errorf("%s with labels %s ran docker %s", name, labels, v)
				}
			}
		}
	}
}

// Our own container is replaced, by its id, only after the image is there.
func TestStartReplacesOurContainer(t *testing.T) {
	f := &fakeConnectorDocker{labels: `{"dev.winterflow.tunnel":"old"}`, fail: map[string]error{"image": errors.New("no such image")}}
	r := connectorRepo(t, f)
	if err := r.StartConnector(context.Background(), testSpec); err != nil {
		t.Fatal(err)
	}
	if want := []string{"info", "container", "image", "pull", "container", "rm", "run"}; !slices.Equal(f.verbs(), want) {
		t.Fatalf("calls = %v", f.verbs())
	}
	if rm := f.calls[5]; !slices.Equal(rm, []string{"rm", "-f", "c0ffee"}) {
		t.Fatalf("rm = %v", rm)
	}
	if id, state, ok := r.ConnectorState(); id != "t-1" || state != "running" || !ok {
		t.Fatalf("state = %q %q %v", id, state, ok)
	}
	f.calls, f.fail["pull"] = nil, errors.New("manifest unknown")
	if err := r.StartConnector(context.Background(), testSpec); err == nil || slices.Contains(f.verbs(), "rm") {
		t.Fatalf("a failed pull: %v, calls %v", err, f.verbs())
	}
}

func TestRemoveConnectorOnlyOfItsTunnel(t *testing.T) {
	f := &fakeConnectorDocker{labels: `{"dev.winterflow.tunnel":"new"}`}
	r := connectorRepo(t, f)
	if err := r.RemoveConnector(context.Background(), "old"); err != nil || slices.Contains(f.verbs(), "rm") {
		t.Fatalf("remove of another tunnel: %v, calls %v", err, f.verbs())
	}
	if err := r.RemoveConnector(context.Background(), "new"); err != nil || !slices.Contains(f.verbs(), "rm") {
		t.Fatalf("remove: %v, calls %v", err, f.verbs())
	}
	if id, state, ok := r.ConnectorState(); id != "" || state != "" || !ok {
		t.Fatalf("state = %q %q %v", id, state, ok)
	}
}

func TestRootlessRefused(t *testing.T) {
	f := &fakeConnectorDocker{info: `["name=seccomp,profile=builtin","name=rootless"]`}
	r := connectorRepo(t, f)
	for range 2 {
		if err := r.StartConnector(context.Background(), testSpec); !errors.Is(err, ErrRootlessDocker) {
			t.Fatalf("err = %v", err)
		}
	}
	if !slices.Equal(f.verbs(), []string{"info"}) {
		t.Fatalf("calls = %v, want docker info once", f.verbs())
	}
	// A failed docker info is no answer: it is asked again.
	f = &fakeConnectorDocker{fail: map[string]error{"info": errors.New("down")}}
	r = connectorRepo(t, f)
	if err := r.StartConnector(context.Background(), testSpec); err == nil {
		t.Fatal("started without knowing")
	}
	f.fail = nil
	if err := r.StartConnector(context.Background(), testSpec); err != nil {
		t.Fatal(err)
	}
}

func TestStartRefusesABadTunnelID(t *testing.T) {
	f := &fakeConnectorDocker{}
	r := connectorRepo(t, f)
	for _, id := range []string{"", "a,b", "a b", "a=b", strings.Repeat("a", 65)} {
		s := testSpec
		s.TunnelID = id
		if err := r.StartConnector(context.Background(), s); err == nil {
			t.Errorf("%q accepted", id)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls = %v", f.calls)
	}
}

// The status report's one docker ps also tells the connector's state; a
// failed one, or one that began before our own change, tells nothing.
func TestConnectorStateComesFromTheStatusPS(t *testing.T) {
	r := newTestRepo(t)
	if _, _, ok := r.ConnectorState(); ok {
		t.Fatal("known before any docker ps")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	log := filepath.Join(bin, "log")
	ps := func(line string, code string) {
		t.Helper()
		script := "#!/bin/sh\necho \"$@\" >> " + log + "\necho '" + line + "'\nexit " + code + "\n"
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what, wantID, wantState string, wantOK bool) {
		t.Helper()
		if id, state, ok := r.ConnectorState(); id != wantID || state != wantState || ok != wantOK {
			t.Fatalf("%s: %q %q %v", what, id, state, ok)
		}
	}
	ours := `{"ID":"c1","Names":"winterflow-cloudflared","State":"exited","Status":"","Labels":"a=b,dev.winterflow.tunnel=t-1"}`
	ps(ours, "0")
	if _, err := r.StatusReport(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("ours", "t-1", "exited", true)
	if raw, _ := os.ReadFile(log); strings.Count(string(raw), "\n") != 1 || strings.Contains(string(raw), "--filter") {
		t.Fatalf("docker calls: %s", raw)
	}
	ps(ours, "1")
	_, _ = r.StatusReport(context.Background())
	check("failed ps", "", "", false)
	ps(`{"ID":"c1","Names":"winterflow-cloudflared","State":"running","Labels":"a=b"}`, "0")
	_, _ = r.StatusReport(context.Background())
	check("foreign", "", "", true)
	ps(`{"ID":"c1","Names":"my-winterflow-cloudflared","State":"running","Labels":"dev.winterflow.tunnel=t-1"}`, "0")
	_, _ = r.StatusReport(context.Background())
	check("another name", "", "", true)

	// A ps that began before the connector was started does not say "none".
	gen := r.connectorGen()
	r.setConnector(runningConnector("t-2"), true)
	r.noteConnector(gen, nil, nil)
	check("stale ps", "t-2", "running", true)
	// One project's ps says nothing about it either.
	_, _ = r.appRunning(context.Background(), "app-1")
	check("filtered ps", "t-2", "running", true)
}

func TestReportNamesAppsWithoutHostnames(t *testing.T) {
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, viaIngress("blog.example.com"))
	mustSave(t, r, "app-2", exposeCompose, "")
	mustSave(t, r, "app-3", tunnelCompose, `"ingress":{"domains":[{"domain":"a.example.com","upstream_port":8080,"ssl":false},{"domain":"b.example.com","upstream_port":9090,"ssl":false,"via":"cloudflare"}],"redirects":[]}`)
	apps, complete := r.TunnelApps()
	want := []command.TunnelApp{
		{AppID: "app-1", Routes: []command.TunnelRoute{{Hostname: "blog.example.com", Port: 31000}}},
		{AppID: "app-2", Routes: []command.TunnelRoute{}},
		{AppID: "app-3", Routes: []command.TunnelRoute{{Hostname: "b.example.com", Port: 9090}}},
	}
	if !complete || !reflect.DeepEqual(apps, want) {
		t.Fatalf("apps = %+v, complete %v", apps, complete)
	}
}

func TestDuplicateHostnameIsReportedByBoth(t *testing.T) {
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, viaIngress("blog.example.com"))
	mustSave(t, r, "app-2", tunnelCompose, viaIngress("blog.example.com"))
	apps, _ := r.TunnelApps()
	if len(apps) != 2 || apps[0].Routes[0] != (command.TunnelRoute{Hostname: "blog.example.com", Port: 31000}) ||
		apps[1].Routes[0] != (command.TunnelRoute{Hostname: "blog.example.com", Port: 31001}) {
		t.Fatalf("apps = %+v", apps)
	}
}

func TestReportLeavesOutUnreadableApps(t *testing.T) {
	good := `{"ports":{"web:8080/http":{"host":31000,"pinned":false}},` + viaIngress("blog.example.com") + `}`
	for name, config := range map[string]string{
		"broken JSON":     `{`,
		"broken ingress":  `{"ingress":[]}`,
		"invalid ingress": strings.Replace(good, "cloudflare", "elsewhere", 1),
		"broken ports":    strings.Replace(good, "31000", "99999", 1),
		"no port yet":     strings.Replace(good, "web:8080/http", "web:8081/http", 1),
		"another's port":  strings.Replace(good, "31000", "31001", 1),
	} {
		r, _ := portRepo(t)
		mustSave(t, r, "app-1", tunnelCompose, viaIngress("blog.example.com"))
		mustSave(t, r, "app-2", tunnelCompose, "")
		path := filepath.Join(r.appDataDir("app-1"), configRel)
		if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		apps, complete := r.TunnelApps()
		if complete || len(apps) != 1 || apps[0].AppID != "app-2" {
			t.Errorf("%s: apps = %+v, complete %v", name, apps, complete)
		}
	}
	r, _ := portRepo(t)
	if err := os.RemoveAll(r.cfg.GetAppsDataDir()); err != nil {
		t.Fatal(err)
	}
	if apps, complete := r.TunnelApps(); complete || len(apps) != 0 {
		t.Errorf("no apps folder: apps = %+v, complete %v", apps, complete)
	}
}

// An app whose files are being written right now is left out.
func TestReportLeavesOutAnAppBeingSaved(t *testing.T) {
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, viaIngress("blog.example.com"))
	unlock, err := r.lockApp(context.Background(), "app-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if apps, complete := r.TunnelApps(); complete || len(apps) != 0 {
		t.Fatalf("apps = %+v, complete %v", apps, complete)
	}
}

func TestHeldPortIsNotReallocated(t *testing.T) {
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, viaIngress("blog.example.com"))
	r.TunnelApps() // the report: 31000 is held from here on
	mustSave(t, r, "app-1", tunnelCompose, "")
	if got := portsOf(t, r, "app-1")["web:8080/http"].Host; got != 31000 {
		t.Fatalf("the entry that has the port lost it: %d", got)
	}
	// Freed by the app: not for another app, nor for its other entry.
	mustSave(t, r, "app-1", adminCompose, "")
	if got := portsOf(t, r, "app-1")["admin:9000/http"].Host; got != 31001 {
		t.Fatalf("allocated %d", got)
	}
	mustSave(t, r, "app-2", tunnelCompose, "")
	if got := portsOf(t, r, "app-2")["web:8080/http"].Host; got != 31002 {
		t.Fatalf("allocated %d", got)
	}
	pin := `"ports":{"web:8080/http":{"host":31000,"pinned":true}}`
	_, err := r.saveWithoutDeploy(exposePayload("app-2", tunnelCompose, pin))
	if !errors.Is(err, ErrPortTaken) || !strings.Contains(err.Error(), "of the app app-1") {
		t.Fatalf("pin: %v", err)
	}
	// Released: free again.
	r.SetHeldPorts(nil)
	mustSave(t, r, "app-2", tunnelCompose, pin)
}

// A pin may not move a held port to another entry of the same app either:
// its hostname would lead to what that entry serves.
func TestHeldPortStaysWithItsEntry(t *testing.T) {
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, viaIngress("blog.example.com"))
	r.TunnelApps()
	_, err := r.saveWithoutDeploy(exposePayload("app-1", adminCompose, `"ports":{"admin:9000/http":{"host":31000,"pinned":true}}`))
	if !errors.Is(err, ErrPortTaken) || !strings.Contains(err.Error(), "port 31000 belongs to web:8080/http of this app") ||
		!strings.Contains(err.Error(), "leave admin:9000/http on another port in this save") {
		t.Fatalf("pin: %v", err)
	}
	// What the refusal says to do works.
	mustSave(t, r, "app-1", adminCompose, "")
	r.SetHeldPorts(nil)
	mustSave(t, r, "app-1", adminCompose, `"ports":{"admin:9000/http":{"host":31000,"pinned":true}}`)
}

// Rolling back to a revision that had the port gives it another one.
func TestRollbackDoesNotTakeAHeldPort(t *testing.T) {
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, viaIngress("blog.example.com"))
	r.TunnelApps()
	v1, _ := gitHead(r.appDataDir("app-1"))
	mustSave(t, r, "app-1", adminCompose, "")
	if _, err := r.rollbackWithoutDeploy("app-1", v1, false); err != nil {
		t.Fatal(err)
	}
	if got := portsOf(t, r, "app-1")["web:8080/http"].Host; got == 31000 {
		t.Fatal("the held port came back")
	}
}

func TestAllPortsHeld(t *testing.T) {
	for key, want := range map[int]string{
		AllPorts:    "check the Cloudflare connection in Settings",
		AwaitDocker: "waiting for Docker to answer; try again once Docker runs",
	} {
		r, _ := portRepo(t)
		mustSave(t, r, "app-1", tunnelCompose, "")
		r.SetHeldPorts(map[int]string{key: ""})
		mustSave(t, r, "app-1", tunnelCompose, "") // keeps what it has
		for _, extra := range []string{"", `"ports":{"web:8080/http":{"host":31005,"pinned":true}}`} {
			_, err := r.saveWithoutDeploy(exposePayload("app-2", tunnelCompose, extra))
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "few minutes") ||
				key == AwaitDocker && strings.Contains(err.Error(), "Cloudflare") {
				t.Fatalf("%d, %q: %v", key, extra, err)
			}
		}
	}
}

// A folder without a configuration is no app.
func TestReportSkipsFoldersThatAreNoApps(t *testing.T) {
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, "")
	if err := os.MkdirAll(r.appDataDir("lost+found"), 0o755); err != nil {
		t.Fatal(err)
	}
	if apps, complete := r.TunnelApps(); !complete || len(apps) != 1 {
		t.Fatalf("apps = %+v, complete %v", apps, complete)
	}
}

// A delete is announced while the folder is whole, and no report reads the
// app from there on.
func TestDeleteIsAnnounced(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no docker
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, "")
	calls := 0
	r.OnAppDelete(func(appID string) {
		calls++
		if appID != "app-1" || r.AppGone(appID) {
			t.Errorf("announced %s, gone %v", appID, r.AppGone(appID))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		if unlock, err := r.lockApp(ctx, appID); err == nil {
			unlock()
			t.Error("the app can still be read")
		}
	})
	if _, err := r.DeleteApp(context.Background(), "app-1", false, false); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !r.AppGone("app-1") {
		t.Fatalf("announced %d times, gone %v", calls, r.AppGone("app-1"))
	}
	// Without the apps folder nothing is known to be gone.
	if err := os.RemoveAll(r.cfg.GetAppsDataDir()); err != nil {
		t.Fatal(err)
	}
	if r.AppGone("app-1") {
		t.Fatal("gone without an apps folder")
	}
}

// A delete whose caller is gone still removes the folder: the containers
// went already.
func TestDeleteOutlivesItsCaller(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no docker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, _ := portRepo(t)
	mustSave(t, r, "app-1", tunnelCompose, "")
	held, err := r.lockApp(context.Background(), "app-1")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := r.DeleteApp(ctx, "app-1", false, false); done <- err }()
	select { // it reaches the folder and waits for its other writer
	case err := <-done:
		t.Fatalf("ended beside another writer: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		t.Fatalf("gave up: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	held()
	if err := <-done; err != nil || !r.AppGone("app-1") {
		t.Fatalf("err %v, gone %v", err, r.AppGone("app-1"))
	}
}

// Every change that is deployed is announced once it is committed, before
// the slow part (a pull, compose up), and can be read then.
func TestCommitIsAnnouncedBeforeTheDeploy(t *testing.T) {
	r, _ := portRepo(t)
	up, commit := newUpstream(t)
	commit("compose.yml", tunnelCompose)
	ctx := context.Background()

	var steps []string
	var want string // the app the announcement is about
	deployErr := error(nil)
	r.runCompose = func(_ context.Context, _ string, args []string) error {
		steps = append(steps, "docker")
		return deployErr
	}
	r.OnAppCommit(func() {
		steps = append(steps, "committed")
		lockCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		unlock, err := r.lockApp(lockCtx, want)
		if err != nil {
			t.Error("the app can't be read yet")
			return
		}
		unlock()
		apps, _ := r.TunnelApps()
		i := slices.IndexFunc(apps, func(a command.TunnelApp) bool { return a.AppID == want })
		if i < 0 || len(apps[i].Routes) != 1 || apps[i].Routes[0].Port == 0 {
			t.Errorf("%s: apps = %+v", want, apps)
		}
	})
	check := func(what string, announced bool) {
		t.Helper()
		first := len(steps) > 0 && steps[0] == "committed"
		count := 0
		for _, s := range steps {
			if s == "committed" {
				count++
			}
		}
		if first != announced || announced && count != 1 || !announced && count != 0 {
			t.Errorf("%s: steps %v", what, steps)
		}
		steps = nil
	}
	save := func(id, extra string, draft bool) string {
		t.Helper()
		hash, _, err := r.SaveAppResult(ctx, exposePayload(id, tunnelCompose, extra), draft)
		if err != nil && deployErr == nil {
			t.Fatal(err)
		}
		return hash
	}

	want = "app-1"
	hash := save(want, viaIngress("blog.example.com"), false)
	check("save", true)
	save(want, viaIngress("shop.example.com"), true)
	check("draft", true)
	if _, err := r.Rollback(ctx, want, hash); err != nil {
		t.Fatal(err)
	}
	check("rollback", true)
	deployErr = errors.New("no such image")
	save(want, viaIngress("news.example.com"), false)
	check("a save whose deploy fails", true)
	deployErr = nil

	want = "git-app"
	p := sourcePayload(up, "")
	p.Config = []byte(strings.TrimSuffix(string(p.Config), "}") + "," + viaIngress("git.example.com") + "}")
	if _, _, err := r.SaveAppResult(ctx, p, false); err != nil {
		t.Fatal(err)
	}
	check("save of a git-sourced app", true)
	commit("a.txt", "1")
	if err := r.UpdateApp(ctx, want); err != nil {
		t.Fatal(err)
	}
	check("update", true)
	if err := r.UpdateApp(ctx, want); err != nil {
		t.Fatal(err)
	}
	check("update without a change", false)
	commit("a.txt", "2")
	if ids := r.RefreshDueSources(ctx); len(ids) != 1 {
		t.Fatalf("updated %v", ids)
	}
	check("source poll", true)

	bad := exposePayload("app-1", tunnelCompose+"  bogus: 1\n", "")
	if _, _, err := r.SaveAppResult(ctx, bad, false); err == nil {
		t.Fatal("saved an unknown x-winterflow key")
	}
	check("a refused save", false)
}

const oldConnectorImage = "cloudflare/cloudflared:2026.1.0@sha256:0000000000000000000000000000000000000000000000000000000000000001"

// The image of the connector that was replaced goes, once the new one runs,
// and is never forced.
func TestPreviousConnectorImageIsRemoved(t *testing.T) {
	for name, tc := range map[string]struct {
		labels, image string
		tags          string
		fail          map[string]error
		removed       bool
		wantErr       bool
	}{
		"another pin":         {labels: `{"dev.winterflow.tunnel":"t-1"}`, image: oldConnectorImage, removed: true},
		"named by its digest": {labels: `{"dev.winterflow.tunnel":"t-1"}`, image: oldConnectorImage, tags: `["cloudflare/cloudflared@sha256:01"]`, removed: true},
		"also tagged":         {labels: `{"dev.winterflow.tunnel":"t-1"}`, image: oldConnectorImage, tags: `["cloudflare/cloudflared@sha256:01","cloudflare/cloudflared:2026.1.0"]`},
		"tags unreadable":     {labels: `{"dev.winterflow.tunnel":"t-1"}`, image: oldConnectorImage, tags: `?`},
		"in use, or gone":     {labels: `{"dev.winterflow.tunnel":"t-1"}`, image: oldConnectorImage, removed: true, fail: map[string]error{"image rm": errors.New("conflict: image is being used")}},
		"the same pin":        {labels: `{"dev.winterflow.tunnel":"t-1"}`, image: ConnectorImage},
		"not a pin of ours":   {labels: `{"dev.winterflow.tunnel":"t-1"}`, image: "cloudflare/cloudflared:latest"},
		"no container":        {image: oldConnectorImage},
		"the new one failed":  {labels: `{"dev.winterflow.tunnel":"t-1"}`, image: oldConnectorImage, fail: map[string]error{"run": errors.New("no space")}, wantErr: true},
		"a foreign container": {labels: `{}`, image: oldConnectorImage, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeConnectorDocker{labels: tc.labels, image: tc.image, tags: tc.tags, fail: tc.fail}
			r := connectorRepo(t, f)
			if err := r.StartConnector(context.Background(), testSpec); (err != nil) != tc.wantErr {
				t.Fatal(err)
			}
			var rm [][]string
			for i, c := range f.calls {
				if c[0] == "image" && c[1] == "rm" {
					rm = append(rm, c)
					if !slices.Contains(f.verbs()[:i], "run") {
						t.Error("removed before the new one ran")
					}
				}
			}
			var want [][]string
			if tc.removed {
				want = [][]string{{"image", "rm", oldConnectorImage}}
			}
			if !reflect.DeepEqual(rm, want) {
				t.Fatalf("removed %v, want %v", rm, want)
			}
			if _, state, ok := r.ConnectorState(); !tc.wantErr && (!ok || state != "running") {
				t.Fatalf("state %q %v", state, ok)
			}
		})
	}
}
