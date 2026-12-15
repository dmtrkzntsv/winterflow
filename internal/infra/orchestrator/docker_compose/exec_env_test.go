package dockercompose

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
	"winterflow/pkg/crypto/cryptotest"
)

// execEnvCompose declares a command with a secret parameter in its argv and
// its env.
const execEnvCompose = `services:
  app:
    image: example/app
  worker:
    image: example/app
  db:
    image: postgres:16
  cache:
    image: redis:8
x-winterflow:
  commands:
    check:
      service: worker
      argv: [./cli, check]
      env:
        CHECK_PASSWORD: "{password}"
      parameters:
        password: { required: true, secret: true }
    reset-password:
      service: app
      argv: [./cli, reset, "{user}", "--password={password}"]
      env:
        NEW_PASSWORD: "{password}"
        WHO: "{user}"
      parameters:
        user: { required: true }
        password: { required: true, secret: true }
`

func TestExecRunEnv(t *testing.T) {
	const secret = "pa55-Word-77"
	r, pub := newSecretRepo(t)
	if _, err := saveConfig(t, r, "app-1", execEnvCompose, plainConfig); err != nil {
		t.Fatal(err)
	}
	life, cancel := context.WithCancel(context.Background())
	eng := &execEngine{execs: map[string]*fakeExec{}, byRun: map[string]*fakeExec{}}
	r.useExecEngine(life, eng, eng.kill)
	r.exec.Sweep(life)
	t.Cleanup(func() {
		for _, run := range r.exec.Live() {
			eng.exit(run.RunID, 0)
		}
		waitFor(t, func() bool { return len(r.exec.Live()) == 0 })
		cancel()
	})
	ctx := context.Background()
	lastSpec := func() dockerapi.ExecSpec {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.specs[len(eng.specs)-1]
	}

	// A raw run: every entry in the env, {NAME} put into the argv; the
	// record keeps the argv as typed and the secret by name.
	raw := command.ExecRequest{AppID: "app-1", RunID: "run-raw-0001", Service: "app", StartedBy: "ui:ana@example.com",
		StartedByUser: "user-1", Argv: []string{"sh", "-c", "login {USER} {PASS}"},
		Env: []command.ExecEnv{{Name: "USER", Value: "ana"}, {Name: "PASS", Value: cryptotest.Encrypt(t, pub, secret), Secret: true}}}
	if err := raw.Validate(); err != nil {
		t.Fatal(err)
	}
	run, err := r.ExecApp(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	spec := lastSpec()
	if want := []string{"sh", "-c", "login ana " + secret}; !slices.Equal(spec.Cmd, want) {
		t.Fatalf("raw argv %q", spec.Cmd)
	}
	if want := []string{"USER=ana", "PASS=" + secret, "WF_RUN_ID=run-raw-0001"}; !slices.Equal(spec.Env, want) {
		t.Fatalf("raw env %q", spec.Env)
	}
	if !slices.Equal(run.Argv, raw.Argv) || run.StartedByUser != "user-1" ||
		!slices.Equal(run.Variables, []command.RunVariable{{Name: "USER", Value: "ana"}, {Name: "PASS", Secret: true}}) {
		t.Fatalf("raw record %+v", run)
	}
	if stored, _, _ := r.execStore.Get("app-1", "run-raw-0001"); !stored.UsesSecret {
		t.Fatalf("raw stored record %+v", stored)
	}

	// A declared run: the secret parameter in argv and env, the record with
	// {password} and the env entry that uses it as a secret.
	decl := command.ExecRequest{AppID: "app-1", RunID: "run-decl-001", Command: "reset-password", StartedBy: "ui:x",
		Params: map[string]string{"user": "ana"}, Secrets: map[string]string{"password": cryptotest.Encrypt(t, pub, secret)}}
	if err := decl.Validate(); err != nil {
		t.Fatal(err)
	}
	run, err = r.ExecApp(ctx, decl)
	if err != nil {
		t.Fatal(err)
	}
	spec = lastSpec()
	if want := []string{"./cli", "reset", "ana", "--password=" + secret}; !slices.Equal(spec.Cmd, want) {
		t.Fatalf("declared argv %q", spec.Cmd)
	}
	if want := []string{"NEW_PASSWORD=" + secret, "WHO=ana", "WF_RUN_ID=run-decl-001"}; !slices.Equal(spec.Env, want) {
		t.Fatalf("declared env %q", spec.Env)
	}
	if want := []string{"./cli", "reset", "ana", "--password={password}"}; !slices.Equal(run.Argv, want) ||
		!slices.Equal(run.Variables, []command.RunVariable{{Name: "NEW_PASSWORD", Secret: true}, {Name: "WHO", Value: "ana"}}) {
		t.Fatalf("declared record %+v", run)
	}

	// A secret this agent cannot decrypt is refused, naming it only.
	bad := raw
	bad.RunID = "run-raw-0002"
	bad.Env = []command.ExecEnv{{Name: "PASS", Value: cryptotest.Ciphertext(t, secret), Secret: true}}
	if _, err := r.ExecApp(ctx, bad); err == nil || err.Error() != "PASS: the secret could not be decrypted; reload the page and try again" {
		t.Fatalf("undecryptable raw: %v", err)
	}
	badDecl := decl
	badDecl.RunID = "run-decl-002"
	badDecl.Secrets = map[string]string{"password": cryptotest.Ciphertext(t, secret)}
	if _, err := r.ExecApp(ctx, badDecl); err == nil || err.Error() != "password: the secret could not be decrypted; reload the page and try again" {
		t.Fatalf("undecryptable declared: %v", err)
	}
	eng.mu.Lock()
	creates := eng.creates
	eng.mu.Unlock()
	if creates != 2 {
		t.Fatalf("%d execs created", creates)
	}

	// A known run id answers its record before anything is decrypted.
	again := raw
	again.Env = []command.ExecEnv{{Name: "PASS", Value: cryptotest.Ciphertext(t, "other"), Secret: true}}
	if got, err := r.ExecApp(ctx, again); err != nil || got.RunID != "run-raw-0001" || got.Status != command.RunRunning {
		t.Fatalf("resend: %+v, %v", got, err)
	}

	// Over the decrypted bytes limit.
	big := raw
	big.RunID = "run-raw-0003"
	big.Env = []command.ExecEnv{{Name: "BIG", Value: cryptotest.Encrypt(t, pub, strings.Repeat("x", command.MaxEnvBytes)), Secret: true}}
	if _, err := r.ExecApp(ctx, big); err == nil || strings.Contains(err.Error(), "xxxx") {
		t.Fatalf("oversized env: %v", err)
	}

	// Monitoring hides the container of a run given a secret, also when
	// the secret is only in its env (a shell can still put it into a
	// child's command line), live and just after its end; not one with
	// plain variables only.
	envRaw := command.ExecRequest{AppID: "app-1", RunID: "run-env-0001", Service: "db", StartedBy: "ui:x",
		Argv: []string{"sh", "-c", `psql -c "$Q"`},
		Env:  []command.ExecEnv{{Name: "PGPASSWORD", Value: cryptotest.Encrypt(t, pub, secret), Secret: true}}}
	envDecl := command.ExecRequest{AppID: "app-1", RunID: "run-env-0002", Command: "check", StartedBy: "ui:x",
		Secrets: map[string]string{"password": cryptotest.Encrypt(t, pub, secret)}}
	plainRun := command.ExecRequest{AppID: "app-1", RunID: "run-plain-01", Service: "cache", StartedBy: "ui:x",
		Argv: []string{"redis-cli", "{MODE}"}, Env: []command.ExecEnv{{Name: "MODE", Value: "info"}}}
	for _, in := range []command.ExecRequest{envRaw, envDecl, plainRun} {
		if err := in.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ExecApp(ctx, in); err != nil {
			t.Fatalf("%s: %v", in.RunID, err)
		}
	}
	hidden := r.ExecSecretContainers(time.Now())
	for _, want := range []string{"ctr-app", "ctr-db", "ctr-worker"} {
		if !slices.Contains(hidden, want) {
			t.Fatalf("live: %v lacks %s", hidden, want)
		}
	}
	if slices.Contains(hidden, "ctr-cache") {
		t.Fatalf("live: %v holds a run with plain variables only", hidden)
	}
	ended := time.Now()
	for _, id := range []string{"run-env-0001", "run-env-0002", "run-plain-01"} {
		eng.exit(id, 0)
		waitFor(t, func() bool {
			got, err := r.ExecGet(ctx, command.ExecGetRequest{AppID: "app-1", RunID: id})
			return err == nil && got.Run.Status == command.RunExited
		})
	}
	hidden = r.ExecSecretContainers(ended)
	if !slices.Contains(hidden, "ctr-db") || !slices.Contains(hidden, "ctr-worker") || slices.Contains(hidden, "ctr-cache") {
		t.Fatalf("just ended: %v", hidden)
	}

	// Nothing under the data dir holds the secret.
	_ = filepath.WalkDir(r.cfg.GetAgentDataDir(), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, _ := os.ReadFile(p); strings.Contains(string(b), secret) {
			t.Errorf("%s holds the secret", p)
		}
		return nil
	})
}
