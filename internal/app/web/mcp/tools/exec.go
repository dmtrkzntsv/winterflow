package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	webmcp "winterflow/internal/app/web/mcp"
	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/compose/xwinterflow"
	"winterflow/internal/domain/model"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/internal/domain/usecase/cmdresult"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/util"
)

// execPollInterval is how often a follow loop reads a run that has no new
// output yet.
var execPollInterval = 2 * time.Second

// outputNote is what every description reading a run's output says.
const outputNote = "Output is the run's stdout and stderr, raw, and may contain secrets the app prints. "

// readNote says when a reader is done.
const readNote = "Read on with get_app_command_run from next_offset until the run has ended and next_offset equals " +
	"run.output_bytes; continue from next_offset only, never from the output's length (offsets count raw bytes)."

type runCommandInput struct {
	ServerID       string            `json:"server_id" jsonschema:"the server, from list_servers"`
	AppID          string            `json:"app_id" jsonschema:"the app, from list_apps"`
	Command        string            `json:"command,omitempty" jsonschema:"a command the app declares (list_app_commands); give params with it, never service, argv, user or workdir"`
	Params         map[string]string `json:"params,omitempty" jsonschema:"the declared command's parameter values, by name"`
	Service        string            `json:"service,omitempty" jsonschema:"or: the compose service whose running container runs argv"`
	Argv           []string          `json:"argv,omitempty" jsonschema:"the command line of a run in service, one item per argument; no shell is involved"`
	User           string            `json:"user,omitempty" jsonschema:"the user argv runs as (default: the container's); only with service and argv"`
	Workdir        string            `json:"workdir,omitempty" jsonschema:"the folder argv runs in (default: the container's); only with service and argv"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty" jsonschema:"stop the run after this many seconds (default: the declared command's, else the server's limit)"`
	RunID          string            `json:"run_id,omitempty" jsonschema:"the run_id of an earlier attempt whose outcome you do not know: the same id starts nothing new; omit to start a new run"`
	Variables      map[string]string `json:"variables,omitempty" jsonschema:"only with service and argv: environment variables of the run, by name (A-Z, 0-9 and _); {NAME} in argv is replaced by the value. Plain values only: a secret goes through secrets_from"`
	SecretsFrom    string            `json:"secrets_from,omitempty" jsonschema:"a submitted secret request with purpose run (request_secrets) for this app: with service and argv its values become secret environment variables of the run; with command, the declared command's secret parameters. Used by this one run; never put a secret in params, variables or argv"`
}

type runInput struct {
	ServerID string `json:"server_id" jsonschema:"the server, from list_servers"`
	AppID    string `json:"app_id" jsonschema:"the app, from list_apps"`
	RunID    string `json:"run_id" jsonschema:"the run, from run_app_command or list_app_command_runs"`
}

type readRunInput struct {
	ServerID string `json:"server_id" jsonschema:"the server, from list_servers"`
	AppID    string `json:"app_id" jsonschema:"the app, from list_apps"`
	RunID    string `json:"run_id" jsonschema:"the run, from run_app_command or list_app_command_runs"`
	Offset   int64  `json:"offset,omitempty" jsonschema:"read output from this byte: the next_offset of the previous answer (default 0)"`
}

func (t *tools) exec(s *sdk.Server) {
	add(s, "list_app_commands", "The commands an app declares under x-winterflow.commands (name, service, argv with "+
		"{param} placeholders, parameters), the server's run limits and how many runs are live on the app and the server.",
		readOnly, t.listAppCommands)
	add(s, "run_app_command", "Run a command inside one of an app's running containers: a declared command (command + "+
		"params) or any command line (service + argv, optionally user, workdir and variables). Secret values come only "+
		"from the user: request_secrets with purpose run and app_id, then secrets_from: <request_id> (one run per "+
		"request). Starts the run, then follows it for "+
		"the rest of 50 seconds and answers once there is output or the run has ended: {status, run_id, run, output, "+
		"next_offset, dropped_bytes}; a run still going answers status running. "+outputNote+readNote+" When the "+
		"start's outcome is unknown (status running with a request_id, or an error), call list_app_command_runs or "+
		"get_app_command_run with the run_id before trying again, and pass that run_id when you do (with the same "+
		"secrets_from: a run already started is followed and its request is not used again).",
		&sdk.ToolAnnotations{DestructiveHint: ptr(true)}, t.runAppCommand)
	add(s, "get_app_command_run", "A run's record and its output from offset; waits up to 50 seconds for new output or "+
		"the run's end. "+outputNote+readNote, readOnly, t.getAppCommandRun)
	add(s, "stop_app_command_run", "Stop a live run (SIGTERM, then SIGKILL after 10 seconds) and answer its record.",
		nil, t.stopAppCommandRun)
	add(s, "list_app_command_runs", "An app's kept runs, newest first, without output (a long argv and long variable "+
		"values are cut), with the server's run limits and the live-run counts.",
		readOnly, t.listAppCommandRuns)
}

