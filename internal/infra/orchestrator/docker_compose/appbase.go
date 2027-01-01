package dockercompose

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/pkg/fsutil"
)

// Two files in an app's .winterflow/ for editing it from two places. Neither
// is ever committed (derivedArtifacts), so a rollback leaves them alone.
const (
	// lastSaveRel is the app's last save with a save id (lastSave).
	lastSaveRel = ".winterflow/last-save.json"
	// baseRequiredRel is there once the app was changed in the local UI:
	// from then on a save must say what it was based on.
	baseRequiredRel = ".winterflow/base-required"
)

// deletedAppsName is the file, in {AGENT_DATA_DIR}, with the ids of the
// newest deleted apps (maxDeletedApps), oldest first: a save of one that
// arrives late must not bring it back.
const (
	deletedAppsName = "deleted-apps.json"
	maxDeletedApps  = 1000
)

// ErrStaleApp refuses an edit based on a read the app no longer matches.
var ErrStaleApp = errors.New(command.StaleAppText)

var (
	errAppGone      = errors.New("This app no longer exists.")
	errAppCreated   = errors.New("This app was already created. Open it to change it.")
	errBaseRequired = errors.New("This app was changed in the server's local UI, and this control plane is too old to change it safely. Update the control plane and try again.")
)

// lastSave is what lastSaveRel holds: the save's id, the app's base right
// after its commit, and the save it came after: the same editor's previous
// one, which must not be applied any more should it still arrive.
type lastSave struct {
	SaveID string `json:"save_id"`
	Digest string `json:"digest"`
	After  string `json:"after,omitempty"`
}

