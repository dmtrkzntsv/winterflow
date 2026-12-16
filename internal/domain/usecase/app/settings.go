package app

import (
	"context"
	"encoding/json"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
)

// CachedSettings reads the agent's last answer from the API's mirror (no
// agent round-trip): the exec defaults, no other section and a nil time
// when the agent never reported. A section the agent never reported stays
// absent.
func (uc *UseCase) CachedSettings(ctx context.Context, serverID string) (command.SettingsResponse, *time.Time, error) {
	defaults := command.SettingsResponse{Settings: command.Settings{Exec: command.DefaultExecSettings()}}
	if uc.serverSettings == nil {
		return defaults, nil, nil
	}
	s, at, ok, err := uc.serverSettings.Get(ctx, serverID)
	if err != nil {
		return command.SettingsResponse{}, nil, err
	}
	if !ok {
		return defaults, nil, nil
	}
	return s, &at, nil
}

// SaveSettings dispatches settings.save: the agent replaces the sections
// given and answers the whole file (command.SettingsResponse), which the
// mirror records. exec needs the settings feature, the server sections
// settings_server; an answer to a save of those without rev comes from an
// agent that ignored them, so it fails and is not recorded.
func (uc *UseCase) SaveSettings(ctx context.Context, userID, serverID string, req command.SettingsSaveRequest) (string, error) {
	if err := req.Validate(); err != nil {
		return "", model.Rejected(err.Error())
	}
	if req.Exec != nil {
		if err := uc.requireFeature(ctx, serverID, command.FeatureSettings); err != nil {
			return "", err
		}
	}
	in := port.DispatchInput{
		AgentID: serverID, UserID: userID, Type: command.TypeSettingsSave, Payload: req,
		OnResult: uc.mirrorSettings(serverID),
	}
	if req.ServerSections() {
		if err := uc.requireFeature(ctx, serverID, command.FeatureSettingsServer); err != nil {
			return "", err
		}
		in.Check = requireRev
	}
	return uc.dispatcher.Dispatch(ctx, in)
}

// requireRev fails a settings answer without rev.
func requireRev(payload []byte) error {
	var got struct {
		Rev string `json:"rev"`
	}
	if err := json.Unmarshal(payload, &got); err != nil || got.Rev == "" {
		return ErrAgentTooOld
	}
	return nil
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

// mirrorTimeout bounds the mirror's write; it runs on the goroutine that
// delivers every command's result.
const mirrorTimeout = 10 * time.Second

// mirrorSettings records a successful settings answer as a whole, also an
// older agent's (exec alone, no rev). The payload itself goes on unchanged
// (its warning reaches the browser).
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
		ctx, cancel := context.WithTimeout(context.Background(), mirrorTimeout)
		defer cancel()
		if err := uc.serverSettings.Put(ctx, serverID, got); err != nil {
			uc.log.Error("settings: update the mirror", "error", err, "server_id", serverID)
		}
	}
}
