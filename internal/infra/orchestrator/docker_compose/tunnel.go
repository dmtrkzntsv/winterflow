package dockercompose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// The Cloudflare tunnel connector: one cloudflared container per server,
// run by the agent's TunnelService.
const (
	// ConnectorImage is pinned by version and multi-arch digest; a new pin
	// replaces the running container.
	ConnectorImage     = "cloudflare/cloudflared:2026.12.2@sha256:1984c699f48667554b8249e4f4953bf3d217ec20a9f6974a3770fb79712087e4"
	connectorImageRepo = "cloudflare/cloudflared"
	connectorName      = "winterflow-cloudflared"
	// connectorLabel marks a connector container as ours and names its tunnel.
	connectorLabel = "dev.winterflow.tunnel"

	// connectorCallBound bounds each short docker call; pulling the image and
	// docker run have the caller's deadline.
	connectorCallBound = 30 * time.Second
	// tunnelReadWait bounds the wait for an app whose files are being written.
	tunnelReadWait = 2 * time.Second
)

// AllPorts, as a key of SetHeldPorts, holds every port: which ones are held
// is not known.
const AllPorts = 0

// AwaitDocker, as a key of SetHeldPorts, holds every port until Docker
// answered: only then is it known whether any has to be held.
const AwaitDocker = -1

var (
	// ErrForeignContainer: the connector's name belongs to a container
	// Winterflow did not create. It is never touched.
	ErrForeignContainer = errors.New("a container named " + connectorName + " exists that Winterflow did not create; remove or rename it")
	// ErrRootlessDocker: rootless Docker's host network is not the host's.
	ErrRootlessDocker = errors.New("Cloudflare Tunnel does not work with rootless Docker")
)

// ConnectorSpec is one connector container. TokenFile is an absolute path.
type ConnectorSpec struct {
	TunnelID, TokenFile   string
	UID, GID, MetricsPort int
}

// tunnelIDRe keeps a tunnel id one value of docker ps's comma-joined labels.
var tunnelIDRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// ValidTunnelID reports whether id can name a tunnel.
func ValidTunnelID(id string) bool { return tunnelIDRe.MatchString(id) }

// connectorArgs is the connector's docker command line. The token is only
// in the file it names.
func connectorArgs(s ConnectorSpec) []string {
	return []string{"run", "-d", "--name", connectorName, "--restart", "unless-stopped",
		"--network", "host", "--userns", "host", "--user", strconv.Itoa(s.UID) + ":" + strconv.Itoa(s.GID),
		"--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--memory", "256m", "--pids-limit", "256",
		"--log-opt", "max-size=5m", "--log-opt", "max-file=2",
		"--label", connectorLabel + "=" + s.TunnelID,
		"-v", s.TokenFile + ":/token:ro", "-e", "TUNNEL_TOKEN_FILE=/token",
		ConnectorImage,
		"tunnel", "--no-autoupdate", "--metrics", "127.0.0.1:" + strconv.Itoa(s.MetricsPort), "run",
	}
}

// --- docker calls -------------------------------------------------------------

func (r *Repository) connectorCall(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, connectorCallBound)
	defer cancel()
	return r.connectorDocker(ctx, args...)
}

// findConnector asks Docker for the container of the connector's exact name:
// its id ("" when there is none), the image it was made from and the tunnel
// its label names. ErrForeignContainer when it has no such label.
func (r *Repository) findConnector(ctx context.Context) (id, image, tunnelID string, err error) {
	out, err := r.connectorCall(ctx, "container", "inspect", "--format", "{{.Id}} {{.Config.Image}} {{json .Config.Labels}}", connectorName)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such container") {
			return "", "", "", nil
		}
		return "", "", "", fmt.Errorf("look for the connector container: %w", err)
	}
	id, rest, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	image, raw, _ := strings.Cut(rest, " ")
	var labels map[string]string
	if err := json.Unmarshal([]byte(raw), &labels); err != nil || id == "" {
		return "", "", "", errors.New("look for the connector container: unexpected answer from docker")
	}
	tunnelID, ours := labels[connectorLabel]
	if !ours {
		return "", "", "", ErrForeignContainer
	}
	return id, image, tunnelID, nil
}

