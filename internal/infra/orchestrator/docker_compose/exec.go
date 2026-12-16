package dockercompose

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"winterflow/internal/domain/backup/recipe"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/compose/xwinterflow"
	"winterflow/internal/infra/dockerapi"
	"winterflow/internal/infra/execrun"
	"winterflow/pkg/crypto"
)

// ErrRunsLive is why the agent does not update itself: its exit would leave
// the app commands that are running unwatched. The error lists the runs.
var ErrRunsLive = errors.New("commands are running")

// ErrExecUnavailable answers the exec commands on an agent whose Docker
// endpoint is not a local unix socket (the runs talk to the daemon's API
// directly).
var ErrExecUnavailable = errors.New("commands cannot run on this server: its Docker endpoint is not a local unix socket")

// ErrExecEndpointUnknown answers the exec commands on an agent that could
// not find its Docker endpoint when it started (the daemon was down, say):
// it is looked up once, at start.
var ErrExecEndpointUnknown = errors.New("commands cannot run on this server: the Docker endpoint could not be found when the agent started; restart the agent")

// execStopBound bounds stopping an app's live runs before a delete takes its
// containers and volumes away.
const execStopBound = 30 * time.Second

// EnableExec resolves the Docker endpoint the CLI uses and, when it is a
// unix socket, sets up the run registry on it (life is the agent's
// lifetime: runs end with it) and sweeps the runs a previous agent left
// live, which takes at most a minute. Call it once, before commands are
// dispatched. Without a usable endpoint the exec commands answer why.
func (r *Repository) EnableExec(life context.Context) {
	r.enableExec(life, func() (string, error) { return dockerapi.ResolveEndpoint(os.Getenv, dockerStdout) })
}

func (r *Repository) enableExec(life context.Context, resolve func() (string, error)) {
	socket, err := resolve()
	if err != nil {
		if errors.Is(err, dockerapi.ErrNotUnixSocket) {
			r.log.Info("app commands are off: the Docker endpoint is not a unix socket", "error", err)
			r.execOff = ErrExecUnavailable
		} else {
			r.log.Warn("app commands are off: the Docker endpoint could not be resolved; restart the agent once Docker runs", "error", err)
			r.execOff = fmt.Errorf("%w (%v)", ErrExecEndpointUnknown, err)
		}
		return
	}
	client := dockerapi.New(socket)
	// Every call pings again until one succeeds, so a daemon that is down
	// now is only logged.
	go func() {
		if err := client.Ping(life); err != nil {
			r.log.Warn("docker ping", "socket", socket, "error", err)
		}
	}()
	r.useExecEngine(life, client, execrun.DockerKiller(dockerCombinedOutput))
	r.exec.Sweep(life)
}

// execUnavailable is why the exec commands are not served (r.exec is nil).
func (r *Repository) execUnavailable() error {
	if r.execOff != nil {
		return r.execOff
	}
	return ErrExecUnavailable
}

// OnExecChange sets the function the run registry publishes each run's
// changes to (execrun.Registry.OnChange); call it before EnableExec. f must
// not block.
func (r *Repository) OnExecChange(f func(command.ExecRunEvent)) {
	r.execOnChange = f
}

// useExecEngine sets up the run registry on eng (tests pass a fake).
func (r *Repository) useExecEngine(life context.Context, eng execrun.Engine, kill execrun.Killer) {
	r.execStore = execrun.NewStore(r.cfg.GetAgentDataDir())
	r.exec = execrun.NewRegistry(life, r.execStore, eng, kill, r.beginExec, r.log)
	if r.execOnChange != nil {
		r.exec.OnChange(r.execOnChange)
	}
}

// dockerStdout runs the docker CLI and returns its stdout
// (dockerapi.ResolveEndpoint's convention).
func dockerStdout(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	return string(out), err
}

// dockerCombinedOutput runs the docker CLI and returns its combined output;
// the error is an *exec.ExitError when it ran and failed
// (execrun.DockerKiller's convention).
func dockerCombinedOutput(ctx context.Context, args []string) ([]byte, error) {
	return exec.CommandContext(ctx, "docker", args...).CombinedOutput()
}