// runEnded reports a run that is over: neither starting nor running.
func runEnded(s command.RunStatus) bool { return s != command.RunStarting && s != command.RunRunning }

// commandsView is list_app_commands' answer.
type commandsView struct {
	Commands []xwinterflow.DeclaredCommand `json:"commands"`
	Limits   command.ExecSettings          `json:"limits"`
	Running  runningView                   `json:"running"`
}

type runningView struct {
	App    int `json:"app"`
	Server int `json:"server"`
}

func (t *tools) listAppCommands(ctx context.Context, in appInput) *sdk.CallToolResult {
	userID, fail := t.appTarget(ctx, in)
	if fail != nil {
		return fail
	}
	// exec.list first: an agent without app commands is refused before
	// app.get is sent. readApp takes the last third of the wait.
	rec, fail := t.dispatchWithin(ctx, userID, in.ServerID, command.TypeExecList, "list the app's runs", t.Wait*2/3,
		func(ctx context.Context, o appuc.Observer) (string, error) {
			return t.Apps.ListRuns(ctx, userID, in.ServerID, in.AppID, o)
		})
	if fail != nil {
		return fail
	}
	var runs command.ExecListResponse
	if err := json.Unmarshal(rec.Result, &runs); err != nil {
		return webmcp.ErrorText("the agent's run list could not be read")
	}
	app, err := t.readApp(ctx, userID, in.ServerID, in.AppID, "the app's commands")
	if err != nil {
		return t.fail(err, "read the app's commands")
	}
	out := commandsView{Commands: app.Commands, Limits: runs.Limits,
		Running: runningView{App: runs.RunningApp, Server: runs.RunningServer}}
	if out.Commands == nil {
		out.Commands = []xwinterflow.DeclaredCommand{}
	}
	return webmcp.JSONResult(out)
}

// runView is run_app_command's and get_app_command_run's answer.
type runView struct {
	Status       command.RunStatus `json:"status"`
	RunID        string            `json:"run_id"`
	Run          command.Run       `json:"run"`
	Output       string            `json:"output"`
	NextOffset   int64             `json:"next_offset"`
	DroppedBytes int64             `json:"dropped_bytes"`
	Hint         string            `json:"hint"`
}

// viewRun is a follow's answer: the run (cut as a list shows it, so a run
// with large variables stays within an answer's budget), the output read
// and what to do next.
func viewRun(f followed) runView {
	v := runView{Status: f.resp.Run.Status, RunID: f.resp.Run.RunID, Run: command.CutRun(f.resp.Run), Output: f.resp.Output,
		NextOffset: f.resp.NextOffset, DroppedBytes: f.dropped}
	switch {
	case runEnded(v.Status) && v.NextOffset >= v.Run.OutputBytes:
		v.Hint = "the run has ended and all its output was read"
	case runEnded(v.Status):
		v.Hint = "the run has ended; read the rest of its output with get_app_command_run from next_offset"
	default:
		v.Hint = "the run goes on: call get_app_command_run with run_id and offset next_offset for more output, " +
			"or stop_app_command_run to end it"
	}
	return v
}

