package dockercompose

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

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
	host, expose, via string
	upstream          int
}

// readCloudOwned fails for a configuration that could be read in two ways
// (checkKeys): what is checked here would not be what the agent reads later.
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
	if err := checkKeys(json.NewDecoder(bytes.NewReader(config)), inConfig); err != nil {
		return own, err
	}
	own.instance = cfg.Instance != nil
	ing, err := model.ParseIngress(config)
	if err != nil || ing == nil {
		return own, err
	}
	for _, d := range ing.Domains {
		// Another via than the tunnel's is from a newer cloud, and its too.
		if d.Via != "" {
			own.tunnel = append(own.tunnel, tunnelAddress{strings.ToLower(d.Domain), d.Expose, d.Via, d.UpstreamPort})
		}
	}
	slices.SortFunc(own.tunnel, func(a, b tunnelAddress) int {
		return cmp.Or(cmp.Compare(a.host, b.host), cmp.Compare(a.expose, b.expose), cmp.Compare(a.via, b.via), cmp.Compare(a.upstream, b.upstream))
	})
	return own, nil
}

// configKeys are the names the agent reads in an app's configuration, by
// foldKey.
var configKeys = func() map[string]string {
	keys := map[string]string{}
	for _, key := range []string{
		"name", "files", "variables", "source", "instance", "template_id", "ports", "backups", "ingress",
		"domains", "redirects", "domain", "expose", "upstream_port", "ssl", "via", "path", "to", "code",
		"host", "pinned",
	} {
		keys[foldKey(key)] = key
	}
	return keys
}()

// foldKey is the same for two keys that Go's decoder takes for one field of a
// struct (strings.EqualFold).
func foldKey(key string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			least = min(least, next)
		}
		return least
	}, key)
}

// keysIn says which value checkKeys is at.
type keysIn int

const (
	inValue  keysIn = iota
	inConfig        // the whole configuration
	inPorts         // its ports
)

// checkKeys refuses the next value of dec when an object in it, at any depth,
// has two keys that differ at most in letter case, or spells a key of
// configKeys in another case. A struct takes any case, merges two objects and
// lets the last key win; a map takes the exact key and keeps the last one. The
// agent reads and rewrites a configuration both ways, and a rewrite sorts the
// keys, so such a one means something else once it is stored. json.Unmarshal
// has read the value before, which bounds its depth.
//
// The keys of the configuration's ports are the user's (services named Files
// and files are two), and everything reads them as a map: there only the same
// key twice is refused.
func checkKeys(dec *json.Decoder, in keysIn) error {
	open, err := dec.Token()
	if err != nil {
		return err
	}
	switch open {
	case json.Delim('['):
		for dec.More() {
			if err := checkKeys(dec, inValue); err != nil {
				return err
			}
		}
	case json.Delim('{'):
		seen := map[string]bool{}
		for dec.More() {
			token, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := token.(string)
			fold := key
			if in != inPorts {
				fold = foldKey(key)
				if name, ok := configKeys[fold]; ok && name != key {
					return fmt.Errorf("the key %q is not spelled %q", key, name)
				}
			}
			if seen[fold] {
				return fmt.Errorf("the key %q is there twice", key)
			}
			seen[fold] = true
			value := inValue
			if in == inConfig && key == "ports" {
				value = inPorts
			}
			if err := checkKeys(dec, value); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = dec.Token() // the closing bracket
	return err
}

// lowerTunnelHosts is config with its tunnel hostnames in lower case, the only
// spelling the tunnel report and the ingress take.
func lowerTunnelHosts(config []byte, ing *model.Ingress) ([]byte, error) {
	if !slices.ContainsFunc(ing.Domains, func(d model.IngressDomain) bool {
		return d.Via != "" && d.Domain != strings.ToLower(d.Domain)
	}) {
		return config, nil
	}
	// Raw values, so that everything else stays as it was sent.
	var cfg, ingress map[string]json.RawMessage
	var domains []map[string]json.RawMessage
	err := json.Unmarshal(config, &cfg)
	if err == nil {
		err = json.Unmarshal(cfg["ingress"], &ingress)
	}
	if err == nil {
		err = json.Unmarshal(ingress["domains"], &domains)
	}
	if err != nil {
		return nil, err
	}
	set := func(in map[string]json.RawMessage, key string, value any) {
		raw, e := json.Marshal(value)
		in[key], err = raw, errors.Join(err, e)
	}
	for i, d := range ing.Domains {
		if d.Via != "" {
			set(domains[i], "domain", strings.ToLower(d.Domain))
		}
	}
	set(ingress, "domains", domains)
	set(cfg, "ingress", ingress)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cfg)
}

// storedCloudOwned is what the cloud owns of the app as it is stored, and its
// configuration; nothing for an app that is not there. The error is for the
// user.
func (r *Repository) storedCloudOwned(appID string) (own cloudOwned, config []byte, err error) {
	if err := r.CheckAppsFolder(); err != nil {
		return own, nil, err
	}
	dir := r.appDataDir(appID)
	stored, err := appStored(dir)
	if err == nil && !stored {
		return own, nil, nil
	}
	if err == nil {
		config, err = os.ReadFile(filepath.Join(dir, configRel))
	}
	if err == nil {
		own, err = readCloudOwned(config)
	}
	if err != nil {
		return cloudOwned{}, nil, r.localUnreadable(appID, err)
	}
	return own, config, nil
}

func (r *Repository) localUnreadable(appID string, err error) error {
	r.log.Warn("refused a change from the local UI: the app's configuration can't be read", "app_id", appID, "error", err)
	return errLocalUnreadable
}

// checkLocal refuses a change asked for in the local UI that would change what
// the cloud owns. next is the app as it would be: what a save carries, or the
// version a rollback brings back. The caller holds the app's operation lock and
// has touched nothing yet. A configuration that can't be read refuses too: what
// it holds is not known. Of a save it may put next's tunnel hostnames in lower
// case.
func (r *Repository) checkLocal(ctx context.Context, appID string, op localOp, next *command.AppPayload) error {
	if !command.IsLocalOrigin(ctx) {
		return nil
	}
	now, config, err := r.storedCloudOwned(appID)
	if err != nil {
		return err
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
		return r.localUnreadable(appID, err)
	}
	if then.instance || !slices.Equal(now.tunnel, then.tunnel) {
		return errCloudOwned
	}
	if op != localSave {
		return nil
	}
	if len(now.tunnel) > 0 {
		if err := checkTunnelPins(now.tunnel, config, next.Config); err != nil {
			return err
		}
	}
	// A routing that the rules refuse would take the app out of the tunnel
	// report. A cloud's save was checked by its API.
	ing, err := model.ParseIngress(next.Config)
	if err != nil || ing == nil {
		return err
	}
	lowered, err := lowerTunnelHosts(next.Config, ing)
	if err != nil {
		return r.localUnreadable(appID, err)
	}
	if ing, err = model.ParseIngress(lowered); err != nil {
		return err
	}
	if err := ing.Validate(); err != nil {
		return fmt.Errorf("%w: %v", model.ErrIngressInvalid, err)
	}
	next.Config = lowered
	return nil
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
// bind mounts cover the agent's own files. It is against accidents, not a
// barrier: whoever signs in to the local UI may save any compose file, and so
// can mount Winterflow's folder anyway. Two ways around it are known and left: a
// named volume whose driver_opts bind a folder, and a save between this check
// and the scheduler's run.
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