// refuseRootless asks docker info once, until it answered.
func (r *Repository) refuseRootless(ctx context.Context) error {
	r.connMu.Lock()
	known, rootless := r.rootlessKnown, r.rootless
	r.connMu.Unlock()
	if !known {
		out, err := r.connectorCall(ctx, "info", "--format", "{{json .SecurityOptions}}")
		if err != nil {
			return fmt.Errorf("docker info: %w", err)
		}
		rootless = bytes.Contains(out, []byte("name=rootless"))
		r.connMu.Lock()
		r.rootlessKnown, r.rootless = true, rootless
		r.connMu.Unlock()
	}
	if rootless {
		return ErrRootlessDocker
	}
	return nil
}

// StartConnector runs the connector, replacing the one of ours that has its
// name. The image is pulled first, so a failed pull leaves that one running.
func (r *Repository) StartConnector(ctx context.Context, s ConnectorSpec) error {
	if !ValidTunnelID(s.TunnelID) {
		return errors.New("invalid tunnel id")
	}
	if err := r.refuseRootless(ctx); err != nil {
		return err
	}
	if _, _, _, err := r.findConnector(ctx); err != nil {
		return err
	}
	if _, err := r.connectorCall(ctx, "image", "inspect", "--format", "{{.Id}}", ConnectorImage); err != nil {
		if _, err := r.connectorDocker(ctx, "pull", "--quiet", ConnectorImage); err != nil {
			return fmt.Errorf("pull the cloudflared image: %w", err)
		}
	}
	r.setConnector(dockerPS{}, false)
	// Asked again: the pull may have taken minutes.
	id, previous, _, err := r.findConnector(ctx)
	if err != nil {
		return err
	}
	if id != "" {
		if _, err := r.connectorCall(ctx, "rm", "-f", id); err != nil {
			return fmt.Errorf("remove the previous connector: %w", err)
		}
	}
	if _, err := r.connectorDocker(ctx, connectorArgs(s)...); err != nil {
		// docker run may have left a container it created.
		r.setConnector(dockerPS{}, false)
		return fmt.Errorf("run cloudflared: %w", err)
	}
	r.setConnector(runningConnector(s.TunnelID), true)
	r.removeConnectorImage(ctx, previous)
	return nil
}

// removeConnectorImage removes the image a replaced connector of ours was made
// from, an earlier pin, so small disks don't collect them. Best effort: Docker
// refuses while a container uses it, and one that also has a tag is left,
// since removing the pin would take the tag with it.
func (r *Repository) removeConnectorImage(ctx context.Context, image string) {
	if image == ConnectorImage || !strings.HasPrefix(image, connectorImageRepo+":") || !strings.Contains(image, "@sha256:") {
		return
	}
	out, err := r.connectorCall(ctx, "image", "inspect", "--format", "{{json .RepoTags}}", image)
	var tags []string
	if err == nil {
		err = json.Unmarshal(out, &tags)
	}
	if err == nil {
		// The containerd image store lists the pin itself here.
		if slices.ContainsFunc(tags, func(t string) bool { return !strings.Contains(t, "@") }) {
			return
		}
		_, err = r.connectorCall(ctx, "image", "rm", image)
	}
	if err != nil {
		r.log.Info("the previous cloudflared image was not removed", "image", image, "error", err)
	}
}

// ResumeConnector starts our stopped connector container.
func (r *Repository) ResumeConnector(ctx context.Context) error {
	r.setConnector(dockerPS{}, false)
	id, _, tunnelID, err := r.findConnector(ctx)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("the connector container is gone")
	}
	if _, err := r.connectorCall(ctx, "start", id); err != nil {
		return fmt.Errorf("start cloudflared: %w", err)
	}
	r.setConnector(runningConnector(tunnelID), true)
	return nil
}

