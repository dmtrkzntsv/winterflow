package execrun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
	"winterflow/pkg/logger"
)

const secretValue = "s3cr3t-Value-42"

// lockedBuf is a log sink tests read while the registry writes.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLog makes h's registry log at debug level into a buffer.
func captureLog(h *harness) *lockedBuf {
	buf := &lockedBuf{}
	h.g.log = &logger.Logger{Logger: slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	return buf
}

// secretInput is a run with the secret PASS in its argv and env.
func secretInput(app, run string) StartInput {
	in := input(app, run)
	in.Run.Argv = []string{"mysql", "-p{PASS}"}
	in.Run.Variables = []command.RunVariable{{Name: "MODE", Value: "fast"}, {Name: "PASS", Secret: true}}
	in.Run.UsesSecret = true
	in.Argv = []string{"mysql", "-p" + secretValue}
	in.Env = []string{"MODE=fast", "PASS=" + secretValue}
	return in
}

// envSecretInput is a run whose secret is only in its env: a shell may
// still put it into a child's command line.
func envSecretInput(app, run string) StartInput {
	in := input(app, run)
	in.Run.Argv = []string{"sh", "-c", `mysql -p"$PASS"`}
	in.Run.Variables = []command.RunVariable{{Name: "PASS", Secret: true}}
	in.Run.UsesSecret = true
	in.Env = []string{"PASS=" + secretValue}
	return in
}

// recordFile is run's record as it is on disk.
func recordFile(t *testing.T, h *harness, app, run string) string {
	t.Helper()
	b, err := os.ReadFile(h.store.recordPath(app, run))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestStartPassesEnvAndArgv(t *testing.T) {
	h := newHarness(t, "", true)
	in := secretInput("app-1", runA)
	r := h.start(t, in)
	h.eng.mu.Lock()
	spec := h.eng.specs[0]
	h.eng.mu.Unlock()
	if !slices.Equal(spec.Cmd, []string{"mysql", "-p" + secretValue}) {
		t.Fatalf("executed argv %q", spec.Cmd)
	}
	if want := []string{"MODE=fast", "PASS=" + secretValue, "WF_RUN_ID=" + runA}; !slices.Equal(spec.Env, want) {
		t.Fatalf("executed env %q, want %q", spec.Env, want)
	}
	if !slices.Equal(r.Argv, []string{"mysql", "-p{PASS}"}) || r.UsesSecret || len(r.Variables) != 2 ||
		r.Variables[1] != (command.RunVariable{Name: "PASS", Secret: true}) {
		t.Fatalf("answered record %+v", r)
	}
	if r.StartedAt.Nanosecond()%int(time.Millisecond) != 0 {
		t.Fatalf("started_at %v is finer than a millisecond", r.StartedAt)
	}
	file := recordFile(t, h, "app-1", runA)
	if !strings.Contains(file, "{PASS}") || strings.Contains(file, secretValue) || !strings.Contains(file, `"uses_secret":true`) {
		t.Fatalf("record file %s", file)
	}
	h.eng.exit(t, runA, 0)
	h.waitStatus(t, "app-1", runA, command.RunExited)
	if file := recordFile(t, h, "app-1", runA); strings.Contains(file, secretValue) {
		t.Fatalf("final record file %s", file)
	}
	// The caller's slices are not the registry's.
	in.Env[1] = "PASS=changed"
	if h.eng.specs[0].Env[1] != "PASS="+secretValue {
		t.Fatal("the executed env aliases the caller's slice")
	}
}

// Without Argv the record's argv is executed (a run with no variables).
func TestStartWithoutArgvRunsRecordArgv(t *testing.T) {
	h := newHarness(t, "", true)
	h.start(t, input("app-1", runA))
	h.eng.mu.Lock()
	spec := h.eng.specs[0]
	h.eng.mu.Unlock()
	if !slices.Equal(spec.Cmd, []string{"echo", "hi"}) || !slices.Equal(spec.Env, []string{"WF_RUN_ID=" + runA}) {
		t.Fatalf("spec %+v", spec)
	}
}

func TestSecretRunHidesDockerErrors(t *testing.T) {
	quoting := errors.New(`OCI runtime exec failed: exec: "mysql -p` + secretValue + `": not found`)
	noSecret := func(t *testing.T, h *harness, log *lockedBuf, where string, got ...string) {
		t.Helper()
		for _, s := range append(got, recordFile(t, h, "app-1", runA), log.String()) {
			if strings.Contains(s, secretValue) {
				t.Fatalf("%s: the secret leaked: %s", where, s)
			}
		}
	}

	t.Run("create", func(t *testing.T) {
		h := newHarness(t, "", true)
		log := captureLog(h)
		h.eng.createErr = quoting
		_, err := h.g.Start(context.Background(), secretInput("app-1", runA))
		if err == nil || err.Error() != SecretHiddenText {
			t.Fatalf("err %v", err)
		}
		r, _, _ := h.store.Get("app-1", runA)
		if r.Error != SecretHiddenText || r.Status != command.RunLost {
			t.Fatalf("record %+v", r)
		}
		noSecret(t, h, log, "create", err.Error())
	})

	t.Run("start before acceptance", func(t *testing.T) {
		h := newHarness(t, "", true)
		log := captureLog(h)
		h.eng.startHook = func(context.Context, *fakeProc, io.Writer, func()) error { return quoting }
		_, err := h.g.Start(context.Background(), secretInput("app-1", runA))
		if err == nil || err.Error() != SecretHiddenText {
			t.Fatalf("err %v", err)
		}
		r, _, _ := h.store.Get("app-1", runA)
		if r.Error != SecretHiddenText || r.Status != command.RunLost {
			t.Fatalf("record %+v", r)
		}
		noSecret(t, h, log, "start", err.Error())
	})

	t.Run("stream after acceptance", func(t *testing.T) {
		h := newHarness(t, "", true)
		log := captureLog(h)
		h.eng.startHook = func(_ context.Context, p *fakeProc, _ io.Writer, started func()) error {
			h.eng.mu.Lock()
			p.state.Running = true
			h.eng.mu.Unlock()
			started()
			return quoting
		}
		h.start(t, secretInput("app-1", runA))
		eventually(t, func() bool {
			got, _ := h.g.Get("app-1", runA, 0, 0)
			return got.Run.OutputLost
		})
		h.eng.exit(t, runA, 1)
		r := h.waitStatus(t, "app-1", runA, command.RunExited)
		if r.Error != SecretHiddenText {
			t.Fatalf("record %+v", r)
		}
		if !strings.Contains(log.String(), SecretHiddenText) {
			t.Fatalf("the broken stream was not logged: %s", log.String())
		}
		noSecret(t, h, log, "stream")
	})

	// A run without secrets keeps Docker's text.
	t.Run("no secret", func(t *testing.T) {
		h := newHarness(t, "", true)
		h.eng.createErr = errors.New("no such user: nobody")
		_, err := h.g.Start(context.Background(), input("app-1", runA))
		if err == nil || !strings.Contains(err.Error(), "no such user") {
			t.Fatalf("err %v", err)
		}
	})
}

// A start whose call failed and whose exec Docker no longer knows may have
// run: the answer begins with command.ExecRunGone (then the cause, the fixed
// text for a run with secrets), so a client keeps the run id. One the daemon
// reads created and never started answers the plain error. Either way the
// record keeps the plain error.
func TestStartGoneAnswer(t *testing.T) {
	gone := func(h *harness, failFirst bool, cause string) {
		h.eng.startHook = func(_ context.Context, p *fakeProc, _ io.Writer, _ func()) error {
			h.eng.mu.Lock()
			delete(h.eng.procs, p.id)
			if failFirst {
				h.eng.failInspects = 1 // the first look answers nothing: decided by the polls
			}
			h.eng.mu.Unlock()
			return errors.New(cause)
		}
	}
	for _, tc := range []struct {
		name              string
		secret, failFirst bool
	}{{"gone", false, false}, {"gone after a failed inspect", false, true}, {"gone, secret", true, false}, {"gone after a failed inspect, secret", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "", true)
			in, cause := input("app-1", runA), "connection reset"
			gone(h, tc.failFirst, cause)
			if tc.secret {
				// The daemon's text quotes the secret: the fixed text stands
				// for it.
				gone(h, tc.failFirst, "connection reset "+secretValue)
				in, cause = secretInput("app-1", runA), SecretHiddenText
			}
			_, err := h.g.Start(context.Background(), in)
			if err != nil && strings.Contains(err.Error(), secretValue) {
				t.Fatal("the answer quotes the secret")
			}
			if err == nil || !strings.HasPrefix(err.Error(), command.ExecRunGone) || !strings.Contains(err.Error(), cause) {
				t.Fatalf("err = %v, want %q then the cause", err, command.ExecRunGone)
			}
			r, _, _ := h.store.Get("app-1", runA)
			if r.Status != command.RunLost || r.StartFailed || r.Error != cause {
				t.Fatalf("record: status %s, start_failed %v, error is the cause %v", r.Status, r.StartFailed, r.Error == cause)
			}
		})
	}
	for _, secret := range []bool{false, true} {
		h := newHarness(t, "", true)
		h.eng.startHook = func(context.Context, *fakeProc, io.Writer, func()) error {
			return errors.New("container is not running")
		}
		in := input("app-1", runA)
		if secret {
			in = secretInput("app-1", runA)
		}
		_, err := h.g.Start(context.Background(), in)
		if err == nil || strings.HasPrefix(err.Error(), command.ExecRunGone) {
			t.Fatalf("never launched (secret %v): err = %v, want the plain error", secret, err)
		}
	}
}

