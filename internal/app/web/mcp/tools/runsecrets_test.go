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
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/transport/codec"
)

// withExecEnv gives u's server app commands with variables and secrets, as
// a current agent reports them.
func (e *env) withExecEnv(t *testing.T, u user) {
	t.Helper()
	if _, err := e.deps.ServerRepository.SaveCapabilities(dbtest.Ctx(t), u.serverID, nil,
		map[string]bool{command.FeatureExec: true, command.FeatureExecEnv: true}); err != nil {
		t.Fatal(err)
	}
}

// askRunSecrets asks for names to run a command in app-1 and submits
// plain for them; it returns the request id and the ciphertexts.
func askRunSecrets(t *testing.T, e *env, u user, plain map[string]string) (string, map[string]string) {
	t.Helper()
	names := make([]string, 0, len(plain))
	for n := range plain {
		names = append(names, n)
	}
	asked, raw := askSecrets(t, e, u, map[string]any{"app_id": "app-1", "names": names, "purpose": "run"})
	return asked.RequestID, e.submit(t, u, raw, plain)
}

// recordedRuns records the app.exec requests and answers each with a
// running record that keeps secrets by name only, as the agent does.
func recordedRuns(e *env) func() []command.ExecRequest {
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
		run := command.Run{RunID: in.RunID, AppID: in.AppID, Service: in.Service, Command: in.Command, Argv: in.Argv,
			Status: command.RunRunning, StartedBy: in.StartedBy, StartedByUser: in.StartedByUser}
		for _, v := range in.Env {
			rv := command.RunVariable{Name: v.Name, Secret: v.Secret}
			if !v.Secret {
				rv.Value = v.Value
			}
			run.Variables = append(run.Variables, rv)
		}
		return reply{Payload: run}
	})
	return func() []command.ExecRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]command.ExecRequest(nil), seen...)
	}
}

// noCiphertext fails when text quotes any of cts.
func noCiphertext(t *testing.T, text string, cts map[string]string) {
	t.Helper()
	for name, ct := range cts {
		if strings.Contains(text, ct) {
			t.Fatalf("an answer quotes %s's ciphertext: %s", name, text)
		}
	}
}

func TestRequestSecretsPurpose(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	s := e.session(t, alice)
	for what, args := range map[string]map[string]any{
		"run without an app":          {"names": []string{"password"}, "purpose": "run"},
		"a parameter name for a save": {"app_id": "app-1", "names": []string{"password"}},
		"variables and parameters":    {"app_id": "app-1", "names": []string{"password", "API_KEY"}, "purpose": "run"},
		"an unknown purpose":          {"app_id": "app-1", "names": []string{"API_KEY"}, "purpose": "deploy"},
	} {
		args["server_id"] = alice.serverID
		if text, isErr := call(t, s, "request_secrets", args); !isErr {
			t.Errorf("%s = %s, want an error", what, text)
		}
	}
	for _, names := range [][]string{{"password", "user_token"}, {"API_KEY", "DB_PASS"}} {
		askSecrets(t, e, alice, map[string]any{"app_id": "app-1", "names": names, "purpose": "run"})
	}
}

// TestRunAppCommandVariablesAndSecrets: a raw run's variables and a run
// request's ciphertexts reach the agent as env; a declared run's as
// secrets. The request is used, and no answer quotes a ciphertext.
func TestRunAppCommandVariablesAndSecrets(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExecEnv(t, alice)
	started := recordedRuns(e)
	outputs(e, command.ExecGetResponse{Run: command.Run{Status: command.RunExited, OutputBytes: 3}, Output: "ok\n", NextOffset: 3})
	s := e.session(t, alice)

	id, cts := askRunSecrets(t, e, alice, map[string]string{"DB_PASS": "s3cret"})
	text, isErr := call(t, s, "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"psql", "-U", "{DB_USER}"},
		"variables": map[string]string{"DB_USER": "app", "A_FIRST": "1"}, "secrets_from": id,
	})
	if isErr {
		t.Fatalf("raw run = %s", text)
	}
	noCiphertext(t, text, cts)
	r := started()[0]
	want := []command.ExecEnv{{Name: "A_FIRST", Value: "1"}, {Name: "DB_USER", Value: "app"},
		{Name: "DB_PASS", Value: cts["DB_PASS"], Secret: true}}
	if len(r.Env) != len(want) || len(r.Secrets) != 0 || r.StartedByUser != "alice@example.test" {
		t.Fatalf("app.exec request = %+v", r)
	}
	for i := range want {
		if r.Env[i] != want[i] {
			t.Fatalf("env[%d] = %+v, want %+v", i, r.Env[i], want[i])
		}
	}
	if st := secretStatus(t, e, alice, id); st != "used" {
		t.Fatalf("the request after the run = %s", st)
	}

	id, cts = askRunSecrets(t, e, alice, map[string]string{"password": "s3cret"})
	text, isErr = call(t, s, "run_app_command", map[string]any{
		"server_id": alice.serverID, "app_id": "app-1", "command": "reset-password",
		"params": map[string]string{"user": "bob"}, "secrets_from": id,
	})
	if isErr {
		t.Fatalf("declared run = %s", text)
	}
	noCiphertext(t, text, cts)
	r = started()[1]
	if r.Command != "reset-password" || r.Params["user"] != "bob" || r.Secrets["password"] != cts["password"] ||
		len(r.Env) != 0 {
		t.Fatalf("app.exec request = %+v", r)
	}
	if st := secretStatus(t, e, alice, id); st != "used" {
		t.Fatalf("the request after the declared run = %s", st)
	}
}

