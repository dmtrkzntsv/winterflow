package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/app/web/mcp/tools"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/compose/xwinterflow"
	"winterflow/internal/domain/port"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/codec"
)

// withExec gives u's server the exec feature, as an agent that serves app
// commands reports it.
func (e *env) withExec(t *testing.T, u user) {
	t.Helper()
	if _, err := e.deps.ServerRepository.SaveCapabilities(dbtest.Ctx(t), u.serverID, nil,
		map[string]bool{command.FeatureExec: true}); err != nil {
		t.Fatal(err)
	}
}

// fastPoll shortens the follow loop's interval for the test.
func fastPoll(t *testing.T) {
	t.Helper()
	prev := *tools.ExecPollInterval
	*tools.ExecPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { *tools.ExecPollInterval = prev })
}

// execAnswer is run_app_command's and get_app_command_run's answer.
type execAnswer struct {
	Status       string      `json:"status"`
	RunID        string      `json:"run_id"`
	Run          command.Run `json:"run"`
	Output       string      `json:"output"`
	NextOffset   int64       `json:"next_offset"`
	DroppedBytes int64       `json:"dropped_bytes"`
	Hint         string      `json:"hint"`
}

// startedRuns records the app.exec requests the agent received and answers
// each with a running record.
func startedRuns(e *env) func() []command.ExecRequest {
	var (
		mu   sync.Mutex
		seen []command.ExecRequest
	)
	e.agent.on(command.TypeAppExec, func(raw json.RawMessage) reply {
		var in command.ExecRequest
		_ = codec.DecodePayload(raw, &in)
		mu.Lock()
		seen = append(seen, in)
		mu.Unlock()
		return reply{Payload: command.Run{RunID: in.RunID, AppID: in.AppID, Service: "app", Command: in.Command,
			Argv: in.Argv, Status: command.RunRunning, StartedBy: in.StartedBy}}
	})
	return func() []command.ExecRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]command.ExecRequest(nil), seen...)
	}
}

// outputs answers exec.get from the script: each call takes the next
// answer, the last one repeating.
func outputs(e *env, script ...command.ExecGetResponse) func() []command.ExecGetRequest {
	var (
		mu   sync.Mutex
		seen []command.ExecGetRequest
	)
	e.agent.on(command.TypeExecGet, func(raw json.RawMessage) reply {
		var in command.ExecGetRequest
		_ = codec.DecodePayload(raw, &in)
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, in)
		i := min(len(seen), len(script)) - 1
		ans := script[i]
		ans.Run.RunID, ans.Run.AppID = in.RunID, in.AppID
		return reply{Payload: ans}
	})
	return func() []command.ExecGetRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]command.ExecGetRequest(nil), seen...)
	}
}

func runningRun(n int64) command.Run { return command.Run{Status: command.RunRunning, OutputBytes: n} }

func TestRunAppCommandDeclared(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	started := startedRuns(e)
	outputs(e, command.ExecGetResponse{Run: runningRun(6), Output: "added\n", NextOffset: 6})
	var out execAnswer
	ok(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "command": "add-user",
		"params": map[string]string{"username": "bob"},
	}, &out)
	runs := started()
	if len(runs) != 1 {
		t.Fatalf("app.exec sent %d times", len(runs))
	}
	r := runs[0]
	if r.Command != "add-user" || r.Params["username"] != "bob" || r.AppID != "app-1" ||
		!command.ValidRunID(r.RunID) || r.StartedBy != "mcp:mcp" {
		t.Fatalf("app.exec request = %+v", r)
	}
	if out.RunID != r.RunID || out.Run.RunID != r.RunID || out.Output != "added\n" || out.NextOffset != 6 ||
		out.Status != "running" || !strings.Contains(out.Hint, "get_app_command_run") {
		t.Fatalf("answer = %+v", out)
	}
}

