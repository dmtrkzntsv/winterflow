package command

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"winterflow/internal/domain/compose/xwinterflow"
	"winterflow/pkg/crypto"
)

// Variables and secrets for a run, and the command history the API keeps.

// Env bounds: entries, and names plus decrypted values in all; a request's
// env (secrets as ciphertexts) and a declared run's secrets are at most
// MaxEnvWireBytes on the wire.
const (
	MaxEnvEntries   = xwinterflow.MaxEnvEntries
	MaxEnvBytes     = xwinterflow.MaxEnvBytes
	MaxEnvWireBytes = 256 << 10
)

// ExecEnv is one variable of a raw run. A secret's Value is the browser's
// ECIES ciphertext for the server.
type ExecEnv struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Secret bool   `json:"secret"`
}

// RunVariable is a variable as a run's record keeps it: a secret by name
// only.
type RunVariable struct {
	Name   string `json:"name"`
	Value  string `json:"value,omitempty"`
	Secret bool   `json:"secret"`
}

// envPlaceholderRE is a {NAME} in a raw run's argv.
var envPlaceholderRE = regexp.MustCompile(`\{([A-Z][A-Z0-9_]*)\}`)

// ValidateEnv checks a raw run's env as it travels: names, count, no NUL,
// a secret in the ciphertext format, MaxEnvWireBytes in all. No error
// quotes a value.
func ValidateEnv(env []ExecEnv) error {
	if len(env) > MaxEnvEntries {
		return fmt.Errorf("env has %d entries, at most %d allowed", len(env), MaxEnvEntries)
	}
	seen := make(map[string]bool, len(env))
	total := 0
	for _, e := range env {
		if err := xwinterflow.CheckEnvName(e.Name); err != nil {
			return fmt.Errorf("env: %w", err)
		}
		if seen[e.Name] {
			return fmt.Errorf("env: %s is given twice", e.Name)
		}
		seen[e.Name] = true
		if strings.IndexByte(e.Value, 0) >= 0 {
			return fmt.Errorf("env: %s holds a NUL byte", e.Name)
		}
		if e.Secret && crypto.CheckCiphertext(e.Value) != nil {
			return fmt.Errorf("env: secret %s is not encrypted for the server", e.Name)
		}
		total += len(e.Name) + len(e.Value)
	}
	if total > MaxEnvWireBytes {
		return fmt.Errorf("env is %d bytes, at most %d allowed", total, MaxEnvWireBytes)
	}
	return nil
}

// ValidatePlainEnv checks env once its secrets are decrypted: names and
// values at most MaxEnvBytes in all, no NUL.
func ValidatePlainEnv(env []ExecEnv) error {
	total := 0
	for _, e := range env {
		if strings.IndexByte(e.Value, 0) >= 0 {
			return fmt.Errorf("env: %s holds a NUL byte", e.Name)
		}
		total += len(e.Name) + len(e.Value)
	}
	if total > MaxEnvBytes {
		return fmt.Errorf("env is %d bytes, at most %d allowed", total, MaxEnvBytes)
	}
	return nil
}

// ExpandArgv replaces {NAME} by the value of the entry of that name, once:
// a value is never split or expanded again, and a {NAME} with no entry
// stays as typed. usesSecret reports that a secret entry was replaced into
// an argument. The argv limits hold for the input and the result.
func ExpandArgv(argv []string, env []ExecEnv) (out []string, usesSecret bool, err error) {
	out, usesSecret, _, err = expandArgv(argv, env, MaxArgvBytes)
	return out, usesSecret, err
}

// expandArgv is ExpandArgv with the byte limit given; n counts the
// replacements made.
func expandArgv(argv []string, env []ExecEnv, maxBytes int) (out []string, usesSecret bool, n int, err error) {
	if err := ValidateArgv(argv); err != nil {
		return nil, false, 0, err
	}
	out, n, ok := xwinterflow.ReplacePlaceholders(argv, envPlaceholderRE, func(name string) (string, bool) {
		i := slices.IndexFunc(env, func(e ExecEnv) bool { return e.Name == name })
		if i < 0 {
			return "", false
		}
		usesSecret = usesSecret || env[i].Secret
		return env[i].Value, true
	}, maxBytes)
	if !ok {
		return nil, false, n, fmt.Errorf("argv is over %d bytes with the variables put in", maxBytes)
	}
	if err := ValidateArgv(out); err != nil {
		return nil, false, n, err
	}
	return out, usesSecret, n, nil
}

// UsesEnv reports a request with variables or secrets, which needs an
// agent with FeatureExecEnv.
func (r ExecRequest) UsesEnv() bool { return len(r.Env) > 0 || len(r.Secrets) > 0 }

// validateSecrets checks a declared run's secrets: each a ciphertext, none
// also given plain, MaxEnvWireBytes in all.
func (r ExecRequest) validateSecrets() error {
	total := 0
	for _, name := range slices.Sorted(maps.Keys(r.Secrets)) {
		if _, ok := r.Params[name]; ok {
			return fmt.Errorf("%s is given both as a parameter and as a secret", name)
		}
		if crypto.CheckCiphertext(r.Secrets[name]) != nil {
			return fmt.Errorf("secret %s is not encrypted for the server", name)
		}
		total += len(name) + len(r.Secrets[name])
	}
	if total > MaxEnvWireBytes {
		return fmt.Errorf("secrets are %d bytes, at most %d allowed", total, MaxEnvWireBytes)
	}
	return nil
}

var errEnvBesideCommand = errors.New("a declared command takes values only through its parameters: give no env with it")

// RunsRev is the agent's run registry revision: Epoch is new at every agent
// start, Seq counts the registry's changes since.
type RunsRev struct {
	Epoch string `json:"epoch"`
	Seq   int64  `json:"seq"`
}

// RunKey names one execution: a run id can come back once the agent no
// longer keeps the first, so the start time is part of it.
type RunKey struct {
	AppID     string    `json:"app_id"`
	RunID     string    `json:"run_id"`
	StartedAt time.Time `json:"started_at"`
}

// ExecRunEvent is the exec.run agent event: a run's record when the daemon
// accepted it and when it ended, with the registry's revision.
type ExecRunEvent struct {
	Run Run     `json:"run"`
	Rev RunsRev `json:"rev"`
}

// ExecHistoryRequest asks for a page of every app's kept runs.
type ExecHistoryRequest struct {
	Cursor string `json:"cursor,omitempty"`
}

// ExecHistoryResponse is a page of kept runs. The first page also carries
// the registry's live runs and its revision, read together.
type ExecHistoryResponse struct {
	Runs       []Run    `json:"runs"`
	Live       []RunKey `json:"live"`
	Rev        RunsRev  `json:"rev"`
	NextCursor string   `json:"next_cursor,omitempty"`
}
