package dockercompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

// SaveApp persists an app into its git-backed folder and brings the
// deployment up. The folder IS the deployment: compose runs in it directly.
// Every save is a commit; the commit hash is returned as the revision.
func (r *Repository) SaveApp(ctx context.Context, app command.AppPayload) (string, error) {
	hash, _, err := r.SaveAppResult(ctx, app, false)
	return hash, err
}

// SaveAppDraft persists and commits without deploying: the commit becomes a
// draft sitting ahead of the deployed mark until the user deploys it.
func (r *Repository) SaveAppDraft(ctx context.Context, app command.AppPayload) (string, error) {
	hash, _, err := r.SaveAppResult(ctx, app, true)
	return hash, err
}

// SaveAppResult is SaveApp (or, draft, SaveAppDraft) with the save's
// warnings.
func (r *Repository) SaveAppResult(ctx context.Context, app command.AppPayload, draft bool) (string, []string, error) {
	return r.SaveAppChecked(ctx, command.SaveAppRequest{App: app, Draft: draft})
}

// SaveAppChecked is the whole app.save: refused when it was based on an old
// read or would bring a deleted app back (checkSave). It holds the app's
// operation lock for the whole run (check, save and compose up), giving up
// after the busy wait.
func (r *Repository) SaveAppChecked(ctx context.Context, in command.SaveAppRequest) (string, []string, error) {
	app := in.App
	unlock, err := r.lockForMutation(ctx, app.AppID)
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	end, err := r.beginOp(app.AppID)
	if err != nil {
		return "", nil, err
	}
	defer end()
	if command.IsLocalOrigin(ctx) {
		// Before checkSave, which would call the app changed and ask for a
		// reload that can't help.
		if _, _, err := r.storedCloudOwned(app.AppID); err != nil {
			return "", nil, err
		}
	}
	if err := r.checkSave(in); err != nil {
		return "", nil, err
	}
	if err := r.checkLocal(ctx, app.AppID, localSave, &in.App); err != nil {
		return "", nil, err
	}
	hash, warnings, err := r.save(in, command.IsLocalOrigin(ctx))
	if err != nil {
		return hash, warnings, err
	}
	r.appCommitted()
	if in.Draft {
		return hash, warnings, nil
	}
	if err := r.composeUp(ctx, app.AppID); err != nil {
		return "", warnings, fmt.Errorf("docker compose up: %w", err)
	}
	r.markDeployed(app.AppID, hash)
	return hash, warnings, nil
}

// DeployedRevision returns the last successfully deployed commit ("" when
// unknown — the app predates the mark or has never been deployed).
func (r *Repository) DeployedRevision(appID string) string {
	sha, _ := readDeployedMark(r.appDataDir(appID))
	return sha
}

// markDeployed records a successful deploy; failures only log (the deploy
// itself succeeded).
func (r *Repository) markDeployed(appID, sha string) {
	if sha == "" {
		if head, err := gitLog(r.appDataDir(appID)); err == nil && len(head) > 0 {
			sha = head[0].Hash
		}
	}
	if sha == "" {
		return
	}
	if err := writeDeployedMark(r.appDataDir(appID), sha); err != nil {
		r.log.Warn("failed to record deployed revision", "app_id", appID, "error", err)
	}
}

// saveWithoutDeploy is SaveApp minus the compose invocation: write the store,
// commit, materialize secrets and shared variables, and fix the symlink.
// Split out so the full persistence path is testable without Docker.
func (r *Repository) saveWithoutDeploy(app command.AppPayload) (string, error) {
	hash, _, err := r.save(command.SaveAppRequest{App: app}, false)
	return hash, err
}