// RemoveConnector removes the connector of tunnelID; one of another tunnel
// (or none) is left as it is.
func (r *Repository) RemoveConnector(ctx context.Context, tunnelID string) error {
	r.setConnector(dockerPS{}, false)
	id, _, label, err := r.findConnector(ctx)
	if err != nil {
		return err
	}
	if id == "" || label != tunnelID {
		return nil
	}
	if _, err := r.connectorCall(ctx, "rm", "-f", id); err != nil {
		return fmt.Errorf("remove the connector: %w", err)
	}
	r.setConnector(dockerPS{}, true)
	return nil
}

// --- the connector's state ----------------------------------------------------

// setConnector records what a change of ours made of the connector: known,
// or not known until the next docker ps. A ps already under way is ignored
// either way, since it may have looked before the change.
func (r *Repository) setConnector(c dockerPS, known bool) {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	r.connGen++
	r.conn, r.connOK = c, known
}

// runningConnector is the container docker has just started.
func runningConnector(tunnelID string) dockerPS {
	return dockerPS{Names: connectorName, State: "running", Labels: connectorLabel + "=" + tunnelID}
}

// connectorGen numbers the connector's changes, read before a docker ps.
func (r *Repository) connectorGen() int {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	return r.connGen
}

// noteConnector remembers what a docker ps of every container, begun at
// gen, says about the connector; psErr is its failure.
func (r *Repository) noteConnector(gen int, out []byte, psErr error) {
	var found dockerPS
	for _, line := range bytes.Split(out, []byte("\n")) {
		if psErr != nil {
			break
		}
		if !bytes.Contains(line, []byte(connectorName)) {
			continue
		}
		var c dockerPS
		if psErr = json.Unmarshal(line, &c); psErr == nil && c.Names == connectorName && hasLabel(c.Labels, connectorLabel) {
			found = c
		}
	}
	r.connMu.Lock()
	defer r.connMu.Unlock()
	if gen != r.connGen {
		return // it began before the connector last changed
	}
	r.conn, r.connOK = found, psErr == nil
}

// ConnectorState is our connector container as the status report's last
// docker ps saw it: its tunnel and Docker's state word, both "" when there
// is none; a change of ours counts at once. ok is false when that isn't
// known: the ps failed, or a change of ours did.
func (r *Repository) ConnectorState() (id, state string, ok bool) {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	if !r.connOK {
		return "", "", false
	}
	return labelValue(r.conn.Labels, connectorLabel), r.conn.State, true
}

// --- what the apps publish ----------------------------------------------------

// TunnelApps reads every app's tunnel hostnames with the host ports they
// lead to, sorted by app id; an app that publishes nothing has no routes. An
// app whose configuration can't be read whole is left out, and complete is
// false: a missing app says nothing about it. A folder without a
// configuration is no app. A hostname whose expose entry has no host port, or
// one another app holds, counts as that.
//
// Every port returned is held (see SetHeldPorts) in the same step that
// checks the app still owns it, so none can go to another app before the
// caller has written it down.
func (r *Repository) TunnelApps() (apps []command.TunnelApp, complete bool) {
	entries, err := r.appFolders() // sorted by name
	if err != nil {
		r.log.Debug("tunnel: read apps", "error", err)
		return nil, false
	}
	complete = true
	for _, e := range entries {
		app, err := r.tunnelApp(e.Name())
		if errors.Is(err, errNoApp) {
			continue
		}
		if err != nil {
			r.log.Debug("tunnel: app left out of the report", "app_id", e.Name(), "error", err)
			complete = false
			continue
		}
		apps = append(apps, app)
	}
	return apps, complete
}

// errNoApp: a folder in apps-data without a configuration.
var errNoApp = errors.New("not an app")