// TestRunAppCommandSecretsRefusedBeforeSend: a run refused before it was
// sent leaves its request submitted for the next try.
func TestRunAppCommandSecretsRefusedBeforeSend(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice) // no exec_env
	s := e.session(t, alice)
	id, _ := askRunSecrets(t, e, alice, map[string]string{"DB_PASS": "s3cret"})
	saveAsked, saveRaw := askSecrets(t, e, alice, map[string]any{"app_id": "app-1", "names": []string{"DB_PASS"}})
	e.submit(t, alice, saveRaw, map[string]string{"DB_PASS": "s3cret"})
	raw := map[string]any{"service": "web", "argv": []string{"env"}}
	for _, c := range []struct {
		what string
		args map[string]any
		want string
	}{
		{"an agent without exec_env", map[string]any{"secrets_from": id}, "update the server's agent"},
		{"a name in both", map[string]any{"secrets_from": id, "variables": map[string]string{"DB_PASS": "x"}}, "DB_PASS"},
		{"variables beside a command", map[string]any{"command": "migrate", "service": "", "argv": nil,
			"variables": map[string]string{"A": "b"}, "secrets_from": id}, "params"},
		{"a save's request", map[string]any{"secrets_from": saveAsked.RequestID}, "purpose run"},
	} {
		args := map[string]any{"server_id": alice.serverID, "app_id": "app-1"}
		for k, v := range raw {
			args[k] = v
		}
		for k, v := range c.args {
			if v == "" || v == nil {
				delete(args, k)
				continue
			}
			args[k] = v
		}
		text, isErr := call(t, s, "run_app_command", args)
		if !isErr || !strings.Contains(text, c.want) || strings.Contains(text, "is used") {
			t.Errorf("%s: %q (isError %v), want %q", c.what, text, isErr, c.want)
		}
	}
	if n := e.agent.count(command.TypeAppExec); n != 0 {
		t.Fatalf("the agent received %d starts", n)
	}
	if st := secretStatus(t, e, alice, id); st != "submitted" {
		t.Fatalf("after refused runs = %s, want submitted", st)
	}
	if st := secretStatus(t, e, alice, saveAsked.RequestID); st != "submitted" {
		t.Fatalf("the save's request = %s, want submitted", st)
	}
	// The secret request now goes with the run.
	e.withExecEnv(t, alice)
	recordedRuns(e)
	// But not to a declared command: a variable's name is no parameter's,
	// refused before the send, so the request is released.
	text, isErr := call(t, s, "run_app_command", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"command": "migrate", "secrets_from": id})
	if !isErr || !strings.Contains(text, "not a parameter name") || strings.Contains(text, "is used") {
		t.Fatalf("a variable's name for a declared command = %q (isError %v)", text, isErr)
	}
	if n := e.agent.count(command.TypeAppExec); n != 0 {
		t.Fatalf("the agent received %d starts", n)
	}
	if st := secretStatus(t, e, alice, id); st != "submitted" {
		t.Fatalf("after a variable's name for a declared command = %s, want submitted", st)
	}
	outputs(e, command.ExecGetResponse{Run: command.Run{Status: command.RunExited}})
	var out execAnswer
	ok(t, s, "run_app_command", map[string]any{"server_id": alice.serverID, "app_id": "app-1", "service": "web",
		"argv": []string{"env"}, "secrets_from": id}, &out)
	if st := secretStatus(t, e, alice, id); st != "used" {
		t.Fatalf("after the run = %s", st)
	}
}