func (t *tools) runAppCommand(ctx context.Context, in runCommandInput) *sdk.CallToolResult {
	userID, fail := t.appTarget(ctx, appInput{ServerID: in.ServerID, AppID: in.AppID})
	if fail != nil {
		return fail
	}
	if len(in.Variables) > 0 && in.Command != "" {
		return webmcp.ErrorText("variables apply only to service and argv: give a declared command's values in params, " +
			"its secret parameters through secrets_from")
	}
	deadline := time.Now().Add(t.Wait)
	runID := in.RunID
	if runID == "" {
		runID = util.GenerateID()
	}
	by, byUser := t.startedBy(ctx, userID)
	req := command.ExecRequest{
		AppID: in.AppID, RunID: runID, Command: in.Command, Params: in.Params, Service: in.Service, Argv: in.Argv,
		User: in.User, Workdir: in.Workdir, TimeoutSeconds: in.TimeoutSeconds, StartedBy: by, StartedByUser: byUser,
		Env: plainEnv(in.Variables),
	}
	var use *secretUse
	if in.SecretsFrom != "" {
		if in.RunID != "" {
			// A retry of a start whose outcome was unknown: a run already
			// started is followed, and the request is not claimed.
			if res, known := t.knownRun(ctx, in, deadline); known {
				return res
			}
		}
		use, fail = t.useSecrets(ctx, userID, in.ServerID, in.AppID, in.SecretsFrom, model.SecretForRun)
		if fail != nil {
			return fail
		}
		defer use.release()
		if fail := putSecrets(&req, use.fill); fail != nil {
			return fail
		}
	}
	// sent is a plain variable: dispatchWithin calls send synchronously,
	// before it returns. A refusal before the dispatch (a bad request, an
	// agent without app commands) is a domain error, and so is any error of
	// the claim's gate (gateFailed): neither sent anything. Any other error
	// may come after the command was published (a bus timeout), so the
	// start may have reached the agent. The secret request goes by its own
	// gate (use.sent).
	sent, gateFailed := false, false
	rec, fail := t.dispatchWithin(ctx, userID, in.ServerID, command.TypeAppExec, "start the command",
		max(time.Until(deadline), time.Second),
		func(ctx context.Context, o appuc.Observer) (string, error) {
			var gate func(context.Context) error
			if use != nil {
				gate = func(ctx context.Context) error {
					err := use.gate(ctx)
					gateFailed = err != nil
					return err
				}
			}
			requestID, err := t.Apps.RunCommandGated(ctx, userID, in.ServerID, req, o, gate)
			if use != nil {
				use.commit()
			}
			sent = !gateFailed && (err == nil || !webmcp.IsDomainError(err))
			return requestID, err
		})
	// spent: the request went with a send, so every answer but a started
	// run says it is used.
	spent, unmarked := "", use.logUsedErr()
	if use != nil && use.sent {
		spent = "the secret request " + in.SecretsFrom + " is used: to run with these values again, ask the user " +
			"again with request_secrets and purpose run"
		if unmarked {
			spent = "the secret request " + in.SecretsFrom + " went with the start but could not be marked used " +
				"(it takes no other run): to run with these values again, ask the user again with request_secrets " +
				"and purpose run"
		}
	}
	switch {
	case fail == nil:
	case gateFailed:
		// Nothing was sent. The request was not marked dispatched (or its
		// claim lapsed), and the deferred release returns it to submitted;
		// or the write that marks it dispatched went through but answered
		// an error, and it stays dispatched (release never returns one), so
		// it reads used. Either way its state is the request's own to tell.
		return withNote(fail, "the command was not sent; get_secret_request "+in.SecretsFrom+
			" tells whether the secret request can be used again")
	case !sent:
		return noteIf(fail, spent)
	case startRefused(rec):
		// The agent refused the start: no process was started. Its id may
		// keep a lost record, so a new try needs a new run_id.
		msg := rec.Error + " (the command did not start; to try again, call run_app_command without run_id)"
		if strings.Contains(rec.Error, xwinterflow.SecretParamRefusal) {
			msg += " (a secret parameter's value goes through request_secrets with purpose run and app_id, then " +
				"secrets_from; never in params)"
		}
		return noteIf(webmcp.ErrorText(msg), spent)
	default:
		return noteIf(withRunID(fail, runID), spent)
	}
	var started command.Run
	if err := json.Unmarshal(rec.Result, &started); err != nil || started.RunID == "" {
		return noteIf(withRunID(result(rec), runID), spent)
	}
	if unmarked {
		// The run started: say so, never hide it behind the request.
		spent = "the secret request " + in.SecretsFrom + " went with this run but could not be marked used; it " +
			"takes no other run"
	} else {
		spent = ""
	}
	f, err := t.follow(ctx, in.ServerID, command.ExecGetRequest{AppID: in.AppID, RunID: runID}, deadline)
	if f.read {
		return noteIf(webmcp.JSONResult(viewRun(f)), spent)
	}
	// The run started; its output was not read: answer the start's record.
	f.resp.Run = started
	v := viewRun(f)
	switch {
	case !f.tried:
		v.Hint = "the run started; the wait ended before its output was read. " + v.Hint
	case err != nil && webmcp.IsDomainError(err):
		v.Hint = "the run started, but reading its output failed: " + err.Error() + ". " + v.Hint
	case err != nil:
		t.Log.Error("mcp: read a command run", "error", err, "run_id", runID)
		v.Hint = "the run started, but reading its output failed. " + v.Hint
	default:
		v.Hint = "the run started; the server's agent did not answer a read of its output in time. " + v.Hint
	}
	return noteIf(webmcp.JSONResult(v), spent)
}