func TestRunAppCommandRawArgv(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	started := startedRuns(e)
	code := 0
	outputs(e, command.ExecGetResponse{Run: command.Run{Status: command.RunExited, ExitCode: &code, OutputBytes: 3},
		Output: "ok\n", NextOffset: 3})
	var out execAnswer
	ok(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls", "-la"},
		"user": "root", "workdir": "/srv", "timeout_seconds": 30, "run_id": "retry-run-0001",
	}, &out)
	r := started()[0]
	if r.Service != "web" || strings.Join(r.Argv, " ") != "ls -la" || r.User != "root" || r.Workdir != "/srv" ||
		r.TimeoutSeconds != 30 || r.RunID != "retry-run-0001" || r.Command != "" {
		t.Fatalf("app.exec request = %+v", r)
	}
	if out.Status != "exited" || out.Output != "ok\n" || out.RunID != "retry-run-0001" ||
		strings.Contains(out.Hint, "get_app_command_run") {
		t.Fatalf("answer = %+v", out)
	}
}

func TestRunAppCommandBothFormsRejected(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	s := e.session(t, alice)
	for name, args := range map[string]map[string]any{
		"both":             {"command": "add-user", "service": "web", "argv": []string{"ls"}},
		"neither":          {},
		"declared + user":  {"command": "add-user", "user": "root"},
		"bad run id":       {"service": "web", "argv": []string{"ls"}, "run_id": "../x"},
		"params with argv": {"service": "web", "argv": []string{"ls"}, "params": map[string]string{"a": "b"}},
	} {
		args["server_id"], args["app_id"] = alice.serverID, "app-1"
		text, isErr := call(t, s, "run_app_command", args)
		if !isErr || strings.Contains(text, "run_id") && name != "bad run id" {
			t.Errorf("%s: %q (isError %v)", name, text, isErr)
		}
	}
	if n := e.agent.total(); n != 0 {
		t.Fatalf("the agent received %d commands", n)
	}
}

func TestRunAppCommandAgentError(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	e.agent.on(command.TypeAppExec, func(json.RawMessage) reply {
		return reply{Err: `service "web" has no running container`}
	})
	text, isErr := call(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"},
	})
	if !isErr || !strings.HasPrefix(text, `service "web" has no running container`) ||
		!strings.Contains(text, "did not start") || !strings.Contains(text, "without run_id") ||
		strings.Contains(text, "list_app_command_runs") {
		t.Fatalf("answer = %q (isError %v)", text, isErr)
	}
}

// TestRunAppCommandDeliveryFailed: a hub that could not deliver the start
// leaves its outcome unknown: the answer names the run_id to check.
func TestRunAppCommandDeliveryFailed(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	e.agent.on(command.TypeAppExec, func(json.RawMessage) reply { return reply{Err: bus.ErrDeliveryFailed} })
	text, isErr := call(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"},
	})
	if !isErr || !strings.HasPrefix(text, bus.ErrDeliveryFailed) || !strings.Contains(text, "run_id") ||
		!strings.Contains(text, "list_app_command_runs") {
		t.Fatalf("answer = %q (isError %v)", text, isErr)
	}
}

// TestRunAppCommandRecordUnsure: an agent that knows the run id but could
// not read its record, or whose start Docker no longer knows, did not
// refuse the start: the answer names the run_id to check, never "did not
// start".
func TestRunAppCommandRecordUnsure(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	for _, unsure := range []string{
		command.ExecRunUnsure + " (run record x: unexpected end of JSON input)",
		command.ExecRunGone + " (connection reset by peer)",
	} {
		e.agent.on(command.TypeAppExec, func(json.RawMessage) reply { return reply{Err: unsure} })
		text, isErr := call(t, e.session(t, alice), "run_app_command", map[string]any{
			"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"},
		})
		if !isErr || !strings.HasPrefix(text, unsure) || !strings.Contains(text, "list_app_command_runs") ||
			strings.Contains(text, "did not start") {
			t.Fatalf("answer = %q (isError %v)", text, isErr)
		}
	}
}

// failingAppExec fails every app.exec dispatch with an internal error, as
// a bus publish that timed out after the command was written does.
type failingAppExec struct{ port.CommandDispatcher }

func (d failingAppExec) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	if in.Type == command.TypeAppExec {
		return "", errors.New("redis: i/o timeout on 10.0.0.7:6380")
	}
	return d.CommandDispatcher.Dispatch(ctx, in)
}