// TestRunAppCommandSecretsAgentRefusal: a start the agent refused has used
// the request, and the answer says a new one is needed; a secret parameter
// given in params points at request_secrets.
func TestRunAppCommandSecretsAgentRefusal(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExecEnv(t, alice)
	s := e.session(t, alice)
	e.agent.on(command.TypeAppExec, func(json.RawMessage) reply {
		return reply{Err: `service "web" has no running container`}
	})
	id, cts := askRunSecrets(t, e, alice, map[string]string{"DB_PASS": "s3cret"})
	text, isErr := call(t, s, "run_app_command", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"service": "web", "argv": []string{"env"}, "secrets_from": id})
	if !isErr || !strings.Contains(text, "did not start") || !strings.Contains(text, "secret request "+id+" is used") ||
		!strings.Contains(text, "request_secrets") {
		t.Fatalf("refused start = %q (isError %v)", text, isErr)
	}
	noCiphertext(t, text, cts)
	if st := secretStatus(t, e, alice, id); st != "used" {
		t.Fatalf("after a refused start = %s, want used", st)
	}
	if text, isErr := call(t, s, "run_app_command", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"service": "web", "argv": []string{"env"}, "secrets_from": id}); !isErr || !strings.Contains(text, "used already") {
		t.Fatalf("a second run with it = %q", text)
	}

	// The agent's own refusal of a secret parameter in params.
	cmd := xwinterflow.DeclaredCommand{Name: "reset-password", Params: []xwinterflow.CommandParam{{Name: "password", Secret: true}}}
	_, refusal := cmd.Resolve(map[string]string{"password": "x"}, nil)
	if refusal == nil {
		t.Fatal("Resolve took a secret parameter in params")
	}
	e.agent.on(command.TypeAppExec, func(json.RawMessage) reply { return reply{Err: refusal.Error()} })
	text, isErr = call(t, s, "run_app_command", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"command": "reset-password", "params": map[string]string{"password": "plain"}})
	if !isErr || !strings.HasPrefix(text, refusal.Error()) || !strings.Contains(text, "request_secrets") ||
		!strings.Contains(text, "purpose run") {
		t.Fatalf("a secret parameter in params = %q", text)
	}
}

// TestRunAppCommandSecretsKnownRunID: a run_id the agent knows is followed
// and claims nothing; an unknown one starts the run with the request.
func TestRunAppCommandSecretsKnownRunID(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExecEnv(t, alice)
	s := e.session(t, alice)
	started := recordedRuns(e)
	id, _ := askRunSecrets(t, e, alice, map[string]string{"DB_PASS": "s3cret"})
	args := map[string]any{"server_id": alice.serverID, "app_id": "app-1", "service": "web", "argv": []string{"env"},
		"secrets_from": id, "run_id": "known-run-0001"}

	reads := outputs(e, command.ExecGetResponse{Run: command.Run{Status: command.RunExited, OutputBytes: 2}, Output: "x\n", NextOffset: 2})
	var out execAnswer
	ok(t, s, "run_app_command", args, &out)
	if out.RunID != "known-run-0001" || out.Output != "x\n" || len(started()) != 0 || len(reads()) != 1 {
		t.Fatalf("a known run = %+v, %d starts", out, len(started()))
	}
	if st := secretStatus(t, e, alice, id); st != "submitted" {
		t.Fatalf("after following a known run = %s, want submitted", st)
	}

	// Any other read failure answers with the run id and claims nothing.
	e.agent.on(command.TypeExecGet, func(json.RawMessage) reply { return reply{Err: "the run's record could not be read"} })
	text, isErr := call(t, s, "run_app_command", args)
	if !isErr || !strings.Contains(text, "known-run-0001") || len(started()) != 0 {
		t.Fatalf("a failed read = %q", text)
	}
	if st := secretStatus(t, e, alice, id); st != "submitted" {
		t.Fatalf("after a failed read = %s, want submitted", st)
	}

	// An unknown run id starts the run with it.
	var once sync.Once
	e.agent.on(command.TypeExecGet, func(json.RawMessage) reply {
		first := false
		once.Do(func() { first = true })
		if first {
			return reply{Err: command.ExecNoRun}
		}
		return reply{Payload: command.ExecGetResponse{Run: command.Run{RunID: "known-run-0001", Status: command.RunExited}}}
	})
	ok(t, s, "run_app_command", args, &out)
	if r := started(); len(r) != 1 || r[0].RunID != "known-run-0001" || len(r[0].Env) != 1 {
		t.Fatalf("starts = %+v", r)
	}
	if st := secretStatus(t, e, alice, id); st != "used" {
		t.Fatalf("after the start = %s, want used", st)
	}
}