func TestStartFailedMark(t *testing.T) {
	disk := func(t *testing.T, h *harness, run string) command.Run {
		t.Helper()
		r, ok, err := h.store.Get("app-1", run)
		if err != nil || !ok {
			t.Fatalf("record %s: %v %v", run, ok, err)
		}
		return r
	}

	t.Run("failed create", func(t *testing.T) {
		h := newHarness(t, "", true)
		h.eng.createErr = errors.New("no such user")
		if _, err := h.g.Start(context.Background(), input("app-1", runA)); err == nil {
			t.Fatal("start succeeded")
		}
		if r := disk(t, h, runA); !r.StartFailed || r.Status != command.RunLost {
			t.Fatalf("record %+v", r)
		}
	})

	t.Run("start refused", func(t *testing.T) {
		h := newHarness(t, "", true)
		h.eng.startHook = func(context.Context, *fakeProc, io.Writer, func()) error {
			return errors.New("container is not running")
		}
		if _, err := h.g.Start(context.Background(), input("app-1", runA)); err == nil {
			t.Fatal("start succeeded")
		}
		if r := disk(t, h, runA); !r.StartFailed {
			t.Fatalf("record %+v", r)
		}
	})

	t.Run("killed later", func(t *testing.T) {
		h := newHarness(t, "", true)
		h.kill.act = effective(h.eng)
		h.start(t, input("app-1", runA))
		if _, err := h.g.Stop(context.Background(), "app-1", runA); err != nil {
			t.Fatal(err)
		}
		if r := disk(t, h, runA); r.StartFailed || r.Status != command.RunStopped {
			t.Fatalf("record %+v", r)
		}
	})

	t.Run("ended before its acceptance was seen", func(t *testing.T) {
		h := newHarness(t, "", true)
		h.eng.startHook = func(_ context.Context, p *fakeProc, _ io.Writer, _ func()) error {
			code := 0
			h.eng.mu.Lock()
			p.state = dockerapi.ExecState{Found: true, ExitCode: &code}
			h.eng.mu.Unlock()
			return nil
		}
		h.start(t, input("app-1", runA))
		h.waitStatus(t, "app-1", runA, command.RunExited)
		if r := disk(t, h, runA); r.StartFailed {
			t.Fatalf("record %+v", r)
		}
	})

	t.Run("accepted, never started", func(t *testing.T) {
		h := newHarness(t, "", true)
		h.eng.startHook = func(_ context.Context, _ *fakeProc, _ io.Writer, started func()) error {
			started()
			return nil
		}
		h.start(t, input("app-1", runA))
		h.waitStatus(t, "app-1", runA, command.RunLost)
		if r := disk(t, h, runA); r.StartFailed {
			t.Fatalf("record %+v", r)
		}
	})

	// A start error whose exec the daemon no longer knows: it may have run.
	t.Run("start error, exec gone", func(t *testing.T) {
		h := newHarness(t, "", true)
		h.eng.startHook = func(_ context.Context, p *fakeProc, _ io.Writer, _ func()) error {
			h.eng.mu.Lock()
			delete(h.eng.procs, p.id)
			h.eng.mu.Unlock()
			return errors.New("connection reset")
		}
		if _, err := h.g.Start(context.Background(), input("app-1", runA)); err == nil {
			t.Fatal("start succeeded")
		}
		if r := disk(t, h, runA); r.StartFailed || r.Status != command.RunLost || r.EndedAt == nil {
			t.Fatalf("record %+v", r)
		}
	})

	// A timeout while the start was still pending, whose exec the daemon
	// then no longer knows: nothing says it never ran.
	t.Run("timed out while starting", func(t *testing.T) {
		h := newHarness(t, "", true)
		h.eng.startHook = func(ctx context.Context, _ *fakeProc, _ io.Writer, _ func()) error {
			<-ctx.Done()
			return ctx.Err()
		}
		h.kill.act = func(_ int, _, run string) (bool, error) {
			h.eng.mu.Lock()
			if p := h.eng.byRun[run]; p != nil {
				delete(h.eng.procs, p.id)
			}
			h.eng.mu.Unlock()
			return true, nil
		}
		in := input("app-1", runA)
		in.Run.TimeoutSeconds = 1
		if _, err := h.g.Start(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		h.waitStatus(t, "app-1", runA, command.RunTimedOut)
		if r := disk(t, h, runA); r.StartFailed || r.EndedAt == nil {
			t.Fatalf("record %+v", r)
		}
	})

	t.Run("sweep, may have run", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(dir)
		for run, ctr := range map[string]string{"run-ctdown01": "ctr-down", "run-gone0001": "ctr-1"} {
			if err := store.Put(command.Run{RunID: run, AppID: "app-1", Service: "web", Argv: []string{"x"},
				Status: command.RunStarting, ContainerID: ctr, ExecID: "exec-" + run, StartedAt: time.Now(),
				TimeoutSeconds: 300}); err != nil {
				t.Fatal(err)
			}
		}
		h := newHarness(t, dir, false)
		h.eng.ctDown["ctr-down"] = true
		h.g.Sweep(context.Background())
		// The container is gone, or the daemon no longer knows the exec.
		for _, run := range []string{"run-ctdown01", "run-gone0001"} {
			if r := disk(t, h, run); r.StartFailed || r.Status != command.RunLost || r.EndedAt == nil {
				t.Fatalf("%s: %+v", run, r)
			}
		}
	})

	t.Run("sweep", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(dir)
		put := func(run, execID string, st command.RunStatus) {
			t.Helper()
			if err := store.Put(command.Run{RunID: run, AppID: "app-1", Service: "web", Argv: []string{"x"}, Status: st,
				ContainerID: "ctr-1", ExecID: execID, StartedAt: time.Now(), TimeoutSeconds: 300}); err != nil {
				t.Fatal(err)
			}
		}
		put("run-noexec01", "", command.RunStarting)
		put("run-created1", "exec-created", command.RunStarting)
		put("run-acceptd1", "exec-accepted", command.RunRunning)
		put("run-adopted1", "exec-live", command.RunStarting)
		put("run-exited01", "exec-exited", command.RunStarting)
		h := newHarness(t, dir, false)
		h.eng.mu.Lock()
		for _, id := range []string{"exec-created", "exec-accepted"} {
			h.eng.procs[id] = &fakeProc{id: id, streamEnd: make(chan struct{}), state: dockerapi.ExecState{Found: true}}
		}
		h.eng.procs["exec-live"] = &fakeProc{id: "exec-live", streamEnd: make(chan struct{}),
			state: dockerapi.ExecState{Found: true, Running: true}}
		three := 3
		h.eng.procs["exec-exited"] = &fakeProc{id: "exec-exited", streamEnd: make(chan struct{}),
			state: dockerapi.ExecState{Found: true, ExitCode: &three}}
		h.eng.mu.Unlock()
		h.kill.act = func(_ int, _, run string) (bool, error) { return run == "run-exited01", nil }
		h.g.Sweep(context.Background())
		// A starting record whose exec ended with an exit code did run.
		if r := disk(t, h, "run-exited01"); r.StartFailed || r.Status != command.RunLost || r.ExitCode == nil || *r.ExitCode != 3 {
			t.Fatalf("starting with an exit code: %+v", r)
		}
		for run, want := range map[string]bool{"run-noexec01": true, "run-created1": true, "run-acceptd1": false} {
			if r := disk(t, h, run); r.StartFailed != want || r.Status != command.RunLost {
				t.Fatalf("%s: %+v", run, r)
			}
		}
		// A starting record the sweep adopts reads running.
		if r := disk(t, h, "run-adopted1"); r.Status != command.RunRunning || r.StartFailed {
			t.Fatalf("adopted: %+v", r)
		}
		h.eng.mu.Lock()
		code := 0
		h.eng.procs["exec-live"].state = dockerapi.ExecState{Found: true, ExitCode: &code}
		h.eng.mu.Unlock()
		h.waitStatus(t, "app-1", "run-adopted1", command.RunLost)
		if r := disk(t, h, "run-adopted1"); r.StartFailed {
			t.Fatalf("adopted, ended: %+v", r)
		}
	})
}

