package model

import "time"

type NotificationType string

const (
	// NotificationOperationResult carries the result of a dispatched command,
	// correlated to its caller by Ref (= request_id).
	NotificationOperationResult NotificationType = "operation_result"
	// NotificationServerStatus is an unsolicited liveness transition for a
	// server (Ref is empty; Payload is ServerStatusPayload).
	NotificationServerStatus NotificationType = "server_status"
	// NotificationAppsStatus is an unsolicited container-status report for a
	// server's apps (Ref is empty; Payload is command.AppsStatusPayload).
	NotificationAppsStatus NotificationType = "apps_status"
	// NotificationAlert is an alert transition (fired/resolved) on one of
	// the org's servers or apps (Ref is empty; Payload is alert.Notice).
	NotificationAlert NotificationType = "alert"
	// NotificationVarsSynced reports that a server's agent stored a
	// shared-variables snapshot (Payload is VarsSyncedPayload).
	NotificationVarsSynced NotificationType = "vars.synced"
	// NotificationVarsSyncFailed reports that an agent refused a snapshot
	// (Payload is VarsSyncFailedPayload).
	NotificationVarsSyncFailed NotificationType = "vars.sync_failed"
	// NotificationVarsReloaded is one app's shared-variable reload outcome
	// (Payload is command.VarsReloadedPayload).
	NotificationVarsReloaded NotificationType = "vars.reloaded"
	// NotificationRollout is a rollout's progress or end, to the org,
	// whenever its counts or state change (Payload is RolloutView).
	NotificationRollout NotificationType = "rollout"
	// NotificationCommandRun tells the organization that a server's
	// command history changed: read it again (Payload is
	// CommandRunPayload).
	NotificationCommandRun NotificationType = "command_run"
	// NotificationAppList tells the organization that a server's stored app,
	// domain and storage lists changed: read the app list again (Payload is
	// AppListPayload).
	NotificationAppList NotificationType = "app_list"
	// NotificationServerSettings tells the organization that the API's
	// copy of a server's agent settings changed: read it again (Payload is
	// ServerSettingsPayload).
	NotificationServerSettings NotificationType = "server_settings"
	// NotificationInbox tells the organization that a member archived or
	// restored Inbox events: read the history again (Payload is
	// InboxPayload).
	NotificationInbox NotificationType = "inbox"
	// NotificationCloudflare tells the organization that its Cloudflare
	// connection or what is published through it changed: read it again
	// (Payload is CloudflarePayload).
	NotificationCloudflare NotificationType = "cloudflare"
)

// CloudflarePayload is the payload of a cloudflare notification: the server
// whose publications changed, or none after a change of the connection.
type CloudflarePayload struct {
	ServerID string `json:"server_id"`
}

// InboxPayload is the payload of an inbox notification: how many events
// were archived or restored.
type InboxPayload struct {
	Archived int `json:"archived"`
	Restored int `json:"restored"`
}

// ServerSettingsPayload is the payload of a server_settings notification.
type ServerSettingsPayload struct {
	ServerID string `json:"server_id"`
}

// CommandRunPayload is the payload of a command_run notification: the app
// whose run changed, or no app after a catch-up of the whole server.
type CommandRunPayload struct {
	ServerID string `json:"server_id"`
	AppID    string `json:"app_id"`
}

// AppListPayload is the payload of an app_list notification: the server
// whose lists to read again.
type AppListPayload struct {
	ServerID string `json:"server_id"`
}

// VarsSyncedPayload is the payload of a vars.synced notification:
// Undecryptable names the secrets the agent could not decrypt (their
// ciphertexts were dropped, so they now show as missing on this server).
type VarsSyncedPayload struct {
	ServerID      string   `json:"server_id"`
	Revision      int64    `json:"revision"`
	Undecryptable []string `json:"undecryptable"`
}

// VarsSyncFailedPayload is the payload of a vars.sync_failed notification.
type VarsSyncFailedPayload struct {
	ServerID string `json:"server_id"`
	Error    string `json:"error"`
}

// ServerStatusPayload is the payload of a server_status notification.
type ServerStatusPayload struct {
	ServerID string `json:"server_id"`
	Liveness string `json:"liveness"` // status.Liveness value: "online" | "unknown"
}

type NotificationStatus int

const (
	NotificationStatusError   NotificationStatus = 1
	NotificationStatusSuccess NotificationStatus = 0
)

type Notification struct {
	Type      NotificationType   `json:"type"`
	Ref       string             `json:"ref"`
	Status    NotificationStatus `json:"status,omitempty"`
	Payload   interface{}        `json:"payload,omitempty"`
	Error     string             `json:"error,omitempty"`
	Timestamp time.Time          `json:"timestamp"`
}