// TestRunAppCommandSecretsUnknownOutcome: a start whose send answered an
// error may have reached the agent: the request is used, and the answer
// says so beside the run id.
func TestRunAppCommandSecretsUnknownOutcome(t *testing.T) {
	e := newEnvCore(t, nil, func(d *tools.Deps, core *bootstrap.Deps) {
		d.Apps = execUseCase(core, failingAppExec{core.CommandDispatcher}, 0)
	})
	alice := e.newUser(t, "alice@example.test")
	e.withExecEnv(t, alice)
	id, cts := askRunSecrets(t, e, alice, map[string]string{"DB_PASS": "s3cret"})
	text, isErr := call(t, e.session(t, alice), "run_app_command", map[string]any{"server_id": alice.serverID,
		"app_id": "app-1", "service": "web", "argv": []string{"env"}, "secrets_from": id})
	if !isErr || !strings.Contains(text, "run_id ") || !strings.Contains(text, "secret request "+id+" is used") {
		t.Fatalf("unknown outcome = %q", text)
	}
	noCiphertext(t, text, cts)
	if st := secretStatus(t, e, alice, id); st != "used" {
		t.Fatalf("after an unknown outcome = %s, want used", st)
	}
}

// failingDispatch fails every MarkDispatched, as a database that went down
// between the claim and the send.
type failingDispatch struct {
	port.SecretRequestRepository
}

func (failingDispatch) MarkDispatched(context.Context, string, string, time.Time) (bool, error) {
	return false, errors.New("database is locked")
}

// TestRunAppCommandSecretsGateFails: the claim's gate failed, so nothing
// was sent: the answer does not say the command may have started nor that
// the request is used, and the request is back to submitted.
func TestRunAppCommandSecretsGateFails(t *testing.T) {
	e := newEnvWith(t, nil, func(d *tools.Deps) { d.SecretRequests = failingDispatch{d.SecretRequests} })
	alice := e.newUser(t, "alice@example.test")
	e.withExecEnv(t, alice)
	recordedRuns(e)
	id, cts := askRunSecrets(t, e, alice, map[string]string{"DB_PASS": "s3cret"})
	text, isErr := call(t, e.session(t, alice), "run_app_command", map[string]any{"server_id": alice.serverID,
		"app_id": "app-1", "service": "web", "argv": []string{"env"}, "secrets_from": id})
	if !isErr || strings.Contains(text, "run_id") || strings.Contains(text, "may have") || strings.Contains(text, "is used") ||
		!strings.Contains(text, "not sent") {
		t.Fatalf("gate failure = %q (isError %v)", text, isErr)
	}
	noCiphertext(t, text, cts)
	if n := e.agent.count(command.TypeAppExec); n != 0 {
		t.Fatalf("the agent received %d starts", n)
	}
	if st := secretStatus(t, e, alice, id); st != "submitted" {
		t.Fatalf("after a failed gate = %s, want submitted", st)
	}
}

// TestRunRecordsCut: every run record in an answer is cut to the list
// bounds: argv, each variable's value and the values in all.
func TestRunRecordsCut(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExec(t, alice)
	big := command.Run{RunID: "big-run-0001", AppID: "app-1", Status: command.RunExited,
		Argv: []string{"echo", strings.Repeat("a", 2000)}}
	for _, n := range []string{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J"} {
		big.Variables = append(big.Variables, command.RunVariable{Name: n, Value: strings.Repeat("v", 1000)})
	}
	check := func(what string, r command.Run) {
		t.Helper()
		total, sum := 0, 0
		for _, a := range r.Argv {
			total += len(a)
		}
		for _, v := range r.Variables {
			if len(v.Value) > command.RunValueMax {
				t.Fatalf("%s: %s is %d bytes", what, v.Name, len(v.Value))
			}
			sum += len(v.Value)
		}
		if total > command.RunArgvMax || !r.ArgvTruncated || sum > command.RunVariablesMax || len(r.Variables) != 10 {
			t.Fatalf("%s: argv %d bytes (truncated %v), variables %d bytes", what, total, r.ArgvTruncated, sum)
		}
	}
	outputs(e, command.ExecGetResponse{Run: big})
	var out execAnswer
	ok(t, e.session(t, alice), "get_app_command_run", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"run_id": "big-run-0001"}, &out)
	check("get_app_command_run", out.Run)

	e.agent.on(command.TypeAppExec, func(json.RawMessage) reply { return reply{Payload: big} })
	ok(t, e.session(t, alice), "run_app_command", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"service": "web", "argv": []string{"echo"}, "run_id": "big-run-0001"}, &out)
	check("run_app_command", out.Run)

	e.agent.on(command.TypeExecStop, func(json.RawMessage) reply { return reply{Payload: big} })
	var stopped struct {
		Result command.Run `json:"result"`
	}
	ok(t, e.session(t, alice), "stop_app_command_run", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"run_id": "big-run-0001"}, &stopped)
	check("stop_app_command_run", stopped.Result)
}