// save is saveWithoutDeploy with the warnings of the save: backup settings
// dropped because the compose file no longer has their backup, a source that
// could not be fetched. The save is recorded once it is committed
// (recordSave), so its editor can correct it when what follows fails. Shared
// variables are rendered too, but not for a draft: it deploys nothing, so its
// shared files (and stale flag) stay as deployed. local is whether the save is
// from the local UI of a server connected to the cloud.
//
// A git-sourced app's upstream is synced first, before the app's lock is
// taken (the clone or fetch can take minutes and must not hold up the other
// writers of the app's files); the files are then written and committed in one
// step under it.
func (r *Repository) save(in command.SaveAppRequest, local bool) (hash string, warnings []string, err error) {
	app := in.App
	dir := r.appDataDir(app.AppID)
	defer func() { err = withoutDir(err, dir) }()
	// The pins the save carries: without a ports key, the stored ones stay.
	pins, pinsSent, err := model.ParsePorts(app.Config)
	if err != nil {
		return "", nil, err
	}
	if err := r.CheckAppsFolder(); err != nil {
		return "", nil, err
	}
	spec := payloadSourceSpec(app.Config)
	if spec != nil {
		if err := r.checkOwnSource(dir); err != nil {
			return "", nil, err
		}
	}
	if app, err = r.checkStoredToken(dir, app, spec); err != nil {
		return "", nil, err
	}
	_, statErr := os.Stat(dir)
	created := errors.Is(statErr, fs.ErrNotExist) // this save creates the app's folder
	source := newSourceUndo(dir)
	var undo *saveUndo // of an app that is there made once it is locked
	if created {
		undo = &saveUndo{dir: dir, created: true}
	}
	unlock := func() {}
	defer func() { unlock(); undo.close() }()
	// A list can show the save from when it starts to write, one that fails
	// too. It is read at the revision this makes, so it is made last, when a
	// refused save is undone.
	listed := false
	defer func() {
		if listed {
			r.IndexChanged()
		}
	}()
	// Every way out before the commit leaves the app as it was: what was done
	// last is undone first.
	refused := func(err error) (string, []string, error) {
		undone := undo.restore()
		if !created {
			undone = errors.Join(undone, r.undoSource(app.AppID, source))
		}
		r.reindexPorts(app.AppID, dir)
		return "", nil, r.notUndone(app.AppID, err, undone)
	}
	sourceWarning := ""
	if spec != nil {
		if sourceWarning, err = r.syncSourceForSave(dir, app, *spec, source); err != nil {
			return refused(sourceErr("sync source", err))
		}
	}

	// One writer of the app's files at a time (a backups update checks its
	// base against them).
	unlock, _ = r.lockApp(context.Background(), app.AppID)
	if err := makeAppDir(dir); err != nil {
		return refused(err)
	}
	if undo, err = r.newSaveUndo(app.AppID, created); err != nil {
		return refused(err)
	}
	if err := gitEnsure(dir); err != nil {
		return refused(fmt.Errorf("init app repo: %w", err))
	}

	r.ensurePortIndex() // before writeAppStore replaces config.json
	prevPorts, err := r.readPorts(dir)
	if err != nil {
		return refused(err)
	}
	if !pinsSent {
		pins = pinnedOnly(prevPorts)
	}
	if err := undo.keep(savedPaths(app)...); err != nil {
		return refused(err)
	}
	listed = true
	store, err := r.writeAppStore(dir, app, undo)
	if err != nil {
		return refused(fmt.Errorf("write app store: %w", err))
	}

	// The x-winterflow block and the backups must be valid against the
	// compose file being saved (for a git-sourced app, the one just pulled),
	// an ingress hostname may only point at one of its http expose entries,
	// and every expose entry gets its host port; nothing is committed if not.
	block, dropped, err := r.cleanBackups(dir)
	if err == nil {
		err = r.applyExpose(app.AppID, dir, app.Config, block, prevPorts, pins)
	}
	if err != nil {
		return refused(err)
	}
	warnings = unsavedWarnings(dir)
	if sourceWarning != "" {
		warnings = append(warnings, sourceWarning)
	}
	warnings = append(warnings, dropped...)

	name := r.appName(dir, app.AppID)
	if local {
		if err := r.requireBase(app.AppID); err != nil {
			return refused(err)
		}
	}
	hash, err = r.gitCommitAll(dir, commitSubject("save "+name, local))
	if err != nil {
		return refused(fmt.Errorf("commit: %w", err))
	}
	r.keepChanges(app.AppID, undo, source)
	r.recordSave(dir, in)

	if !in.Draft {
		err = r.materializeForDeploy(dir, store)
	} else if err = r.materializeSecrets(dir, store); err != nil {
		err = fmt.Errorf("materialize secrets: %w", err)
	}
	// The override file follows the compose files just committed, a draft's
	// too: until the next deploy, every compose command passes it.
	r.refreshComposeOverride(app.AppID, dir)
	if err != nil {
		return "", nil, err
	}
	if _, err := ensureAppSymlink(r.cfg.GetAppsDir(), "apps-data", app.AppID, name); err != nil {
		r.log.Warn("failed to update app symlink", "app_id", app.AppID, "error", err)
	}
	return hash, warnings, nil
}

// makeAppDir makes an app's folder inside the apps folder (an existing one
// is fine), never the apps folder itself.
func makeAppDir(dir string) error {
	err := os.Mkdir(dir, 0o755)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ErrAppsFolderMissing
	case err == nil || errors.Is(err, fs.ErrExist):
		return nil
	}
	return err
}