// ExecApp starts a run in one of the app's running containers and answers
// its record: a command the app's compose files declare, with its
// parameters, or a raw argv in one of their services. A known run id
// answers its record first, before the request is read against the compose
// files: a save may since have dropped the command or service it names,
// and a resent start must still find its run.
func (r *Repository) ExecApp(ctx context.Context, in command.ExecRequest) (command.Run, error) {
	if r.exec == nil {
		return command.Run{}, r.execUnavailable()
	}
	if run, ok, err := r.exec.Known(ctx, in.AppID, in.RunID); err != nil || ok {
		return run, err
	}
	if !r.appExists(in.AppID) {
		return command.Run{}, fmt.Errorf("app %s not found", in.AppID)
	}
	start, err := r.execRun(in)
	if err != nil {
		return command.Run{}, err
	}
	start.Project = projectName(in.AppID)
	start.Limits = r.settings.Exec()
	start.Hold = func() (func(), error) { return r.beginExec(in.AppID) }
	return r.exec.Start(ctx, start)
}

// execRun resolves the run a request asks for against the app's compose
// files as they are on disk (the files compose runs with): the record, and
// apart from it the argv and env to execute, secrets decrypted. No error
// quotes a value.
func (r *Repository) execRun(in command.ExecRequest) (execrun.StartInput, error) {
	dir := r.appDataDir(in.AppID)
	files := r.appComposeFiles(dir)
	if len(files) == 0 {
		return execrun.StartInput{}, errors.New("the app has no compose file")
	}
	contents, err := composeContents(dir, files)
	if err != nil {
		return execrun.StartInput{}, fmt.Errorf("read compose files: %w", err)
	}
	run := command.Run{RunID: in.RunID, AppID: in.AppID, StartedBy: in.StartedBy, StartedByUser: in.StartedByUser}
	if in.Command != "" {
		spec, err := xwinterflow.Parse(xwinterflow.ModeApp, contents...)
		if err != nil {
			return execrun.StartInput{}, fmt.Errorf("read the app's commands: %w", err)
		}
		c, ok := spec.Command(in.Command)
		if !ok {
			return execrun.StartInput{}, fmt.Errorf("the app declares no command %q", in.Command)
		}
		secrets := make(map[string]string, len(in.Secrets))
		for _, name := range slices.Sorted(maps.Keys(in.Secrets)) {
			v, err := r.decryptRunSecret(name, in.Secrets[name])
			if err != nil {
				return execrun.StartInput{}, err
			}
			secrets[name] = v
		}
		res, err := c.Resolve(in.Params, secrets)
		if err != nil {
			return execrun.StartInput{}, err
		}
		if err := command.ValidateArgv(res.Argv); err != nil {
			return execrun.StartInput{}, fmt.Errorf("command %s: %w", c.Name, err)
		}
		env := make([]command.ExecEnv, 0, len(res.Env))
		for _, e := range res.Env {
			env = append(env, command.ExecEnv{Name: e.Name, Value: e.Value, Secret: e.Secret})
		}
		if err := command.ValidatePlainEnv(env); err != nil {
			return execrun.StartInput{}, fmt.Errorf("command %s: %w", c.Name, err)
		}
		// The declaration decides where and as whom it runs (Validate
		// refuses a user or workdir beside a command); the request may only
		// ask for a shorter timeout.
		run.Command, run.Service, run.Argv = c.Name, c.Service, res.RecordArgv
		run.User, run.Workdir = c.User, c.Workdir
		run.TimeoutSeconds = shorterTimeout(c.TimeoutSeconds, in.TimeoutSeconds)
		// Any secret given hides Docker's errors and the container's command
		// lines: one only in the env can still reach a child's.
		run.Variables, run.UsesSecret = runVariables(env), res.UsesSecret || len(in.Secrets) > 0
		return execrun.StartInput{Run: run, Argv: res.Argv, Env: envLines(env)}, nil
	}
	comp, err := recipe.ParseComposeNodes(recipe.DecodeFiles(contents...)...)
	if err != nil {
		return execrun.StartInput{}, fmt.Errorf("read compose files: %w", err)
	}
	if _, ok := comp.Services[in.Service]; !ok {
		return execrun.StartInput{}, fmt.Errorf("the app has no service %q", in.Service)
	}
	env := make([]command.ExecEnv, 0, len(in.Env))
	usesSecret := false
	for _, e := range in.Env {
		if e.Secret {
			v, err := r.decryptRunSecret(e.Name, e.Value)
			if err != nil {
				return execrun.StartInput{}, err
			}
			e.Value, usesSecret = v, true
		}
		env = append(env, e)
	}
	if err := command.ValidatePlainEnv(env); err != nil {
		return execrun.StartInput{}, err
	}
	argv, err := command.ExpandArgv(in.Argv, env)
	if err != nil {
		return execrun.StartInput{}, err
	}
	run.Service, run.Argv = in.Service, slices.Clone(in.Argv)
	run.User, run.Workdir, run.TimeoutSeconds = in.User, in.Workdir, in.TimeoutSeconds
	run.Variables, run.UsesSecret = runVariables(env), usesSecret
	return execrun.StartInput{Run: run, Argv: argv, Env: envLines(env)}, nil
}