func (r *Repository) tunnelApp(appID string) (command.TunnelApp, error) {
	app := command.TunnelApp{AppID: appID, Routes: []command.TunnelRoute{}}
	// A save writes config.json before it gives out the ports.
	ctx, cancel := context.WithTimeout(context.Background(), tunnelReadWait)
	defer cancel()
	unlock, err := r.lockApp(ctx, appID)
	if err != nil {
		return app, err
	}
	defer unlock()
	raw, err := os.ReadFile(filepath.Join(r.appDataDir(appID), configRel))
	if errors.Is(err, fs.ErrNotExist) {
		return app, errNoApp
	}
	if err != nil {
		return app, err
	}
	ing, err := model.ParseIngress(raw)
	if err != nil {
		return app, err
	}
	if ing == nil {
		return app, nil
	}
	if err := ing.Validate(); err != nil {
		return app, err
	}
	ports, _, err := model.ParsePorts(raw)
	if err != nil {
		return app, err
	}
	var meta struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return app, err
	}
	if meta.Name == "" {
		meta.Name = appID
	}

	r.portMu.Lock()
	defer r.portMu.Unlock()
	if err := r.loadPortIndexLocked(); err != nil {
		return app, err
	}
	for _, d := range ing.Domains {
		if d.Via != model.ViaCloudflare {
			continue
		}
		port := d.UpstreamPort
		if d.Expose != "" {
			entry := d.Expose + "/http"
			p, ok := ports[entry]
			if !ok {
				return app, fmt.Errorf("%s has no host port for %s", entry, d.Domain)
			}
			if r.portIndex[p.Host] != (portOwner{appID: appID, entry: entry}) {
				return app, fmt.Errorf("port %d of %s is not the app's", p.Host, entry)
			}
			port = p.Host
		}
		app.Routes = append(app.Routes, command.TunnelRoute{Hostname: strings.ToLower(d.Domain), Port: port})
	}
	for _, rt := range app.Routes {
		if _, held := r.heldPorts[rt.Port]; !held {
			if r.heldPorts == nil {
				r.heldPorts = map[int]string{}
			}
			r.heldPorts[rt.Port] = meta.Name
		}
	}
	return app, nil
}

// AppName is the app's name, its id when it can't be read.
func (r *Repository) AppName(appID string) string { return r.appName(r.appDataDir(appID), appID) }

// OnAppDelete sets what is told of an app right before its folder is removed,
// with the app's file lock held. Set before commands are served.
func (r *Repository) OnAppDelete(fn func(appID string)) { r.onAppDelete = fn }

// OnAppCommit sets what is told that an app's files were committed, before
// they are deployed: a deploy may pull images for a long time. It runs with
// the app's operation lock held but not its file lock, so the app can be read
// at once; it must not wait. A change that fails after its commit may not be
// told of. Set before commands are served.
func (r *Repository) OnAppCommit(fn func()) { r.onAppCommit = fn }

func (r *Repository) appCommitted() {
	if r.onAppCommit != nil {
		r.onAppCommit()
	}
}

// AppGone reports whether nothing is left of an app: no folder, or one whose
// configuration a delete removed already. False while the apps folder is
// missing.
func (r *Repository) AppGone(appID string) bool {
	if r.CheckAppsFolder() != nil {
		return false
	}
	_, err := os.Stat(filepath.Join(r.appDataDir(appID), configRel))
	return errors.Is(err, fs.ErrNotExist)
}

// removeAppDir removes an app's folder, announced (OnAppDelete) in one step
// with it, so no report reads the app in between. It takes no context: the
// app's containers are gone by then, whoever still waits for the delete. With
// an error, untouched says that nothing of the folder was removed.
func (r *Repository) removeAppDir(appID string) (untouched bool, err error) {
	unlock, _ := r.lockApp(context.Background(), appID)
	defer unlock()
	dir := r.appDataDir(appID)
	git := filepath.Join(dir, ".git")
	history := countEntries(git)
	defer r.IndexChanged() // also when only a part could be removed
	if r.onAppDelete != nil {
		r.onAppDelete(appID)
	}
	// The history goes first: an app that has one but no configuration is
	// listed as unreadable, and a delete cut short must not leave that.
	if err := os.RemoveAll(git); err != nil {
		return countEntries(git) == history, err
	}
	return false, os.RemoveAll(dir)
}

