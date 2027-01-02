package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/pkg/cert"
)

// Without HUB_CERT_DIR the agent looks for its certificate in the folder it
// runs in, and the local UI keeps its own beside it.
func TestConsoleWithoutCertDir(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"HUB_CERT_DIR": ""})
	here := t.TempDir()
	t.Chdir(here)
	e.start()
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	if _, err := os.Stat(filepath.Join(here, cert.ConsoleCertFile)); err != nil {
		t.Error(err)
	}
}

func TestConsoleWithoutID(t *testing.T) {
	e := newConsoleEnv(t, map[string]string{"AGENT_ID": ""})
	e.start()
	e.waitFor("the problem", func() bool { return e.problem("console.running") != "" })
	for _, place := range []string{"settings", "certificate", "hub.json"} {
		if got := e.problem("console.running"); !strings.Contains(got, place) {
			t.Errorf("%q does not name %s", got, place)
		}
	}
}