// decryptRunSecret decrypts a run's secret with the agent's key. The
// failure names the entry only: the cause's text stays out of the answer.
func (r *Repository) decryptRunSecret(name, ciphertext string) (string, error) {
	v, err := crypto.DecryptWithPrivateKey(r.cfg.GetAgentKeyPath(), ciphertext)
	if err != nil {
		return "", fmt.Errorf("%s: the secret could not be decrypted; reload the page and try again", name)
	}
	return v, nil
}

// runVariables is env as a run's record keeps it: secrets by name only.
func runVariables(env []command.ExecEnv) []command.RunVariable {
	if len(env) == 0 {
		return nil
	}
	vars := make([]command.RunVariable, len(env))
	for i, e := range env {
		vars[i] = command.RunVariable{Name: e.Name, Secret: e.Secret}
		if !e.Secret {
			vars[i].Value = e.Value
		}
	}
	return vars
}

// envLines is env as the daemon takes it: NAME=value.
func envLines(env []command.ExecEnv) []string {
	lines := make([]string, len(env))
	for i, e := range env {
		lines[i] = e.Name + "=" + e.Value
	}
	return lines
}

// ExecSecretContainers answers the containers whose command lines
// Monitoring hides (execrun.Registry.SecretContainers); nil when app
// commands are off.
func (r *Repository) ExecSecretContainers(since time.Time) []string {
	if r.exec == nil {
		return nil
	}
	return r.exec.SecretContainers(since)
}

// shorterTimeout is the shorter of two requested timeouts, 0 meaning none
// asked for.
func shorterTimeout(a, b int) int {
	if a <= 0 {
		return b
	}
	if b > 0 && b < a {
		return b
	}
	return a
}

// ExecGet answers a run's record and its output from an offset.
func (r *Repository) ExecGet(_ context.Context, in command.ExecGetRequest) (command.ExecGetResponse, error) {
	if r.exec == nil {
		return command.ExecGetResponse{}, r.execUnavailable()
	}
	return r.exec.Get(in.AppID, in.RunID, in.Offset, in.MaxBytes)
}

// ExecStop stops a run and answers its record.
func (r *Repository) ExecStop(ctx context.Context, in command.ExecStopRequest) (command.Run, error) {
	if r.exec == nil {
		return command.Run{}, r.execUnavailable()
	}
	return r.exec.Stop(ctx, in.AppID, in.RunID)
}

// ExecList answers the app's kept runs, the current limits and the live-run
// counts.
func (r *Repository) ExecList(_ context.Context, in command.ExecListRequest) (command.ExecListResponse, error) {
	if r.exec == nil {
		return command.ExecListResponse{}, r.execUnavailable()
	}
	runs, app, server, err := r.exec.List(in.AppID)
	if err != nil {
		return command.ExecListResponse{}, err
	}
	if runs == nil {
		runs = []command.Run{}
	}
	return command.ExecListResponse{Runs: runs, Limits: r.settings.Exec(), RunningApp: app, RunningServer: server}, nil
}