// payloadSourceSpec is the source configuration of the config blob a save
// carries; nil for an editor-authored app (or an unreadable blob, which
// writeAppStore and cleanBackups then report).
func payloadSourceSpec(config []byte) *sourceSpec {
	var cfg map[string]any
	if json.Unmarshal(config, &cfg) != nil {
		return nil
	}
	return sourceFromConfig(cfg)
}

// errTokenHost refuses to use a stored access token for another server.
var errTokenHost = errors.New("The repository address changed. Enter the access token again.")

// checkStoredToken settles what becomes of the stored access token in a save
// that keeps it (the placeholder). It is sent only to the server it was
// entered for: whoever can edit the app could have it sent to their own. So
// it stays while the repository does not leave that server, and is dropped
// (from the payload returned) when the new address takes no token, so that no
// chain of saves can carry it on to another. Any other save has to bring the
// token again. spec is nil for a save without a repository.
func (r *Repository) checkStoredToken(dir string, app command.AppPayload, spec *sourceSpec) (command.AppPayload, error) {
	if app.Source == nil || string(app.Source.Token) != command.EncryptedPlaceholder || loadSecretStore(dir).SourceToken == "" {
		return app, nil
	}
	stored := r.appSourceSpec(dir)
	if spec != nil && stored != nil && spec.RepoURL == stored.RepoURL {
		return app, nil
	}
	if spec == nil || !takesToken(spec.RepoURL) {
		source := *app.Source
		source.Token = nil
		app.Source = &source
		return app, nil
	}
	if stored == nil || !takesToken(stored.RepoURL) || !sameHost(stored.RepoURL, spec.RepoURL) {
		return app, errTokenHost
	}
	return app, nil
}

// undoSource takes back what a sync did, for a save or rollback that fails
// after it.
func (r *Repository) undoSource(appID string, undo *sourceUndo) error {
	unlock, _ := r.lockSource(context.Background(), appID)
	defer unlock()
	return undo.undo()
}

// keepChanges ends the undo of a save or rollback that is committed.
func (r *Repository) keepChanges(appID string, undo *saveUndo, source *sourceUndo) {
	if err := errors.Join(undo.discard(), source.forget()); err != nil {
		r.log.Warn("remove the files kept for an undo", "app_id", appID, "error", err)
	}
}

// syncSourceForSave syncs the upstream of the app being saved and pins its
// head, so source.lock lands in the save's commit. It runs before the app's
// lock is taken, on the source's own (see lockSource), with the token the
// payload carries (the stored one for the placeholder) as writeAppStore will
// store it.
//
// When the fetch fails (no internet) and the app already runs from this
// repository and branch, the save goes on with the commit it has, and warning
// says so.
func (r *Repository) syncSourceForSave(dir string, app command.AppPayload, spec sourceSpec, undo *sourceUndo) (warning string, err error) {
	token := ""
	if app.Source != nil {
		ct := string(app.Source.Token)
		if ct == command.EncryptedPlaceholder {
			ct = loadSecretStore(dir).SourceToken
		}
		token = r.decryptSourceToken(ct)
	}
	if err := makeAppDir(dir); err != nil {
		return "", err
	}
	unlock, _ := r.lockSource(context.Background(), app.AppID)
	defer unlock()
	_, err = r.ensureSource(context.Background(), dir, spec, token, "", undo)
	if !errors.Is(err, errSourceFetch) {
		return "", err
	}
	stored := r.appSourceSpec(dir)
	if stored == nil || stored.RepoURL != spec.RepoURL || stored.Branch != spec.Branch {
		return "", err
	}
	lock := undo.lockWas()
	if repo, oerr := openRepo(dir); oerr != nil || !hasCommit(repo, lock.SHA) {
		return "", err
	}
	// Its files need not all be there: an update can have been cut off.
	if _, err := r.ensureSource(context.Background(), dir, spec, token, lock.SHA, undo); err != nil {
		return "", err
	}
	r.log.Warn("source fetch failed, saving with the commit on the server", "app_id", app.AppID, "sha", lock.SHA, "error", err)
	return fmt.Sprintf("The repository could not be fetched, so the app was saved with the commit already on the server (%.8s). %s",
		lock.SHA, command.ExternalSentence("The error was", strings.ReplaceAll(err.Error(), redactedURL(spec.RepoURL), "the repository"))), nil
}

