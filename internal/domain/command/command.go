// Package command defines the transport-agnostic catalog of commands that the
// API ("brain") sends to agents and the typed payloads they carry.
//
// On the wire every command travels inside a single gRPC envelope
// (proto.RequestEnvelope / proto.ResponseEnvelope): the envelope's Type field
// holds one of the Type constants below and its Payload field holds the JSON
// encoding of the matching request/response struct. The codec package
// (internal/infra/transport/codec) marshals and unmarshals between these
// structs and the envelope, keyed on Type — so handlers on both ends work with
// typed Go values instead of raw bytes, while the wire stays a single envelope.
//
// This replaces v1's ~14 hand-rolled gRPC oneof message pairs
// (winterflow-agent server.proto) with one envelope plus a type switch.
package command

// Type identifies a command. Values are stable strings shared by the API and
// the agent; they MUST NOT change once a protocol version ships.
type Type string

const (
	// App lifecycle (implemented in the first vertical slice).
	TypeAppSave    Type = "app.save"    // create/persist a new app revision
	TypeAppGet     Type = "app.get"     // fetch an app's config + revisions
	TypeAppsList   Type = "apps.list"   // list deployed apps (info) — agent is source of truth
	TypeAppsStatus Type = "apps.status" // container status for all apps

	// App lifecycle (declared now, implemented in later iterations).
	TypeAppDelete  Type = "app.delete"
	TypeAppRename  Type = "app.rename"
	TypeAppControl Type = "app.control"
	TypeAppLogs    Type = "app.logs"

	// App history (git-backed).
	TypeAppRevisions Type = "app.revisions" // list an app's commit history
	TypeAppRollback  Type = "app.rollback"  // restore a revision as a new commit + redeploy

	// Docker registries.
	TypeRegistryList   Type = "registry.list"
	TypeRegistryCreate Type = "registry.create"
	TypeRegistryDelete Type = "registry.delete"

	// Docker networks.
	TypeNetworkList   Type = "network.list"
	TypeNetworkCreate Type = "network.create"
	TypeNetworkDelete Type = "network.delete"

	// Docker volumes.
	TypeVolumeList   Type = "volume.list"
	TypeVolumeCreate Type = "volume.create"
	TypeVolumeDelete Type = "volume.delete"

	// Domain registrations (ingress names + TLS mode).
	TypeDomainList   Type = "domain.list"
	TypeDomainCreate Type = "domain.create"
	TypeDomainDelete Type = "domain.delete"

	// Shared variables (org- and server-level).
	TypeVarsSync   Type = "vars.sync"   // store the server's full shared-variables snapshot
	TypeVarsReload Type = "vars.reload" // re-render and compose up the selected apps
	// The organization's alert rules, kept by a connected server.
	TypeAlertsSync Type = "alerts.sync" // store the rules and the server's overrides

	// Storages (local folders and S3-compatible buckets).
	TypeStorageList   Type = "storage.list"
	TypeStorageTest   Type = "storage.test"
	TypeStorageSave   Type = "storage.save"
	TypeStorageDelete Type = "storage.delete"
	// Backups of apps that are not on this server (deleted, or another
	// server's) found in a storage: listed and deleted on request.
	TypeStorageOrphans      Type = "storage.orphans"
	TypeStorageDeleteOrphan Type = "storage.delete-orphan"

	// Backups.
	TypeBackupUpdate      Type = "backup.update"       // replace an app's backups list (overrides)
	TypeBackupPoints      Type = "backup.points"       // list a backup's restore points
	TypeBackupRun         Type = "backup.run"          // run a backup now; answers when the run ends
	TypeBackupDeletePoint Type = "backup.delete-point" // delete one restore point
	TypeBackupRestore     Type = "backup.restore"      // restore a point in place; answers when the restore ends

	// Container images.
	TypeImageTags Type = "image.tags" // list available registry tags for an image

	// Host processes (Monitoring's Processes tab).
	TypeProcessList Type = "process.list" // read every process's CPU, memory and disk I/O

	// App commands: a process run inside an app's container.
	TypeAppExec  Type = "app.exec"  // start a run; answers its record at once
	TypeExecGet  Type = "exec.get"  // a run's record and output from an offset
	TypeExecStop Type = "exec.stop" // stop a run
	TypeExecList Type = "exec.list" // an app's kept runs, limits and live counts
	// Every app's kept runs in pages, with the live runs and the registry's
	// revision (the API's history catches up with it).
	TypeExecHistory Type = "exec.history"

	// Agent settings ({AGENT_DATA_DIR}/settings.json).
	TypeSettingsGet  Type = "settings.get"
	TypeSettingsSave Type = "settings.save"

	// Run or remove the server's Cloudflare tunnel connector.
	TypeTunnelSet Type = "tunnel.set"

	// Recovery keys of a server connected to Winterflow cloud.
	TypeRecoveryList   Type = "recovery.list"
	TypeRecoveryCreate Type = "recovery.create"
	TypeRecoveryDelete Type = "recovery.delete"

	// Agent self-management.
	TypeAgentUpdate Type = "agent.update"
)