func TestSecretContainers(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	now := time.Now().UTC()
	put := func(run, ctr, execID string, st command.RunStatus, endedAt *time.Time) {
		t.Helper()
		if err := store.Put(command.Run{RunID: run, AppID: "app-1", Service: "web", Argv: []string{"x"}, Status: st,
			ContainerID: ctr, ExecID: execID, StartedAt: now.Add(-3 * time.Hour), EndedAt: endedAt,
			TimeoutSeconds: 300, UsesSecret: true}); err != nil {
			t.Fatal(err)
		}
	}
	recent, old := now.Add(-10*time.Second), now.Add(-2*time.Hour)
	put("run-recent01", "ctr-recent", "exec-r", command.RunExited, &recent)
	put("run-old00001", "ctr-old", "exec-o", command.RunExited, &old)
	put("run-adopt001", "ctr-adopt", "exec-a", command.RunRunning, nil)
	h := newHarness(t, dir, false)
	h.eng.mu.Lock()
	h.eng.procs["exec-a"] = &fakeProc{id: "exec-a", streamEnd: make(chan struct{}),
		state: dockerapi.ExecState{Found: true, Running: true}}
	h.eng.mu.Unlock()
	h.kill.act = func(int, string, string) (bool, error) { return false, nil } // the kill fails: adopted
	h.g.Sweep(context.Background())

	got := h.g.SecretContainers(now.Add(-time.Minute))
	slices.Sort(got)
	if want := []string{"ctr-adopt", "ctr-recent"}; !slices.Equal(got, want) {
		t.Fatalf("after the restart %v, want %v", got, want)
	}
	if got := h.g.SecretContainers(now.Add(-3 * time.Hour)); slices.Contains(got, "ctr-old") {
		t.Fatalf("an end older than an hour is kept: %v", got)
	}

	// A live secret run is listed; a run without secrets is not.
	h.eng.mu.Lock()
	h.eng.container = "ctr-live"
	h.eng.mu.Unlock()
	h.start(t, secretInput("app-1", runA))
	h.eng.mu.Lock()
	h.eng.container = "ctr-env"
	h.eng.mu.Unlock()
	h.start(t, envSecretInput("app-1", "run-envonly1"))
	h.eng.mu.Lock()
	h.eng.container = "ctr-plain"
	h.eng.mu.Unlock()
	plain := input("app-1", runB)
	plain.Run.Variables = []command.RunVariable{{Name: "MODE", Value: "fast"}}
	plain.Env = []string{"MODE=fast"}
	h.start(t, plain)
	got = h.g.SecretContainers(time.Now())
	if !slices.Contains(got, "ctr-live") || !slices.Contains(got, "ctr-env") || slices.Contains(got, "ctr-plain") {
		t.Fatalf("live: %v", got)
	}
	// A secret only in the env: listed just after its end too.
	envEnd := time.Now()
	h.eng.exit(t, "run-envonly1", 0)
	h.waitStatus(t, "app-1", "run-envonly1", command.RunExited)
	if !slices.Contains(h.g.SecretContainers(envEnd), "ctr-env") {
		t.Fatal("an env-only secret run that just ended is not listed")
	}
	h.eng.exit(t, runB, 0)
	h.waitStatus(t, "app-1", runB, command.RunExited)
	if slices.Contains(h.g.SecretContainers(envEnd), "ctr-plain") {
		t.Fatal("a run with plain variables only is listed")
	}

	// Ended: listed for a since before its end, not after.
	before := time.Now()
	h.eng.exit(t, runA, 0)
	h.waitStatus(t, "app-1", runA, command.RunExited)
	if !slices.Contains(h.g.SecretContainers(before), "ctr-live") {
		t.Fatal("a secret run that ended after since is not listed")
	}
	if slices.Contains(h.g.SecretContainers(time.Now().Add(time.Second)), "ctr-live") {
		t.Fatal("a secret run that ended before since is listed")
	}
}

