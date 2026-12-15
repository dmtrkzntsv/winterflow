package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
)

// execCompose declares one command (add-user) on the app service.
const execCompose = `services:
  app:
    image: example/nextcloud
  db:
    image: postgres:16
x-winterflow:
  commands:
    add-user:
      label: Add user
      service: app
      user: www-data
      workdir: /var/www
      argv: [php, occ, user:add, "{username}"]
      timeout: 2m
      parameters:
        username: { required: true, pattern: '^[a-z]+$' }
`

// fakeExec is one exec the fake daemon runs: live until killed or exited.
type fakeExec struct {
	end   chan struct{}
	once  sync.Once
	state dockerapi.ExecState // guarded by execEngine.mu
}

// execEngine is a fake Docker daemon whose ends are confirmed at once.
type execEngine struct {
	mu      sync.Mutex
	finds   []string // "project/service"
	specs   []dockerapi.ExecSpec
	execs   map[string]*fakeExec
	byRun   map[string]*fakeExec
	kills   []string // run ids
	onKill  func(runID string)
	creates int
}

func (e *execEngine) FindServiceContainer(_ context.Context, project, service string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finds = append(e.finds, project+"/"+service)
	return "ctr-" + service, nil
}

func (e *execEngine) ExecCreate(_ context.Context, _ string, spec dockerapi.ExecSpec) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.creates++
	id := fmt.Sprintf("exec-%d", e.creates)
	x := &fakeExec{end: make(chan struct{}), state: dockerapi.ExecState{Found: true}}
	e.execs[id] = x
	e.specs = append(e.specs, spec)
	for _, env := range spec.Env {
		if run, ok := strings.CutPrefix(env, "WF_RUN_ID="); ok {
			e.byRun[run] = x
		}
	}
	return id, nil
}

func (e *execEngine) ExecStart(ctx context.Context, execID string, _ io.Writer, started func()) error {
	e.mu.Lock()
	x := e.execs[execID]
	x.state.Running = true
	e.mu.Unlock()
	started()
	select {
	case <-x.end:
	case <-ctx.Done():
	}
	return nil
}

func (e *execEngine) ExecInspect(_ context.Context, execID string) (dockerapi.ExecState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	x := e.execs[execID]
	if x == nil {
		return dockerapi.ExecState{}, nil
	}
	return x.state, nil
}

func (e *execEngine) ContainerRunning(context.Context, string) (bool, error) { return true, nil }

// exit ends run runID's process with code.
func (e *execEngine) exit(runID string, code int) {
	e.mu.Lock()
	x := e.byRun[runID]
	if x != nil {
		x.state = dockerapi.ExecState{Found: true, ExitCode: &code}
	}
	e.mu.Unlock()
	if x != nil {
		x.once.Do(func() { close(x.end) })
	}
}

// kill is the run's Killer: the process ends at once (SIGKILL's 137).
func (e *execEngine) kill(_ context.Context, _, runID string) (bool, error) {
	e.mu.Lock()
	e.kills = append(e.kills, runID)
	hook := e.onKill
	e.mu.Unlock()
	if hook != nil {
		hook(runID)
	}
	e.exit(runID, 137)
	return true, nil
}

func (e *execEngine) killed() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.kills)
}

