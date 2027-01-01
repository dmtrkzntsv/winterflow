// Package appsfolder reads the apps folder ({AGENT_DATA_DIR}/apps-data) for
// everything in the agent that walks it, and tells a server without apps from
// one whose apps' disk is not mounted. Two marks with one id do that: the
// first beside the agent's certificate, the second in the apps folder. With
// the first there, a folder that is missing, or has neither the mark with that
// id nor an app, is ErrMissing. The orchestrator makes the folder and the marks.
package appsfolder

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"winterflow/pkg/config"
)

// MarkName is the mark in the apps folder.
const MarkName = ".mark"

// ErrMissing: there are apps, but their folder is not there.
var ErrMissing = errors.New("The apps folder is missing; check that its disk is mounted.")

// FirstMarkPath is the mark beside the agent's certificate; "" without a
// certificate folder, where nothing tells the two cases apart.
func FirstMarkPath(cfg *config.ServerConfig) string {
	if cfg.GetHubCertDir() == "" {
		return ""
	}
	return filepath.Join(cfg.GetHubCertDir(), "apps-folder.mark")
}

// Marks are the ids in the two marks: the folder's own and the first. One
// that is not there, or can't be read, is "".
func Marks(cfg *config.ServerConfig) (own, first string) {
	read := func(path string) string {
		raw, _ := os.ReadFile(path)
		return strings.TrimSpace(string(raw))
	}
	if path := FirstMarkPath(cfg); path != "" {
		first = read(path)
	}
	return read(filepath.Join(cfg.GetAppsDataDir(), MarkName)), first
}

// Folder is one read of the apps folder.
type Folder struct {
	// Apps are the folders that may be an app's, sorted by name.
	Apps []os.DirEntry
	// Marked: both marks are there, with one id.
	Marked bool
}

// Read reads the apps folder. ErrMissing says its disk is not mounted,
// fs.ErrNotExist that it does not exist and nothing says it ever did.
func Read(cfg *config.ServerConfig) (Folder, error) {
	var f Folder
	own, first := Marks(cfg)
	entries, err := os.ReadDir(cfg.GetAppsDataDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && first != "" {
			return f, ErrMissing
		}
		return f, err
	}
	for _, e := range entries {
		// lost+found is the root of a disk mounted here.
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && e.Name() != "lost+found" {
			f.Apps = append(f.Apps, e)
		}
	}
	// Another id is the mark of a folder below the mount point.
	f.Marked = own != "" && own == first
	if !f.Marked && first != "" && !f.HasConfig(cfg) {
		return Folder{}, ErrMissing
	}
	return f, nil
}

// HasConfig reports whether one of the folders holds an app's configuration.
// A folder alone proves nothing: Docker makes the missing bind sources of the
// containers it starts, also below a mount point whose disk is not there.
func (f Folder) HasConfig(cfg *config.ServerConfig) bool {
	return slices.ContainsFunc(f.Apps, func(e os.DirEntry) bool {
		_, err := os.Stat(filepath.Join(cfg.GetAppsDataDir(), e.Name(), ".winterflow", "config.json"))
		return err == nil
	})
}