// TestRunAppCommandDispatchErrorNamesRunID: a dispatch error after the
// checks may come after the start was published: the answer names the
// run_id to check, and hides the internal error's text.
func TestRunAppCommandDispatchErrorNamesRunID(t *testing.T) {
	e := newEnvCore(t, nil, func(d *tools.Deps, core *bootstrap.Deps) {
		d.Apps = execUseCase(core, failingAppExec{core.CommandDispatcher}, 0)
	})
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	text, isErr := call(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"},
	})
	if !isErr || !strings.HasPrefix(text, "failed to start the command") || !strings.Contains(text, "run_id ") ||
		!strings.Contains(text, "list_app_command_runs") || strings.Contains(text, "redis") {
		t.Fatalf("answer = %q (isError %v)", text, isErr)
	}
}

// TestRunAppCommandReadFailsDomain: the run started but reading its output
// failed at the agent: the start's record, with the agent's words.
func TestRunAppCommandReadFailsDomain(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	startedRuns(e)
	e.agent.on(command.TypeExecGet, func(json.RawMessage) reply { return reply{Err: "the run's log is unreadable"} })
	var out execAnswer
	ok(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"},
	}, &out)
	if out.Status != "running" || !command.ValidRunID(out.RunID) || out.Run.RunID != out.RunID ||
		!strings.Contains(out.Hint, "the run's log is unreadable") {
		t.Fatalf("answer = %+v", out)
	}
}

// TestRunAppCommandReadFailsInternal: an internal failure reading the
// output answers the start's record without the error's text.
func TestRunAppCommandReadFailsInternal(t *testing.T) {
	e := newEnvCore(t, nil, func(d *tools.Deps, core *bootstrap.Deps) {
		d.Apps = execUseCase(core, failingExecGet{core.CommandDispatcher}, 0)
	})
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	startedRuns(e)
	text, isErr := call(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"},
	})
	var out execAnswer
	if isErr || json.Unmarshal([]byte(text), &out) != nil {
		t.Fatalf("answer = %q (isError %v)", text, isErr)
	}
	if out.Status != "running" || !command.ValidRunID(out.RunID) || !strings.Contains(out.Hint, "reading its output failed") ||
		strings.Contains(text, "redis") || strings.Contains(text, "secret internal detail") {
		t.Fatalf("answer = %s", text)
	}
}

// TestRunAppCommandSlowStart: an app.exec still unanswered at the bound
// answers running with the run_id and says how to find the run.
func TestRunAppCommandSlowStart(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	startedRuns(e)
	e.agent.delay(command.TypeAppExec, wait+700*time.Millisecond)
	var out struct {
		Status    string `json:"status"`
		RequestID string `json:"request_id"`
		RunID     string `json:"run_id"`
		Hint      string `json:"hint"`
	}
	ok(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"},
	}, &out)
	if out.Status != "running" || out.RequestID == "" || !command.ValidRunID(out.RunID) ||
		!strings.Contains(out.Hint, "list_app_command_runs") || !strings.Contains(out.Hint, "get_app_command_run") {
		t.Fatalf("answer = %+v", out)
	}
}

func TestGetRunWaitsForOutput(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	reads := outputs(e,
		command.ExecGetResponse{Run: runningRun(4), NextOffset: 4},
		command.ExecGetResponse{Run: runningRun(4), NextOffset: 4},
		command.ExecGetResponse{Run: runningRun(6), Output: "hi", NextOffset: 6})
	var out execAnswer
	ok(t, e.session(t, alice), "get_app_command_run", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001", "offset": 4,
	}, &out)
	if out.Output != "hi" || out.NextOffset != 6 {
		t.Fatalf("answer = %+v", out)
	}
	got := reads()
	if len(got) != 3 || got[0].Offset != 4 || got[2].Offset != 4 {
		t.Fatalf("exec.get reads = %+v", got)
	}
	// exec.get is never recorded: its output stays out of the database.
	var n int
	if err := e.conn.SQL.QueryRowContext(dbtest.Ctx(t), "SELECT count(*) FROM command_results WHERE kind = 'exec.get'").
		Scan(&n); err != nil || n != 0 {
		t.Fatalf("exec.get records = %d (%v), want none", n, err)
	}
}