// savedPaths are the committed-state files writeAppStore writes for app
// (secret files are written only after the commit).
func savedPaths(app command.AppPayload) []string {
	out := []string{configRel, secretsRel, envRel, gitignoreRel}
	for _, f := range app.Files {
		if f.Encrypted {
			continue
		}
		if rel, err := safeRel(f.ItemName()); err == nil {
			out = append(out, rel)
		}
	}
	return out
}

// Revisions returns the app's git history (newest first) and the current HEAD.
func (r *Repository) Revisions(ctx context.Context, appID string) ([]command.RevisionInfo, string, error) {
	dir := r.appDataDir(appID)
	if _, err := os.Stat(dir); err != nil {
		return nil, "", fmt.Errorf("app %s not found", appID)
	}
	log, err := gitLog(dir)
	if err != nil {
		return nil, "", err
	}
	out := make([]command.RevisionInfo, 0, len(log))
	for _, c := range log {
		out = append(out, command.RevisionInfo{Hash: c.Hash, Subject: c.Subject, Timestamp: c.Timestamp})
	}
	current := ""
	if len(log) > 0 {
		current = log[0].Hash
	}
	return out, current, nil
}

// Rollback restores the given commit's tree as a NEW commit (history stays
// linear), re-materializes secrets from the restored store, and redeploys.
// Returns the new HEAD hash.
func (r *Repository) Rollback(ctx context.Context, appID, hash string) (string, error) {
	unlock, err := r.lockForMutation(ctx, appID)
	if err != nil {
		return "", err
	}
	defer unlock()
	end, err := r.beginOp(appID)
	if err != nil {
		return "", err
	}
	defer end()
	if err := r.checkLocalRollback(ctx, appID, hash); err != nil {
		return "", err
	}
	newHead, err := r.rollbackWithoutDeploy(appID, hash, command.IsLocalOrigin(ctx))
	if err != nil {
		return "", withoutDir(err, r.appDataDir(appID))
	}
	r.appCommitted()
	if err := r.composeUp(ctx, appID); err != nil {
		return "", fmt.Errorf("docker compose up: %w", err)
	}
	r.markDeployed(appID, newHead)
	return newHead, nil
}

// rollbackWithoutDeploy restores the commit, commits the restored tree, and
// re-materializes secrets — everything except bringing containers up.
func (r *Repository) rollbackWithoutDeploy(appID, hash string, local bool) (string, error) {
	unlock, _ := r.lockApp(context.Background(), appID)
	defer unlock()
	dir := r.appDataDir(appID)
	if _, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("app %s not found", appID)
	}
	if local { // before anything is touched
		if err := r.requireBase(appID); err != nil {
			return "", err
		}
	}
	r.ensurePortIndex() // before the restored revision's config.json replaces the current
	source := newSourceUndo(dir)
	undo, err := r.newSaveUndo(appID, false)
	if err != nil {
		return "", err
	}
	defer undo.close()
	defer r.IndexChanged() // also one that fails: a list may have been read meanwhile
	// Every way out before the commit leaves the app as it was: what was done
	// last is undone first.
	refused := func(err error) (string, error) {
		undone := errors.Join(r.undoSource(appID, source), undo.restore())
		r.reindexPorts(appID, dir)
		return "", r.notUndone(appID, err, undone)
	}
	if err := gitRestore(dir, hash, undo); err != nil {
		return refused(sourceErr("restore "+hash, err))
	}
	// Git-sourced app: the restored lock names the SHA that was deployed at
	// that revision — put source/ back exactly there.
	if spec := r.appSourceSpec(dir); spec != nil {
		if lock, ok := readSourceLock(dir); ok {
			unlockSource, _ := r.lockSource(context.Background(), appID)
			_, err := r.ensureSource(context.Background(), dir, *spec, r.sourceTokenPlaintext(dir), lock.SHA, source)
			unlockSource()
			if err != nil {
				return refused(sourceErr("restore source", err))
			}
		}
	}
	// The restored revision's ports come back where no other app took them
	// meanwhile (a pin another app holds refuses the rollback).
	if err := r.restorePorts(appID, dir); err != nil {
		return refused(err)
	}
	short := hash
	if len(short) > 8 {
		short = short[:8]
	}
	newHead, err := r.gitCommitAll(dir, commitSubject("rollback to "+short, local))
	if err != nil {
		return refused(fmt.Errorf("commit rollback: %w", err))
	}
	r.keepChanges(appID, undo, source)
	err = r.materializeForDeploy(dir, loadSecretStore(dir))
	r.refreshComposeOverride(appID, dir)
	if err != nil {
		return "", err
	}
	// The restored config may carry a different name — keep the symlink true.
	if _, err := ensureAppSymlink(r.cfg.GetAppsDir(), "apps-data", appID, r.appName(dir, appID)); err != nil {
		r.log.Warn("failed to update app symlink", "app_id", appID, "error", err)
	}
	return newHead, nil
}

