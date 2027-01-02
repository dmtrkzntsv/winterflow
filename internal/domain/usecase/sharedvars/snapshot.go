package sharedvars

import (
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// Snapshot is what a connected server knows of the shared variables: what the
// cloud last sent its agent. It is for reading only and holds no secret, not
// even encrypted.
type Snapshot struct {
	ServerID   string
	ServerName string
	OrgID      string
	Revision   int64
	Variables  []SnapshotVariable
}

// SnapshotVariable is one variable of a Snapshot.
type SnapshotVariable struct {
	Name     string
	Scope    string // model.SharedScopeOrg or model.SharedScopeServer
	IsSecret bool
	Value    string // "" for a secret
	Missing  bool   // a secret nobody encrypted for this server yet
}

// SnapshotOf is what the agent of serverID stored, with the ciphertexts left
// out.
func SnapshotOf(serverID string, in command.SyncVarsRequest) Snapshot {
	out := Snapshot{ServerID: serverID, ServerName: in.ServerName, OrgID: in.OrgID, Revision: in.Revision}
	add := func(scope string, vars []command.SharedVar) {
		for _, v := range vars {
			sv := SnapshotVariable{Name: v.Name, Scope: scope, IsSecret: v.IsSecret}
			if v.IsSecret {
				sv.Missing = v.Ciphertext == ""
			} else {
				sv.Value = v.Value
			}
			out.Variables = append(out.Variables, sv)
		}
	}
	add(model.SharedScopeOrg, in.Org)
	add(model.SharedScopeServer, in.Server)
	return out
}

func (s Snapshot) view(v SnapshotVariable) VariableView {
	out := VariableView{ID: v.Scope + ":" + v.Name, Name: v.Name, Scope: v.Scope, IsSecret: v.IsSecret, Value: v.Value, MissingOn: []string{}}
	if v.IsSecret {
		out.Value = command.EncryptedPlaceholder
	}
	if v.Missing {
		out.MissingOn = []string{s.ServerID}
	}
	return out
}

// sync is always up to date: this is the agent's own copy.
func (s Snapshot) sync() ServerSync {
	rev := s.Revision
	return ServerSync{ServerID: s.ServerID, Name: s.ServerName, HasKey: true, Revision: rev, AgentRevision: &rev, State: SyncSynced}
}

// OrgVariables is the snapshot as GET /api/v1/org/list-shared-variables.
func (s Snapshot) OrgVariables() OrgVariables {
	out := OrgVariables{Variables: []VariableView{}, Servers: []ServerSync{s.sync()}}
	for _, v := range s.Variables {
		if v.Scope == model.SharedScopeOrg {
			out.Variables = append(out.Variables, s.view(v))
		}
	}
	return out
}

// ServerVariables is the snapshot as GET /api/v1/server/list-shared-variables.
func (s Snapshot) ServerVariables() ServerVariables {
	out := ServerVariables{
		Variables: []VariableView{}, Inherited: []InheritedVariable{}, MissingOrgSecrets: []string{}, Sync: s.sync(),
		BuiltIns: builtins(model.ServerVarsInfo{ServerID: s.ServerID, Name: s.ServerName, OrgID: s.OrgID}),
	}
	own := map[string]bool{}
	for _, v := range s.Variables {
		if v.Scope == model.SharedScopeServer {
			own[v.Name] = true
			out.Variables = append(out.Variables, s.view(v))
		}
	}
	for _, v := range s.Variables {
		if v.Scope != model.SharedScopeOrg {
			continue
		}
		out.Inherited = append(out.Inherited, InheritedVariable{VariableView: s.view(v), Overridden: own[v.Name]})
		if v.Missing && !own[v.Name] {
			out.MissingOrgSecrets = append(out.MissingOrgSecrets, v.Name)
		}
	}
	return out
}