// newExecRepo is a repository with app-1 saved (execCompose, a draft: no
// compose runs) and its run registry on a fake daemon. Every run still
// live at the end is ended before the data dir goes.
func newExecRepo(t *testing.T) (*Repository, *execEngine) {
	t.Helper()
	r := newTestRepo(t)
	if _, err := saveConfig(t, r, "app-1", execCompose, plainConfig); err != nil {
		t.Fatal(err)
	}
	life, cancel := context.WithCancel(context.Background())
	eng := &execEngine{execs: map[string]*fakeExec{}, byRun: map[string]*fakeExec{}}
	r.useExecEngine(life, eng, eng.kill)
	r.exec.Sweep(life)
	t.Cleanup(func() {
		for _, run := range r.exec.Live() {
			eng.exit(run.RunID, 0)
		}
		waitFor(t, func() bool { return len(r.exec.Live()) == 0 })
		cancel()
	})
	return r, eng
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func declared(runID string) command.ExecRequest {
	return command.ExecRequest{AppID: "app-1", RunID: runID, Command: "add-user",
		Params: map[string]string{"username": "ann"}, StartedBy: "ui:test"}
}

func TestExecAppDeclared(t *testing.T) {
	r, eng := newExecRepo(t)
	ctx := context.Background()
	// A shorter timeout asked for by the request applies (a user or
	// workdir beside a command is refused by Validate).
	in := declared("run-0001")
	in.TimeoutSeconds = 30
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	run, err := r.ExecApp(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != command.RunRunning || run.Command != "add-user" || run.Service != "app" ||
		run.User != "www-data" || run.Workdir != "/var/www" || run.TimeoutSeconds != 30 || run.StartedBy != "ui:test" {
		t.Fatalf("run = %+v", run)
	}
	eng.mu.Lock()
	spec, finds := eng.specs[0], slices.Clone(eng.finds)
	eng.mu.Unlock()
	if want := []string{"php", "occ", "user:add", "ann"}; !slices.Equal(spec.Cmd, want) ||
		spec.User != "www-data" || spec.WorkingDir != "/var/www" || !slices.Contains(spec.Env, "WF_RUN_ID=run-0001") {
		t.Fatalf("exec spec = %+v", spec)
	}
	if want := projectName("app-1") + "/app"; !slices.Equal(finds, []string{want}) {
		t.Fatalf("container lookup = %v, want %s", finds, want)
	}

	// Without a shorter request the declaration's timeout applies.
	if run, err := r.ExecApp(ctx, declared("run-0002")); err != nil || run.TimeoutSeconds != 120 {
		t.Fatalf("run = %+v, %v", run, err)
	}

	eng.exit("run-0001", 0)
	waitFor(t, func() bool {
		got, err := r.ExecGet(ctx, command.ExecGetRequest{AppID: "app-1", RunID: "run-0001"})
		return err == nil && got.Run.Status == command.RunExited
	})

	// A parameter the declaration refuses, or an unknown command.
	bad := declared("run-0003")
	bad.Params = map[string]string{"username": "Ann!"}
	if _, err := r.ExecApp(ctx, bad); err == nil || !strings.Contains(err.Error(), "username") {
		t.Fatalf("a bad parameter: %v", err)
	}
	unknown := declared("run-0004")
	unknown.Command, unknown.Params = "drop-all", nil
	if _, err := r.ExecApp(ctx, unknown); err == nil || !strings.Contains(err.Error(), "drop-all") {
		t.Fatalf("an unknown command: %v", err)
	}
}

func TestExecAppRaw(t *testing.T) {
	r, eng := newExecRepo(t)
	ctx := context.Background()
	in := command.ExecRequest{AppID: "app-1", RunID: "run-raw-1", Service: "nope", Argv: []string{"ls"}}
	if _, err := r.ExecApp(ctx, in); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("unknown service: %v", err)
	}
	in.Service, in.User, in.Workdir = "db", "postgres", "/tmp"
	run, err := r.ExecApp(ctx, in)
	if err != nil || run.Service != "db" || run.User != "postgres" || run.Command != "" {
		t.Fatalf("raw run = %+v, %v", run, err)
	}
	eng.mu.Lock()
	spec := eng.specs[0]
	eng.mu.Unlock()
	if !slices.Equal(spec.Cmd, []string{"ls"}) || spec.User != "postgres" || spec.WorkingDir != "/tmp" {
		t.Fatalf("exec spec = %+v", spec)
	}

	// An unknown app.
	in.AppID, in.RunID = "app-2", "run-raw-2"
	if _, err := r.ExecApp(ctx, in); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown app: %v", err)
	}
}

