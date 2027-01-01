package sharedvars

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
)

// The local UI shows what the agent has: values, secrets by name only, and
// what this server's own variables replace.
func TestSnapshot(t *testing.T) {
	snap := SnapshotOf("srv-1", command.SyncVarsRequest{
		Revision: 7, ServerID: "srv-1", ServerName: "attic", OrgID: "org-1",
		Org: []command.SharedVar{
			{Name: "SMTP_HOST", Value: "mail.example.com"},
			{Name: "SMTP_PASS", IsSecret: true, Ciphertext: "sealed-1"},
			{Name: "API_KEY", IsSecret: true},
		},
		Server: []command.SharedVar{{Name: "SMTP_HOST", Value: "10.0.0.5"}},
	})

	org := snap.OrgVariables()
	var got []string
	for _, v := range org.Variables {
		got = append(got, fmt.Sprintf("%s=%s%v", v.Name, v.Value, v.MissingOn))
	}
	if want := "SMTP_HOST=mail.example.com[] SMTP_PASS=<encrypted>[] API_KEY=<encrypted>[srv-1]"; strings.Join(got, " ") != want {
		t.Errorf("organization's = %v, want %s", got, want)
	}
	if len(org.Servers) != 1 || org.Servers[0].Revision != 7 || org.Servers[0].State != SyncSynced {
		t.Errorf("servers = %+v", org.Servers)
	}

	server := snap.ServerVariables()
	if len(server.Variables) != 1 || server.Variables[0].Value != "10.0.0.5" {
		t.Errorf("server's = %+v", server.Variables)
	}
	got = nil
	for _, v := range server.Inherited {
		got = append(got, fmt.Sprintf("%s:%v", v.Name, v.Overridden))
	}
	if want := "SMTP_HOST:true SMTP_PASS:false API_KEY:false"; strings.Join(got, " ") != want {
		t.Errorf("inherited = %v, want %s", got, want)
	}
	if fmt.Sprint(server.MissingOrgSecrets) != "[API_KEY]" {
		t.Errorf("missing = %v", server.MissingOrgSecrets)
	}

	raw, err := json.Marshal([]any{snap, org, server})
	if err != nil || strings.Contains(string(raw), "sealed-1") {
		t.Errorf("a ciphertext left the agent: %s, %v", raw, err)
	}

	// Before the first sync, lists and not nulls.
	raw, err = json.Marshal([]any{Snapshot{}.OrgVariables(), Snapshot{}.ServerVariables()})
	if err != nil || strings.Contains(string(raw), "null") {
		t.Errorf("empty = %s, %v", raw, err)
	}
}