// deleteRemovedNothing settles the list of deleted apps after a delete that
// failed before it removed anything; listed says that it put the id there. A
// whole app goes off the list, and can be saved again. One that an earlier
// delete removed a part of is on it, though that one may not have been able to
// put it there (a full disk). Of an app that isn't here the list says what it
// did before.
func (r *Repository) deleteRemovedNothing(appID string, listed bool) {
	_, err := os.Lstat(r.appDataDir(appID))
	switch {
	case r.appWhole(appID), listed && errors.Is(err, fs.ErrNotExist):
		r.dropDeletedApp(appID)
	case !listed && err == nil:
		_ = r.addDeletedAppLate(appID) // no write when it is there
	}
}

// appWhole says whether an app has lost nothing to a delete yet. The history goes
// first (removeAppDir), so one that reads, with every file of the last commit,
// is the sign.
func (r *Repository) appWhole(appID string) bool {
	dir := r.appDataDir(appID)
	if _, err := gitCount(dir); err != nil {
		return false
	}
	return gitHeadReads(dir) == nil
}

// countEntries counts the files and folders in dir, itself included.
func countEntries(dir string) int {
	n := 0
	_ = filepath.WalkDir(dir, func(string, fs.DirEntry, error) error { n++; return nil })
	return n
}

// SetHeldPorts replaces the ports that may not be given out, each with the
// name of the app to show: Cloudflare may still route that app's hostname to
// them. The expose entry that has a held port now keeps it; nothing else
// gets it, not even another entry of the same app. The keys AllPorts and
// AwaitDocker hold every port.
func (r *Repository) SetHeldPorts(ports map[int]string) {
	r.portMu.Lock()
	defer r.portMu.Unlock()
	r.heldPorts = make(map[int]string, len(ports))
	for port, name := range ports {
		r.heldPorts[port] = name
	}
}

// heldLocked says whether host is held against the app's expose entry, and
// for which app. The caller holds portMu and has loaded the index.
func (r *Repository) heldLocked(host int, appID, entry string) (name string, held bool) {
	if o, ok := r.portIndex[host]; ok && o == (portOwner{appID: appID, entry: entry}) {
		return "", false
	}
	if name, held = r.heldPorts[host]; !held {
		return "", r.errAllHeldLocked(entry) != nil
	}
	return name, held
}

// errAllHeldLocked says why every port is held; nil when that is not so.
func (r *Repository) errAllHeldLocked(entry string) error {
	if _, ok := r.heldPorts[AwaitDocker]; ok {
		return fmt.Errorf("%s: ports can't be given out yet: Winterflow is waiting for Docker to answer; try again once Docker runs", entry)
	}
	if _, ok := r.heldPorts[AllPorts]; ok {
		return fmt.Errorf("%s: ports can't be given out until Winterflow has checked which ones Cloudflare still uses; check the Cloudflare connection in Settings", entry)
	}
	return nil
}

// errPortHeldLocked refuses a pin on a held port. One that another entry of
// the same app has is let go once a save moved its hostname off it: waiting
// alone may never help.
func (r *Repository) errPortHeldLocked(appID, entry string, port int, name string) error {
	if _, own := r.heldPorts[port]; !own {
		if err := r.errAllHeldLocked(entry); err != nil {
			return err
		}
	}
	if o, ok := r.portIndex[port]; ok && o.appID == appID {
		return fmt.Errorf("%w: %s: port %d belongs to %s of this app, and a Cloudflare hostname leads there or did until just now; leave %s on another port in this save, and give it port %d a few minutes after %s has left that port",
			ErrPortTaken, entry, port, o.entry, entry, port, o.entry)
	}
	if name == "" {
		return fmt.Errorf("%w: %s: port %d may still be used by a Cloudflare hostname; try again in a few minutes", ErrPortTaken, entry, port)
	}
	return fmt.Errorf("%w: %s: port %d is still reserved for a Cloudflare hostname of the app %s; try again in a few minutes", ErrPortTaken, entry, port, name)
}