// ExecHistory answers a page of every app's kept runs (the first with the
// registry's revision and live runs). With app commands off it answers an
// empty first page with the zero revision, and refuses a cursor.
func (r *Repository) ExecHistory(_ context.Context, in command.ExecHistoryRequest) (command.ExecHistoryResponse, error) {
	if r.exec == nil {
		if in.Cursor != "" {
			return command.ExecHistoryResponse{}, r.execUnavailable()
		}
		return command.ExecHistoryResponse{Runs: []command.Run{}, Live: []command.RunKey{}}, nil
	}
	return r.exec.History(in.Cursor)
}

// runsRev is the run registry's revision for a status report; nil with app
// commands off.
func (r *Repository) runsRev() *command.RunsRev {
	if r.exec == nil {
		return nil
	}
	rev := r.exec.Rev()
	return &rev
}

// GetSettings answers the agent's settings, defaults filled in.
func (r *Repository) GetSettings() command.SettingsResponse {
	set, warning := r.settings.Get()
	return command.SettingsResponse{Settings: set, Warning: warning}
}

// SaveSettings replaces the sections given and answers the settings saved.
func (r *Repository) SaveSettings(in command.SettingsSaveRequest) (command.SettingsResponse, error) {
	snap, err := r.settings.Save(in)
	if err != nil {
		return command.SettingsResponse{}, err
	}
	return command.SettingsResponse{Settings: snap.Values.Settings()}, nil
}

// stopAppRuns stops the app's live runs, all at once and within
// execStopBound, before a delete removes its containers and volumes. The
// registry stays open to the app: the delete may still fail (forgetApp
// closes it once the delete went through).
func (r *Repository) stopAppRuns(ctx context.Context, appID string) {
	if r.exec == nil {
		return
	}
	var ids []string
	for _, run := range r.exec.Live() {
		if run.AppID == appID {
			ids = append(ids, run.RunID)
		}
	}
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, execStopBound)
	defer cancel()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.exec.Stop(ctx, appID, id); err != nil {
				r.log.Warn("delete: command not stopped, continuing", "app_id", appID, "run_id", id, "error", err)
			}
		}()
	}
	wg.Wait()
}

// forgetExec closes the run registry to a deleted app: it stops what still
// runs and removes the app's runs (bounded by the registry, 30 s). Closing
// lasts for the life of the process, so an app that never ran a command
// (or an id this agent never had) is left open.
func (r *Repository) forgetExec(appID string) {
	if r.exec == nil {
		return
	}
	if !r.hasRuns(appID) {
		return
	}
	r.exec.Forget(context.Background(), appID)
}

// hasRuns reports whether the app has a live run or kept runs on disk.
func (r *Repository) hasRuns(appID string) bool {
	for _, run := range r.exec.Live() {
		if run.AppID == appID {
			return true
		}
	}
	_, err := os.Stat(r.execStore.Dir(appID))
	return err == nil
}

// liveRunsNamed is how many runs liveRunsError names; the rest are counted.
const liveRunsNamed = 10

// liveRunsError is ErrRunsLive naming the live runs with their apps (the
// first liveRunsNamed, by app then run id) and the ways out: stop them, or
// restart their apps, which ends their commands too.
func (r *Repository) liveRunsError() error {
	var runs []command.Run
	if r.exec != nil {
		runs = r.exec.Live()
	}
	return runsLiveError(runs)
}

func runsLiveError(runs []command.Run) error {
	const way = "stop them first, or restart their apps, which also ends their commands"
	if len(runs) == 0 {
		return fmt.Errorf("%w; %s", ErrRunsLive, way)
	}
	runs = slices.Clone(runs)
	slices.SortFunc(runs, func(a, b command.Run) int {
		if c := strings.Compare(a.AppID, b.AppID); c != 0 {
			return c
		}
		return strings.Compare(a.RunID, b.RunID)
	})
	named := runs[:min(len(runs), liveRunsNamed)]
	var groups []string
	for i := 0; i < len(named); {
		j := i
		var ids []string
		for ; j < len(named) && named[j].AppID == named[i].AppID; j++ {
			ids = append(ids, named[j].RunID)
		}
		groups = append(groups, fmt.Sprintf("app %s (%s)", named[i].AppID, strings.Join(ids, ", ")))
		i = j
	}
	list := strings.Join(groups, ", ")
	if more := len(runs) - len(named); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Errorf("%w: %s; %s", ErrRunsLive, list, way)
}
