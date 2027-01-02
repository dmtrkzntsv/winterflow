package sharedvars

import (
	"context"
	"fmt"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/pkg/util"
)

// Newer reports whether in, what the agent of serverID has, is to be taken into
// the database, which may be an older copy: its revision is higher, or the same
// with other variables. Another server's never is.
func (u *UseCase) Newer(ctx context.Context, serverID string, in command.SyncVarsRequest) (bool, error) {
	ours, err := u.snapshot(ctx, serverID)
	if err != nil || in.ServerID != serverID || in.Revision < ours.Revision {
		return false, err
	}
	return in.Revision > ours.Revision || differ(ours.Org, in.Org) || differ(ours.Server, in.Server), nil
}

// differ reports whether the agent's variables of one scope are other ones than
// ours. A ciphertext that only the agent has does not count: it is dropped here,
// without a new revision, once the agent can't decrypt it.
func differ(ours, agents []command.SharedVar) bool {
	byName := map[string]command.SharedVar{}
	for _, v := range ours {
		byName[v.Name] = v
	}
	for _, v := range agents {
		have, ok := byName[v.Name]
		if v.IsSecret && have.IsSecret && have.Ciphertext == "" {
			have.Ciphertext = v.Ciphertext
		}
		if !ok || have != v {
			return true
		}
	}
	return len(ours) != len(agents)
}

// Import makes both scopes exactly what in, the snapshot of serverID's agent,
// says. Ciphertexts are stored as they are, and a secret without one stays
// without. A variable that is there keeps its id and description. It sends the
// agent nothing.
func (u *UseCase) Import(ctx context.Context, orgID, serverID string, in command.SyncVarsRequest) error {
	if serverID == "" || in.ServerID != serverID {
		return fmt.Errorf("the variables are those of server %q, not of %q", in.ServerID, serverID)
	}
	if err := in.Validate(); err != nil {
		return err
	}
	if owner, err := u.ServerOrg(ctx, serverID); err != nil {
		return err
	} else if owner != orgID {
		return fmt.Errorf("server %s belongs to another organization", serverID)
	}
	org, err := u.d.Repo.ListOrg(ctx, orgID)
	if err != nil {
		return err
	}
	own, err := u.d.Repo.ListServer(ctx, serverID)
	if err != nil {
		return err
	}
	sealed, err := u.d.Repo.CiphertextsForServer(ctx, serverID)
	if err != nil {
		return err
	}
	out := model.SharedVariableImport{ServerID: serverID, Revision: in.Revision}
	now := time.Now().UTC().Truncate(time.Second)
	add := func(scope *string, have []model.SharedVariable, want []command.SharedVar) {
		byName := map[string]model.SharedVariable{}
		for _, v := range have {
			byName[v.Name] = v
		}
		for _, w := range want {
			v, found := byName[w.Name]
			if found = found && v.IsSecret == w.IsSecret; found {
				delete(byName, w.Name)
			} else { // also in place of one of the other kind
				v = model.SharedVariable{ID: util.GenerateID(), OrgID: orgID, ServerID: scope, Name: w.Name, IsSecret: w.IsSecret}
			}
			if !found || v.Value != w.Value || sealed[v.ID] != w.Ciphertext {
				v.UpdatedAt, v.UpdatedBy = now, "" // nobody knows who changed it
			}
			s := model.SharedVariableImported{Variable: v, Create: !found}
			if w.IsSecret {
				s.Ciphertext = w.Ciphertext
			} else {
				s.Variable.Value = w.Value
			}
			out.Save = append(out.Save, s)
		}
		for _, v := range byName {
			out.Delete = append(out.Delete, v.ID)
		}
	}
	add(nil, org, in.Org)
	add(&serverID, own, in.Server)
	return u.d.Repo.Import(ctx, out)
}
