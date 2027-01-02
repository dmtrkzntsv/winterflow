package command

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Recovery keys: one-time keys people sign in with at the local UI of a server
// connected to Winterflow cloud, for when the cloud can't be reached. The agent
// owns them. Neither a key nor its hash is in any answer.

// FeatureRecoveryKeys marks a connected server that serves these commands.
const FeatureRecoveryKeys = "recovery_keys"

const (
	// MaxRecoveryLabelBytes bounds a key's label.
	MaxRecoveryLabelBytes = 100
	// maxMadeByBytes fits the longest email address, and any user id.
	maxMadeByBytes = 320
)

// recoveryHashRE is a SHA-256 in lower-case hex.
var recoveryHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

var errRecoveryID = errors.New("A recovery key's id must be 8 to 64 letters, digits and dashes.")

// RecoveryKey is one key of a server, without its hash.
type RecoveryKey struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	MadeBy string `json:"made_by" description:"The email of the user who made it (the user id when the account has none), or cli for one made on the server."`
	// MadeByID is whose key it is: an email may be shared or never verified.
	MadeByID  string    `json:"made_by_id" description:"The id of the user who made it; empty for one made on the server. A key made in the local UI has the maker of the key that was signed in with."`
	CreatedAt time.Time `json:"created_at"`
	// UsedAt is when the key was last signed in with, nil when never.
	UsedAt *time.Time `json:"used_at" description:"When somebody last signed in with it; null when nobody did."`
	// StillOpens is false once the key was used up. The server's last key
	// stays true after its use, until another key is made.
	StillOpens bool `json:"still_opens" description:"Whether it still opens the server. A used key does not, except the server's last one (used_at set and still_opens true), which works until another key is made."`
}

// ConsoleInfo is how to reach the server's local UI.
type ConsoleInfo struct {
	Enabled bool     `json:"enabled" description:"Whether the local UI runs."`
	URLs    []string `json:"urls" nullable:"false"`
	// Fingerprint is the SHA-256 of the local UI's certificate, "" for none.
	Fingerprint string `json:"fingerprint"`
	// Command makes a key on the server, as it can be typed there.
	Command string `json:"command" description:"The command that makes a recovery key on the server, as it can be typed there; empty from an agent that does not say."`
}

type RecoveryListRequest struct{}

type RecoveryListResponse struct {
	Keys    []RecoveryKey `json:"keys" nullable:"false"`
	Console ConsoleInfo   `json:"console"`
}

// RecoveryCreateRequest adds a key its maker generated. The same id and hash
// again is the same request, sent again.
type RecoveryCreateRequest struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Hash  string `json:"hash"` // never logged, never in an error
	// MadeBy is what people see of the maker, MadeByID the user's id, "" for a
	// key made with the command. Both, and SessionKey, are set by the API or
	// the command line, never by the client.
	MadeBy   string `json:"made_by"`
	MadeByID string `json:"made_by_id"`
	// SessionKey names the recovery key that the local UI's session was opened
	// with (its Gen). The agent takes the maker from that key, and only for a
	// command of the local UI.
	SessionKey string `json:"session_key,omitempty"`
}

type RecoveryCreateResponse struct {
	ID string `json:"id"`
}

type RecoveryDeleteRequest struct {
	ID string `json:"id"`
}

type RecoveryDeleteResponse struct {
	ID string `json:"id"`
}

// Normalized is the request with the spaces around its label removed.
func (r RecoveryCreateRequest) Normalized() RecoveryCreateRequest {
	r.Label = strings.TrimSpace(r.Label)
	return r
}

// Validate checks the request, its label as Normalized makes it.
func (r RecoveryCreateRequest) Validate() error {
	r = r.Normalized()
	switch {
	case !ValidRunID(r.ID):
		return errRecoveryID
	case len(r.Label) > MaxRecoveryLabelBytes:
		return fmt.Errorf("A recovery key's label can have at most %d bytes.", MaxRecoveryLabelBytes)
	case !oneLine(r.Label):
		return errors.New("A recovery key's label must be one line of text.")
	case !recoveryHashRE.MatchString(r.Hash):
		return errors.New("The hash must be the SHA-256 of the recovery key, as 64 lower-case hex characters.")
	case r.MadeBy == "" || len(r.MadeBy) > maxMadeByBytes || !oneLine(r.MadeBy):
		return errors.New("The name of who makes the recovery key is missing or not valid.")
	case len(r.MadeByID) > maxMadeByBytes || !oneLine(r.MadeByID):
		return errors.New("The user id of who makes the recovery key is not valid.")
	}
	return nil
}

func (r RecoveryDeleteRequest) Validate() error {
	if !ValidRunID(r.ID) {
		return errRecoveryID
	}
	return nil
}

// oneLine reports whether s has no line break or other control character,
// which a terminal would act on.
func oneLine(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' })
}
