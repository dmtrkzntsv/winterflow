package app

import (
	"context"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
)

// The recovery keys belong to the agent: the API passes the commands on and
// stores nothing of them.

// ListRecoveryKeys dispatches recovery.list (command.RecoveryListResponse).
func (uc *UseCase) ListRecoveryKeys(ctx context.Context, userID, serverID string) (string, error) {
	return uc.dispatchRecovery(ctx, userID, serverID, command.TypeRecoveryList, command.RecoveryListRequest{})
}

// CreateRecoveryKey dispatches recovery.create. The maker and the
// session's key are the caller's to set, never the client's.
func (uc *UseCase) CreateRecoveryKey(ctx context.Context, userID, serverID string, req command.RecoveryCreateRequest) (string, error) {
	req = req.Normalized()
	if err := req.Validate(); err != nil {
		return "", model.Rejected(err.Error())
	}
	return uc.dispatchRecovery(ctx, userID, serverID, command.TypeRecoveryCreate, req)
}

// DeleteRecoveryKey dispatches recovery.delete.
func (uc *UseCase) DeleteRecoveryKey(ctx context.Context, userID, serverID, id string) (string, error) {
	req := command.RecoveryDeleteRequest{ID: id}
	if err := req.Validate(); err != nil {
		return "", model.Rejected(err.Error())
	}
	return uc.dispatchRecovery(ctx, userID, serverID, command.TypeRecoveryDelete, req)
}

func (uc *UseCase) dispatchRecovery(ctx context.Context, userID, serverID string, typ command.Type, payload any) (string, error) {
	if err := uc.requireFeature(ctx, serverID, command.FeatureRecoveryKeys); err != nil {
		return "", err
	}
	return uc.dispatcher.Dispatch(ctx, port.DispatchInput{AgentID: serverID, UserID: userID, Type: typ, Payload: payload})
}
