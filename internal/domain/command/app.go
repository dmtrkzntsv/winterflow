package command

import (
	"fmt"
	"regexp"

	"winterflow/internal/domain/backup/recipe"
	"winterflow/internal/domain/compose/xwinterflow"
	"winterflow/internal/domain/model"
)

// ValidAppID reports whether id is safe to use as a single path element under
// the agent's apps-data dir. It is the one rule shared by the API handlers
// (reject early with 400) and the agent dispatcher (fail closed): a legit id
// is a generated UUID, so anything empty, "."/"..", or containing a path
// separator (or NUL) is refused rather than normalised.
func ValidAppID(id string) bool { return model.ValidAppID(id) }

// validateAppID is ValidAppID as an error, shared by the app-scoped requests'
// Validate methods (the agent dispatcher calls Validate on every decoded
// request before it reaches the orchestrator).
func validateAppID(id string) error { return model.ValidateAppID(id) }

// AppPayload is the on-the-wire form of an app to deploy. It mirrors v1's AppV1:
// a JSON config blob plus the variable and file contents the agent renders into
// the deployment. Contents are kept as bytes so binary files survive the trip.
type AppPayload struct {
	AppID     string        `json:"app_id"`
	Config    []byte        `json:"config"`    // JSON-encoded app config blob
	Variables []ContentItem `json:"variables"` // id -> content
	Files     []ContentItem `json:"files"`     // id -> content
	// Source, when set, makes this a git-sourced app: the agent clones the
	// repo into the app's source/ dir and pins the deployed SHA per save.
	Source *SourcePayload `json:"source,omitempty"`
}

// SourcePayload configures deployment from an upstream git repository.
type SourcePayload struct {
	RepoURL     string `json:"repo_url"`
	Branch      string `json:"branch"`
	ComposePath string `json:"compose_path,omitempty"` // compose file inside the repo
	AutoUpdate  bool   `json:"auto_update"`
	PollSeconds int    `json:"poll_seconds,omitempty"` // 0 = default (120)
	// Token is ECIES ciphertext for private repos, the "<encrypted>"
	// placeholder to keep the stored token, or empty for anonymous access.
	Token []byte `json:"token,omitempty"`
}

// ContentItem is a single variable or file carried in an app payload.
//
//   - Name is the authoritative key: the ${VAR} name for a variable, or the
//     filename (relative path) for a file.
//   - Encrypted marks a secret. When set, Content is an ECIES payload (base64)
//     that the agent decrypts with its private key before writing/substituting,
//     unless Content is the sentinel "<encrypted>", which means "keep the value
//     already stored for this item" (used when editing without re-entering a
//     secret).
type ContentItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Content   []byte `json:"content"`
	Encrypted bool   `json:"encrypted,omitempty"`
}

// ItemName is the item's key: its Name, or its ID when the name is empty.
func (c ContentItem) ItemName() string {
	if c.Name != "" {
		return c.Name
	}
	return c.ID
}

// EncryptedPlaceholder is the sentinel value meaning "preserve the existing
// stored secret" — the browser sends it instead of re-encrypting an unchanged
// secret on edit.
const EncryptedPlaceholder = model.EncryptedSecret

// --- app.save -----------------------------------------------------------------

type SaveAppRequest struct {
	App AppPayload `json:"app"`
	// Draft commits the changes without deploying them; the commit sits ahead
	// of the deployed mark until explicitly deployed.
	Draft bool `json:"draft,omitempty"`
	// Base is the GetAppResponse.Base this save was made from: the agent
	// refuses it (StaleAppText) once the app differs. Without one, from a
	// control plane that predates it, the save is not compared until the app
	// was first changed on the server itself.
	Base string `json:"base,omitempty"`
	// SaveID is this save's own random id (^[A-Za-z0-9-]{8,64}$). After are
	// the ids of the same editor's earlier saves since it read the app,
	// whatever became of them, at most MaxSaveAfter: a save with an old Base
	// is accepted when the app's last save is one of them and the app is as
	// that one left it (its deploy failed, or its answer was lost).
	SaveID string   `json:"save_id,omitempty"`
	After  []string `json:"after,omitempty"`
	// Unchecked is the control plane's own save: it is compared with nothing.
	Unchecked bool `json:"unchecked,omitempty"`
	// Create: the app must not exist yet, unless After has its last save.
	Create bool `json:"create,omitempty"`
}

// FeatureAppBase: app.get answers a base, and app.save and app.rename refuse
// one the app no longer has.
const FeatureAppBase = "app_base"

// StaleAppText is the whole text of the refusal of an edit whose base the app
// no longer has.
const StaleAppText = "This app was changed meanwhile. Reload and try again."