// HubMove is the envelope type a draining hub sends down each agent stream:
// the agent asks the API which hub to connect to. The agent's transport
// handles it itself (never the dispatcher) and sends no reply; it is not a
// command the API dispatches.
const HubMove Type = "hub.move"

// Detached reports whether a command's answer waits for long work that runs
// elsewhere (backup.run and backup.restore wait for their run on the backup
// scheduler, a single-app vars.reload for its turn on the reload worker).
// Such a command is dispatched off the standalone bridge's single goroutine,
// so it never holds up other commands. The type decides, not the payload
// (the bridge has not decoded it): a bulk vars.reload answers at once either
// way.
func (t Type) Detached() bool {
	return t == TypeBackupRun || t == TypeBackupRestore || t == TypeVarsReload
}

// OffBridge reports whether the in-process bridge runs a command on a
// goroutine of its own: the detached ones, plus process.list, whose /proc
// reads can block on a hung process, app.exec (resolves the container and
// starts the process, bounded at 30 s), exec.stop (a helper container),
// exec.history (reads every app's records), history.list (reads the local
// database, which another reader or writer may have), settings.save (applies the
// settings, which can reload the ingress), tunnel.set (pulls an image and
// starts the connector) and the recovery commands (wait up to 5 s for the key
// file's lock, which the command line takes too). The gRPC agent runs every
// request on its own goroutine already.
func (t Type) OffBridge() bool {
	return t.Detached() || t == TypeProcessList || t == TypeAppExec || t == TypeExecStop || t == TypeExecHistory ||
		t == TypeHistoryList || t == TypeSettingsSave || t == TypeTunnelSet || t == TypeRecoveryList || t == TypeRecoveryCreate || t == TypeRecoveryDelete
}

// OutlivesStream reports whether the gRPC agent runs a command on its own
// lifetime rather than the stream it arrived on, replying on whichever
// stream is current when it is done: the detached ones, plus app.exec and
// exec.stop, which the registry bounds itself and which a hub drain or a
// stream recycle must not cut midway (a stop takes up to minutes),
// settings.save and tunnel.set, whose write and apply must not stop halfway,
// and app.delete, which would keep an app whose containers, and volumes, may be
// gone already.
// recovery.create and recovery.delete can't be cut, but their answer must not
// be lost: the user has to know whether the key they were shown works, and
// whether a deleted one is gone.
func (t Type) OutlivesStream() bool {
	return t.Detached() || t == TypeAppExec || t == TypeExecStop || t == TypeSettingsSave || t == TypeTunnelSet ||
		t == TypeAppDelete || t == TypeRecoveryCreate || t == TypeRecoveryDelete
}

// ContentTypeJSON is the envelope content type used for every command payload.
const ContentTypeJSON = "application/json"

// SchemaVersion is the semantic version of the payload schemas in this package.
const SchemaVersion = "1.0.0"
