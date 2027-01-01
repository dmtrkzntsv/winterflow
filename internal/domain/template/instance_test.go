package template

import (
	"reflect"
	"strings"
	"testing"

	"winterflow/internal/domain/backup/recipe"
	"winterflow/internal/domain/model"
)

func TestCheckName(t *testing.T) {
	if err := CheckName("My notes"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "  ", " padded", strings.Repeat("n", 101)} {
		wantInvalid(t, CheckName(bad), "name")
	}
}

func TestCheckHosts(t *testing.T) {
	s := spec(t)
	if err := CheckHosts(s, []model.InstanceHost{{Host: "notes.example.test", Expose: "app:8080"}}); err != nil {
		t.Fatal(err)
	}
	if err := CheckHosts(s, nil); err != nil {
		t.Fatal(err)
	}
	wantInvalid(t, CheckHosts(s, []model.InstanceHost{{Host: "db.example.test", Expose: "db:5432"}}), "hosts[0].expose")
	wantInvalid(t, CheckHosts(s, []model.InstanceHost{{Host: "a.test", Expose: "app:9090"}}), `"app:9090" is not an http expose entry`)
	wantInvalid(t, CheckHosts(s, []model.InstanceHost{{Host: "Not A Host", Expose: "app:8080"}}), "hosts")
	twice := []model.InstanceHost{{Host: "a.test", Expose: "app:8080"}, {Host: "a.test", Expose: "app:8080"}}
	wantInvalid(t, CheckHosts(s, twice), "hosts")
	many := make([]model.InstanceHost, 51)
	wantInvalid(t, CheckHosts(s, many), "at most 50")
}

func TestInstanceHostVia(t *testing.T) {
	s := spec(t)
	hosts := []model.InstanceHost{{Host: "notes.example.com", Expose: "app:8080", Via: model.ViaCloudflare}}
	if err := CheckHosts(s, hosts); err != nil {
		t.Fatal(err)
	}
	_, p, err := Render(notes(), Input{AppID: "a", Name: "notes", Hosts: hosts})
	if err != nil {
		t.Fatal(err)
	}
	ing, err := model.ParseIngress(p.Config)
	if err != nil || !reflect.DeepEqual(ing.TunnelDomainNames(), []string{"notes.example.com"}) {
		t.Fatalf("ingress = %+v, %v", ing, err)
	}
	hosts[0].Via = "other"
	wantInvalid(t, CheckHosts(s, hosts), `via "other"`)

	// A host without via hashes as it did before the field existed, so a
	// create replayed across an upgrade is still the same request.
	got := RequestHash(HashInput{ServerID: "srv-1", TemplateID: "tpl-1", Revision: 2, Name: "blog",
		Hosts: []model.InstanceHost{{Host: "blog.example.com", Expose: "web:8080"}}})
	if want := "6dc45c20203d1422e70533acdc3709b103c5044071c916498a69fbdccbd40ae9"; got != want {
		t.Fatalf("hash = %s, want %s", got, want)
	}
}

func TestCreateBackups(t *testing.T) {
	s := spec(t)
	got, err := CreateBackups(s, map[string]BackupChoice{"db": {Enabled: true, Storage: "nas"}})
	if err != nil || !reflect.DeepEqual(got, []recipe.BackupConfig{{Name: "db", Enabled: true, Storage: "nas"}}) {
		t.Fatalf("backups = %+v, %v", got, err)
	}
	if got, err := CreateBackups(s, nil); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no choice = %#v, %v", got, err)
	}
	_, err = CreateBackups(s, map[string]BackupChoice{"media": {Enabled: true, Storage: "nas"}})
	wantInvalid(t, err, "backups.media")
	_, err = CreateBackups(s, map[string]BackupChoice{"db": {Enabled: true}})
	wantInvalid(t, err, "backups.db.storage: an enabled backup needs a storage")
	_, err = CreateBackups(s, map[string]BackupChoice{"db": {Storage: "../x"}})
	wantInvalid(t, err, "backups.db.storage")
}
