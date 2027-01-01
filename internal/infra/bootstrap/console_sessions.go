package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/authn"
	"winterflow/internal/infra/recoverykeys"
)

// keySessionTimeout bounds what is done in the database under the key file's
// lock, for which others wait 5 s.
const keySessionTimeout = 2 * time.Second

// ErrKeySpent is a sign-in that failed after its key was marked used.
var ErrKeySpent = errors.New("The sign-in failed after the recovery key was used up. Sign in with another one, or make a new one on the server: sudo winterflow recovery-key")

// KeySessions are the sessions of a connected server's local UI. Each comes
// from a recovery key and lives only as long as that key is in the file, so
// both the file and the database are asked on every request.
//
// The lock order is the key file, then the database: nothing here asks for the
// keys inside a transaction.
type KeySessions struct {
	tokens *authn.UseCase
	keys   *recoverykeys.Store
	userID string
}

// SignIn opens a session with the key whose hash this is, and answers its token
// and how many keys still open the server. The error is
// recoverykeys.ErrNoKey only when there is no such key.
func (s *KeySessions) SignIn(ctx context.Context, hash, userAgent string) (raw string, left int, err error) {
	left, err = s.keys.Use(hash, func(k recoverykeys.Key) error {
		ctx, cancel := context.WithTimeout(ctx, keySessionTimeout)
		defer cancel()
		var err error
		raw, err = s.tokens.IssueNamedSession(ctx, s.userID, k.Gen, userAgent)
		if err != nil && k.UsedAt != nil {
			return fmt.Errorf("%w: %w", ErrKeySpent, err)
		}
		return err
	})
	if err != nil {
		return "", 0, err
	}
	return raw, left, nil
}

// Authenticate resolves a session's token while its key is there. It is
// model.ErrUnauthorized for anything else, and model.ErrAuthUnavailable when
// that can't be told.
func (s *KeySessions) Authenticate(ctx context.Context, raw string) (model.Principal, error) {
	p, err := s.tokens.Authenticate(ctx, raw)
	if errors.Is(err, model.ErrUnauthorized) {
		return model.Principal{}, err
	}
	if err != nil {
		return model.Principal{}, fmt.Errorf("%w: %w", model.ErrAuthUnavailable, err)
	}
	if p.Kind != model.TokenSession || p.Name == "" {
		return model.Principal{}, model.ErrUnauthorized
	}
	there, err := s.keys.Exists(p.Name)
	if err != nil {
		return model.Principal{}, fmt.Errorf("%w: %w", model.ErrAuthUnavailable, err)
	}
	if !there {
		return model.Principal{}, model.ErrUnauthorized
	}
	return p, nil
}

// Forget takes the used keys off the list whose sessions have all ended.
func (s *KeySessions) Forget(ctx context.Context) error {
	return s.keys.Forget(func() (map[string]bool, error) {
		ctx, cancel := context.WithTimeout(ctx, keySessionTimeout)
		defer cancel()
		return s.tokens.LiveSessionNames(ctx, s.userID)
	})
}