// StatusReport is the apps.status body: container status for every app the
// agent has, using ONE `docker ps` invocation for all of them (grouped by the
// compose project label) — this runs on a timer forever, so per-app compose
// forks are off the table. An exec failure fails the whole collection: the
// reporter skips the tick rather than flooding "unknown" while Docker
// restarts. Each app's stale names come with the shared-variables revision
// they were computed against (one consistent pair), so the API never reads a
// just-applied revision beside the previous snapshot's stale set.
//
// While the apps folder is missing the report goes on with no app in it, and
// whatever docker ps says: it is the agent's pulse, and the API takes no app
// for gone because a report does not name it (only a list does that).
func (r *Repository) StatusReport(ctx context.Context) (command.GetAppsStatusResponse, error) {
	entries, err := r.appFolders()
	missing := errors.Is(err, ErrAppsFolderMissing)
	if err != nil && !missing {
		return command.GetAppsStatusResponse{}, err
	}

	byProject, err := r.dockerPSByProject(ctx)
	if err != nil && !missing {
		return command.GetAppsStatusResponse{}, err
	}

	out := make([]command.AppStatus, 0, len(entries))
	for _, e := range entries {
		appID := e.Name()
		cs := toContainerStatuses(byProject[projectName(appID)])
		out = append(out, command.AppStatus{
			AppID:      appID,
			StatusCode: aggregateStatus(cs),
			Containers: cs,
		})
	}
	apps, rev := r.withStale(out)
	index := r.IndexRev()
	return command.GetAppsStatusResponse{Apps: apps, VarsRevision: &rev, RunsRev: r.runsRev(), IndexRev: &index}, nil
}

// ListApps returns the apps present on disk (the agent's filesystem is the
// source of truth) and heals the human-readable symlinks in apps/ as a side
// effect of every complete listing. Version is the app's commit count. An app
// whose configuration can't be read is named in unreadable: it is there, and
// leaving it out silently would read as deleted. Without the apps folder the
// list is an error, never empty.
func (r *Repository) ListApps(ctx context.Context) (apps []model.App, unreadable []string, err error) {
	entries, err := r.appFolders()
	if err != nil {
		return nil, nil, err
	}

	names := map[string]string{}
	apps = make([]model.App, 0, len(entries))
	for _, e := range entries {
		appID := e.Name()
		dir := r.appDataDir(appID)
		_, raw, err := r.readAppConfig(dir)
		if errors.Is(err, fs.ErrNotExist) {
			if _, herr := gitHead(dir); noCommit(herr) {
				continue // never committed: no app (yet), e.g. a clone in progress
			}
		}
		var app model.App
		if err == nil {
			err = json.Unmarshal(raw, &app)
		}
		if err != nil {
			r.log.Warn("failed to read app config", "app_id", appID, "error", err)
			unreadable = append(unreadable, appID)
			continue
		}
		app.ID = appID // dir name is authoritative
		if n, err := r.commitCount(appID, dir); err == nil {
			app.Version = strconv.Itoa(n)
		}
		apps = append(apps, app)
		names[appID] = app.Name
	}

	// A disk that went away during the walk leaves apps out as not committed.
	if err := r.CheckAppsFolder(); err != nil {
		return nil, nil, err
	}

	// Healing removes the links of apps it is not given.
	if len(unreadable) == 0 && !r.keepAppLinks() {
		if err := healAppSymlinks(r.cfg.GetAppsDir(), "apps-data", names); err != nil {
			r.log.Warn("failed to heal app symlinks", "error", err)
		}
	}
	return apps, unreadable, nil
}

// appSourceSpec reads the app's source configuration from the committed
// config blob; nil for editor-authored apps.
func (r *Repository) appSourceSpec(dir string) *sourceSpec {
	cfg, _, err := r.readAppConfig(dir)
	if err != nil {
		return nil
	}
	return sourceFromConfig(cfg)
}

