package command

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"winterflow/internal/domain/compose/xwinterflow"
)

// App commands: a process started inside one of an app's running
// containers as an asynchronous run. app.exec starts it and answers the run
// record at once; exec.get reads its output from an offset, exec.stop ends
// it, exec.list lists the app's kept runs.

// Features an agent reports when it serves these commands.
const (
	FeatureExec     = "exec"
	FeatureSettings = "settings"
	// FeatureExecEnv: env and secrets for a run, exec.run events and
	// exec.history.
	FeatureExecEnv = "exec_env"
)

// Argv bounds, for a raw request and again after its variables, or a
// declared command's parameters, are put in; a raw request's user and
// workdir bound, each.
const (
	MaxArgvItems        = xwinterflow.MaxArgvItems
	MaxArgvBytes        = xwinterflow.MaxArgvBytes
	MaxUserWorkdirBytes = xwinterflow.MaxUserWorkdirBytes
)

// RunStatus is a run's state.
type RunStatus string

const (
	RunStarting RunStatus = "starting" // recorded, process not started yet
	RunRunning  RunStatus = "running"
	RunExited   RunStatus = "exited"    // ended by itself; ExitCode set
	RunTimedOut RunStatus = "timed_out" // stopped at its timeout
	RunStopped  RunStatus = "stopped"   // stopped on request
	RunLost     RunStatus = "lost"      // the agent or the container went away under it
)

// Known reports one of the statuses above.
func (s RunStatus) Known() bool {
	switch s {
	case RunStarting, RunRunning, RunExited, RunTimedOut, RunStopped, RunLost:
		return true
	}
	return false
}

// Run is a run's record. ContainerID and ExecID are the agent's own
// bookkeeping, not meant for browsers.
type Run struct {
	RunID       string   `json:"run_id"`
	AppID       string   `json:"app_id"`
	Service     string   `json:"service"`
	Command     string   `json:"command"` // declared command name, or empty for a raw run
	ContainerID string   `json:"container_id,omitempty"`
	ExecID      string   `json:"exec_id,omitempty"`
	Argv        []string `json:"argv"`
	// ArgvTruncated marks an exec.list record whose argv was cut short
	// (exec.get carries the full argv).
	ArgvTruncated  bool       `json:"argv_truncated,omitempty"`
	User           string     `json:"user,omitempty"`
	Workdir        string     `json:"workdir,omitempty"`
	Status         RunStatus  `json:"status"`
	ExitCode       *int       `json:"exit_code"`
	StartedAt      time.Time  `json:"started_at"`
	EndedAt        *time.Time `json:"ended_at"`
	TimeoutSeconds int        `json:"timeout_seconds"` // the timeout that applied
	OutputBytes    int64      `json:"output_bytes"`    // total bytes the command wrote
	Truncated      bool       `json:"truncated"`       // oldest output dropped at the cap
	OutputLost     bool       `json:"output_lost"`     // the stream broke; later output is missing
	StartedBy      string     `json:"started_by"`
	Error          string     `json:"error,omitempty"`
	// Variables are a raw run's env or a declared run's resolved env,
	// secrets by name only.
	Variables []RunVariable `json:"variables,omitempty"`
	// StartedByUser names the signed-in person behind StartedBy.
	StartedByUser string `json:"started_by_user,omitempty"`
	// StartFailed marks a start the daemon refused: no process ran.
	StartFailed bool `json:"start_failed,omitempty"`
	// UsesSecret marks a run given any secret: Docker's errors are hidden
	// and Monitoring hides its container's command lines. The agent's own,
	// blanked by outward().
	UsesSecret bool `json:"uses_secret,omitempty"`
}

// ExecRunUnsure begins the text of an app.exec failure that does not mean
// nothing started: the run id is known to the agent but its record could
// not be read. A client keeps the run_id and looks again, as for no answer
// (every app.exec failure but this and ExecRunGone is a start that launched
// no process).
const ExecRunUnsure = "the run's record could not be read; the command may have started"

