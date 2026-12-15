package model

import "time"

// SecretRequestStatus is where a secret request stands.
type SecretRequestStatus string

const (
	// SecretPending waits for the user to submit the values.
	SecretPending SecretRequestStatus = "pending"
	// SecretSubmitted holds the submitted ciphertexts until a save uses them.
	SecretSubmitted SecretRequestStatus = "submitted"
	// SecretClaimed: a save holds the request (until ClaimedUntil) while it
	// checks and dispatches; no other save may use it meanwhile. A claim
	// past its deadline reads as submitted.
	SecretClaimed SecretRequestStatus = "claimed"
	// SecretDispatched: the claim's save is being sent with the
	// ciphertexts. No claim takes it again, even past ClaimedUntil: it ends
	// used (or, only when the send failed, its holder releases it), and it
	// reads used.
	SecretDispatched SecretRequestStatus = "dispatched"
	// SecretUsed: a save was dispatched with the ciphertexts (now deleted).
	SecretUsed SecretRequestStatus = "used"
	// SecretExpired: never submitted, or submitted and never used, in time.
	SecretExpired SecretRequestStatus = "expired"
)

// SecretPurpose is what a secret request's values are for.
type SecretPurpose string

const (
	// SecretForSave: the values go into an app's save (save_app); the
	// default, and every request made before purposes.
	SecretForSave SecretPurpose = "save"
	// SecretForRun: the values go into one run of an app's command.
	SecretForRun SecretPurpose = "run"
)

// SecretRequest is a secret link: an agent's request for an app's secret
// values, filled in by a member of OrgID in the browser, which encrypts each
// value to ServerID's key. Only the ciphertexts are ever stored.
type SecretRequest struct {
	ID        string
	OrgID     string
	ServerID  string
	AppID     string // "" when the request is for a new app
	CreatedBy string
	Names     []string
	Notes     map[string]string
	Message   string
	// Purpose is what the values are for ("" is stored as save).
	Purpose SecretPurpose
	Status  SecretRequestStatus
	// Ciphertexts are the submitted values by name (submitted only).
	Ciphertexts map[string]string
	CreatedAt   time.Time
	// ExpiresAt is the current deadline: of the submission while pending,
	// of the ciphertexts' use while submitted.
	ExpiresAt   time.Time
	SubmittedAt *time.Time
	UsedAt      *time.Time
	EndedAt     *time.Time
	// ClaimedUntil is a claimed (or dispatched) request's claim deadline.
	ClaimedUntil *time.Time
}

// StatusAt is the request's status at now: a pending or submitted request
// past its deadline reads expired before the sweep marks it.
// A claim past its deadline reads submitted (its save went away); a
// dispatched request reads used.
func (r SecretRequest) StatusAt(now time.Time) SecretRequestStatus {
	status := r.Status
	if status == SecretDispatched {
		return SecretUsed
	}
	if status == SecretClaimed && (r.ClaimedUntil == nil || !now.Before(*r.ClaimedUntil)) {
		status = SecretSubmitted
	}
	if (status == SecretPending || status == SecretSubmitted) && !now.Before(r.ExpiresAt) {
		return SecretExpired
	}
	return status
}