// refreshSourceWithoutDeploy fetches the upstream and, when its head moved,
// re-pins and commits. Returns whether anything changed and the new SHA.
func (r *Repository) refreshSourceWithoutDeploy(appID string, local bool) (bool, string, error) {
	dir := r.appDataDir(appID)
	spec := r.appSourceSpec(dir)
	if spec == nil {
		return false, "", fmt.Errorf("app %s is not git-sourced", appID)
	}
	// What the app's last commit says, not the lock on the disk: that one has
	// moved already when an update's commit failed, and nothing is deployed
	// before it is committed.
	prev := r.committedSource(appID, dir)
	unlockSource, _ := r.lockSource(context.Background(), appID)
	sha, err := r.ensureSource(context.Background(), dir, *spec, r.sourceTokenPlaintext(dir), "", nil)
	unlockSource()
	if err != nil {
		return false, "", err
	}
	if sha == prev {
		return false, sha, nil
	}
	short := sha
	if len(short) > 8 {
		short = short[:8]
	}
	// The commit stages everything, so it is made under the app's lock, with
	// no writer between its files and its own commit: it would otherwise take
	// in that writer's half-written files, and two go-git writes to one
	// repository can corrupt its index. It waits without a deadline: the
	// holders are bounded.
	unlock, _ := r.lockApp(context.Background(), appID)
	defer unlock()
	// The upstream compose file may add or drop expose entries. A failure
	// here is left for the deploy to report: source/ has moved already.
	r.ensurePortIndex()
	defer r.IndexChanged()
	if spec, err := r.appSpec(dir); err != nil {
		r.log.Warn("source update: read x-winterflow", "app_id", appID, "error", err)
	} else if ports, err := r.readPorts(dir); err != nil {
		r.log.Warn("source update: read ports", "app_id", appID, "error", err)
	} else if err := r.syncPorts(appID, dir, spec.Expose, ports, pinnedOnly(ports)); err != nil {
		r.log.Warn("source update: allocate ports", "app_id", appID, "error", err)
	}
	if local {
		if err := r.requireBase(appID); err != nil {
			r.refreshComposeOverride(appID, dir) // source/ moved already
			return false, "", err
		}
	}
	_, err = r.gitCommitAll(dir, commitSubject("update source to "+short, local))
	r.refreshComposeOverride(appID, dir) // source/ moved either way
	if err != nil {
		return false, "", fmt.Errorf("commit source update: %w", err)
	}
	return true, sha, nil
}

// defaultPollSeconds is the upstream poll interval when an app doesn't set
// its own.
const defaultPollSeconds = 120

// RefreshDueSources polls every git-sourced app whose auto_update is on and
// whose interval has elapsed; on an upstream advance it re-pins (a commit)
// and redeploys. Returns the ids that were updated. Redeploy failures are
// logged, not fatal — the pin already moved and the next control action or
// poll retries the deploy.
func (r *Repository) RefreshDueSources(ctx context.Context) []string {
	entries, err := r.appFolders()
	if err != nil {
		return nil
	}
	var updated []string
	now := time.Now()
	for _, e := range entries {
		appID := e.Name()
		if r.restoreRunning(appID) {
			continue // polled again once the restore is over
		}
		spec := r.appSourceSpec(filepath.Join(r.cfg.GetAppsDataDir(), appID))
		if spec == nil || !spec.AutoUpdate {
			continue
		}
		interval := time.Duration(spec.PollSeconds) * time.Second
		if interval <= 0 {
			interval = defaultPollSeconds * time.Second
		}
		r.sourceMu.Lock()
		last := r.sourceChecks[appID]
		due := now.Sub(last) >= interval
		if due {
			r.sourceChecks[appID] = now
		}
		r.sourceMu.Unlock()
		if !due {
			continue
		}

		func() {
			// Busy (a reload or a user action holds the app): skip this
			// round rather than stall polling for every other app.
			unlock, err := r.lockForMutation(ctx, appID)
			if err != nil {
				r.log.Info("source poll skipped", "app_id", appID, "error", err)
				return
			}
			defer unlock()
			changed, sha, err := r.refreshSourceWithoutDeploy(appID, false)
			if err != nil {
				r.log.Warn("source poll failed", "app_id", appID, "error", err)
				return
			}
			if !changed {
				return
			}
			r.appCommitted()
			r.log.Info("source updated, redeploying", "app_id", appID, "sha", sha)
			if err := r.deploy(ctx, appID); err != nil {
				r.log.Warn("redeploy after source update failed", "app_id", appID, "error", err)
			}
			updated = append(updated, appID)
		}()
	}
	return updated
}

// appName reads the display name from the committed config, falling back to
// the app id.
func (r *Repository) appName(dir, appID string) string {
	cfg, _, err := r.readAppConfig(dir)
	if err != nil {
		return appID
	}
	if n, _ := cfg["name"].(string); n != "" {
		return n
	}
	return appID
}