// TestGetRunFollowsNextOffset: a read continues from the answer's
// next_offset (skipped output included), never from the output's length.
func TestGetRunFollowsNextOffset(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	reads := outputs(e,
		command.ExecGetResponse{Run: runningRun(500), NextOffset: 400, DroppedBytes: 400},
		command.ExecGetResponse{Run: runningRun(500), Output: "tail", NextOffset: 500})
	var out execAnswer
	ok(t, e.session(t, alice), "get_app_command_run", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001",
	}, &out)
	got := reads()
	if len(got) != 2 || got[1].Offset != 400 || out.DroppedBytes != 400 || out.NextOffset != 500 {
		t.Fatalf("reads %+v, answer %+v", got, out)
	}
}

func TestGetRunReturnsAtEnd(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	code := 0
	reads := outputs(e, command.ExecGetResponse{Run: command.Run{Status: command.RunExited, ExitCode: &code}})
	var out execAnswer
	ok(t, e.session(t, alice), "get_app_command_run", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001",
	}, &out)
	if n := len(reads()); n != 1 || out.Status != "exited" || out.Output != "" {
		t.Fatalf("%d reads, answer %+v", n, out)
	}
}

// TestGetRunBoundedByWait: a run with no new output answers what it has
// at the bound.
func TestGetRunBoundedByWait(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	outputs(e, command.ExecGetResponse{Run: runningRun(0)})
	s := e.session(t, alice)
	start := time.Now()
	var out execAnswer
	ok(t, s, "get_app_command_run", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001",
	}, &out)
	if d := time.Since(start); d < wait || d > wait+3*time.Second {
		t.Fatalf("answered after %s, want about %s", d, wait)
	}
	if out.Status != "running" || out.Output != "" {
		t.Fatalf("answer = %+v", out)
	}
}

func TestGetRunAgentError(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	e.agent.on(command.TypeExecGet, func(json.RawMessage) reply { return reply{Err: "no such run"} })
	text, isErr := call(t, e.session(t, alice), "get_app_command_run", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001",
	})
	if !isErr || text != "no such run" {
		t.Fatalf("answer = %q (isError %v)", text, isErr)
	}
}

func TestListAppCommands(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	e.agent.on(command.TypeExecList, func(json.RawMessage) reply {
		return reply{Payload: command.ExecListResponse{Runs: []command.Run{}, Limits: command.DefaultExecSettings(),
			RunningApp: 1, RunningServer: 3}}
	})
	appGet := func(cmds []xwinterflow.DeclaredCommand) {
		e.agent.on(command.TypeAppGet, func(json.RawMessage) reply {
			return reply{Payload: command.GetAppResponse{App: command.AppPayload{AppID: "app-1"}, Commands: cmds}}
		})
	}
	s := e.session(t, alice)
	args := map[string]any{"server_id": alice.serverID, "app_id": "app-1"}

	appGet(nil)
	text, isErr := call(t, s, "list_app_commands", args)
	if isErr || !strings.Contains(text, `"commands":[]`) {
		t.Fatalf("no commands = %q (isError %v)", text, isErr)
	}

	appGet([]xwinterflow.DeclaredCommand{{Name: "add-user", Service: "app", Argv: []string{"occ", "{u}"}}})
	var out struct {
		Commands []xwinterflow.DeclaredCommand `json:"commands"`
		Limits   command.ExecSettings          `json:"limits"`
		Running  struct {
			App    int `json:"app"`
			Server int `json:"server"`
		} `json:"running"`
	}
	ok(t, s, "list_app_commands", args, &out)
	if len(out.Commands) != 1 || out.Commands[0].Name != "add-user" || out.Limits.PerApp != 5 ||
		out.Running.App != 1 || out.Running.Server != 3 {
		t.Fatalf("answer = %+v", out)
	}
}

