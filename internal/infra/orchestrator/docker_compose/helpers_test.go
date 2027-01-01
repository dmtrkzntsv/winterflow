package dockercompose

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"winterflow/internal/infra/agentsettings"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// newTestRepo builds a Repository rooted at a throwaway data dir, its
// settings.json written at the defaults as the agent's first start does.
func newTestRepo(t *testing.T) *Repository {
	t.Helper()
	t.Setenv("AGENT_DATA_DIR", t.TempDir())
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	return newTestRepoIn(t)
}

// newTestRepoIn is newTestRepo in the folders the environment names.
func newTestRepoIn(t *testing.T) *Repository {
	t.Helper()
	r := NewRepository(
		config.NewServerConfig("standalone"),
		logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}),
	)
	r.Settings().Init(noEnv)
	return r
}

// noEnv is an environment without any variable.
func noEnv(string) (string, bool) { return "", false }

// settingsPath is the agent's settings.json.
func settingsPath(r *Repository) string {
	return filepath.Join(r.cfg.GetAgentDataDir(), agentsettings.FileName)
}

// setSetting writes one section of settings.json as raw JSON, keeping the
// others.
func setSetting(t *testing.T, r *Repository, section, raw string) {
	t.Helper()
	top := map[string]json.RawMessage{}
	if data, err := os.ReadFile(settingsPath(r)); err == nil {
		if err := json.Unmarshal(data, &top); err != nil {
			t.Fatal(err)
		}
	}
	top[section] = json.RawMessage(raw)
	data, err := json.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath(r), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// noUndo is the undo of a change that is not taken back.
func noUndo(dir string) *saveUndo { return &saveUndo{dir: dir, root: rootT(dir), created: true} }

func rootT(dir string) *os.Root {
	root, err := os.OpenRoot(dir)
	if err != nil {
		panic(err)
	}
	return root
}

// gitCommitAll is that of an app without its agent.
func gitCommitAll(dir, subject string) (string, error) {
	r := Repository{log: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})}
	return r.gitCommitAll(dir, subject)
}