// ExecRunGone begins the text of an app.exec failure whose start call
// failed and whose exec Docker then no longer knew: the process may have
// run (its lost record is listed). The cause follows in parentheses. A
// client keeps the run_id and looks again, as for ExecRunUnsure.
const ExecRunGone = "Docker no longer knows this command; it may have started"

// ExecNoRun is the whole text of an exec.get or exec.stop failure for a run
// id the agent does not know.
const ExecNoRun = "no such run"

// runIDRE is a caller-made run id (a UUID in practice): safe as a file name.
var runIDRE = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// ValidRunID reports a run id's shape.
func ValidRunID(id string) bool { return runIDRE.MatchString(id) }

func validateRunID(id string) error {
	if !ValidRunID(id) {
		return fmt.Errorf("invalid run id %q", id)
	}
	return nil
}

// ValidateArgv checks an argv: not empty, at most MaxArgvItems items and
// MaxArgvBytes in total, no NUL byte.
func ValidateArgv(argv []string) error {
	if len(argv) == 0 {
		return errors.New("argv is empty")
	}
	if len(argv) > MaxArgvItems {
		return fmt.Errorf("argv has %d items, at most %d allowed", len(argv), MaxArgvItems)
	}
	total := 0
	for _, a := range argv {
		if strings.IndexByte(a, 0) >= 0 {
			return errors.New("argv contains a NUL byte")
		}
		total += len(a)
	}
	if total > MaxArgvBytes {
		return fmt.Errorf("argv is %d bytes, at most %d allowed", total, MaxArgvBytes)
	}
	return nil
}

// ExecRequest starts a run: either a declared command (Command + Params) or
// a raw one (Service + Argv). A known RunID answers the existing record.
type ExecRequest struct {
	AppID          string            `json:"app_id"`
	RunID          string            `json:"run_id"`
	Command        string            `json:"command,omitempty"`
	Params         map[string]string `json:"params,omitempty"`
	Service        string            `json:"service,omitempty"`
	Argv           []string          `json:"argv,omitempty"`
	User           string            `json:"user,omitempty"`
	Workdir        string            `json:"workdir,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"` // 0: the configured limit
	StartedBy      string            `json:"started_by"`
	Env            []ExecEnv         `json:"env,omitempty"`     // raw runs only
	Secrets        map[string]string `json:"secrets,omitempty"` // declared runs only: parameter -> ciphertext
	StartedByUser  string            `json:"started_by_user,omitempty"`
}

func (r ExecRequest) Validate() error {
	if err := validateAppID(r.AppID); err != nil {
		return err
	}
	if err := validateRunID(r.RunID); err != nil {
		return err
	}
	if r.TimeoutSeconds < 0 {
		return errors.New("timeout_seconds must not be negative")
	}
	if r.Command != "" {
		if r.Service != "" || len(r.Argv) > 0 {
			return errors.New("give either command or service and argv, not both")
		}
		if r.User != "" || r.Workdir != "" {
			return errors.New("a declared command runs as the user and in the folder it declares: give no user or workdir with it")
		}
		if len(r.Env) > 0 {
			return errEnvBesideCommand
		}
		return r.validateSecrets()
	}
	if r.Service == "" && len(r.Argv) == 0 {
		return errors.New("give either command or service and argv")
	}
	if len(r.Params) > 0 {
		return errors.New("params apply only to a declared command")
	}
	if len(r.Secrets) > 0 {
		return errors.New("secrets apply only to a declared command; give a raw command env")
	}
	if !ValidServiceName(r.Service) {
		return fmt.Errorf("invalid service name %q", r.Service)
	}
	if err := ValidateArgv(r.Argv); err != nil {
		return err
	}
	if err := xwinterflow.CheckUserWorkdir(r.User); err != nil {
		return fmt.Errorf("user %w", err)
	}
	if err := xwinterflow.CheckUserWorkdir(r.Workdir); err != nil {
		return fmt.Errorf("workdir %w", err)
	}
	return ValidateEnv(r.Env)
}

// ExecGetRequest reads a run's record and its output from Offset, at most
// MaxBytes (0: the agent's own cap).
type ExecGetRequest struct {
	AppID    string `json:"app_id"`
	RunID    string `json:"run_id"`
	Offset   int64  `json:"offset"`
	MaxBytes int    `json:"max_bytes"`
}

