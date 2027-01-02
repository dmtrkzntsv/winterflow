package app

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
)

// ErrAgentTooOld refuses a request the server's agent does not serve: it
// did not report the feature it needs (a 400).
var ErrAgentTooOld = model.Rejected("update the server's agent to use this")

// ErrNoAnswer is ReadRun's answer when the agent did not answer exec.get
// within its wait (15 s): no news, not a failure of the run; ask again.
var ErrNoAnswer = errors.New("the server's agent did not answer in time")

const (
	// execStartWait is how long the API awaits an app.exec answer: the
	// agent resolves the container and starts the process (about a minute
	// at worst).
	execStartWait = 2 * time.Minute
	// execStopWait is how long the API awaits an exec.stop answer: the
	// agent waits for the process to end, a kill helper slot included
	// (about 3.5 minutes at worst).
	execStopWait = 4 * time.Minute
	// readRunWait bounds ReadRun's wait for exec.get's answer.
	readRunWait = 15 * time.Second
)

// requireFeature refuses with ErrAgentTooOld unless the server's agent
// reported the feature (no features source: refused).
func (uc *UseCase) requireFeature(ctx context.Context, serverID, name string) error {
	if uc.features == nil {
		return ErrAgentTooOld
	}
	ok, err := uc.features.ServerHasFeature(ctx, serverID, name)
	if err != nil {
		uc.log.Error("look up the server's features", "error", err, "server_id", serverID)
		return err
	}
	if !ok {
		return ErrAgentTooOld
	}
	return nil
}

// checkExec validates an app command request (model.Rejected on failure)
// and the server's exec feature.
func (uc *UseCase) checkExec(ctx context.Context, serverID string, req interface{ Validate() error }) error {
	if err := req.Validate(); err != nil {
		return model.Rejected(err.Error())
	}
	return uc.requireFeature(ctx, serverID, command.FeatureExec)
}

// RunCommand dispatches app.exec: the agent starts the run and answers its
// record (command.Run) at once. req.RunID comes from the caller; the same id
// again starts nothing new. req.StartedBy (and StartedByUser) are the
// caller's to set. A run with variables or secrets needs an agent that
// reported FeatureExecEnv: an older one ignores the unknown keys, and would
// run a raw argv's {PASS} literally.
func (uc *UseCase) RunCommand(ctx context.Context, userID, serverID string, req command.ExecRequest, observe Observer) (string, error) {
	return uc.RunCommandGated(ctx, userID, serverID, req, observe, nil)
}

// RunCommandGated is RunCommand with before (when set) called once every
// check passed, right before the dispatch, as SaveAppGated calls its gate:
// its error sends nothing. A secret request's claim marks itself
// dispatched there.
func (uc *UseCase) RunCommandGated(ctx context.Context, userID, serverID string, req command.ExecRequest, observe Observer,
	before func(context.Context) error) (string, error) {
	if err := uc.RequireConnected(ctx, serverID); err != nil {
		return "", err
	}
	if err := uc.checkExec(ctx, serverID, req); err != nil {
		return "", err
	}
	if req.UsesEnv() {
		if err := uc.requireFeature(ctx, serverID, command.FeatureExecEnv); err != nil {
			return "", err
		}
	}
	if before != nil {
		if err := before(ctx); err != nil {
			return "", err
		}
	}
	in := port.DispatchInput{
		AgentID: serverID, UserID: userID, Type: command.TypeAppExec, Payload: req, Wait: execStartWait,
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// GetRun dispatches exec.get: the run's record and its output from
// req.Offset (command.ExecGetResponse). A browser may poll it, so it is a
// plain dispatch.
func (uc *UseCase) GetRun(ctx context.Context, userID, serverID string, req command.ExecGetRequest) (string, error) {
	if err := uc.checkExec(ctx, serverID, req); err != nil {
		return "", err
	}
	return uc.dispatcher.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID, UserID: userID, Type: command.TypeExecGet, Payload: req,
	})
}

// ReadRun is GetRun awaited: dispatched for no user (the answer reaches no
// SSE stream), waiting at most 15 s for it. The caller has checked the
// server's ownership. Its errors: a bad request, an agent without the
// feature and the agent's own failure (its text unchanged) are
// model.Rejected; no answer in time is ErrNoAnswer; ctx's end is ctx.Err();
// anything else (dispatching, the feature lookup, an unreadable answer) is
// an internal error.
func (uc *UseCase) ReadRun(ctx context.Context, serverID string, req command.ExecGetRequest) (command.ExecGetResponse, error) {
	if err := uc.checkExec(ctx, serverID, req); err != nil {
		return command.ExecGetResponse{}, err
	}
	ch, deliver := port.NewResultChan()
	if _, err := uc.dispatcher.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID, Type: command.TypeExecGet, Payload: req, OnResult: deliver,
	}); err != nil {
		return command.ExecGetResponse{}, err
	}
	res, ok := port.AwaitResult(ctx, ch, uc.readRunWait)
	if !ok {
		if err := ctx.Err(); err != nil {
			return command.ExecGetResponse{}, err
		}
		return command.ExecGetResponse{}, ErrNoAnswer
	}
	if err := res.Err(); err != nil {
		return command.ExecGetResponse{}, model.Rejected(err.Error())
	}
	var out command.ExecGetResponse
	if err := json.Unmarshal(res.Payload, &out); err != nil {
		return command.ExecGetResponse{}, errors.New("the agent's answer could not be read")
	}
	return out, nil
}

// StopRun dispatches exec.stop: the agent stops the run and answers its
// record once the process ended.
func (uc *UseCase) StopRun(ctx context.Context, userID, serverID string, req command.ExecStopRequest, observe Observer) (string, error) {
	if err := uc.checkExec(ctx, serverID, req); err != nil {
		return "", err
	}
	in := port.DispatchInput{
		AgentID: serverID, UserID: userID, Type: command.TypeExecStop, Payload: req, Wait: execStopWait,
	}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}

// ListRuns dispatches exec.list: the app's kept runs, the limits and the
// live-run counts (command.ExecListResponse).
func (uc *UseCase) ListRuns(ctx context.Context, userID, serverID, appID string, observe Observer) (string, error) {
	req := command.ExecListRequest{AppID: appID}
	if err := uc.checkExec(ctx, serverID, req); err != nil {
		return "", err
	}
	in := port.DispatchInput{AgentID: serverID, UserID: userID, Type: command.TypeExecList, Payload: req}
	Observe(&in, observe)
	return uc.dispatcher.Dispatch(ctx, in)
}
