package dockercompose

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReadCloudUse(t *testing.T) {
	r := newTestRepo(t)
	apps := r.cfg.GetAppsDataDir()
	put := func(app, name, content string) {
		t.Helper()
		path := filepath.Join(apps, app, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	app := func(name, config, value string) {
		put(name, ".winterflow/config.json", config)
		put(name, "compose.yml", "services:\n  web:\n    image: nginx\n    environment:\n      X: "+value+"\n")
	}
	app("a-tunnel", `{"ingress":{"domains":[{"domain":"B.example.com","via":"cloudflare"},{"domain":"c.example.com"},{"domain":"a.example.com","via":"cloudflare"}]}}`, "1")
	app("b-shared", `{}`, "${PASS}")
	put("b-shared", envSharedSecretsRel, "PASS=\"x\"\n")
	app("c-server", `{}`, "${WF_SERVER_NAME:-box}")
	app("d-own", `{}`, "${PASS}")
	put("d-own", envRel, "PASS=\"mine\"\n")
	put("d-own", envSharedRel, "PASS=\"x\"\n")
	app("e-local", `{}`, "${WF_APP_ID}${WF_DATA_DIR}${WF_TZ}${UNDEFINED}")
	put("e-local", envSharedRel, "WF_APP_ID=\"e\"\nWF_DATA_DIR=\"d\"\n")
	app("f-broken", `{"ingress":`, "1")
	use, err := ReadCloudUse(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for what, got := range map[string][2][]string{
		"addresses": {use.Addresses, {"a.example.com", "b.example.com"}},
		"unread":    {use.Unread, {"f-broken"}},
		"variables": {use.Variables, {"b-shared", "c-server"}},
	} {
		if !slices.Equal(got[0], got[1]) {
			t.Errorf("%s: %q, want %q", what, got[0], got[1])
		}
	}
	// What can't be read may use one.
	if os.Geteuid() != 0 {
		if err := os.Chmod(filepath.Join(apps, "a-tunnel", "compose.yml"), 0); err != nil {
			t.Fatal(err)
		}
		if use, err := ReadCloudUse(r.cfg); err != nil || !slices.Equal(use.Variables, []string{"a-tunnel", "b-shared", "c-server"}) {
			t.Errorf("an unreadable file: %q, %v", use.Variables, err)
		}
	}
	// A disk that is not mounted must not read as a server without apps.
	if err := os.RemoveAll(apps); err != nil {
		t.Fatal(err)
	}
	if use, err := ReadCloudUse(r.cfg); err == nil {
		t.Errorf("without the apps folder: %+v", use)
	}
}

func TestRestoreRecorded(t *testing.T) {
	r := newTestRepo(t)
	dir := r.cfg.GetAgentDataDir()
	for _, want := range []bool{false, true, false} {
		if got, err := RestoreRecorded(dir); err != nil || got != want {
			t.Errorf("%v, %v; want %v", got, err, want)
		}
		if want {
			r.clearRestoreMark("a1")
		} else if err := r.setRestoreMark(RestoreMark{App: "a1"}); err != nil {
			t.Fatal(err)
		}
	}
}