func TestListCutsVariables(t *testing.T) {
	h := newHarness(t, "", true)
	in := input("app-1", runA)
	for i := range 20 {
		in.Run.Variables = append(in.Run.Variables, command.RunVariable{
			Name: "V" + string(rune('A'+i)), Value: strings.Repeat("é", 150), // 300 bytes each
		})
	}
	in.Run.Variables = append(in.Run.Variables, command.RunVariable{Name: "PASS", Secret: true})
	in.Run.UsesSecret = true
	h.start(t, in)
	runs, _, _, err := h.g.List("app-1")
	if err != nil || len(runs) != 1 {
		t.Fatalf("list %v %v", runs, err)
	}
	r := runs[0]
	if len(r.Variables) != 21 || r.UsesSecret {
		t.Fatalf("listed %d variables, uses_secret %v", len(r.Variables), r.UsesSecret)
	}
	total := 0
	for _, v := range r.Variables {
		if len(v.Value) > 256 || !utf8.ValidString(v.Value) || !strings.HasPrefix(strings.Repeat("é", 150), v.Value) {
			t.Fatalf("%s cut to %d bytes: %q", v.Name, len(v.Value), v.Value)
		}
		total += len(v.Value)
	}
	if total > 2048 || total == 0 {
		t.Fatalf("listed values are %d bytes", total)
	}
	// The record itself is whole.
	resp, _ := h.g.Get("app-1", runA, 0, 0)
	if !slices.Equal(resp.Run.Variables, in.Run.Variables) {
		t.Fatal("get did not return the whole variables")
	}
}

// SecretContainers drops the ends it no longer reports, so they do not wait
// for the next secret run's end.
func TestSecretContainersPrunesExpired(t *testing.T) {
	h := newHarness(t, "", true)
	h.g.mu.Lock()
	h.g.secretEnded["ctr-old"] = time.Now().Add(-2 * secretKeep)
	h.g.secretEnded["ctr-new"] = time.Now()
	h.g.mu.Unlock()
	if got := h.g.SecretContainers(time.Now().Add(-time.Minute)); !slices.Equal(got, []string{"ctr-new"}) {
		t.Fatalf("containers %v", got)
	}
	h.g.mu.Lock()
	_, kept := h.g.secretEnded["ctr-old"]
	n := len(h.g.secretEnded)
	h.g.mu.Unlock()
	if kept || n != 1 {
		t.Fatalf("expired end kept: %v, %d entries", kept, n)
	}
}
