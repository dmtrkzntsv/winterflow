package dockercompose

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/backup/helper"
	"winterflow/internal/infra/dockerapi"
)

// TestExecDockerRunStopTimeout runs app commands in a real container (an
// alpine service running as uid 1000): one that exits with output on both
// streams, one stopped on request, one stopped at its timeout.
func TestExecDockerRunStopTimeout(t *testing.T) {
	requireDocker(t)
	r := newTestRepo(t)
	// Only an endpoint that is not a unix socket skips; one that cannot be
	// resolved with a working daemon is a failure.
	if _, err := dockerapi.ResolveEndpoint(os.Getenv, dockerStdout); errors.Is(err, dockerapi.ErrNotUnixSocket) {
		t.Skip("the Docker endpoint is not a unix socket:", err)
	} else if err != nil {
		t.Fatalf("resolve the Docker endpoint: %v", err)
	}
	life, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if r.EnableExec(life); r.exec == nil {
		t.Fatal("app commands are off on a unix socket endpoint")
	}
	appID := "exec-itg-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	// A container_name hides the service from the container's name: the
	// status still reports it, and a run still finds the container.
	compose := "services:\n  app:\n    image: " + helper.Image + "\n    container_name: " + appID + "-box\n    user: \"1000\"\n    command: [sleep, \"600\"]\n"
	ctx, cancelCtx := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancelCtx()
	t.Cleanup(func() {
		if _, err := r.DeleteApp(context.Background(), appID, true, false); err != nil {
			t.Errorf("delete the app: %v", err)
		}
	})
	if _, _, err := r.SaveAppResult(ctx, command.AppPayload{
		AppID:  appID,
		Config: []byte(`{"name":"` + appID + `","files":[{"filename":"compose.yml"}]}`),
		Files:  []command.ContentItem{{Name: "compose.yml", Content: []byte(compose)}},
	}, false); err != nil {
		t.Fatalf("save and deploy: %v", err)
	}
	container := dockerT(t, "ps", "-q", "--filter", "label=com.docker.compose.project="+projectName(appID))
	if container == "" {
		t.Fatal("the app's container is not running")
	}
	report, err := r.StatusReport(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var reported []command.ContainerStatus
	for _, a := range report.Apps {
		if a.AppID == appID {
			reported = a.Containers
		}
	}
	if len(reported) != 1 || reported[0].Name != appID+"-box" || reported[0].Service != "app" || reported[0].OneOff {
		t.Fatalf("status containers %+v, want %s-box of service app", reported, appID)
	}

	raw := func(runID string, timeout int, argv ...string) command.Run {
		t.Helper()
		in := command.ExecRequest{AppID: appID, RunID: runID, Service: "app", Argv: argv, TimeoutSeconds: timeout, StartedBy: "test"}
		if err := in.Validate(); err != nil {
			t.Fatal(err)
		}
		run, err := r.ExecApp(ctx, in)
		if err != nil {
			t.Fatalf("start %s: %v", runID, err)
		}
		return run
	}
	ended := func(runID string) command.ExecGetResponse {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		for {
			got, err := r.ExecGet(ctx, command.ExecGetRequest{AppID: appID, RunID: runID})
			if err != nil {
				t.Fatalf("get %s: %v", runID, err)
			}
			switch got.Run.Status {
			case command.RunExited, command.RunStopped, command.RunTimedOut, command.RunLost:
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s did not end: %+v", runID, got.Run)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	// Exits by itself: the code from the daemon, both streams captured.
	raw("run-exit-1", 0, "sh", "-c", "echo out; echo err 1>&2; exit 3")
	got := ended("run-exit-1")
	if got.Run.Status != command.RunExited || got.Run.ExitCode == nil || *got.Run.ExitCode != 3 ||
		!strings.Contains(got.Output, "out\n") || !strings.Contains(got.Output, "err\n") {
		t.Fatalf("exit run: %+v output %q", got.Run, got.Output)
	}

	// Stopped on request: the process is gone from the container.
	if run := raw("run-stop-1", 0, "sleep", "300"); run.Status != command.RunRunning {
		t.Fatalf("stop run started as %+v", run)
	}
	stopped, err := r.ExecStop(ctx, command.ExecStopRequest{AppID: appID, RunID: "run-stop-1"})
	if err != nil || stopped.Status != command.RunStopped {
		t.Fatalf("stop: %+v, %v", stopped, err)
	}
	if top := dockerT(t, "top", container); strings.Contains(top, "sleep 300") {
		t.Fatalf("sleep 300 still runs after the stop:\n%s", top)
	}

	// Stopped at its timeout.
	raw("run-timeout-1", 2, "sleep", "300")
	if got := ended("run-timeout-1"); got.Run.Status != command.RunTimedOut || got.Run.TimeoutSeconds != 2 {
		t.Fatalf("timeout run: %+v", got.Run)
	}
	if top := dockerT(t, "top", container); strings.Contains(top, "sleep 300") {
		t.Fatalf("sleep 300 still runs after the timeout:\n%s", top)
	}
}