// MaxSaveAfter bounds the earlier saves a save names.
const MaxSaveAfter = 50

// saveIDRE is the shape of a caller-made save id (a UUID in practice).
var saveIDRE = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

var errSaveID = model.Rejected("The save id is not valid. Reload the page and try again.")

// Validate checks the app id, the shape of the save ids, that the config blob
// is a JSON object, and refuses user variables named like storage variables (WF_STORAGE_,
// WF_BACKUP_): those only come from storages.
func (r SaveAppRequest) Validate() error {
	if err := validateAppID(r.App.AppID); err != nil {
		return err
	}
	if r.SaveID != "" && !saveIDRE.MatchString(r.SaveID) {
		return errSaveID
	}
	if len(r.After) > MaxSaveAfter {
		return model.Rejected(fmt.Sprintf("A save can name at most %d earlier saves. Reload the page and try again.", MaxSaveAfter))
	}
	for _, id := range r.After {
		if !saveIDRE.MatchString(id) {
			return errSaveID
		}
	}
	if err := model.CheckConfigObject(r.App.Config); err != nil {
		return err
	}
	for _, v := range r.App.Variables {
		if err := model.ReservedVariableError(v.ItemName()); err != nil {
			return err
		}
	}
	return nil
}

type SaveAppResponse struct {
	AppID    string `json:"app_id"`
	Revision string `json:"revision"` // git commit hash of the save
	// Warnings are non-fatal ingress problems (config excluded, reload
	// failed): the save itself succeeded.
	Warnings []string `json:"warnings,omitempty"`
}

// --- app.get ------------------------------------------------------------------

type GetAppRequest struct {
	AppID string `json:"app_id"`
}

func (r GetAppRequest) Validate() error { return validateAppID(r.AppID) }

type GetAppResponse struct {
	App AppPayload `json:"app"`
	// Base identifies what an editor edits of the app: a save or rename made
	// from this answer carries it. Backup settings have BackupsBase. Empty
	// from an agent without FeatureAppBase.
	Base string `json:"base,omitempty"`
	// StorageVariables are the WF_STORAGE_ variables the app's compose files
	// reference: shown read-only in the Variables panel, never with values.
	StorageVariables []StorageVariable `json:"storage_variables,omitempty"`
	// Backups are the app's effective backups (recipe + overrides);
	// BackupsError says why they could not be read (an invalid recipe).
	Backups      []recipe.EffectiveBackup `json:"backups,omitempty"`
	BackupsError string                   `json:"backups_error,omitempty"`
	// BackupsBase identifies the stored backups list (the overrides): the
	// base an update-backups sent from this view carries.
	BackupsBase string `json:"backups_base,omitempty"`
	// BackupTargets are where a backup added in the UI can point (the
	// compose files' volumes and each service's mounts); nil when a compose
	// file can't be read.
	BackupTargets *recipe.Targets `json:"backup_targets,omitempty"`
	// RetentionDays is the server's backups.retention_days setting (0: no
	// ceiling).
	RetentionDays int `json:"retention_days,omitempty"`
	// DeclaredVariables are the variables the compose files declare under
	// x-winterflow (the editor's form), Expose their expose entries with
	// the host ports the agent allocated, XWinterflowWarnings what the block
	// gets away with (a literal volume name, an unused variable). Empty
	// when the compose files can't be read (BackupsError says why).
	DeclaredVariables   []xwinterflow.DeclaredVariable `json:"declared_variables,omitempty"`
	Expose              []ExposedPort                  `json:"expose,omitempty"`
	XWinterflowWarnings []string                       `json:"x_winterflow_warnings,omitempty"`
	// Commands are the commands the compose files declare under
	// x-winterflow, sorted by name.
	Commands []xwinterflow.DeclaredCommand `json:"commands"`
}

// ExposedPort is one x-winterflow expose entry with its host port.
type ExposedPort struct {
	ID        string `json:"id"` // <container>:<port>/<protocol>, the key of its pin
	Container string `json:"container"`
	Port      int    `json:"port"`
	Protocol  string `json:"protocol"` // http | tcp | udp
	// HostPort is 0 until a save allocates one.
	HostPort int `json:"host_port"`
	// Bind is 127.0.0.1 for http (reached through the ingress), 0.0.0.0
	// for tcp and udp (reached on the server's address).
	Bind   string `json:"bind"`
	Pinned bool   `json:"pinned"`
}

// --- app.revisions --------------------------------------------------------

// RevisionInfo is one commit of an app's git history.
type RevisionInfo struct {
	Hash      string `json:"hash"`
	Subject   string `json:"subject"`
	Timestamp int64  `json:"timestamp"` // unix seconds
}