func TestStopAndListRuns(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	e.agent.on(command.TypeExecStop, func(raw json.RawMessage) reply {
		var in command.ExecStopRequest
		_ = codec.DecodePayload(raw, &in)
		return reply{Payload: command.Run{RunID: in.RunID, AppID: in.AppID, Status: command.RunStopped}}
	})
	e.agent.on(command.TypeExecList, func(json.RawMessage) reply {
		return reply{Payload: command.ExecListResponse{Runs: []command.Run{{RunID: "run-00000001", Status: command.RunStopped}},
			Limits: command.DefaultExecSettings()}}
	})
	s := e.session(t, alice)
	var stopped struct {
		Status string      `json:"status"`
		Result command.Run `json:"result"`
	}
	ok(t, s, "stop_app_command_run", map[string]any{"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001"}, &stopped)
	if stopped.Status != "succeeded" || stopped.Result.Status != command.RunStopped || stopped.Result.RunID != "run-00000001" {
		t.Fatalf("stop = %+v", stopped)
	}
	var listed struct {
		Result command.ExecListResponse `json:"result"`
	}
	ok(t, s, "list_app_command_runs", map[string]any{"server_id": alice.serverID, "app_id": "app-1"}, &listed)
	if len(listed.Result.Runs) != 1 || listed.Result.Limits.PerServer != 50 {
		t.Fatalf("list = %+v", listed)
	}
}

// execCalls is one call of each app command tool.
func execCalls(serverID string) map[string]map[string]any {
	return map[string]map[string]any{
		"list_app_commands":     {"server_id": serverID, "app_id": "app-1"},
		"run_app_command":       {"server_id": serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"}},
		"get_app_command_run":   {"server_id": serverID, "app_id": "app-1", "run_id": "run-00000001"},
		"stop_app_command_run":  {"server_id": serverID, "app_id": "app-1", "run_id": "run-00000001"},
		"list_app_command_runs": {"server_id": serverID, "app_id": "app-1"},
	}
}

func TestExecToolsCheckOwnership(t *testing.T) {
	e := newEnv(t, nil)
	alice, bob := e.newUser(t, "alice@example.test"), e.newUser(t, "bob@example.test")
	e.withExec(t, bob)
	s := e.session(t, alice)
	for tool, args := range execCalls(bob.serverID) {
		text, isErr := call(t, s, tool, args)
		if !isErr || !strings.Contains(text, "forbidden") {
			t.Errorf("%s on another org's server = %q (isError %v), want forbidden", tool, text, isErr)
		}
	}
	if n := e.agent.total(); n != 0 {
		t.Fatalf("the agent received %d commands for another org's server", n)
	}
}

func TestExecToolsOldAgent(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	s := e.session(t, alice)
	for tool, args := range execCalls(alice.serverID) {
		text, isErr := call(t, s, tool, args)
		if !isErr || !strings.Contains(text, "update the server's agent") {
			t.Errorf("%s on an old agent = %q (isError %v)", tool, text, isErr)
		}
	}
	if n := e.agent.total(); n != 0 {
		t.Fatalf("the agent received %d commands", n)
	}
}

// TestRunAppCommandStartedByFallback: without a way to name the token, a
// run reads as started by "mcp:session".
func TestRunAppCommandStartedByFallback(t *testing.T) {
	fastPoll(t)
	e := newEnvWith(t, nil, func(d *tools.Deps) { d.PATs = nil })
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	started := startedRuns(e)
	outputs(e, command.ExecGetResponse{Run: command.Run{Status: command.RunExited}})
	var out execAnswer
	ok(t, e.session(t, alice), "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"ls"},
	}, &out)
	if r := started(); len(r) != 1 || r[0].StartedBy != "mcp:session" {
		t.Fatalf("app.exec requests = %+v", r)
	}
}

// execUseCase is the app usecase over the core's deps, with dispatcher
// (nil: the core's) and ReadRun's wait shortened to readWait.
func execUseCase(core *bootstrap.Deps, dispatcher port.CommandDispatcher, readWait time.Duration) *appuc.UseCase {
	if dispatcher == nil {
		dispatcher = core.CommandDispatcher
	}
	return appuc.NewUseCase(&appuc.Deps{
		CommandDispatcher: dispatcher, AppRepository: core.AppRepository, AppDomainRepository: core.AppDomainRepository,
		ServerDomainRepository: core.ServerDomainRepository, ServerStorageRepository: core.ServerStorageRepository,
		Servers: core.ServerRepository, ServerSettings: core.ServerSettingsRepository, Features: core.ServerRepository,
		ReadRunWait: readWait, Log: testLog,
	})
}