// TestRunAppCommandSecretsUnmarked: a run that started although its
// request could not be marked used is still answered as started, with a
// note that the request takes no other run.
func TestRunAppCommandSecretsUnmarked(t *testing.T) {
	fastPoll(t)
	e := newEnvWith(t, nil, func(d *tools.Deps) { d.SecretRequests = failingUse{d.SecretRequests} })
	alice := e.newUser(t, "alice@example.test")
	e.withExecEnv(t, alice)
	recordedRuns(e)
	outputs(e, command.ExecGetResponse{Run: command.Run{Status: command.RunExited}})
	id, _ := askRunSecrets(t, e, alice, map[string]string{"DB_PASS": "s3cret"})
	var out execAnswer
	ok(t, e.session(t, alice), "run_app_command", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"service": "web", "argv": []string{"env"}, "secrets_from": id}, &out)
	// MarkUsed's retries may use up the wait: the run reads started either way.
	if out.RunID == "" || out.Run.Status == "" || !strings.Contains(out.Hint, "could not be marked used") {
		t.Fatalf("answer = %+v", out)
	}
	if text, isErr := call(t, e.session(t, alice), "run_app_command", map[string]any{"server_id": alice.serverID,
		"app_id": "app-1", "service": "web", "argv": []string{"env"}, "secrets_from": id}); !isErr ||
		!strings.Contains(text, "already being used") && !strings.Contains(text, "used already") {
		t.Fatalf("a second run with it = %q", text)
	}
}

// Nothing of a secret link is spent on a server that left the cloud: the run
// and the save are refused before the link is taken, and a new link is
// refused before the user fills it in.
func TestSecretsOfADisconnectedServer(t *testing.T) {
	fastPoll(t)
	e := newEnv(t, nil)
	alice := e.newUser(t, "alice@example.test")
	e.withExecEnv(t, alice)
	started := recordedRuns(e)
	run, cts := askRunSecrets(t, e, alice, map[string]string{"DB_PASS": "s3cret"})
	save, raw := askSecrets(t, e, alice, map[string]any{"names": []string{"API_KEY"}})
	e.submit(t, alice, raw, map[string]string{"API_KEY": "key-1"})
	if _, err := e.deps.ServerRepository.DisconnectServer(dbtest.Ctx(t), alice.serverID); err != nil {
		t.Fatal(err)
	}
	s := e.session(t, alice)
	left := model.ErrServerDisconnected.Error()

	text, isErr := call(t, s, "run_app_command", map[string]any{"server_id": alice.serverID, "app_id": "app-1",
		"service": "web", "argv": []string{"true"}, "secrets_from": run})
	if !isErr || !strings.Contains(text, left) {
		t.Errorf("run = %s", text)
	}
	noCiphertext(t, text, cts)
	text, isErr = call(t, s, "save_app", map[string]any{"server_id": alice.serverID, "name": "web", "secrets_from": save.RequestID,
		"files": []map[string]any{{"name": "compose.yml", "content": secretCompose}}})
	if !isErr || !strings.Contains(text, left) || strings.Contains(text, "app_id") {
		t.Errorf("save = %s", text)
	}
	for _, id := range []string{run, save.RequestID} {
		if st := secretStatus(t, e, alice, id); st != "submitted" {
			t.Errorf("request %s reads %s", id, st)
		}
	}
	text, isErr = call(t, s, "request_secrets", map[string]any{"server_id": alice.serverID, "names": []string{"API_KEY"}})
	if !isErr || !strings.Contains(text, left) {
		t.Errorf("request_secrets = %s", text)
	}
	if n := len(started()); n != 0 {
		t.Errorf("%d runs reached the agent", n)
	}
}
