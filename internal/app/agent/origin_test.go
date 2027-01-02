package agent

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strconv"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/transport/grpc/proto"
)

// commandTypes are the constants of type command.Type in the source, so that
// none can be forgotten.
func commandTypes(t *testing.T) map[command.Type]bool {
	t.Helper()
	pkgs, err := parser.ParseDir(token.NewFileSet(), "../../domain/command", func(f fs.FileInfo) bool {
		return !strings.HasSuffix(f.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	types := map[command.Type]bool{}
	for _, file := range pkgs["command"].Files {
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if id, ok := spec.Type.(*ast.Ident); !ok || id.Name != "Type" {
				return true
			}
			for _, v := range spec.Values {
				s, err := strconv.Unquote(v.(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				types[command.Type(s)] = true
			}
			return true
		})
	}
	if len(types) < 40 {
		t.Fatalf("only %d command types found", len(types))
	}
	return types
}

// originRunner keeps what reached the agent.
type originRunner struct {
	calls int
	local bool
}

func (r *originRunner) Dispatch(ctx context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	r.calls++
	r.local = command.IsLocalOrigin(ctx)
	return &proto.ResponseEnvelope{RequestId: req.RequestId, Type: req.Type, Base: &proto.BaseResponse{}}
}

// Every command type is decided here, once: may the local UI of a connected
// server send it? A new type fails until it is listed.
func TestLocalRunnerRefusesCloudCommands(t *testing.T) {
	const cloud = "This is managed in Winterflow cloud."
	const unknown = "The local UI can't send this command."
	want := map[command.Type]string{ // "" is allowed
		command.TypeAppSave: "", command.TypeAppGet: "", command.TypeAppsList: "", command.TypeAppsStatus: "",
		command.TypeAppDelete: "", command.TypeAppRename: "", command.TypeAppControl: "", command.TypeAppLogs: "",
		command.TypeAppRevisions: "", command.TypeAppRollback: "",
		command.TypeRegistryList: "", command.TypeRegistryCreate: "", command.TypeRegistryDelete: "",
		command.TypeNetworkList: "", command.TypeNetworkCreate: "", command.TypeNetworkDelete: "",
		command.TypeVolumeList: "", command.TypeVolumeCreate: "", command.TypeVolumeDelete: "",
		command.TypeDomainList: "", command.TypeDomainCreate: "", command.TypeDomainDelete: "",
		command.TypeStorageList: "", command.TypeStorageTest: "", command.TypeStorageSave: "", command.TypeStorageDelete: "",
		command.TypeStorageOrphans: cloud, command.TypeStorageDeleteOrphan: cloud,
		command.TypeBackupUpdate: "", command.TypeBackupPoints: "", command.TypeBackupRun: "",
		command.TypeBackupDeletePoint: "", command.TypeBackupRestore: "",
		command.TypeImageTags: "", command.TypeProcessList: "",
		command.TypeAppExec: "", command.TypeExecGet: "", command.TypeExecStop: "", command.TypeExecList: "", command.TypeExecHistory: "",
		command.TypeSettingsGet: "", command.TypeSettingsSave: "",
		command.TypeRecoveryList: "", command.TypeRecoveryCreate: "", command.TypeRecoveryDelete: "",

		command.TypeAlertsSync:  cloud,
		command.TypeHistoryList: cloud,
		command.TypeVarsSync:    cloud, command.TypeVarsReload: cloud, command.TypeTunnelSet: cloud, command.TypeAgentUpdate: cloud,
		command.HubMove: unknown,
	}
	types := commandTypes(t)
	for typ := range types {
		if _, ok := want[typ]; !ok {
			t.Errorf("%s: decide whether the local UI may send it", typ)
		}
	}
	for typ := range want {
		if !types[typ] {
			t.Errorf("%s is no command type", typ)
		}
	}
	want["no.such.command"], want[""] = unknown, unknown
	for typ, refusal := range want {
		next := &originRunner{}
		resp := NewLocalRunner(next).Dispatch(context.Background(), &proto.RequestEnvelope{
			Base: &proto.BaseMessage{AgentId: "srv-1"}, RequestId: "r-1", Type: string(typ)})
		if resp.GetRequestId() != "r-1" || resp.GetType() != string(typ) {
			t.Errorf("%s: the answer is to %q, %q", typ, resp.GetRequestId(), resp.GetType())
		}
		if refusal == "" {
			if next.calls != 1 || !next.local {
				t.Errorf("%s: reached the agent %d times, marked as local: %v", typ, next.calls, next.local)
			}
			continue
		}
		if next.calls != 0 || resp.Base.GetResponseCode() != proto.ResponseCode_RESPONSE_CODE_SERVER_ERROR || resp.Base.GetDetail() != refusal {
			t.Errorf("%s: reached the agent %d times, answer %v; want %q", typ, next.calls, resp.Base, refusal)
		}
	}
}