func TestExecUnavailableWithoutRegistry(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	if _, err := r.ExecApp(ctx, declared("run-0001")); !errors.Is(err, ErrExecUnavailable) {
		t.Fatalf("ExecApp: %v", err)
	}
	if _, err := r.ExecList(ctx, command.ExecListRequest{AppID: "app-1"}); !errors.Is(err, ErrExecUnavailable) {
		t.Fatalf("ExecList: %v", err)
	}
	if _, err := r.ExecGet(ctx, command.ExecGetRequest{AppID: "app-1", RunID: "run-0001"}); !errors.Is(err, ErrExecUnavailable) {
		t.Fatalf("ExecGet: %v", err)
	}
	if _, err := r.ExecStop(ctx, command.ExecStopRequest{AppID: "app-1", RunID: "run-0001"}); !errors.Is(err, ErrExecUnavailable) {
		t.Fatalf("ExecStop: %v", err)
	}
	// An update and a delete do not need it.
	undo, err := r.beginUpdate()
	if err != nil {
		t.Fatal(err)
	}
	undo()
	r.forgetApp("app-1")
}

// Without a usable Docker endpoint the exec commands say why: not a unix
// socket, or not found at start (restart the agent).
func TestExecUnavailableReasons(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		err  error
		want error
		text string
	}{
		"not a unix socket": {fmt.Errorf("%w: tcp://10.0.0.1:2375", dockerapi.ErrNotUnixSocket), ErrExecUnavailable, "not a local unix socket"},
		"not found":         {errors.New("docker context inspect: exit status 1"), ErrExecEndpointUnknown, "restart the agent"},
	} {
		r := newTestRepo(t)
		r.enableExec(ctx, func() (string, error) { return "", tc.err })
		if r.exec != nil {
			t.Fatalf("%s: a registry was set up", name)
		}
		for op, err := range map[string]error{
			"ExecApp": func() error { _, err := r.ExecApp(ctx, declared("run-0001")); return err }(),
			"ExecGet": func() error {
				_, err := r.ExecGet(ctx, command.ExecGetRequest{AppID: "app-1", RunID: "run-0001"})
				return err
			}(),
			"ExecStop": func() error {
				_, err := r.ExecStop(ctx, command.ExecStopRequest{AppID: "app-1", RunID: "run-0001"})
				return err
			}(),
			"ExecList": func() error { _, err := r.ExecList(ctx, command.ExecListRequest{AppID: "app-1"}); return err }(),
		} {
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
				t.Errorf("%s: %s = %v", name, op, err)
			}
		}
	}
	// The two messages differ.
	if strings.Contains(ErrExecEndpointUnknown.Error(), "unix socket") || strings.Contains(ErrExecUnavailable.Error(), "restart") {
		t.Fatal("the two reasons read alike")
	}
}

func TestExecRefusedDuringRestore(t *testing.T) {
	r, eng := newExecRepo(t)
	end, err := r.beginRestore("app-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ExecApp(context.Background(), declared("run-0001")); !errors.Is(err, ErrRestoring) {
		t.Fatalf("a run during a restore: %v", err)
	}
	eng.mu.Lock()
	creates := eng.creates
	eng.mu.Unlock()
	if creates != 0 {
		t.Fatal("an exec was created during the restore")
	}
	end()
	if _, err := r.ExecApp(context.Background(), declared("run-0002")); err != nil {
		t.Fatalf("after the restore: %v", err)
	}
}

func TestExecRefusedDuringUpdate(t *testing.T) {
	r, _ := newExecRepo(t)
	undo, err := r.beginUpdate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ExecApp(context.Background(), declared("run-0001")); !errors.Is(err, ErrAgentUpdating) {
		t.Fatalf("a run during an update: %v", err)
	}
	undo()
	if _, err := r.ExecApp(context.Background(), declared("run-0002")); err != nil {
		t.Fatalf("after a failed update: %v", err)
	}
}