type GetRevisionsRequest struct {
	AppID string `json:"app_id"`
}

func (r GetRevisionsRequest) Validate() error { return validateAppID(r.AppID) }

type GetRevisionsResponse struct {
	AppID     string         `json:"app_id"`
	Current   string         `json:"current"`  // HEAD hash
	Deployed  string         `json:"deployed"` // last successfully deployed hash ("" = unknown)
	Revisions []RevisionInfo `json:"revisions"`
}

// --- app.rollback ---------------------------------------------------------

type RollbackAppRequest struct {
	AppID string `json:"app_id"`
	Hash  string `json:"hash"`
}

func (r RollbackAppRequest) Validate() error { return validateAppID(r.AppID) }

type RollbackAppResponse struct {
	AppID    string `json:"app_id"`
	Revision string `json:"revision"` // the new HEAD created by the rollback
}

// --- apps.status --------------------------------------------------------------

// ContainerStatusCode mirrors v1's ContainerStatusCode enum.
type ContainerStatusCode int

const (
	ContainerStatusUnknown ContainerStatusCode = iota
	ContainerStatusActive
	ContainerStatusIdle
	ContainerStatusRestarting
	ContainerStatusProblematic
	ContainerStatusStopped
)

type ContainerStatus struct {
	ContainerID string `json:"container_id"`
	Name        string `json:"name"`
	// Service is the container's compose service (its
	// com.docker.compose.service label), which a container_name hides from
	// Name; empty from an agent that predates it.
	Service string `json:"service,omitempty"`
	// OneOff marks a container `docker compose run` started (the
	// com.docker.compose.oneoff label True): never a target of an app
	// command.
	OneOff     bool                `json:"one_off,omitempty"`
	StatusCode ContainerStatusCode `json:"status_code"`
	ExitCode   int32               `json:"exit_code"`
	Error      string              `json:"error,omitempty"`
}

type AppStatus struct {
	AppID      string              `json:"app_id"`
	StatusCode ContainerStatusCode `json:"status_code"`
	Containers []ContainerStatus   `json:"containers"`
	// StaleVars names the shared variables whose rendered values differ from
	// the agent's current snapshot; empty = fresh. A stale app needs a
	// vars.reload (or its next deploy) to pick the new values up.
	StaleVars []string `json:"stale_vars,omitempty"`
	// Backups is the health of each of the app's backups (none: omitted).
	// It never changes StatusCode.
	Backups []BackupHealth `json:"backups,omitempty"`
}

type GetAppsStatusRequest struct{}

type GetAppsStatusResponse struct {
	Apps []AppStatus `json:"apps"`
	// VarsRevision is the agent's shared-variables snapshot revision. Nil
	// from agents that predate shared variables: the API never drift-pushes
	// vars.sync to those.
	VarsRevision *int64 `json:"vars_revision,omitempty"`
	// RunsRev is the run registry's revision; with app commands off, an
	// epoch without runs. Nil from agents without command history.
	RunsRev *RunsRev `json:"runs_rev,omitempty"`
	// AlertsRevision is the revision of the alert rules a connected server
	// holds, 0 without any. Nil from every other agent: the API never sends
	// those alerts.sync.
	AlertsRevision *int64 `json:"alerts_revision,omitempty"`
	// IndexRev is the revision of the agent's lists. Nil from agents that
	// predate it.
	IndexRev *IndexRev `json:"index_rev,omitempty"`
}

// IndexRev is the revision of an agent's lists (apps, domains, storages):
// Epoch grows with every agent start, Seq counts the changes since.
type IndexRev struct {
	Epoch int64 `json:"epoch"`
	Seq   int64 `json:"seq"`
}

// Before reports whether a is older than b.
func (a IndexRev) Before(b IndexRev) bool {
	if a.Epoch != b.Epoch {
		return a.Epoch < b.Epoch
	}
	return a.Seq < b.Seq
}

// AppsStatusPayload is the payload of an apps_status SSE notification
// (model.NotificationAppsStatus): one server's latest container status,
// pushed to the org's members when it changes.
type AppsStatusPayload struct {
	ServerID string      `json:"server_id"`
	Apps     []AppStatus `json:"apps"`
}

// --- apps.list ----------------------------------------------------------------

// ListAppsRequest asks the agent for the apps it actually has deployed (its
// filesystem is the source of truth). The API reconciles its DB cache against
// the response (model.App is the catalog-level info record, distinct from
// AppPayload, which carries the deployable config/vars/files).
type ListAppsRequest struct {
	// Partial: the caller understands Unreadable. Without it a list with an
	// unreadable app is an error, since the caller would take it for deleted.
	Partial bool `json:"partial,omitempty"`
}

