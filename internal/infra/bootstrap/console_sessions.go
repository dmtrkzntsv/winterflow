package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/authn"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/pkg/logger"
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
	log    *logger.Logger
	logged throttle
}

// throttle says when a text may be logged again.
type throttle struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// due reports whether text was not due within the last minute.
func (t *throttle) due(text string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	maps.DeleteFunc(t.last, func(_ string, at time.Time) bool { return now.Sub(at) >= time.Minute })
	if _, ok := t.last[text]; ok {
		return false
	}
	if t.last == nil {
		t.last = map[string]time.Time{}
	}
	t.last[text] = now
	return true
}

// SignIn opens a session with the key whose hash this is, and answers its token
// and how many keys still open the server. The error is
// recoverykeys.ErrNoKey only when there is no such key.
func (s *KeySessions) SignIn(ctx context.Context, hash, userAgent string) (raw string, left int, err error) {
	left, err = s.keys.Use(ctx, hash, func(k recoverykeys.Key) error {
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
		return model.Principal{}, s.unavailable(ctx, err)
	}
	if p.Kind != model.TokenSession || p.Name == "" {
		return model.Principal{}, model.ErrUnauthorized
	}
	there, err := s.keys.Exists(p.Name)
	if err != nil {
		return model.Principal{}, s.unavailable(ctx, err)
	}
	if !there {
		return model.Principal{}, model.ErrUnauthorized
	}
	return p, nil
}

// unavailable is model.ErrAuthUnavailable because of err, which the answer leaves
// out and the log therefore tells: every page asks, so not each time.
func (s *KeySessions) unavailable(ctx context.Context, err error) error {
	gone := errors.Is(ctx.Err(), context.Canceled) // a browser that left is no fault
	if !gone && s.logged.due(err.Error(), time.Now()) {
		s.log.Error("a session can't be checked", "error", err)
	}
	return fmt.Errorf("%w: %w", model.ErrAuthUnavailable, err)
}

// Forget takes the used keys off the list whose sessions have all ended.
func (s *KeySessions) Forget(ctx context.Context) error {
	return s.keys.Forget(func() (map[string]bool, error) {
		ctx, cancel := context.WithTimeout(ctx, keySessionTimeout)
		defer cancel()
		return s.tokens.LiveSessionNames(ctx, s.userID)
	})
}