// knownRun follows in.RunID when the agent knows it: a retry with
// secrets_from of a start whose outcome was unknown claims the request only
// for a run that never started. known is false only for "no such run";
// any other failure is answered with the run id, claiming nothing.
func (t *tools) knownRun(ctx context.Context, in runCommandInput, deadline time.Time) (*sdk.CallToolResult, bool) {
	f, err := t.follow(ctx, in.ServerID, command.ExecGetRequest{AppID: in.AppID, RunID: in.RunID}, deadline)
	const unused = "the secret request was not used"
	switch {
	case f.read:
		v := viewRun(f)
		v.Hint = "a run with this run_id exists, so nothing new was started and " + unused + ". " + v.Hint
		return webmcp.JSONResult(v), true
	case err != nil && errors.Is(err, model.ErrRejected) && err.Error() == command.ExecNoRun:
		return nil, false
	case err != nil:
		return withNote(withRunID(t.fail(err, "read the command run"), in.RunID), unused), true
	}
	return webmcp.ErrorText(fmt.Sprintf("the server's agent did not answer a read of run_id %s within %s; nothing was "+
		"started and %s: call run_app_command again with the same run_id and secrets_from", in.RunID,
		t.Wait.Round(time.Second), unused)), true
}

// plainEnv is a raw run's plain variables, sorted by name.
func plainEnv(vars map[string]string) []command.ExecEnv {
	var env []command.ExecEnv
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		env = append(env, command.ExecEnv{Name: name, Value: vars[name]})
	}
	return env
}

// putSecrets puts a run request's ciphertexts in req: a raw run's as
// secret variables (after the plain ones, sorted by name), a declared
// command's as its secret parameters. A name also given plain is refused.
func putSecrets(req *command.ExecRequest, fill map[string]string) *sdk.CallToolResult {
	for _, name := range slices.Sorted(maps.Keys(fill)) {
		if req.Command != "" {
			if _, ok := req.Params[name]; ok {
				return webmcp.ErrorText(name + ": secrets_from gives it, so leave it out of params")
			}
			if req.Secrets == nil {
				req.Secrets = map[string]string{}
			}
			req.Secrets[name] = fill[name]
			continue
		}
		if slices.ContainsFunc(req.Env, func(e command.ExecEnv) bool { return e.Name == name }) {
			return webmcp.ErrorText(name + ": secrets_from gives it, so leave it out of variables")
		}
		req.Env = append(req.Env, command.ExecEnv{Name: name, Value: fill[name], Secret: true})
	}
	return nil
}

// noteIf is withNote when note is set.
func noteIf(res *sdk.CallToolResult, note string) *sdk.CallToolResult {
	if note == "" {
		return res
	}
	return withNote(res, note)
}