// --- compose helpers ------------------------------------------------------

// composeFiles names an app's compose files explicitly, so every invocation
// (and run.sh, and anything appended later) loads exactly them. A git-sourced
// app uses its compose_path inside source/, else the compose file compose
// would find at the repo root. Otherwise, and when the repo has none, it is
// the file compose auto-detects in the app folder plus its override file
// (model.DetectComposeFiles). nil when there is no compose file at all.
func (r *Repository) composeFiles(dir string, spec *sourceSpec) []string {
	if spec != nil {
		if spec.ComposePath != "" {
			if rel, err := safeRel(spec.ComposePath); err == nil {
				return []string{filepath.Join(sourceDirRel, rel)}
			}
		} else if found := model.DetectComposeFiles(fileIn(filepath.Join(dir, sourceDirRel))); found != nil {
			return []string{filepath.Join(sourceDirRel, found[0])}
		}
	}
	return model.DetectComposeFiles(fileIn(dir))
}

// appComposeFiles is composeFiles for the app in dir.
func (r *Repository) appComposeFiles(dir string) []string {
	return r.composeFiles(dir, r.appSourceSpec(dir))
}

// fileIn reports whether a regular file name exists in dir.
func fileIn(dir string) func(name string) bool {
	return func(name string) bool {
		info, err := os.Stat(filepath.Join(dir, name))
		return err == nil && info.Mode().IsRegular()
	}
}

// composeArgs builds the common CLI prefix. Compose and env files are always
// explicit: with -f pointing into source/, compose's implicit project
// directory moves there and would stop auto-loading the app's committed .env.
// Env files load in order — .env.shared, .env.shared.secrets, .env,
// storage.env, .env.secrets — later ones winning: shared values first, so
// the app's own win. The agent-computed storage values sit with the app's
// files, as storages placed them; their WF_STORAGE_/WF_BACKUP_ names are
// reserved on both sides (shared variables may not start with WF_, app
// variables not with WF_STORAGE_/WF_BACKUP_), so no other file can collide
// with them.
//
// The app's backup profiles are passed as on a deploy: a custom backup's
// service only exists for compose while its profile is active.
func (r *Repository) composeArgs(appID string, verb ...string) []string {
	dir := r.appDataDir(appID)
	files := r.appComposeFiles(dir)
	return r.composeArgsFor(appID, files, r.appProfiles(dir, files), verb...)
}

// composeArgsFor is composeArgs with the app's compose files already
// resolved and the profiles to activate (--profile; none: compose's own
// COMPOSE_PROFILES handling). The x-winterflow override file, when there is
// one (every commit and deploy re-renders it), is the last -f.
func (r *Repository) composeArgsFor(appID string, files, profiles []string, verb ...string) []string {
	return r.composeArgsWith(appID, files, profiles, true, verb...)
}

// composeArgsWith is composeArgsFor, passing the override file only with
// override.
func (r *Repository) composeArgsWith(appID string, files, profiles []string, override bool, verb ...string) []string {
	args := []string{"compose", "--project-name", projectName(appID)}
	dir := r.appDataDir(appID)
	for _, f := range files {
		args = append(args, "-f", f)
	}
	for _, f := range []string{envSharedRel, envSharedSecretsRel} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			args = append(args, "--env-file", f)
		}
	}
	args = append(args, "--env-file", envRel)
	for _, rel := range []string{storageEnvRel, envSecretsRel} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err == nil {
			args = append(args, "--env-file", rel)
		}
	}
	// The x-winterflow override file goes last, over every compose file.
	if _, err := os.Stat(filepath.Join(dir, composeOverrideRel)); err == nil && override {
		args = append(args, "-f", composeOverrideRel)
	}
	for _, p := range profiles {
		args = append(args, "--profile", p)
	}
	return append(args, verb...)
}

func (r *Repository) composeRun(ctx context.Context, appID string, verb ...string) error {
	return r.composeExec(ctx, appID, r.composeArgs(appID, verb...))
}

// composeExec runs docker with args in the app's folder.
func (r *Repository) composeExec(ctx context.Context, appID string, args []string) error {
	return r.runCompose(ctx, r.appDataDir(appID), args)
}

// dockerWaitDelay is how long a docker command's pipes may stay open after
// its context ended: `docker compose` runs a plugin as a child that keeps
// the pipes of a killed CLI open, which would hold Wait past the deadline.
const dockerWaitDelay = 5 * time.Second

