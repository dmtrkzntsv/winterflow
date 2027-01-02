package agent

import (
	"context"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/codec"
	"winterflow/internal/infra/transport/grpc/proto"
)

// localCommands says which commands the local UI of a connected server may send
// (true), and which are the cloud's: it alone has the shared variables, the
// Cloudflare connection and the apps of every server, and the program is updated
// from there. A type that is not listed is refused too.
var localCommands = map[command.Type]bool{
	command.TypeAppSave:      true,
	command.TypeAppGet:       true,
	command.TypeAppsList:     true,
	command.TypeAppsStatus:   true,
	command.TypeAppDelete:    true,
	command.TypeAppRename:    true,
	command.TypeAppControl:   true,
	command.TypeAppLogs:      true,
	command.TypeAppRevisions: true,
	command.TypeAppRollback:  true,

	command.TypeRegistryList:   true,
	command.TypeRegistryCreate: true,
	command.TypeRegistryDelete: true,
	command.TypeNetworkList:    true,
	command.TypeNetworkCreate:  true,
	command.TypeNetworkDelete:  true,
	command.TypeVolumeList:     true,
	command.TypeVolumeCreate:   true,
	command.TypeVolumeDelete:   true,
	command.TypeDomainList:     true,
	command.TypeDomainCreate:   true,
	command.TypeDomainDelete:   true,

	command.TypeStorageList:       true,
	command.TypeStorageTest:       true,
	command.TypeStorageSave:       true,
	command.TypeStorageDelete:     true,
	command.TypeBackupUpdate:      true,
	command.TypeBackupPoints:      true,
	command.TypeBackupRun:         true,
	command.TypeBackupDeletePoint: true,
	command.TypeBackupRestore:     true,

	command.TypeImageTags:   true,
	command.TypeProcessList: true,
	command.TypeAppExec:     true,
	command.TypeExecGet:     true,
	command.TypeExecStop:    true,
	command.TypeExecList:    true,
	command.TypeExecHistory: true,

	command.TypeSettingsGet:    true,
	command.TypeSettingsSave:   true,
	command.TypeRecoveryList:   true,
	command.TypeRecoveryCreate: true,
	command.TypeRecoveryDelete: true,

	// Backups of apps that are not on this server: the cloud knows whether one
	// is another server's, or only hidden while its disk is missing.
	command.TypeStorageOrphans:      false,
	command.TypeStorageDeleteOrphan: false,
	// The cloud raises its revision past the agent's and sends its own set, so
	// one from here would erase the cloud's variables.
	command.TypeVarsSync:    false,
	command.TypeAlertsSync:  false, // alike: the rules are the organization's
	command.TypeVarsReload:  false,
	command.TypeTunnelSet:   false,
	command.TypeAgentUpdate: false,
	// It is for the cloud's own database: the local UI reads this one.
	command.TypeHistoryList: false,
}

// NewLocalRunner gives next the commands of a connected server's local UI, with
// their context marked (command.IsLocalOrigin), and refuses those that the
// cloud alone may send, whatever the local API let through.
func NewLocalRunner(next CommandRunner) CommandRunner { return localRunner{next} }

type localRunner struct{ next CommandRunner }

func (l localRunner) Dispatch(ctx context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	typ := command.Type(req.GetType())
	allowed, known := localCommands[typ]
	if allowed {
		return l.next.Dispatch(command.WithLocalOrigin(ctx), req)
	}
	detail := "This is managed in Winterflow cloud."
	if !known {
		detail = "The local UI can't send this command."
	}
	resp, _ := codec.EncodeResponse(req.GetBase().GetAgentId(), req.GetRequestId(), typ,
		proto.ResponseCode_RESPONSE_CODE_SERVER_ERROR, detail, nil)
	return resp
}