func TestUpdateRefusedWhileRunLive(t *testing.T) {
	r, eng := newExecRepo(t)
	ctx := context.Background()
	for _, id := range []string{"run-bbbb", "run-aaaa"} {
		if _, err := r.ExecApp(ctx, declared(id)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := r.beginUpdate()
	if !errors.Is(err, ErrRunsLive) || err.Error() != "commands are running: app app-1 (run-aaaa, run-bbbb); stop them first, or restart their apps, which also ends their commands" {
		t.Fatalf("update while runs are live: %v", err)
	}
	if _, err := r.UpdateAgent(ctx, command.UpdateAgentRequest{Version: "999999.0.0"}); !errors.Is(err, ErrRunsLive) {
		t.Fatalf("UpdateAgent while runs are live: %v", err)
	}
	eng.exit("run-aaaa", 0)
	eng.exit("run-bbbb", 0)
	waitFor(t, func() bool { return len(r.exec.Live()) == 0 })
	undo, err := r.beginUpdate()
	if err != nil {
		t.Fatalf("update once the runs ended: %v", err)
	}
	undo()
}

func TestRestoreRefusedWhileRunLive(t *testing.T) {
	r, eng := newExecRepo(t)
	if _, err := r.ExecApp(context.Background(), declared("run-0001")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.beginRestore("app-1"); !errors.Is(err, ErrAppBusy) ||
		err.Error() != "the app is busy: a command is running in it; stop it first, then try again" {
		t.Fatalf("a restore while a run is live: %v", err)
	}
	// Another app's restore is not held up.
	end, err := r.beginRestore("app-2")
	if err != nil {
		t.Fatalf("another app's restore: %v", err)
	}
	end()
	eng.exit("run-0001", 0)
	waitFor(t, func() bool { return len(r.exec.Live()) == 0 })
	end, err = r.beginRestore("app-1")
	if err != nil {
		t.Fatalf("a restore once the run ended: %v", err)
	}
	end()
}

func TestForgetAppStopsRuns(t *testing.T) {
	r, eng := newExecRepo(t)
	ctx := context.Background()
	if _, err := r.ExecApp(ctx, declared("run-0001")); err != nil {
		t.Fatal(err)
	}
	r.forgetApp("app-1")
	if got := eng.killed(); !slices.Equal(got, []string{"run-0001"}) {
		t.Fatalf("killed = %v", got)
	}
	if len(r.exec.Live()) != 0 {
		t.Fatal("the run is still live")
	}
	if _, err := os.Stat(r.execStore.Dir("app-1")); !os.IsNotExist(err) {
		t.Fatalf("the app's runs folder is left: %v", err)
	}
	if _, err := r.ExecApp(ctx, declared("run-0002")); err == nil {
		t.Fatal("a deleted app still runs commands")
	}
	// Its slot in the operation count is gone with it.
	if end, err := r.beginRestore("app-1"); err != nil {
		t.Fatalf("restore bookkeeping after forget: %v", err)
	} else {
		end()
	}
}

// An app that never ran a command, or an id this agent never had, is not
// closed by a delete.
func TestForgetAppLeavesAnAppWithoutRunsOpen(t *testing.T) {
	r, _ := newExecRepo(t)
	r.forgetApp("app-1")
	if _, err := r.ExecApp(context.Background(), declared("run-0001")); err != nil {
		t.Fatalf("a run after forgetting an app without runs: %v", err)
	}
}

// DeleteApp stops the app's runs before compose down; the stop alone does
// not close the app (a delete can still fail after it).
func TestDeleteAppStopsRunsBeforeDown(t *testing.T) {
	r, eng := newExecRepo(t)
	ctx := context.Background()
	if _, err := r.ExecApp(ctx, declared("run-0001")); err != nil {
		t.Fatal(err)
	}
	var killedAtDown []string
	r.runCompose = func(_ context.Context, _ string, args []string) error {
		if slices.Contains(args, "down") {
			killedAtDown = eng.killed()
		}
		return nil
	}
	if _, err := r.DeleteApp(ctx, "app-1", false, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(killedAtDown, []string{"run-0001"}) {
		t.Fatalf("killed before compose down = %v", killedAtDown)
	}

	r.stopAppRuns(ctx, "app-2") // nothing live: nothing happens
	if got := eng.killed(); len(got) != 1 {
		t.Fatalf("killed = %v", got)
	}
}

func TestStopAppRunsLeavesTheAppOpen(t *testing.T) {
	r, eng := newExecRepo(t)
	ctx := context.Background()
	if _, err := r.ExecApp(ctx, declared("run-0001")); err != nil {
		t.Fatal(err)
	}
	r.stopAppRuns(ctx, "app-1")
	if got := eng.killed(); !slices.Equal(got, []string{"run-0001"}) {
		t.Fatalf("killed = %v", got)
	}
	if run, err := r.ExecApp(ctx, declared("run-0002")); err != nil || run.Status != command.RunRunning {
		t.Fatalf("a run after the stop: %+v, %v", run, err)
	}
}

func TestExecListAndSettings(t *testing.T) {
	r, _ := newExecRepo(t)
	ctx := context.Background()
	list, err := r.ExecList(ctx, command.ExecListRequest{AppID: "app-1"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(list)
	if !strings.Contains(string(raw), `"runs":[]`) || list.Limits != command.DefaultExecSettings() {
		t.Fatalf("empty list = %s", raw)
	}
	limits := command.ExecSettings{TimeoutSeconds: 10, OutputBytes: 1 << 16, PerApp: 1, PerServer: 3}
	saved, err := r.SaveSettings(command.SettingsSaveRequest{Exec: &limits})
	if err != nil || saved.Settings.Exec != limits {
		t.Fatalf("save = %+v, %v", saved, err)
	}
	if got := r.GetSettings(); got.Settings.Exec != limits || got.Warning != "" {
		t.Fatalf("get = %+v", got)
	}
	// A run takes the limits in force when it starts.
	run, err := r.ExecApp(ctx, declared("run-0001"))
	if err != nil || run.TimeoutSeconds != 10 {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if _, err := r.ExecApp(ctx, declared("run-0002")); err == nil {
		t.Fatal("the per-app limit did not apply")
	}
	list, err = r.ExecList(ctx, command.ExecListRequest{AppID: "app-1"})
	if err != nil || len(list.Runs) != 1 || list.RunningApp != 1 || list.RunningServer != 1 || list.Limits != limits {
		t.Fatalf("list = %+v, %v", list, err)
	}
	bad := limits
	bad.PerApp = 0
	if _, err := r.SaveSettings(command.SettingsSaveRequest{Exec: &bad}); err == nil {
		t.Fatal("an out-of-range setting was saved")
	}
}

func TestGetAppListsCommands(t *testing.T) {
	r, _ := newExecRepo(t)
	resp, err := r.GetApp(context.Background(), "app-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Commands) != 1 || resp.Commands[0].Name != "add-user" || resp.Commands[0].User != "www-data" ||
		len(resp.Commands[0].Params) != 1 {
		t.Fatalf("commands = %+v", resp.Commands)
	}

	// A git-sourced app: the commands come from the repo's compose file
	// under source/.
	if _, err := saveConfig(t, r, "app-git", "services:\n  web:\n    image: x\n", plainConfig); err != nil {
		t.Fatal(err)
	}
	gitDir := r.appDataDir("app-git")
	if err := os.WriteFile(filepath.Join(gitDir, configRel),
		[]byte(`{"name":"git","source":{"repo_url":"https://example.invalid/app.git","compose_path":"deploy/compose.yml"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gitDir, sourceDirRel, "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, sourceDirRel, "deploy", "compose.yml"), []byte(execCompose), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, err = r.GetApp(context.Background(), "app-git")
	if err != nil {
		t.Fatal(err)
	}
	if resp.App.Source == nil || len(resp.Commands) != 1 || resp.Commands[0].Name != "add-user" {
		t.Fatalf("git-sourced app: source %+v, commands %+v", resp.App.Source, resp.Commands)
	}

	// None declared, or a block that no longer reads (the file changed on
	// disk): [], never null.
	if _, err := saveConfig(t, r, "app-2", "services:\n  web:\n    image: x\n", plainConfig); err != nil {
		t.Fatal(err)
	}
	for _, compose := range []string{
		"",
		"services:\n  web:\n    image: x\nx-winterflow:\n  commands:\n    bad name: { service: web, argv: [x] }\n",
	} {
		if compose != "" {
			if err := os.WriteFile(r.appDataDir("app-2")+"/compose.yml", []byte(compose), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		resp, err := r.GetApp(context.Background(), "app-2")
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(resp)
		if !strings.Contains(string(raw), `"commands":[]`) {
			t.Fatalf("commands not [] in %s", raw)
		}
	}
}

func TestRunsLiveErrorBounded(t *testing.T) {
	var runs []command.Run
	for i := range 50 {
		runs = append(runs, command.Run{AppID: fmt.Sprintf("app-%d", i%3), RunID: fmt.Sprintf("run-%04d", i)})
	}
	err := runsLiveError(runs)
	want := "commands are running: app app-0 (run-0000, run-0003, run-0006, run-0009, run-0012, run-0015, run-0018, run-0021, run-0024, run-0027)" +
		" and 40 more; stop them first, or restart their apps, which also ends their commands"
	if !errors.Is(err, ErrRunsLive) || err.Error() != want {
		t.Fatalf("got %v", err)
	}
	err = runsLiveError(runs[:4])
	want = "commands are running: app app-0 (run-0000, run-0003), app app-1 (run-0001), app app-2 (run-0002); stop them first, or restart their apps, which also ends their commands"
	if err.Error() != want {
		t.Fatalf("got %v", err)
	}
}

// A resent start of a known run answers its record even after a save
// dropped the command and the service it named: the run id is looked up
// before the request is read against the compose files.
func TestExecAppKnownRunAfterSave(t *testing.T) {
	r, eng := newExecRepo(t)
	ctx := context.Background()
	live, err := r.ExecApp(ctx, declared("run-known-1"))
	if err != nil {
		t.Fatal(err)
	}
	raw := command.ExecRequest{AppID: "app-1", RunID: "run-known-2", Service: "db", Argv: []string{"ls"}}
	if _, err := r.ExecApp(ctx, raw); err != nil {
		t.Fatal(err)
	}
	eng.exit("run-known-2", 0)
	waitFor(t, func() bool {
		got, err := r.ExecGet(ctx, command.ExecGetRequest{AppID: "app-1", RunID: "run-known-2"})
		return err == nil && got.Run.Status == command.RunExited
	})
	// The save drops add-user and the db service.
	if _, err := saveConfig(t, r, "app-1", "services:\n  app:\n    image: example/nextcloud\n", plainConfig); err != nil {
		t.Fatal(err)
	}
	got, err := r.ExecApp(ctx, declared("run-known-1"))
	if err != nil || got.RunID != live.RunID || got.Status != command.RunRunning {
		t.Fatalf("resent live start: %+v, %v", got, err)
	}
	got, err = r.ExecApp(ctx, raw)
	if err != nil || got.Status != command.RunExited {
		t.Fatalf("resent ended start: %+v, %v", got, err)
	}
	eng.mu.Lock()
	creates := eng.creates
	eng.mu.Unlock()
	if creates != 2 {
		t.Fatalf("%d execs created, want 2", creates)
	}
	// An unknown id is still read against the files.
	if _, err := r.ExecApp(ctx, declared("run-known-3")); err == nil || !strings.Contains(err.Error(), "add-user") {
		t.Fatalf("a new start of a dropped command: %v", err)
	}
}