// dockerCommand is docker with args in dir, bound to ctx.
func dockerCommand(ctx context.Context, dir string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = dir
	cmd.WaitDelay = dockerWaitDelay
	return cmd
}

// dockerIn runs docker with args in dir; the error carries its output.
func dockerIn(ctx context.Context, dir string, args []string) error {
	cmd := dockerCommand(ctx, dir, args)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (r *Repository) composeUp(ctx context.Context, appID string) error {
	// The last line of defence: a restore's own start goes through
	// composeRun, so this refuses only other callers.
	if err := r.refuseDuringRestore(appID); err != nil {
		return err
	}
	dir := r.appDataDir(appID)
	files := r.appComposeFiles(dir)
	// The backups are validated on every deploy: a git-sourced app's compose
	// file changes upstream.
	cfg, err := r.appBackups(dir, files)
	if err != nil {
		return err
	}
	// The storage variables are resolved on every deploy: a storage removed
	// or changed since the last one must not be served stale.
	if err := r.materializeStorageEnv(ctx, dir, files, cfg.backups); err != nil {
		return err
	}
	// The x-winterflow block is applied through its override file, built
	// from the files just read and the env files just written.
	if err := r.writeComposeOverride(dir, cfg.spec); err != nil {
		return err
	}
	// Every enabled sqlite and files backup must reach its data through the
	// app's own mounts.
	if _, err := r.resolveBackups(ctx, appID, files, cfg.backups); err != nil {
		return err
	}
	profiles := r.composeProfiles(dir, cfg.backups)
	// Refresh the manual-run helper alongside every deploy; never fail one on it.
	if err := r.writeRunHelper(appID, files, profiles); err != nil {
		r.log.Warn("write manual-run helper", "app_id", appID, "error", err)
	}
	if err := r.composeExec(ctx, appID, r.composeArgsFor(appID, files, profiles, "up", "-d", "--remove-orphans")); err != nil {
		return err
	}
	return r.stopOffServices(ctx, appID, files, cfg, activeProfiles(dir, profiles))
}

// composeDown is a no-op (nil) if the app dir does not exist. volumes=true
// adds -v (see composeDownVerb).
func (r *Repository) composeDown(ctx context.Context, appID string, volumes bool) error {
	if _, err := os.Stat(r.appDataDir(appID)); err != nil {
		return nil
	}
	// Every profile is activated: down removes all of the project's services,
	// whatever the recipe says or whether it can be read at all. The
	// override file is left out: it only adds ports and environment to the
	// services, which down doesn't need, so a stop or a delete never depends
	// on it.
	dir := r.appDataDir(appID)
	args := r.composeArgsWith(appID, r.appComposeFiles(dir), []string{"*"}, false, composeDownVerb(volumes)...)
	return r.composeExec(ctx, appID, args)
}

func (r *Repository) composeRestart(ctx context.Context, appID string) error {
	if err := r.refuseDuringRestore(appID); err != nil {
		return err
	}
	return r.composeRun(ctx, appID, "restart")
}

func (r *Repository) composePull(ctx context.Context, appID string) error {
	return r.composeRun(ctx, appID, "pull")
}

// dockerPSByProject lists every container on the host in one `docker ps`
// exec and groups the compose-managed ones by compose project name. The
// tunnel connector, which has no project, is remembered on the way
// (ConnectorState), so the list is not filtered.
func (r *Repository) dockerPSByProject(ctx context.Context) (map[string][]composePS, error) {
	gen := r.connectorGen()
	out, err := dockerPSAll(ctx)
	r.noteConnector(gen, out, err)
	if err != nil {
		return nil, err
	}
	return parseDockerPS(out)
}

// dockerPSLabel is dockerPSByProject restricted to containers matching a
// `--filter label=` expression ("key" or "key=value"). It says nothing about
// the connector.
func (r *Repository) dockerPSLabel(ctx context.Context, label string) (map[string][]composePS, error) {
	out, err := dockerPSAll(ctx, "--filter", "label="+label)
	if err != nil {
		return nil, err
	}
	return parseDockerPS(out)
}

// dockerPSAll is `docker ps --all` as NDJSON, with extra arguments.
func dockerPSAll(ctx context.Context, extra ...string) ([]byte, error) {
	args := append([]string{"ps", "--all", "--no-trunc", "--format", "json"}, extra...)
	return exec.CommandContext(ctx, "docker", args...).Output()
}

// projectName derives a stable docker compose project name from an app id.
func projectName(appID string) string {
	return wfProjectPrefix + filepath.Base(appID)
}
