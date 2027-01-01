package dockercompose

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"winterflow/internal/infra/appsfolder"
	"winterflow/pkg/fsutil"
)

// ErrAppsFolderMissing refuses what needs the apps while their folder is
// gone. It is made once, at a new server's first start, so a folder missing
// later is a disk that is no longer mounted: made again, it would hold only
// the app being saved, and the next ingress reload would drop every other
// site.
var ErrAppsFolderMissing = appsfolder.ErrMissing

// folderState is what the last read of the apps folder said, under mu.
type folderState struct {
	mu sync.Mutex
	// lost: the folder could not be read.
	lost bool
	// marked: both marks were seen or written. markFailed: one could not be
	// written, which is not tried again before the next start.
	marked, markFailed bool
	// onBack is told when a lost folder is back (OnAppsFolderBack); untold:
	// it came back before onBack was set.
	onBack func()
	untold bool
}

// startAppsFolder makes the apps folder of a new server. Nothing makes it
// again later, nor here once the first mark says that there was one.
func (r *Repository) startAppsFolder() {
	if _, err := appsfolder.Read(r.cfg); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(r.cfg.GetAppsDataDir(), 0o755); err != nil {
			r.log.Warn("create the apps folder", "path", r.cfg.GetAppsDataDir(), "error", err)
		}
	}
	_, _ = r.appFolders()
}

// appFolders reads the folders in the apps folder, sorted by name; what is no
// app's is left out. An error says nothing about which apps there are: it must
// never be taken for "no apps". Every read keeps the marks and notices a
// folder that is lost or back, so a disk mounted late needs no restart.
func (r *Repository) appFolders() ([]os.DirEntry, error) {
	f, err := appsfolder.Read(r.cfg)
	if errors.Is(err, fs.ErrNotExist) {
		err = ErrAppsFolderMissing // made at the start, gone since
	}
	r.folder.mu.Lock()
	wasLost := r.folder.lost
	r.folder.lost = err != nil
	if err == nil && !(f.Marked && r.folder.marked) && !r.folder.markFailed {
		r.markAppsFolderLocked(f)
	}
	back := err == nil && wasLost
	tell := r.folder.onBack
	if back && tell == nil {
		r.folder.untold = true
	}
	r.folder.mu.Unlock()
	switch {
	case err != nil && !wasLost:
		r.log.Error("the apps folder can't be read; nothing about the apps is changed until it is back. "+
			"If the apps were removed on purpose, remove the first mark and restart",
			"path", r.cfg.GetAppsDataDir(), "first_mark", appsfolder.FirstMarkPath(r.cfg), "error", err)
	case back:
		r.log.Info("the apps folder is back", "path", r.cfg.GetAppsDataDir())
		r.IndexChanged() // the lists asked for meanwhile were errors
		if tell != nil {
			go tell()
		}
	}
	return f.Apps, err
}

// CheckAppsFolder is nil when the apps folder can be read, so an app without
// a folder is really not on this server.
func (r *Repository) CheckAppsFolder() error {
	_, err := r.appFolders()
	return err
}

// appMayExist is appExists for what an app's absence would condemn: while the
// apps folder can't be read, every app may be there.
func (r *Repository) appMayExist() func(appID string) bool {
	if r.CheckAppsFolder() != nil {
		return func(string) bool { return true }
	}
	return r.appExists
}

// OnAppsFolderBack sets what is told, on a goroutine of its own, when an apps
// folder that could not be read is back: what read it meanwhile reads again.
func (r *Repository) OnAppsFolderBack(fn func()) {
	r.folder.mu.Lock()
	r.folder.onBack = fn
	untold := r.folder.untold
	r.folder.untold = false
	r.folder.mu.Unlock()
	if untold {
		go fn()
	}
}

// markAppsFolderLocked writes the marks that are missing. The first one that
// is missing gets the folder's id back; a folder with apps but without the
// first mark's id gets a new one, in both, so the folder it may be mounted
// over, marked when it was all there was, is told from it. The folder's own
// comes first: the first mark alone would turn a server without apps into one
// whose disk is gone. A first mark that can't be replaced gives the folder its
// id instead: two ids would read as a lost disk once the last app is deleted.
// Only a folder known to be the apps' is marked (see
// knownGood). Where a mark can't be written the server works as without them.
func (r *Repository) markAppsFolderLocked(f appsfolder.Folder) {
	firstPath := appsfolder.FirstMarkPath(r.cfg)
	if firstPath == "" {
		return
	}
	own, first := appsfolder.Marks(r.cfg)
	id := own
	if own == "" || first != "" && own != first {
		if !r.knownGood(f) {
			return
		}
		var b [16]byte
		_, _ = rand.Read(b[:])
		id = hex.EncodeToString(b[:])
	}
	writeOwn := func(id string) error {
		return fsutil.WriteFile(filepath.Join(r.cfg.GetAppsDataDir(), appsfolder.MarkName), []byte(id+"\n"), 0o644)
	}
	var err error
	if own != id {
		err = writeOwn(id)
	}
	if err == nil && first != id {
		err = fsutil.WriteFileAtomic(firstPath, []byte(id+"\n"), 0o644, ".apps-folder-*")
		if err != nil && first != "" {
			err = writeOwn(first)
		}
	}
	if err != nil {
		r.folder.markFailed = true
		r.log.Warn("the apps folder could not be marked; a disk that is not mounted may read as a server without apps", "error", err)
		return
	}
	r.folder.marked = true
}

// keepAppLinks reports whether the links in apps/ are all that says that
// there are apps: the folder could be marked and is not.
func (r *Repository) keepAppLinks() bool {
	r.folder.mu.Lock()
	defer r.folder.mu.Unlock()
	return !r.folder.marked && !r.folder.markFailed && appsfolder.FirstMarkPath(r.cfg) != ""
}

// knownGood reports whether an unmarked folder is certainly the apps': it has
// an app, or it is empty and no link in apps/ says that there is one (an
// upgrade while the apps' disk is not mounted).
func (r *Repository) knownGood(f appsfolder.Folder) bool {
	if len(f.Apps) > 0 {
		return f.HasConfig(r.cfg)
	}
	links, err := os.ReadDir(r.cfg.GetAppsDir())
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	for _, l := range links {
		if appIDFromLink(r.cfg.GetAppsDir(), l.Name(), "apps-data") != "" {
			return false
		}
	}
	return true
}
