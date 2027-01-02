package model

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type User struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	AvatarURL  string    `json:"avatar_url"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

var (
	ErrorUserNotFound = errors.New("user not found")
	// ErrTokenNotFound is returned when a token id does not exist for the user.
	ErrTokenNotFound = errors.New("token not found")
	// ErrInvalidCredentials is returned for a wrong email/password pair.
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrEmailTaken is returned when an account already answers to the
	// email: a password account's, or a linked sign-in provider's.
	ErrEmailTaken = errors.New("email already in use")
	// ErrNotBootstrap is returned when a bootstrap is attempted on a
	// non-empty instance (users already exist).
	ErrNotBootstrap = errors.New("users already exist")
	// ErrPasswordAlreadySet refuses adding a password to an account that
	// has one (change it instead).
	ErrPasswordAlreadySet = errors.New("the account already has a password")
	// ErrNotIdentityEmail refuses a password set for an address none of
	// the account's linked sign-in providers vouched for.
	ErrNotIdentityEmail = errors.New("use the email address of one of your linked sign-in accounts")
)

// MinPasswordLen is the minimum accepted password length (registration,
// change-password, admin resets keep their generated 16-char temps).
const MinPasswordLen = 4

// ValidEmail reports whether an account can be made with that address, trimmed and
// in lower case. A sign-in doesn't ask.
func ValidEmail(email string) bool {
	at := strings.IndexByte(email, '@')
	return at > 0 && at < len(email)-1 && len(email) <= 255 && !strings.Contains(email, " ") && TypableEmail(email)
}

// TypableEmail is all that is asked of an address that a provider vouched for. What
// no browser sends, such as an arrow key's bytes or what stands for a byte that is
// no text, would make an account that nobody can sign in to with a password.
func TypableEmail(email string) bool {
	return !strings.ContainsFunc(email, func(r rune) bool { return r == utf8.RuneError || unicode.IsControl(r) })
}

// Credentials is the non-secret slice of a user's local login (the hash
// never leaves the repository layer).
type Credentials struct {
	Email              string `json:"email"`
	MustChangePassword bool   `json:"must_change_password"`
}

// Member is an organization membership row joined with its user, as shown
// on the members page. Email is empty for users without local credentials.
type Member struct {
	User
	Email    string `json:"email"`
	Provider string `json:"provider"`
}

// UserToken is a personal access token as the token routes show it (an
// AccessToken of kind pat). The plaintext is never stored; Prefix (e.g.
// "wfp_9k3Ldx2p") identifies the token in lists.
type UserToken struct {
	ID         string     `json:"token_id"`
	UserID     string     `json:"-"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	ExpiresAt  *time.Time `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	CreatedAt  time.Time  `json:"created_at"`
}
