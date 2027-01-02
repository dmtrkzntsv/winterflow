package server

import (
	"context"
	"errors"
	"net/http"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// ExecRunRequest is the body of POST /api/v1/app/exec/run: a declared
// command (command + params) or a raw one (service + argv). Who started
// the run is set by the API, never read from the body.
type ExecRunRequest struct {
	ServerID       string            `json:"server_id"`
	AppID          string            `json:"app_id"`
	RunID          string            `json:"run_id" description:"A UUID the client makes; the same id again starts nothing new."`
	Command        string            `json:"command,omitempty" description:"A command the app's x-winterflow.commands declares."`
	Params         map[string]string `json:"params,omitempty" description:"The declared command's parameter values."`
	Service        string            `json:"service,omitempty" description:"Compose service of a raw run."`
	Argv           []string          `json:"argv,omitempty" description:"Argv of a raw run."`
	User           string            `json:"user,omitempty"`
	Workdir        string            `json:"workdir,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty" description:"0 or absent: the server's limit."`
	Env            []command.ExecEnv `json:"env,omitempty" description:"Variables of a raw run, set in the command's environment; {NAME} in argv is replaced by the value. A secret's value is the ECIES ciphertext for the server (GET /api/v1/server/get-public-key)."`
	Secrets        map[string]string `json:"secrets,omitempty" description:"A declared command's secret parameters: name to ECIES ciphertext for the server."`
}

func (r ExecRunRequest) exec(c caller) command.ExecRequest {
	return command.ExecRequest{
		AppID: r.AppID, RunID: r.RunID, Command: r.Command, Params: r.Params, Service: r.Service, Argv: r.Argv,
		User: r.User, Workdir: r.Workdir, TimeoutSeconds: r.TimeoutSeconds, StartedBy: c.startedBy,
		Env: r.Env, Secrets: r.Secrets, StartedByUser: c.email,
	}
}

// ExecGetRunRequest is the body of POST /api/v1/app/exec/get-run.
type ExecGetRunRequest struct {
	ServerID string `json:"server_id"`
	AppID    string `json:"app_id"`
	RunID    string `json:"run_id"`
	Offset   int64  `json:"offset" description:"Output byte offset to read from (next_offset of the previous read)."`
}

func (r ExecGetRunRequest) exec() command.ExecGetRequest {
	return command.ExecGetRequest{AppID: r.AppID, RunID: r.RunID, Offset: r.Offset}
}

// ExecStopRunRequest is the body of POST /api/v1/app/exec/stop-run.
type ExecStopRunRequest struct {
	ServerID string `json:"server_id"`
	AppID    string `json:"app_id"`
	RunID    string `json:"run_id"`
}

func (r ExecStopRunRequest) exec() command.ExecStopRequest {
	return command.ExecStopRequest{AppID: r.AppID, RunID: r.RunID}
}

func (r ExecRunRequest) Validate() error     { return r.exec(caller{}).Validate() }
func (r ExecGetRunRequest) Validate() error  { return r.exec().Validate() }
func (r ExecStopRunRequest) Validate() error { return r.exec().Validate() }

func (r ExecRunRequest) server() string     { return r.ServerID }
func (r ExecGetRunRequest) server() string  { return r.ServerID }
func (r ExecStopRunRequest) server() string { return r.ServerID }

// caller names who starts a run in its record.
type caller struct {
	startedBy string // "ui:" and their email, else their user id, or recoveryUser
	email     string // their email ("" when they have none)
}

// recoveryUser starts every run of a local UI: nobody has an address there, and
// the one account's id says nothing to whoever reads the record, here or in the
// cloud.
const recoveryUser = "ui:recovery key"

// callerOf names the user starting a run.
func (h *Handler) callerOf(ctx context.Context, userID string) caller {
	if h.localUI {
		return caller{startedBy: recoveryUser}
	}
	if h.users != nil {
		if creds, err := h.users.GetCredentials(ctx, userID); err == nil && creds.Email != "" {
			return caller{startedBy: "ui:" + creds.Email, email: creds.Email}
		}
	}
	return caller{startedBy: "ui:" + userID}
}

// RunCommand starts a run of one of the app's commands; its record
// arrives over SSE. A dispatch that failed without a rejection is a 503,
// never a 400: it may have failed after the command was published (a bus
// write that timed out), so the run may have started, and a client keeps
// its run_id and looks for it. Every 4xx means nothing was sent.
func (h *Handler) RunCommand(w http.ResponseWriter, r *http.Request) {
	dispatchServerBodyFailing(h, w, r, "run command", http.StatusServiceUnavailable, func(ctx context.Context, userID, serverID string, req ExecRunRequest) (string, error) {
		return h.usecase.RunCommand(ctx, userID, serverID, req.exec(h.callerOf(ctx, userID)), nil)
	})
}

// GetRun reads a run's record and its output from an offset; the answer
// arrives over SSE.
func (h *Handler) GetRun(w http.ResponseWriter, r *http.Request) {
	dispatchServerBody(h, w, r, "read run", func(ctx context.Context, userID, serverID string, req ExecGetRunRequest) (string, error) {
		return h.usecase.GetRun(ctx, userID, serverID, req.exec())
	})
}

// StopRun stops a run; its final record arrives over SSE.
func (h *Handler) StopRun(w http.ResponseWriter, r *http.Request) {
	dispatchServerBody(h, w, r, "stop run", func(ctx context.Context, userID, serverID string, req ExecStopRunRequest) (string, error) {
		return h.usecase.StopRun(ctx, userID, serverID, req.exec(), nil)
	})
}

// GetRuns lists the app's kept runs; they arrive over SSE.
func (h *Handler) GetRuns(w http.ResponseWriter, r *http.Request) {
	appID := r.URL.Query().Get("app_id")
	userID, serverID, ok := h.serverFromQuery(w, r)
	if !ok {
		return
	}
	reqID, err := h.usecase.ListRuns(r.Context(), userID, serverID, appID, nil)
	if err != nil {
		if errors.Is(err, model.ErrRejected) {
			webutil.Error(w, err.Error(), nil)
			return
		}
		webutil.NotSent(w, err, http.StatusBadRequest, "failed to list runs")
		return
	}
	accepted(w, "list runs dispatched", reqID)
}