// startRefused reports a start the agent answered with a failure: every
// app.exec failure is a start that never launched a process (execrun
// answers an error only before the exec is started, or once docker says it
// never launched), but those below. A hub's delivery failure is not one:
// the command may have reached the agent. Nor is a failure that begins with
// one of startUnsure.
func startRefused(rec cmdresult.Record) bool {
	return rec.Status == cmdresult.Failed && rec.Error != bus.ErrDeliveryFailed &&
		!slices.ContainsFunc(startUnsure, func(p string) bool { return strings.HasPrefix(rec.Error, p) })
}

// startUnsure begin the agent's app.exec failures that may have started
// the command: command.ExecRunUnsure (it knows the run id but could not
// read its record) and command.ExecRunGone (Docker no longer knows an exec
// whose start call failed).
var startUnsure = []string{command.ExecRunUnsure, command.ExecRunGone}

// withRunID adds the run's id to a start's answer once app.exec was sent:
// an error's text says it, a JSON answer (running, unknown) carries
// "run_id" and how to learn what became of the run, so the client does not
// start it twice.
func withRunID(res *sdk.CallToolResult, runID string) *sdk.CallToolResult {
	if res == nil || len(res.Content) != 1 {
		return res
	}
	text, ok := res.Content[0].(*sdk.TextContent)
	if !ok {
		return res
	}
	find := "call list_app_command_runs, or get_app_command_run with run_id " + runID +
		", to see whether it started before you try again; if it did, run_app_command with run_id " + runID +
		" starts nothing new"
	if res.IsError {
		return webmcp.ErrorText(text.Text + " (run_id " + runID + "; " + find + ")")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text.Text), &fields); err != nil {
		return res
	}
	id, _ := json.Marshal(runID)
	hint, _ := json.Marshal("the start's outcome is not known yet: " + find)
	fields["run_id"], fields["hint"] = id, hint
	return webmcp.JSONResult(fields)
}

func (t *tools) getAppCommandRun(ctx context.Context, in readRunInput) *sdk.CallToolResult {
	if _, fail := t.appTarget(ctx, appInput{ServerID: in.ServerID, AppID: in.AppID}); fail != nil {
		return fail
	}
	f, err := t.follow(ctx, in.ServerID,
		command.ExecGetRequest{AppID: in.AppID, RunID: in.RunID, Offset: in.Offset}, time.Now().Add(t.Wait))
	switch {
	case f.read:
		return webmcp.JSONResult(viewRun(f))
	case err != nil:
		// A bad request, an agent without app commands or the agent's own
		// failure in its words; anything else as the other tools answer it.
		return t.fail(err, "read the command run")
	}
	// No read was answered: nothing is known of the run but its id.
	return webmcp.JSONResult(unansweredView{RunID: in.RunID, NextOffset: in.Offset,
		Hint: fmt.Sprintf("the server's agent did not answer within %s; call get_app_command_run again with "+
			"run_id %s and offset %d", t.Wait.Round(time.Second), in.RunID, in.Offset)})
}

// unansweredView is get_app_command_run's answer when no read was
// answered: the run's id, where to read from, and how to ask again.
type unansweredView struct {
	RunID      string `json:"run_id"`
	NextOffset int64  `json:"next_offset"`
	Hint       string `json:"hint"`
}

// followed is what a follow read: the last answer (when read) and the
// output skipped over all its reads.
type followed struct {
	resp    command.ExecGetResponse
	dropped int64
	read    bool // a read was answered
	tried   bool // a read was sent
}

// follow reads a run with exec.get from req.Offset, every
// execPollInterval, until a read has output, the run has ended, the
// deadline passes (the read in flight included) or the client goes away.
// Each read continues from the previous answer's next_offset. A read the
// agent did not answer in time (appuc.ErrNoAnswer) is no news: it polls on.
// exec.get is awaited through ReadRun, never recorded: its output reaches
// only this caller. The error is a read's failure (a domain error carries
// the agent's words); one after an answered read is logged and the answer
// kept.
func (t *tools) follow(ctx context.Context, serverID string, req command.ExecGetRequest, deadline time.Time) (followed, error) {
	var f followed
	for {
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			return f, nil
		}
		f.tried = true
		rctx, cancel := context.WithDeadline(ctx, deadline)
		resp, err := t.Apps.ReadRun(rctx, serverID, req)
		ended := rctx.Err() != nil
		cancel()
		switch {
		case err != nil && ended:
			// The deadline passed or the client went away.
			return f, nil
		case errors.Is(err, appuc.ErrNoAnswer):
			// No news yet: ask again.
		case err != nil && f.read:
			if !webmcp.IsDomainError(err) {
				t.Log.Error("mcp: read a command run", "error", err, "run_id", req.RunID)
			}
			return f, nil
		case err != nil:
			return f, err
		default:
			f.resp, f.read = resp, true
			f.dropped += resp.DroppedBytes
			req.Offset = resp.NextOffset
			if resp.Output != "" || runEnded(resp.Run.Status) {
				return f, nil
			}
		}
		pause := min(execPollInterval, time.Until(deadline))
		if pause <= 0 {
			return f, nil
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return f, nil
		case <-timer.C:
		}
		if !time.Now().Before(deadline) {
			return f, nil
		}
	}
}