// TestGetRunPollsPastNoAnswer: a read the agent does not answer in time is
// no news; the call polls on and answers the output that comes later.
func TestGetRunPollsPastNoAnswer(t *testing.T) {
	fastPoll(t)
	e := newEnvCore(t, nil, func(d *tools.Deps, core *bootstrap.Deps) { d.Apps = execUseCase(core, nil, 100*time.Millisecond) })
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	var (
		mu    sync.Mutex
		calls int
	)
	e.agent.on(command.TypeExecGet, func(raw json.RawMessage) reply {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			time.Sleep(300 * time.Millisecond) // past ReadRun's wait
		}
		var in command.ExecGetRequest
		_ = codec.DecodePayload(raw, &in)
		return reply{Payload: command.ExecGetResponse{Run: command.Run{RunID: in.RunID, Status: command.RunRunning,
			OutputBytes: 2}, Output: "hi", NextOffset: 2}}
	})
	var out execAnswer
	ok(t, e.session(t, alice), "get_app_command_run", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001",
	}, &out)
	mu.Lock()
	n := calls
	mu.Unlock()
	if out.Output != "hi" || out.NextOffset != 2 || n < 2 {
		t.Fatalf("answer %+v after %d reads", out, n)
	}
}

// TestGetRunNoAnswerToDeadline: no read answered within the call's wait
// answers the run_id and how to ask again, without a status.
func TestGetRunNoAnswerToDeadline(t *testing.T) {
	fastPoll(t)
	e := newEnvCore(t, nil, func(d *tools.Deps, core *bootstrap.Deps) { d.Apps = execUseCase(core, nil, 100*time.Millisecond) })
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	outputs(e, command.ExecGetResponse{Run: runningRun(0)})
	e.agent.delay(command.TypeExecGet, 10*time.Second)
	s := e.session(t, alice)
	start := time.Now()
	text, isErr := call(t, s, "get_app_command_run", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001", "offset": 7,
	})
	if d := time.Since(start); d < wait || d > wait+3*time.Second {
		t.Fatalf("answered after %s, want about %s", d, wait)
	}
	var out map[string]any
	if isErr || json.Unmarshal([]byte(text), &out) != nil {
		t.Fatalf("answer = %q (isError %v)", text, isErr)
	}
	hint, _ := out["hint"].(string)
	if out["run_id"] != "run-00000001" || out["next_offset"] != float64(7) || out["status"] != nil ||
		!strings.Contains(hint, "did not answer") || !strings.Contains(hint, "get_app_command_run") {
		t.Fatalf("answer = %s", text)
	}
}

// failingExecGet fails every exec.get dispatch with an internal error.
type failingExecGet struct{ port.CommandDispatcher }

func (d failingExecGet) Dispatch(ctx context.Context, in port.DispatchInput) (string, error) {
	if in.Type == command.TypeExecGet {
		return "", errors.New("redis: dial tcp 10.0.0.7:6380: secret internal detail")
	}
	return d.CommandDispatcher.Dispatch(ctx, in)
}

// TestGetRunInternalErrorHidden: an internal failure reads as the other
// tools answer one, without its text.
func TestGetRunInternalErrorHidden(t *testing.T) {
	e := newEnvCore(t, nil, func(d *tools.Deps, core *bootstrap.Deps) {
		d.Apps = execUseCase(core, failingExecGet{core.CommandDispatcher}, 0)
	})
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	text, isErr := call(t, e.session(t, alice), "get_app_command_run", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "run_id": "run-00000001",
	})
	if !isErr || strings.Contains(text, "redis") || strings.Contains(text, "secret internal detail") ||
		text != "failed to read the command run" {
		t.Fatalf("answer = %q (isError %v)", text, isErr)
	}
}