func (r ExecGetRequest) Validate() error {
	if err := validateAppID(r.AppID); err != nil {
		return err
	}
	if err := validateRunID(r.RunID); err != nil {
		return err
	}
	if r.Offset < 0 {
		return errors.New("offset must not be negative")
	}
	if r.MaxBytes < 0 {
		return errors.New("max_bytes must not be negative")
	}
	return nil
}

// ExecGetResponse is a run's record and an output chunk. NextOffset is where
// the next read starts; DroppedBytes counts output between the asked offset
// and the oldest output still kept.
type ExecGetResponse struct {
	Run          Run    `json:"run"`
	Output       string `json:"output"`
	NextOffset   int64  `json:"next_offset"`
	DroppedBytes int64  `json:"dropped_bytes"`
}

// ExecStopRequest stops a run; the answer is a Run.
type ExecStopRequest struct {
	AppID string `json:"app_id"`
	RunID string `json:"run_id"`
}

func (r ExecStopRequest) Validate() error {
	if err := validateAppID(r.AppID); err != nil {
		return err
	}
	return validateRunID(r.RunID)
}

// ExecListRequest lists an app's kept runs.
type ExecListRequest struct {
	AppID string `json:"app_id"`
}

func (r ExecListRequest) Validate() error { return validateAppID(r.AppID) }

// ExecListResponse is an app's kept runs, newest first, without output,
// with the current limits and the live-run counts.
type ExecListResponse struct {
	Runs          []Run        `json:"runs"`
	Limits        ExecSettings `json:"limits"`
	RunningApp    int          `json:"running_app"`
	RunningServer int          `json:"running_server"`
}

// ExecSettings is the settings file's exec section.
type ExecSettings struct {
	TimeoutSeconds int   `json:"timeout_seconds"`
	OutputBytes    int64 `json:"output_bytes"` // output kept per run
	PerApp         int   `json:"per_app"`      // live runs per app
	PerServer      int   `json:"per_server"`   // live runs on the server
}

// Exec settings bounds.
const (
	MaxExecTimeoutSeconds = 86400
	MinExecOutputBytes    = 64 << 10
	MaxExecOutputBytes    = 64 << 20
	MaxExecPerApp         = 50
	MaxExecPerServer      = 50
)

// DefaultExecSettings are the exec settings when the file has none.
func DefaultExecSettings() ExecSettings {
	return ExecSettings{TimeoutSeconds: 300, OutputBytes: 1 << 20, PerApp: 5, PerServer: 50}
}

func (s ExecSettings) Validate() error {
	if s.TimeoutSeconds < 1 || s.TimeoutSeconds > MaxExecTimeoutSeconds {
		return fmt.Errorf("timeout_seconds must be 1..%d", MaxExecTimeoutSeconds)
	}
	if s.OutputBytes < MinExecOutputBytes || s.OutputBytes > MaxExecOutputBytes {
		return fmt.Errorf("output_bytes must be %d..%d", MinExecOutputBytes, MaxExecOutputBytes)
	}
	if s.PerApp < 1 || s.PerApp > MaxExecPerApp {
		return fmt.Errorf("per_app must be 1..%d", MaxExecPerApp)
	}
	if s.PerServer < 1 || s.PerServer > MaxExecPerServer {
		return fmt.Errorf("per_server must be 1..%d", MaxExecPerServer)
	}
	return nil
}

// Settings is the agent's settings file, one section per feature.
type Settings struct {
	Exec ExecSettings `json:"exec"`
}

// SettingsGetRequest asks for every section, defaults filled in.
type SettingsGetRequest struct{}

// SettingsSaveRequest replaces the sections given; nil sections are kept.
type SettingsSaveRequest struct {
	Exec *ExecSettings `json:"exec,omitempty"`
}

// SettingsResponse answers settings.get and settings.save. Warning is set
// when the file could not be read and defaults were answered.
type SettingsResponse struct {
	Settings Settings `json:"settings"`
	Warning  string   `json:"warning,omitempty"`
}
