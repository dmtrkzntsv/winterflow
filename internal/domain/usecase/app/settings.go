package app

import (
	"context"
	"encoding/json"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
)

// CachedSettings reads the server's settings from the API's mirror (no
// agent round-trip): the defaults and a nil time when the agent never
// reported them.
func (uc *UseCase) CachedSettings(ctx context.Context, serverID string) (command.Settings, *time.Time, error) {
	defaults := command.Settings{Exec: command.DefaultExecSettings()}
	if uc.serverSettings == nil {
		return defaults, nil, nil
	}
	s, at, ok, err := uc.serverSettings.Get(ctx, serverID)
	if err != nil {
		return command.Settings{}, nil, err
	}
	if !ok {
		return defaults, nil, nil
	}
	return s, &at, nil
}

// SaveSettings dispatches settings.save: the agent replaces the sections
// given and answers the whole file (command.SettingsResponse), which the
// mirror records.
func (uc *UseCase) SaveSettings(ctx context.Context, userID, serverID string, req command.SettingsSaveRequest) (string, error) {
	if req.Exec == nil {
		return "", model.Rejected("exec is required")
	}
	if err := req.Exec.Validate(); err != nil {
		return "", model.Rejected(err.Error())
	}
	if err := uc.requireFeature(ctx, serverID, command.FeatureSettings); err != nil {
		return "", err
	}
	return uc.dispatcher.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID, UserID: userID, Type: command.TypeSettingsSave, Payload: req,
		OnResult: uc.mirrorSettings(serverID),
	})
}

// SyncSettings dispatches settings.get and records the answer in the
// mirror (the index sync's call when an agent comes online). It is not
// gated on the settings feature: an agent without the command answers an
// error, which settles the sync.
func (uc *UseCase) SyncSettings(ctx context.Context, userID, serverID string) (string, error) {
	return uc.dispatcher.Dispatch(ctx, port.DispatchInput{
		AgentID: serverID, UserID: userID, Type: command.TypeSettingsGet, Payload: command.SettingsGetRequest{},
		OnResult: uc.mirrorSettings(serverID),
	})
}

// mirrorSettings records a successful settings answer's settings. The
// payload itself goes on unchanged (its warning reaches the browser).
func (uc *UseCase) mirrorSettings(serverID string) func(port.CommandResult) {
	return func(res port.CommandResult) {
		if !res.Success || len(res.Payload) == 0 || uc.serverSettings == nil {
			return
		}
		var got command.SettingsResponse
		if err := json.Unmarshal(res.Payload, &got); err != nil {
			uc.log.Error("settings: decode result", "error", err, "server_id", serverID)
			return
		}
		if err := uc.serverSettings.Put(context.Background(), serverID, got.Settings); err != nil {
			uc.log.Error("settings: update the mirror", "error", err, "server_id", serverID)
		}
	}
}