type ListAppsResponse struct {
	Apps []model.App `json:"apps"`
	// Unreadable are the ids of the apps that are there but whose
	// configuration can't be read.
	Unreadable []string `json:"unreadable,omitempty"`
	// IndexRev is the lists' revision from before this one was read.
	IndexRev *IndexRev `json:"index_rev,omitempty"`
}

// --- app.control --------------------------------------------------------------

// ControlAction identifies a lifecycle action for an app.
type ControlAction string

const (
	ControlStart   ControlAction = "start"
	ControlStop    ControlAction = "stop"
	ControlRestart ControlAction = "restart"
	ControlUpdate  ControlAction = "update"
)

type ControlAppRequest struct {
	AppID  string        `json:"app_id"`
	Action ControlAction `json:"action"`
}

func (r ControlAppRequest) Validate() error { return validateAppID(r.AppID) }

type ControlAppResponse struct {
	AppID  string        `json:"app_id"`
	Action ControlAction `json:"action"`
}

// --- app.delete ---------------------------------------------------------------

type DeleteAppRequest struct {
	AppID string `json:"app_id"`
	// DeleteVolumes also removes the app's compose-owned Docker volumes
	// (never external ones). False keeps them, as before.
	DeleteVolumes bool `json:"delete_volumes,omitempty"`
	// DeleteBackups also deletes the app's backups (every copy, in every
	// storage its backups use). False keeps them, marked as a deleted app's,
	// for the server's backups.retention_days.
	DeleteBackups bool `json:"delete_backups,omitempty"`
}

func (r DeleteAppRequest) Validate() error { return validateAppID(r.AppID) }

type DeleteAppResponse struct {
	AppID string `json:"app_id"`
	// Warnings lists cleanup steps that failed after the app was removed
	// (e.g. a volume still in use).
	Warnings []string `json:"warnings,omitempty"`
	// VolumesDeleted is true only when the agent honoured delete_volumes
	// (the volume sweep ran). An agent that predates the flag never sets it,
	// which lets the UI tell "volumes removed" from "request ignored".
	VolumesDeleted bool `json:"volumes_deleted,omitempty"`
	// BackupsDeleted is true only when the agent honoured delete_backups
	// (an agent that predates the flag keeps them).
	BackupsDeleted bool `json:"backups_deleted,omitempty"`
}

// --- app.rename ---------------------------------------------------------------

type RenameAppRequest struct {
	AppID string `json:"app_id"`
	Name  string `json:"name"`
	// Base is as in SaveAppRequest.
	Base string `json:"base,omitempty"`
}

func (r RenameAppRequest) Validate() error { return validateAppID(r.AppID) }

type RenameAppResponse struct {
	AppID string `json:"app_id"`
	Name  string `json:"name"`
	// Base is the app's base after the rename.
	Base string `json:"base,omitempty"`
}

// --- app.logs -----------------------------------------------------------------

// LogLevel mirrors v1's best-effort log level classification.
type LogLevel int8

const (
	LogLevelUnknown LogLevel = iota
	LogLevelTrace
	LogLevelDebug
	LogLevelInfo
	LogLevelWarn
	LogLevelError
	LogLevelFatal
)

type LogEntry struct {
	Timestamp   int64    `json:"timestamp"`
	Level       LogLevel `json:"level"`
	Message     string   `json:"message"`
	ContainerID string   `json:"container_id,omitempty"`
	Container   string   `json:"container,omitempty"`
}

type GetLogsRequest struct {
	AppID string `json:"app_id"`
	Since int64  `json:"since,omitempty"` // unix seconds; 0 = no lower bound
	Tail  int32  `json:"tail,omitempty"`  // 0 = all
	// Service, when set, is the one compose service whose logs are read
	// (`docker compose logs <service>`). An agent older than the field
	// ignores it and answers every service's lines without echoing it.
	Service string `json:"service,omitempty"`
}

// serviceNameRE is a compose service name (compose's own [a-zA-Z0-9._-]+),
// starting with a letter or digit so it can never read as a flag.
var serviceNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// ValidServiceName reports a compose service name's shape.
func ValidServiceName(name string) bool { return serviceNameRE.MatchString(name) }

func (r GetLogsRequest) Validate() error {
	if r.Service != "" && !ValidServiceName(r.Service) {
		return fmt.Errorf("invalid service name %q", r.Service)
	}
	return validateAppID(r.AppID)
}

type GetLogsResponse struct {
	AppID string     `json:"app_id"`
	Logs  []LogEntry `json:"logs"`
	// Service echoes the request's service when the agent read only that
	// service's logs ("" from an agent that predates the filter).
	Service string `json:"service,omitempty"`
}
