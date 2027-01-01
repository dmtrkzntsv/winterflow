package dockercompose

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"winterflow/internal/domain/backup/recipe"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// What the local UI of a server connected to Winterflow cloud may not change:
// the cloud keeps a record of each app made from a template, and the DNS records
// of each tunnel address. The cloud's own commands, and those of a server that
// is not connected, carry no mark (command.IsLocalOrigin) and are not checked.

var (
	errCloudOwned      = errors.New("Change this in Winterflow cloud.")
	errLocalUnreadable = errors.New("The app's configuration can't be read, so the app can't be changed in the local UI.")
	errLocalRevision   = errors.New("The configuration of that version can't be read, so the local UI can't roll back to it.")
	errLocalRestore    = errors.New("This backup covers Winterflow's own files on the server. Restore it in Winterflow cloud.")
)

// localOp is a change of an app that the local UI may ask for.
type localOp int

const (
	localSave localOp = iota
	localRename
	localRollback
	localDelete
	localUpdate
	localBackups
)

// cloudOwned is what the cloud owns of an app's configuration.
type cloudOwned struct {
	instance bool            // made from a template
	tunnel   []tunnelAddress // sorted
}

// tunnelAddress is a hostname published through the Cloudflare tunnel and where
// it leads.
type tunnelAddress struct {
	host, expose string
	upstream     int
}

