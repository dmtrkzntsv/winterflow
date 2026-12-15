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
}

func (r ExecRunRequest) exec(startedBy string) command.ExecRequest {
	return command.ExecRequest{
		AppID: r.AppID, RunID: r.RunID, Command: r.Command, Params: r.Params, Service: r.Service, Argv: r.Argv,
		User: r.User, Workdir: r.Workdir, TimeoutSeconds: r.TimeoutSeconds, StartedBy: startedBy,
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

func (r ExecRunRequest) Validate() error     { return r.exec("").Validate() }
func (r ExecGetRunRequest) Validate() error  { return r.exec().Validate() }
func (r ExecStopRunRequest) Validate() error { return r.exec().Validate() }

func (r ExecRunRequest) server() string     { return r.ServerID }
func (r ExecGetRunRequest) server() string  { return r.ServerID }
func (r ExecStopRunRequest) server() string { return r.ServerID }

// startedBy names the caller in a run's record: "ui:" and their email, or
// their user id when they have none.
func (h *Handler) startedBy(ctx context.Context, userID string) string {
	if h.users != nil {
		if creds, err := h.users.GetCredentials(ctx, userID); err == nil && creds.Email != "" {
			return "ui:" + creds.Email
		}
	}
	return "ui:" + userID
}

// RunCommand starts a run of one of the app's commands; its record
// arrives over SSE. A dispatch that failed without a rejection is a 503,
// never a 400: it may have failed after the command was published (a bus
// write that timed out), so the run may have started, and a client keeps
// its run_id and looks for it. Every 4xx means nothing was sent.
func (h *Handler) RunCommand(w http.ResponseWriter, r *http.Request) {
	dispatchServerBodyFailing(h, w, r, "run command", http.StatusServiceUnavailable, func(ctx context.Context, userID, serverID string, req ExecRunRequest) (string, error) {
		return h.usecase.RunCommand(ctx, userID, serverID, req.exec(h.startedBy(ctx, userID)), nil)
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
		webutil.Error(w, "failed to list runs", nil)
		return
	}
	accepted(w, "list runs dispatched", reqID)
}
