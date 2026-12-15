package dockercompose

import (
	"context"
	"errors"
	"fmt"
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

// useExecEngine sets up the run registry on eng (tests pass a fake).
func (r *Repository) useExecEngine(life context.Context, eng execrun.Engine, kill execrun.Killer) {
	r.execStore = execrun.NewStore(r.cfg.GetAgentDataDir())
	r.exec = execrun.NewRegistry(life, r.execStore, eng, kill, r.beginExec, r.log)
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
	run, err := r.execRun(in)
	if err != nil {
		return command.Run{}, err
	}
	return r.exec.Start(ctx, execrun.StartInput{
		Run:     run,
		Project: projectName(in.AppID),
		Limits:  r.settings.Exec(),
		Hold:    func() (func(), error) { return r.beginExec(in.AppID) },
	})
}

// execRun resolves the run a request asks for against the app's compose
// files as they are on disk (the files compose runs with).
func (r *Repository) execRun(in command.ExecRequest) (command.Run, error) {
	dir := r.appDataDir(in.AppID)
	files := r.appComposeFiles(dir)
	if len(files) == 0 {
		return command.Run{}, errors.New("the app has no compose file")
	}
	contents, err := composeContents(dir, files)
	if err != nil {
		return command.Run{}, fmt.Errorf("read compose files: %w", err)
	}
	run := command.Run{RunID: in.RunID, AppID: in.AppID, StartedBy: in.StartedBy}
	if in.Command != "" {
		spec, err := xwinterflow.Parse(xwinterflow.ModeApp, contents...)
		if err != nil {
			return command.Run{}, fmt.Errorf("read the app's commands: %w", err)
		}
		c, ok := spec.Command(in.Command)
		if !ok {
			return command.Run{}, fmt.Errorf("the app declares no command %q", in.Command)
		}
		argv, err := c.ResolveArgv(in.Params)
		if err != nil {
			return command.Run{}, err
		}
		if err := command.ValidateArgv(argv); err != nil {
			return command.Run{}, fmt.Errorf("command %s: %w", c.Name, err)
		}
		// The declaration decides where and as whom it runs (Validate
		// refuses a user or workdir beside a command); the request may only
		// ask for a shorter timeout.
		run.Command, run.Service, run.Argv = c.Name, c.Service, argv
		run.User, run.Workdir = c.User, c.Workdir
		run.TimeoutSeconds = shorterTimeout(c.TimeoutSeconds, in.TimeoutSeconds)
		return run, nil
	}
	comp, err := recipe.ParseComposeNodes(recipe.DecodeFiles(contents...)...)
	if err != nil {
		return command.Run{}, fmt.Errorf("read compose files: %w", err)
	}
	if _, ok := comp.Services[in.Service]; !ok {
		return command.Run{}, fmt.Errorf("the app has no service %q", in.Service)
	}
	run.Service, run.Argv = in.Service, in.Argv
	run.User, run.Workdir, run.TimeoutSeconds = in.User, in.Workdir, in.TimeoutSeconds
	return run, nil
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

// GetSettings answers the agent's settings, defaults filled in.
func (r *Repository) GetSettings() command.SettingsResponse {
	set, warning := r.settings.Get()
	return command.SettingsResponse{Settings: set, Warning: warning}
}

// SaveSettings replaces the sections given and answers the settings saved.
func (r *Repository) SaveSettings(in command.SettingsSaveRequest) (command.SettingsResponse, error) {
	set, err := r.settings.Save(in)
	if err != nil {
		return command.SettingsResponse{}, err
	}
	return command.SettingsResponse{Settings: set}, nil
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