func readCloudOwned(config []byte) (own cloudOwned, err error) {
	var cfg *struct {
		Instance *json.RawMessage `json:"instance"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		return own, err
	}
	if cfg == nil {
		return own, errors.New("the configuration is empty")
	}
	own.instance = cfg.Instance != nil
	ing, err := model.ParseIngress(config)
	if err != nil || ing == nil {
		return own, err
	}
	for _, d := range ing.Domains {
		// Another via than the tunnel's is from a newer cloud, and its too.
		if d.Via != "" {
			own.tunnel = append(own.tunnel, tunnelAddress{strings.ToLower(d.Domain), d.Expose, d.UpstreamPort})
		}
	}
	slices.SortFunc(own.tunnel, func(a, b tunnelAddress) int {
		return cmp.Or(cmp.Compare(a.host, b.host), cmp.Compare(a.expose, b.expose), cmp.Compare(a.upstream, b.upstream))
	})
	return own, nil
}

// checkLocal refuses a change asked for in the local UI that would change what
// the cloud owns. next is the app as it would be: what a save carries, or the
// version a rollback brings back. The caller holds the app's operation lock and
// has touched nothing yet. A configuration that can't be read refuses too: what
// it holds is not known.
func (r *Repository) checkLocal(ctx context.Context, appID string, op localOp, next *command.AppPayload) error {
	if !command.IsLocalOrigin(ctx) {
		return nil
	}
	if err := r.CheckAppsFolder(); err != nil {
		return err
	}
	dir := r.appDataDir(appID)
	unreadable := func(err error) error {
		r.log.Warn("refused a change from the local UI: the app's configuration can't be read", "app_id", appID, "error", err)
		return errLocalUnreadable
	}
	stored, err := appStored(dir)
	if err != nil {
		return unreadable(err)
	}
	var now cloudOwned
	var config []byte
	if stored {
		if config, err = os.ReadFile(filepath.Join(dir, configRel)); err == nil {
			now, err = readCloudOwned(config)
		}
		if err != nil {
			return unreadable(err)
		}
	}
	// The spec lets an app made from a template start, stop, restart and back
	// up. An update is in neither of its lists, so it is refused with the rest.
	if now.instance && op != localBackups {
		return errCloudOwned
	}
	if len(now.tunnel) > 0 && (op == localRollback || op == localDelete) {
		return errCloudOwned
	}
	if next == nil {
		return nil
	}
	then, err := readCloudOwned(next.Config)
	if err != nil {
		return unreadable(err)
	}
	if then.instance || !slices.Equal(now.tunnel, then.tunnel) {
		return errCloudOwned
	}
	if len(now.tunnel) == 0 {
		return nil
	}
	return checkTunnelPins(now.tunnel, config, next.Config)
}

// checkTunnelPins refuses a save that moves an address to another host port by
// a pin: one for the address's own entry, or one that takes its port away.
func checkTunnelPins(addresses []tunnelAddress, config, next []byte) error {
	ports, _, err := model.ParsePorts(config)
	if err != nil {
		return errLocalUnreadable
	}
	pins, _, err := model.ParsePorts(next)
	if err != nil {
		return err
	}
	for _, a := range addresses {
		entry := a.expose + "/http"
		port, ok := ports[entry]
		if a.expose == "" || !ok {
			continue
		}
		for id, pin := range pinnedOnly(pins) {
			if (id == entry) != (pin.Host == port.Host) {
				return errCloudOwned
			}
		}
	}
	return nil
}

// checkLocalRollback is checkLocal for a rollback to the commit hash, whose
// configuration may hold a marker or an address that the app has no more.
func (r *Repository) checkLocalRollback(ctx context.Context, appID, hash string) error {
	if !command.IsLocalOrigin(ctx) {
		return nil
	}
	if err := r.checkLocal(ctx, appID, localRollback, nil); err != nil {
		return err
	}
	config, err := configAt(r.appDataDir(appID), hash)
	if err == nil {
		_, err = readCloudOwned(config)
	}
	if err != nil {
		r.log.Warn("refused a rollback from the local UI: that version's configuration can't be read", "app_id", appID, "revision", hash, "error", err)
		return errLocalRevision
	}
	return r.checkLocal(ctx, appID, localRollback, &command.AppPayload{Config: config})
}

// configAt is the configuration of the app in dir at the commit hash.
func configAt(dir, hash string) ([]byte, error) {
	repo, err := git.PlainOpen(dir)
	if err != nil {
		return nil, err
	}
	commit, err := repo.CommitObject(plumbing.NewHash(hash))
	if err != nil {
		return nil, err
	}
	file, err := commit.File(configRel)
	if err != nil {
		return nil, err
	}
	text, err := file.Contents()
	return []byte(text), err
}

// CheckLocalDelete refuses a delete from the local UI that DeleteApp would
// refuse, before the caller stops the app's backups for it.
func (r *Repository) CheckLocalDelete(ctx context.Context, appID string) error {
	if !command.IsLocalOrigin(ctx) {
		return nil
	}
	unlock, err := r.lockForMutation(ctx, appID)
	if err != nil {
		return err
	}
	defer unlock()
	return r.checkLocal(ctx, appID, localDelete, nil)
}

// CheckLocalRestore refuses a restore from the local UI that would bring back
// an old configuration of an app, around every check above: of a backup whose
// bind mounts cover the agent's own files.
func (r *Repository) CheckLocalRestore(ctx context.Context, appID, backup string) error {
	if !command.IsLocalOrigin(ctx) {
		return nil
	}
	if !r.appExists(appID) {
		return fmt.Errorf("app %s not found", appID)
	}
	files := r.appComposeFiles(r.appDataDir(appID))
	cfg, err := r.appBackups(r.appDataDir(appID), files)
	if err != nil {
		return err
	}
	b, err := runnableBackup(cfg.backups, backup)
	if err != nil {
		return err
	}
	plans, err := r.resolveBackups(ctx, appID, files, []recipe.EffectiveBackup{b})
	if err != nil {
		return err
	}
	plan := plans[b.Name]
	for _, p := range plan.Paths {
		if bind := plan.Mounts[p.Mount].Bind; bind != "" && r.coversOwnFiles(filepath.Join(bind, p.Sub)) {
			return errLocalRestore
		}
	}
	return nil
}

// coversOwnFiles reports whether path holds, or is in, anything of the agent's
// data folder but what an app keeps in its own folder.
func (r *Repository) coversOwnFiles(path string) bool {
	rel, err := filepath.Rel(realPath(r.cfg.GetAgentDataDir()), realPath(path))
	if err != nil {
		return true
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if parts[0] == ".." {
		// Beside the data folder, unless it is above it.
		return !slices.ContainsFunc(parts, func(p string) bool { return p != ".." })
	}
	return len(parts) < 3 || parts[0] != filepath.Base(r.cfg.GetAppsDataDir()) ||
		parts[2] == filepath.Dir(configRel) || parts[2] == git.GitDirName
}

// realPath is path, absolute and without links as far as it exists.
func realPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	if parent := filepath.Dir(path); parent != path {
		return filepath.Join(realPath(parent), filepath.Base(path))
	}
	return path
}

// logLocal notes what the local UI asked for and the app's history does not
// show.
func (r *Repository) logLocal(ctx context.Context, appID, action string) {
	if command.IsLocalOrigin(ctx) {
		r.log.Info("app control from the local UI", "app_id", appID, "action", action, "origin", "local")
	}
}