func (t *tools) stopAppCommandRun(ctx context.Context, in runInput) *sdk.CallToolResult {
	userID, fail := t.appTarget(ctx, appInput{ServerID: in.ServerID, AppID: in.AppID})
	if fail != nil {
		return fail
	}
	rec, fail := t.dispatch(ctx, userID, in.ServerID, command.TypeExecStop, "stop the run",
		func(ctx context.Context, o appuc.Observer) (string, error) {
			return t.Apps.StopRun(ctx, userID, in.ServerID, command.ExecStopRequest{AppID: in.AppID, RunID: in.RunID}, o)
		})
	if fail != nil {
		return fail
	}
	return result(cutResult(rec))
}

// cutResult is an app.exec or exec.stop record with its run cut as a list
// shows it (a result that is no run, as is).
func cutResult(rec cmdresult.Record) cmdresult.Record {
	var run command.Run
	if err := json.Unmarshal(rec.Result, &run); err != nil || run.RunID == "" {
		return rec
	}
	if b, err := json.Marshal(command.CutRun(run)); err == nil {
		rec.Result = b
	}
	return rec
}

func (t *tools) listAppCommandRuns(ctx context.Context, in appInput) *sdk.CallToolResult {
	userID, fail := t.appTarget(ctx, in)
	if fail != nil {
		return fail
	}
	rec, fail := t.dispatch(ctx, userID, in.ServerID, command.TypeExecList, "list the app's runs",
		func(ctx context.Context, o appuc.Observer) (string, error) {
			return t.Apps.ListRuns(ctx, userID, in.ServerID, in.AppID, o)
		})
	if fail != nil {
		return fail
	}
	return result(rec)
}

// startedBy names the caller in a run's record: "mcp:" and the OAuth
// client's name, else the access token's name, else "session"; and the
// signed-in user's email ("" when unknown). A failed lookup falls back; it
// never refuses the run.
func (t *tools) startedBy(ctx context.Context, userID string) (by, user string) {
	if t.Credentials != nil {
		if creds, err := t.Credentials.GetCredentials(ctx, userID); err != nil {
			t.Log.Warn("mcp: name the caller", "error", err)
		} else {
			user = creds.Email
		}
	}
	return t.client(ctx, userID), user
}

// client names the caller's MCP client: "mcp:" and the OAuth client's
// name, else the access token's name, else "session".
func (t *tools) client(ctx context.Context, userID string) string {
	p, _ := webutil.PrincipalFrom(ctx)
	switch {
	case p.Kind == model.TokenOAuth && p.GrantID != "" && t.ConnectedApps != nil:
		apps, err := t.ConnectedApps.ListConnectedApps(ctx, userID)
		if err != nil {
			t.Log.Warn("mcp: name the caller's OAuth client", "error", err)
			break
		}
		for _, a := range apps {
			if a.GrantID == p.GrantID && a.ClientName != "" {
				return "mcp:" + a.ClientName
			}
		}
	case p.Kind == model.TokenPAT && p.TokenID != "" && t.PATs != nil:
		pats, err := t.PATs.ListPATs(ctx, userID)
		if err != nil {
			t.Log.Warn("mcp: name the caller's token", "error", err)
			break
		}
		for _, tok := range pats {
			if tok.ID == p.TokenID && tok.Name != "" {
				return "mcp:" + tok.Name
			}
		}
	}
	return "mcp:session"
}
