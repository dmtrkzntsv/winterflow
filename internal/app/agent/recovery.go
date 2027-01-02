package agent

import (
	"context"
	"errors"
	"sync/atomic"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/recoverykeys"
)

// errNoRecovery answers the recovery commands on a dispatcher without a
// recovery service.
var errNoRecovery = errors.New("Only a server connected to Winterflow cloud has recovery keys.")

// errConnectedAgain: a key made now would open the server for the earlier
// connection's people once the service restarts.
var errConnectedAgain = errors.New("This server was connected to Winterflow cloud again. Restart the Winterflow service before you make a recovery key.")

// RecoveryService serves the recovery keys of a connected server. Its store
// shares the key file with the command line.
type RecoveryService struct {
	keys    *recoverykeys.Store
	console atomic.Pointer[func() command.ConsoleInfo]
	current func() bool
}

func NewRecoveryService(keys *recoverykeys.Store) *RecoveryService {
	return &RecoveryService{keys: keys}
}

// SetConsole gives what says where the local UI is, asked at each
// recovery.list. Until then the UI reads as off. It may be called while
// commands are served.
func (s *RecoveryService) SetConsole(info func() command.ConsoleInfo) { s.console.Store(&info) }

// SetCurrent gives what says whether the server still has the connection that
// the agent started with. Call it before commands are served.
func (s *RecoveryService) SetCurrent(current func() bool) { s.current = current }

func (s *RecoveryService) list() (command.RecoveryListResponse, error) {
	if s == nil {
		return command.RecoveryListResponse{}, errNoRecovery
	}
	keys, err := s.keys.List()
	if err != nil {
		return command.RecoveryListResponse{}, err
	}
	out := command.RecoveryListResponse{Keys: make([]command.RecoveryKey, len(keys))}
	for i, k := range keys {
		out.Keys[i] = RecoveryKeyInfo(k)
	}
	if info := s.console.Load(); info != nil {
		out.Console = (*info)()
	}
	if out.Console.URLs == nil {
		out.Console.URLs = []string{}
	}
	return out, nil
}

// RecoveryKeyInfo is what people may see of a stored key.
func RecoveryKeyInfo(k recoverykeys.Key) command.RecoveryKey {
	out := command.RecoveryKey{ID: k.ID, Label: k.Label, MadeBy: k.MadeBy, MadeByID: k.MadeByID, CreatedAt: k.CreatedAt,
		UsedAt: k.UsedAt, StillOpens: k.UsedAt == nil}
	if out.UsedAt == nil {
		out.UsedAt = k.HeldAt
	}
	return out
}

// create adds a key. Whose it is, the cloud says for its own users; for the
// local UI, which knows none of them, the key its session came from does.
func (s *RecoveryService) create(ctx context.Context, in command.RecoveryCreateRequest) (command.RecoveryCreateResponse, error) {
	if s == nil {
		return command.RecoveryCreateResponse{}, errNoRecovery
	}
	if s.current != nil && !s.current() {
		return command.RecoveryCreateResponse{}, errConnectedAgain
	}
	in = in.Normalized()
	key := recoverykeys.Key{ID: in.ID, Label: in.Label, Hash: in.Hash, MadeBy: in.MadeBy, MadeByID: in.MadeByID}
	var err error
	if command.IsLocalOrigin(ctx) {
		err = s.keys.CreateSignedIn(key, in.SessionKey)
	} else {
		err = s.keys.Create(key)
	}
	return command.RecoveryCreateResponse{ID: in.ID}, err
}

func (s *RecoveryService) delete(in command.RecoveryDeleteRequest) (command.RecoveryDeleteResponse, error) {
	if s == nil {
		return command.RecoveryDeleteResponse{}, errNoRecovery
	}
	return command.RecoveryDeleteResponse{ID: in.ID}, s.keys.Delete(in.ID)
}