// appBase identifies what an editor edits of the app in dir: its config (no
// backup settings, of the ports only the pins), plain files, variables and
// stored secrets. It is not the commit, which backup updates and source polls
// move too. It is computed from what is stored, by name, so the order and the
// formatting of a save don't matter; a configured file that can't be read
// counts as missing, as in GetApp. File reads only.
//
// A source poll changes it in one case: the new compose file no longer has an
// expose entry that was pinned, so the pin is gone from the config. An editor
// that was open then has to reload, as its form still shows the pin.
func (r *Repository) appBase(dir string) (string, error) {
	cfg, raw, err := r.readAppConfig(dir)
	if err != nil {
		return "", fmt.Errorf("read config: %w", err)
	}
	delete(cfg, backupsKey)
	if ports, _, err := model.ParsePorts(raw); err == nil { // else as stored
		delete(cfg, model.PortsKey)
		if pins := pinnedOnly(ports); len(pins) > 0 {
			cfg[model.PortsKey] = pins
		}
	}
	for _, key := range []string{"files", "variables"} {
		if list, ok := cfg[key].([]any); ok {
			slices.SortFunc(list, func(a, b any) int { return cmp.Compare(canonical(a), canonical(b)) })
		}
	}
	store := loadSecretStore(dir)
	files := map[string][]byte{}
	for _, rel := range r.managedPlainFiles(dir) {
		if store.Files[rel] != "" {
			continue
		}
		if content, err := os.ReadFile(filepath.Join(dir, rel)); err == nil {
			files[rel] = content
		}
	}
	// The values as written, not parsed: parseEnv trims them.
	variables := map[string][]byte{}
	env, _ := os.ReadFile(filepath.Join(dir, envRel))
	for line := range strings.SplitSeq(string(env), "\n") {
		if name, val, ok := strings.Cut(line, "="); ok && name != managedEnvVar {
			variables[name] = []byte(val)
		}
	}
	// Maps, so the keys are sorted.
	out, err := json.Marshal(map[string]any{
		"config": cfg, "files": files, "variables": variables,
		"secrets": map[string]any{"variables": store.Variables, "files": store.Files, "source_token": store.SourceToken},
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(out)
	return hex.EncodeToString(sum[:]), nil
}

// canonical is a decoded JSON value as text, its keys sorted.
func canonical(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// checkSave refuses a save that must not be applied to the app as it is now.
// The caller holds the app's operation lock, which every writer of the app
// takes, and has touched nothing yet. viaAfter says that the save is accepted
// only as the one after its editor's previous save (keepLastSave).
func (r *Repository) checkSave(in command.SaveAppRequest) (viaAfter bool, err error) {
	// Without the apps folder every app would look deleted.
	if err := r.CheckAppsFolder(); err != nil {
		return false, err
	}
	dir := r.appDataDir(in.App.AppID)
	exists, err := appStored(dir)
	if err != nil {
		return false, err
	}
	deleted, err := r.readDeletedApps()
	if err != nil && !exists {
		return false, err // it may be one of them
	}
	if slices.Contains(deleted, filepath.Base(in.App.AppID)) {
		return false, errAppGone
	}
	refused := ErrStaleApp
	if in.Create {
		refused = errAppCreated
	}
	last := readLastSave(dir)
	switch {
	case in.Unchecked:
		return false, nil
	case !exists && (in.Base != "" || in.After != "" && !in.Create):
		return false, errAppGone
	case !exists:
		return false, nil
	case in.SaveID != "" && in.SaveID == last.After:
		// Its editor has replaced it, perhaps with the content its base had.
		return false, refused
	case !in.Create && in.Base == "" && in.After == "":
		if _, err := os.Stat(filepath.Join(dir, baseRequiredRel)); !errors.Is(err, fs.ErrNotExist) {
			return false, errBaseRequired
		}
		return false, nil
	}
	base, err := r.appBase(dir)
	if err != nil {
		return false, err
	}
	if !in.Create && in.Base == base {
		return false, nil
	}
	// The editor's previous save went through without the editor knowing,
	// and nothing changed the app since.
	if in.After != "" && in.After == last.SaveID && base == last.Digest {
		return true, nil
	}
	return false, refused
}

// checkRename refuses a rename of the app in dir whose base is an old one.
func (r *Repository) checkRename(dir, base string) error {
	if err := r.CheckAppsFolder(); err != nil {
		return err
	}
	if exists, err := appStored(dir); err != nil {
		return err
	} else if !exists {
		return errAppGone
	}
	now, err := r.appBase(dir)
	if err != nil {
		return err
	}
	if now != base {
		return ErrStaleApp
	}
	return nil
}

// appStored reports whether dir holds an app. A folder without a
// configuration and without a commit is none: a first save that a crash cut
// short, which no list shows either.
func appStored(dir string) (bool, error) {
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return false, err
	}
	if _, err := os.Stat(filepath.Join(dir, configRel)); errors.Is(err, fs.ErrNotExist) {
		_, err := gitHead(dir)
		return !noCommit(err), nil
	}
	return true, nil
}

// readLastSave is the app's last save; zero without one that reads.
func readLastSave(dir string) lastSave {
	var l lastSave
	raw, err := os.ReadFile(filepath.Join(dir, lastSaveRel))
	if err != nil || json.Unmarshal(raw, &l) != nil {
		return lastSave{}
	}
	return l
}

// recordSave notes the save just committed. The caller holds the app's file
// lock. A failure only costs its editor a reload, should the deploy fail.
func (r *Repository) recordSave(dir string, in command.SaveAppRequest) {
	if in.SaveID == "" {
		return
	}
	base, err := r.appBase(dir)
	if err == nil {
		err = writeLastSave(dir, lastSave{SaveID: in.SaveID, Digest: base, After: in.After})
	}
	if err != nil {
		r.log.Warn("the save could not be recorded", "app_id", in.App.AppID, "error", err)
	}
}

func writeLastSave(dir string, l lastSave) error {
	raw, _ := json.Marshal(l)
	return fsutil.WriteFile(filepath.Join(dir, lastSaveRel), raw, 0o600)
}

// keepLastSave puts a failed save that was accepted through After in the
// place of the one it came after, when it left the app as it was: its
// editor's next save names this one. Never for a save accepted for its base,
// which may be another editor's.
func (r *Repository) keepLastSave(in command.SaveAppRequest) {
	if in.SaveID == "" {
		return
	}
	unlock, _ := r.lockApp(context.Background(), in.App.AppID)
	defer unlock()
	dir := r.appDataDir(in.App.AppID)
	last := readLastSave(dir)
	if last.SaveID != in.After {
		return // it was committed, and recorded
	}
	base, err := r.appBase(dir)
	if err == nil && base == last.Digest {
		err = writeLastSave(dir, lastSave{SaveID: in.SaveID, Digest: base, After: in.After})
	}
	if err != nil {
		r.log.Warn("the failed save could not be recorded", "app_id", in.App.AppID, "error", err)
	}
}

// requireBase has every later save of the app refused that does not say what
// it was based on. Call it, under the app's operation lock, before the first
// change made in the local UI is committed: the mark is on the disk when it
// returns, and is never removed.
func (r *Repository) requireBase(appID string) error {
	path := filepath.Join(r.appDataDir(appID), baseRequiredRel)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	// Only this folder is made: an app that is gone stays gone.
	if err := os.Mkdir(filepath.Dir(path), 0o755); err == nil {
		fsutil.SyncDir(r.appDataDir(appID))
	} else if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("mark the app as changed on the server: %w", err)
	}
	return fsutil.WriteFile(path, nil, 0o644)
}

func (r *Repository) deletedAppsPath() string {
	return filepath.Join(r.cfg.GetAgentDataDir(), deletedAppsName)
}

// readDeletedApps are the ids of the newest deleted apps, oldest first. A
// list that does not read is an error, never empty.
func (r *Repository) readDeletedApps() ([]string, error) {
	raw, err := os.ReadFile(r.deletedAppsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var ids []string
	if err == nil {
		err = json.Unmarshal(raw, &ids)
	}
	if err != nil {
		return nil, fmt.Errorf("The list of deleted apps can't be read. Fix or remove %s: %w", r.deletedAppsPath(), err)
	}
	return ids, nil
}

// changeDeletedApps rewrites the list with what change makes of it, one
// change at a time: deletes of different apps run side by side.
func (r *Repository) changeDeletedApps(change func(ids []string) []string) error {
	r.deletedMu.Lock()
	defer r.deletedMu.Unlock()
	ids, err := r.readDeletedApps()
	if err != nil {
		return err
	}
	next := change(slices.Clone(ids))
	if slices.Equal(next, ids) {
		return nil
	}
	raw, err := json.Marshal(next[max(0, len(next)-maxDeletedApps):])
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(r.deletedAppsPath(), raw, 0o600, ".deleted-apps-*")
}

// addDeletedApp puts the id of an app about to be removed on the list; added
// is false when it was there (a delete that was cut short).
func (r *Repository) addDeletedApp(appID string) (added bool, err error) {
	err = r.changeDeletedApps(func(ids []string) []string {
		if added = !slices.Contains(ids, appID); added {
			ids = append(ids, appID)
		}
		return ids
	})
	return added && err == nil, err
}

// dropDeletedApp takes the id out again: the app is still there.
func (r *Repository) dropDeletedApp(appID string) {
	err := r.changeDeletedApps(func(ids []string) []string {
		return slices.DeleteFunc(ids, func(id string) bool { return id == appID })
	})
	if err != nil {
		r.log.Error("an app that could not be deleted stays on the list of deleted apps, so it can't be saved; delete it again",
			"app_id", appID, "error", err)
	}
}
