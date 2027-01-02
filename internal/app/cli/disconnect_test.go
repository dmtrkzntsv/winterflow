package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/hubfile"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
)

// theAccount are the answers to everything but the question.
const theAccount = leaverMail + "\n" + leaverPass + "\n" + leaverPass + "\n"

// quickly has the command wait for less, and keeps the test's signals from it.
func quickly(t *testing.T) {
	t.Helper()
	oldLook, oldPoll, oldBack, oldCtx := copyLook, disconnectPoll, comesBack, interruptible
	t.Cleanup(func() { copyLook, disconnectPoll, comesBack, interruptible = oldLook, oldPoll, oldBack, oldCtx })
	copyLook, disconnectPoll, comesBack = 10*time.Millisecond, 10*time.Millisecond, 3*time.Second
	interruptible = func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }
}

// hooked sets one of the command's hooks for the test.
func hooked[F any](t *testing.T, hook *F, f F) {
	t.Helper()
	old := *hook
	*hook = f
	t.Cleanup(func() { *hook = old })
}

// connectedWith is a server that is still connected, with its settings file and
// an app that goes through the Cloudflare tunnel.
func connectedWith(t *testing.T, env map[string]string) *leftServer {
	t.Helper()
	l := newLeftServer(t, env)
	quickly(t)
	l.writeSettings()
	l.addApp("shop", `{"name":"Shop","ingress":{"domains":[{"domain":"shop.example.com","upstream_port":8080,"via":"cloudflare"}]}}`, "nginx")
	return l
}

func (l *leftServer) addApp(name, config, image string) {
	l.t.Helper()
	dir := filepath.Join(l.data(), "apps-data", name)
	write(l.t, filepath.Join(dir, ".winterflow", "config.json"), config)
	write(l.t, filepath.Join(dir, "compose.yml"), "services:\n  web:\n    image: "+image+"\n")
}

// setting adds a line to the settings file.
func (l *leftServer) setting(line string) {
	l.t.Helper()
	write(l.t, systemEnvFile, l.read(systemEnvFile)+line+"\n")
}

// runs does what systemd does: it starts the server again whenever it ends with
// an error. starts counts, and between is called before each start but the first.
func (l *leftServer) runs(p Program, between ...func()) (starts *atomic.Int32, stop func()) {
	l.t.Helper()
	// Between two starts nobody else takes the signal.
	ignored := make(chan os.Signal, 1)
	signal.Notify(ignored, syscall.SIGTERM)
	starts = &atomic.Int32{}
	var stopping atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stopping.Load() {
			starts.Add(1)
			if Main(p, []string{"serve"}, io.Discard, io.Discard) == 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
			for _, f := range between {
				f()
			}
		}
	}()
	ended := false
	stop = func() {
		if ended {
			return
		}
		ended = true
		stopping.Store(true)
		for {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			select {
			case <-done:
				signal.Stop(ignored)
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	l.t.Cleanup(stop)
	return starts, stop
}

func (l *leftServer) until(what string, ok func() bool) {
	l.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			l.t.Fatalf("%s: not within 20 s", what)
		}
	}
}

func disconnecting(p Program, args ...string) (code int, stdout, stderr string) {
	var out, errs bytes.Buffer
	code = Main(p, append([]string{"disconnect"}, args...), &out, &errs)
	return code, out.String(), errs.String()
}

// unchanged checks that the server's files are as they were, none was made, and
// what the command says.
func (l *leftServer) unchanged(before map[string]string, code int, stdout, stderr, want string) {
	l.t.Helper()
	if code != 1 || !strings.Contains(stderr, want) || !strings.Contains(stderr, "othing was changed") && want != noVariablesText {
		l.t.Errorf("exit code %d, want 1 and %q:\n%s%s", code, want, stdout, stderr)
	}
	after := kept(l.t, l.dir, filepath.Dir(systemEnvFile))
	for path, was := range before {
		if now, ok := after[path]; !ok || now != was {
			l.t.Errorf("%s changed (there: %v)", path, ok)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			l.t.Errorf("%s was made", path)
		}
	}
}

func (l *leftServer) now() map[string]string { return kept(l.t, l.dir, filepath.Dir(systemEnvFile)) }

// script answers a prompt with each of its steps: what was typed, or a function
// that does something first. After the last one nobody types any more.
type script struct {
	steps []func() (string, error)
	gone  chan struct{}
}

func (s *script) Read(p []byte) (int, error) {
	if len(s.steps) == 0 {
		<-s.gone
		return 0, io.EOF
	}
	step := s.steps[0]
	s.steps = s.steps[1:]
	line, err := step()
	return copy(p, line), err
}

// typing has the steps answer the prompts of a terminal.
func typing(t *testing.T, steps ...func() (string, error)) {
	t.Helper()
	s := &script{steps: steps, gone: make(chan struct{})}
	t.Cleanup(func() { close(s.gone) })
	hooked(t, &askOn, func() (io.Reader, bool) { return s, true })
}

func typed(line string) func() (string, error) {
	return func() (string, error) { return line + "\n", nil }
}

// The whole way, with no cloud to be reached: the recovery key before, the
// password after, at the same address with the same certificate.
func TestDisconnectWithTheCloudAway(t *testing.T) {
	for name, tt := range map[string]struct {
		program Program
		env     string
	}{
		"winterflow":       {Winterflow, ""},
		"winterflow-agent": {Agent, "WINTERFLOW_API_URL=http://127.0.0.1:1"},
	} {
		t.Run(name, func(t *testing.T) {
			l := connectedWith(t, map[string]string{"WINTERFLOW_API_URL": "http://127.0.0.1:1"})
			if tt.env != "" {
				l.setting(tt.env)
			}
			log := captureLog(t)
			starts, stop := l.runs(tt.program)
			l.until("the local UI", l.answers)
			spare := l.key
			if status, body, cookies := l.call("POST", "/api/v1/auth/recover", `{"key":"`+spare+`"}`, ""); status != 200 || len(cookies) == 0 {
				t.Fatalf("the recovery key before: %d %s", status, body)
			}
			print, err := cert.ConsoleFingerprint(l.certs())
			if err != nil {
				t.Fatal(err)
			}
			apps := files(t, filepath.Join(l.data(), "apps-data", "shop"))
			settings := l.read(systemEnvFile)

			answering(t, "y\n"+theAccount, true)
			code, stdout, stderr := disconnecting(tt.program)
			if code != 0 {
				t.Fatalf("exit code %d:\n%s%s\n%s", code, stdout, stderr, log())
			}
			for _, want := range []string{
				"This server will no longer be managed from Winterflow cloud.\n\nYour apps keep running. Their charts, command and alert history, variables and backups stay.\nThese end:\n",
				"- these Cloudflare addresses, until you connect Cloudflare here: shop.example.com\nWeb addresses are away for some seconds while Winterflow restarts.\n",
				"https://127.0.0.1:" + l.port, print + " (the same as before)", leaverMail, "This server is a standalone now.",
			} {
				if !strings.Contains(stdout, want) {
					t.Errorf("without %q:\n%s", want, stdout)
				}
			}
			if !l.answers() {
				t.Error("the sign-in page is not there when the command says so")
			}
			l.isStandalone()
			if now, err := cert.ConsoleFingerprint(l.certs()); err != nil || now != print {
				t.Errorf("the certificate changed: %s, %v", now, err)
			}
			if n := starts.Load(); n != 2 {
				t.Errorf("%d starts, want 2", n)
			}
			if after := files(t, filepath.Join(l.data(), "apps-data", "shop")); !maps.Equal(apps, after) {
				t.Errorf("the app's files changed:\n%q\n%q", apps, after)
			}
			if l.read(systemEnvFile) != settings {
				t.Error("the settings file changed")
			}

			before := kept(t, l.data(), l.certs())
			code, stdout, stderr = disconnecting(tt.program)
			if code != 0 || !strings.Contains(stdout, "This server was disconnected from Winterflow cloud") || !strings.Contains(stdout, "https://127.0.0.1:"+l.port) || stderr != "" {
				t.Errorf("once more: exit code %d: %s%s", code, stdout, stderr)
			}
			stop()
			for path := range kept(t, l.data(), l.certs()) {
				if _, ok := before[path]; !ok && strings.Contains(path, "disconnect") {
					t.Errorf("%s was made", path)
				}
			}
		})
	}
}

// Wherever it ends, either nothing is changed or the disconnect is decided, and
// it can be run again.
func TestDisconnectInterrupted(t *testing.T) {
	l := connectedWith(t, nil)
	before := l.now()
	answers := []string{"y", leaverMail, leaverPass, leaverPass}
	for n := range answers {
		for name, end := range map[string]func(stop func()) (string, error){
			"Ctrl-C": func(stop func()) (string, error) { stop(); select {} },
			"closed": func(func()) (string, error) { return "", io.EOF },
		} {
			t.Run(name+" at "+[]string{"the question", "the address", "the password", "the password again"}[n], func(t *testing.T) {
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				hooked(t, &interruptible, func() (context.Context, context.CancelFunc) { return ctx, stop })
				var steps []func() (string, error)
				for _, a := range answers[:n] {
					steps = append(steps, typed(a))
				}
				typing(t, append(steps, func() (string, error) { return end(stop) })...)
				l := *l
				l.t = t
				code, stdout, stderr := disconnecting(Winterflow)
				l.unchanged(before, code, stdout, stderr, "Nothing was changed.")
			})
		}
	}
	t.Run("no", func(t *testing.T) {
		typing(t, typed(""))
		code, stdout, stderr := disconnecting(Winterflow)
		l.unchanged(before, code, stdout, stderr, "Nothing was changed.")
	})
	t.Run("before the commit", func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		hooked(t, &interruptible, func() (context.Context, context.CancelFunc) { return ctx, stop })
		hooked(t, &rehearsed, func(*bootstrap.Database) { stop() })
		answering(t, "y\n"+theAccount, true)
		code, stdout, stderr := disconnecting(Winterflow)
		l.unchanged(before, code, stdout, stderr, "Nothing was changed.")
	})

	// The service runs, and the command is gone right after it was decided.
	_, stop := l.runs(Winterflow)
	l.until("the local UI", l.answers)
	ctx, interrupt := context.WithCancel(context.Background())
	old := interruptible
	interruptible = func() (context.Context, context.CancelFunc) { return ctx, interrupt }
	hooked(t, &committed, func() { interrupt() })
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "is disconnected all the same") {
		t.Errorf("after the commit: exit code %d: %s%s", code, stdout, stderr)
	}
	interruptible, committed = old, func() {}
	// Nothing is asked any more.
	answering(t, "", false)
	code, stdout, stderr = disconnecting(Winterflow)
	if code != 0 || !strings.Contains(stdout, "https://127.0.0.1:"+l.port) || strings.Contains(stdout, "will no longer") {
		t.Errorf("run again: exit code %d: %s%s", code, stdout, stderr)
	}
	if !l.finished() {
		t.Error("it is not finished")
	}
	stop()
}

// Each of these is found before anybody is asked for a password, and nothing is
// changed.
func TestDisconnectRehearsalFailureChangesNothing(t *testing.T) {
	usesPass := func(l *leftServer) {
		l.addApp("needy", `{}`, "x:$"+"{PASS}")
		write(l.t, filepath.Join(l.data(), "apps-data", "needy", ".env.shared.secrets"), "PASS=\"old\"\n")
	}
	snapshot := func(l *leftServer) string { return filepath.Join(l.data(), "vars", "snapshot.json") }
	replace := func(t *testing.T, path, old, new string) {
		raw, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(raw), old) {
			t.Fatalf("%s lacks %q: %v", path, old, err)
		}
		write(t, path, strings.ReplaceAll(string(raw), old, new))
	}
	for name, tt := range map[string]struct {
		setup func(t *testing.T, l *leftServer)
		want  string
	}{
		"no room": {func(t *testing.T, l *leftServer) {
			hooked(t, &roomFor, func(n uint64, _ string, _ ...string) error {
				if n != 3 {
					t.Errorf("room for %d databases", n)
				}
				return localdb.ErrNoRoom
			})
		}, "not enough free space"},
		"two databases": {func(t *testing.T, l *leftServer) {
			addUser(t, l.console())
			execDB(t, l.db(), `UPDATE user_connected_accounts SET external_id = 'srv-0'`)
		}, "There are two databases with data"},
		"a damaged database": {func(t *testing.T, l *leftServer) {
			write(t, l.db(), strings.Repeat("garbage ", 1000))
		}, "is damaged"},
		"a damaged key": {func(t *testing.T, l *leftServer) {
			write(t, filepath.Join(l.certs(), cert.AgentKeyFile), "x")
		}, "agent.key can't be used"},
		"another key's certificate": {func(t *testing.T, l *leftServer) {
			other := t.TempDir()
			if _, _, err := cert.EnsureAgentIdentity(other, "srv-1"); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(l.certs(), cert.AgentCertFile), l.read(filepath.Join(other, cert.AgentCertFile)))
		}, "agent.crt"},
		"a server that left, without its data": {func(t *testing.T, l *leftServer) {
			if err := serverstate.WriteMark(l.certs(), serverstate.Mark{ServerID: "srv-1", State: serverstate.Owned}); err != nil {
				t.Fatal(err)
			}
		}, "is mounted"},
		"a standalone's certificate": {func(t *testing.T, l *leftServer) {
			if err := cert.RenewAgentIdentity(l.certs(), "srv-1"); err != nil {
				t.Fatal(err)
			}
		}, "of a standalone Winterflow"},
		"another id in the settings": {func(t *testing.T, l *leftServer) { l.setting("AGENT_ID=srv-2") }, "srv-2"},
		"another id in hub.json": {func(t *testing.T, l *leftServer) {
			write(t, hubfile.Path(l.data()), `{"host":"127.0.0.1","port":"1","server_id":"srv-3"}`)
		}, "srv-3"},
		"hub.json that can't be read": {func(t *testing.T, l *leftServer) { write(t, hubfile.Path(l.data()), `{"host`) }, "hub.json"},
		"only hub.json": {func(t *testing.T, l *leftServer) {
			replace(t, systemEnvFile, "CLOUD_CONNECTED=true\n", "")
		}, "CLOUD_CONNECTED=true"},
		"no snapshot": {func(t *testing.T, l *leftServer) {
			usesPass(l)
			if err := os.Remove(snapshot(l)); err != nil {
				t.Fatal(err)
			}
		}, noVariablesText},
		"another server's snapshot": {func(t *testing.T, l *leftServer) {
			usesPass(l)
			replace(t, snapshot(l), "srv-1", "srv-0")
		}, noVariablesText},
		"a damaged snapshot": {func(t *testing.T, l *leftServer) { write(t, snapshot(l), "{") }, "shared variables"},
		"a restore": {func(t *testing.T, l *leftServer) {
			write(t, filepath.Join(l.data(), "backups", "restoring.json"), `[{"app":"shop"}]`)
		}, "restore"},
		"no apps folder": {func(t *testing.T, l *leftServer) {
			write(t, filepath.Join(l.certs(), "apps-folder.mark"), "x")
			if err := os.RemoveAll(filepath.Join(l.data(), "apps-data")); err != nil {
				t.Fatal(err)
			}
		}, "The apps folder is missing"},
		"a database that is lost": {func(t *testing.T, l *leftServer) {
			if err := os.Rename(l.db(), l.db()+".copy-1"); err != nil {
				t.Fatal(err)
			}
		}, "start the service (sudo systemctl start winterflow)"},
	} {
		t.Run(name, func(t *testing.T) {
			l := connectedWith(t, nil)
			tt.setup(t, l)
			before := l.now()
			typing(t, func() (string, error) { t.Error("it asks"); return "", io.EOF })
			code, stdout, stderr := disconnecting(Winterflow)
			l.unchanged(before, code, stdout, stderr, tt.want)
			if strings.Contains(stderr, ".rehearsal-") {
				t.Errorf("it names its own files: %s", stderr)
			}
		})
	}

	// Without an app that needs them it goes on without them.
	l := connectedWith(t, nil)
	if err := os.Remove(snapshot(l)); err != nil {
		t.Fatal(err)
	}
	answering(t, theAccount, false)
	if code, stdout, stderr := disconnecting(Winterflow, "--yes"); code != 0 {
		t.Errorf("without variables: exit code %d: %s%s", code, stdout, stderr)
	}
}

// A release from before serve.lock that runs is noticed by its database alone.
func TestDisconnectWhileAnOldReleaseRuns(t *testing.T) {
	l := connectedWith(t, nil)
	conn, err := sqlite.Open(t.Context(), sqlite.Scheme+l.db())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM users`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	typing(t, func() (string, error) { t.Error("it asks"); return "", io.EOF })
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "Another program has the database") || !strings.Contains(stderr, "Nothing was changed.") || l.left() != nil {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
}

func TestTwoDisconnectsAtOnce(t *testing.T) {
	l := connectedWith(t, nil)
	var second int
	var said string
	typing(t, func() (string, error) {
		second, _, said = disconnecting(Winterflow)
		return "y\n", nil
	}, typed(leaverMail), typed(leaverPass), typed(leaverPass))
	if code, stdout, stderr := disconnecting(Winterflow); code != 0 {
		t.Errorf("the first: exit code %d: %s%s", code, stdout, stderr)
	}
	if second != 1 || !strings.Contains(said, "another command") || !strings.Contains(said, "Wait for it to end") {
		t.Errorf("the second: exit code %d: %s", second, said)
	}
	if l.left() == nil {
		t.Error("it is not disconnected")
	}
}

func TestDisconnectWhileConnecting(t *testing.T) {
	l := connectedWith(t, nil)
	l.setting("WINTERFLOW_API_URL=" + os.Getenv("WINTERFLOW_API_URL"))
	var second int
	var said string
	typing(t, func() (string, error) { t.Error("it asks"); return "", io.EOF })
	url := whenAsked(t, claimedAPI(t), func() { second, _, said = disconnecting(Winterflow) })
	if code, stdout, stderr := connectAt(url, "--reenroll"); code != 0 {
		t.Errorf("connect: exit code %d: %s%s", code, stdout, stderr)
	}
	if second != 1 || !strings.Contains(said, "another command") {
		t.Errorf("disconnect meanwhile: exit code %d: %s", second, said)
	}
	typing(t, func() (string, error) {
		second, _, said = connectAt(url, "--reenroll")
		return "", io.EOF
	})
	disconnecting(Winterflow)
	if second != 1 || !strings.Contains(said, "another command") {
		t.Errorf("connect meanwhile: exit code %d: %s", second, said)
	}
}

// What the running service has only in its -wal is in the rehearsal.
func TestDisconnectCopiesFromTheRunningService(t *testing.T) {
	sampleSoon(t)
	l := connectedWith(t, nil)
	_, stop := l.runs(Winterflow)
	l.until("a sample", func() bool { return l.answers() && recorded(t, l.db(), "metric_samples") > 0 })
	alone, err := sqlite.OpenAlone(t.Context(), sqlite.Scheme+l.db())
	if err != nil {
		t.Fatal(err)
	}
	inFile := -1
	_ = alone.QueryRow(`SELECT count(*) FROM metric_samples`).Scan(&inFile)
	alone.Close()
	if inFile > 0 {
		t.Fatalf("%d samples are in the file itself", inFile)
	}
	samples, dir := 0, ""
	hooked(t, &rehearsed, func(d *bootstrap.Database) {
		dir = filepath.Dir(d.Path)
		if err := d.Conn.SQL.QueryRow(`SELECT count(*) FROM metric_samples`).Scan(&samples); err != nil {
			t.Error(err)
		}
		if !l.answers() {
			t.Error("the local UI is away")
		}
	})
	hooked(t, &beforeCommit, func() {
		if samples == 0 {
			t.Error("the rehearsal has no samples")
		}
		for _, left := range []string{dir, l.db() + serverstate.RehearsalSuffix, filepath.Join(l.data(), serverstate.CopyRequestFile), filepath.Join(l.data(), serverstate.CopyAnswerFile)} {
			if _, err := os.Lstat(left); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s is still there: %v", left, err)
			}
		}
		if l.left() != nil || !l.answers() {
			t.Error("the service is not as it was")
		}
	})
	answering(t, "y\n"+theAccount, true)
	// What a killed command left is in nobody's way.
	write(t, l.db()+serverstate.RehearsalSuffix, "old")
	write(t, filepath.Join(l.data(), serverstate.CopyRequestFile), "")
	if code, stdout, stderr := disconnecting(Winterflow); code != 0 {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if n := recorded(t, l.db(), "metric_samples"); n < samples || n == 0 {
		t.Errorf("%d samples afterwards, want at least %d", n, samples)
	}
	stop()
}

// A running service without a database says why there is no copy, and one that
// is too old says nothing.
func TestDisconnectWithoutACopy(t *testing.T) {
	l := connectedWith(t, nil)
	if err := os.Rename(l.db(), l.db()+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(l.db(), 0o700); err != nil {
		t.Fatal(err)
	}
	_, stop := l.runs(Winterflow)
	l.until("the agent", l.reports)
	typing(t, func() (string, error) { t.Error("it asks"); return "", io.EOF })
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "Nothing was changed.") || !strings.Contains(stderr, "database") || l.left() != nil {
		t.Errorf("without a database: exit code %d: %s%s", code, stdout, stderr)
	}
	stop()

	if err := os.Remove(l.db()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(l.db()+".away", l.db()); err != nil {
		t.Fatal(err)
	}
	hooked(t, &copyWait, 100*time.Millisecond)
	release := running(t, l.data())
	before := l.now()
	code, stdout, stderr = disconnecting(Winterflow)
	l.unchanged(before, code, stdout, stderr, "sudo systemctl restart winterflow")
	hooked(t, &copyWait, time.Minute)
	// It ends while it is asked.
	go func() {
		for {
			if _, err := os.Lstat(filepath.Join(l.data(), serverstate.CopyRequestFile)); err == nil {
				release()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	code, stdout, stderr = disconnecting(Winterflow)
	l.unchanged(before, code, stdout, stderr, "ended")
}

// Without a UI the service still has the database open, and there is no page to
// wait for.
func TestDisconnectWithoutAUI(t *testing.T) {
	l := connectedWith(t, map[string]string{"WEB_PORT": "0"})
	write(t, systemEnvFile, strings.Replace(l.read(systemEnvFile), "WEB_PORT="+l.port, "WEB_PORT=0", 1))
	log := captureLog(t)
	l.runs(Winterflow)
	l.until("the agent", l.reports)
	l.until("the database", func() bool { return strings.Contains(log(), "history is still recorded") })
	answering(t, theAccount, false)
	code, stdout, stderr := disconnecting(Winterflow, "--yes")
	if code != 0 || !strings.Contains(stdout, "This server is a standalone now.") || !strings.Contains(stdout, "set a port in "+systemEnvFile) || !l.finished() {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
}

// A server that was killed has rows in its -wal. The command uses them, leaves
// them where they are, and says that the service has to be started.
func TestDisconnectServiceStopped(t *testing.T) {
	sampleSoon(t)
	l := connectedWith(t, nil)
	_, stop := l.runs(Winterflow)
	l.until("a sample", func() bool { return l.answers() && recorded(t, l.db(), "metric_samples") > 0 })
	killed := l.powerCut()
	stop()
	l.at(killed)
	t.Setenv("DATABASE_URL", "")
	l.writeSettings()
	if fi, err := os.Stat(l.db() + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("no -wal: %v, %v", fi, err)
	}
	before := l.now()
	samples := 0
	hooked(t, &rehearsed, func(d *bootstrap.Database) {
		_ = d.Conn.SQL.QueryRow(`SELECT count(*) FROM metric_samples`).Scan(&samples)
	})
	hooked(t, &beforeCommit, func() {
		if after := l.now(); !maps.Equal(before, after) {
			t.Error("something changed before the commit")
		}
		if _, yes, _ := serverstate.Running(l.data()); yes {
			t.Error("the service can't be started")
		}
	})
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 0 || !strings.Contains(stdout, "sudo systemctl start winterflow") || strings.Contains(stdout, "is a standalone now") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if samples == 0 {
		t.Error("the rehearsal lacks what was in the -wal")
	}
	d := l.left()
	if d == nil || d.Finished || d.ServerID != "srv-1" || d.Email != leaverMail || d.ID == "" {
		t.Fatalf("decided: %+v", d)
	}
	fi, err := os.Stat(filepath.Join(l.data(), serverstate.DisconnectedFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi, err)
	}
	// Once more, still stopped: nothing is asked, and the decision stays.
	typing(t, func() (string, error) { t.Error("it asks"); return "", io.EOF })
	if code, stdout, stderr := disconnecting(Winterflow); code != 0 || !strings.Contains(stdout, "sudo systemctl start winterflow") || l.left().ID != d.ID {
		t.Errorf("again: exit code %d: %s%s", code, stdout, stderr)
	}
	if code := l.serveUntil(t, Winterflow, []string{"serve"}, l.answers); code != 0 {
		t.Errorf("serve: exit code %d", code)
	}
	if !l.finished() {
		t.Error("it is not finished")
	}
}

// The disk with the database is away when the service comes back: nothing is made
// in its place, the command says so, and it all goes on once the disk is there.
func TestDisconnectAndTheDatabasesDiskIsAway(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "disk")
	path := filepath.Join(disk, "server.sqlite")
	if err := os.Mkdir(disk, 0o700); err != nil {
		t.Fatal(err)
	}
	l := connectedWith(t, map[string]string{"DATABASE_URL": sqlite.Scheme + path})
	l.setting("DATABASE_URL=" + sqlite.Scheme + path)
	log := captureLog(t)
	var away atomic.Bool
	_, stop := l.runs(Winterflow, func() {
		if away.CompareAndSwap(false, true) {
			if err := os.Rename(disk, disk+".away"); err != nil {
				t.Error(err)
			}
		}
	})
	l.until("the local UI", l.answers)
	wait := disconnectWait
	hooked(t, &disconnectWait, 2*time.Second)
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "isn't a standalone yet") || !strings.Contains(stderr, path+" is missing") || !strings.Contains(stderr, "mount it") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, path+" is missing") {
		t.Errorf("it waits without saying why: %s", stdout)
	}
	if d := l.left(); d == nil || !d.HadDatabase || d.Finished || d.Converted {
		t.Errorf("the decision: %+v", d)
	}
	if _, err := os.Lstat(disk); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("something was made in its place: %v", err)
	}
	if l.listens() {
		t.Error("there is a UI")
	}
	if !strings.Contains(log(), path+" is missing") {
		t.Error("the log doesn't say what it waits for")
	}
	// Stopped, and the settings file alone says where the database is.
	stop()
	os.Unsetenv("DATABASE_URL")
	disconnectWait = wait
	code, stdout, stderr = disconnecting(Winterflow)
	if code != 0 || !strings.Contains(stdout, path+" is missing") || !strings.Contains(stdout, "sudo systemctl start winterflow") {
		t.Errorf("stopped: exit code %d: %s%s", code, stdout, stderr)
	}
	t.Setenv("DATABASE_URL", sqlite.Scheme+path)
	// Both are this process: the command must not come while the start reads the
	// environment.
	if err := os.WriteFile(l.calls, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, stop = l.runs(Winterflow)
	l.until("the agent", l.reports)
	if err := os.Rename(disk+".away", disk); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = disconnecting(Winterflow)
	if code != 0 || strings.Contains(stdout, "is missing") {
		t.Errorf("with the disk: exit code %d: %s%s", code, stdout, stderr)
	}
	l.isStandalone()
	stop()
}

// The file says whether there was a database, and the command, when there is
// none, that there is nothing to keep.
func TestDisconnectWithoutADatabase(t *testing.T) {
	l := connectedWith(t, nil)
	if err := os.Remove(l.db()); err != nil {
		t.Fatal(err)
	}
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 0 || !strings.Contains(stdout, "There is no database at "+l.db()) || l.left() == nil || l.left().HadDatabase {
		t.Errorf("exit code %d, %+v: %s%s", code, l.left(), stdout, stderr)
	}
	// It goes away while somebody types.
	l = connectedWith(t, nil)
	typing(t, func() (string, error) { return "y\n", os.Rename(l.db(), l.db()+".away") }, typed(leaverMail), typed(leaverPass), typed(leaverPass))
	code, stdout, stderr = disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "is gone") || !strings.Contains(stderr, "Nothing was changed.") || l.left() != nil {
		t.Errorf("gone meanwhile: exit code %d: %s%s", code, stdout, stderr)
	}
}

// A service that nothing starts again is noticed.
func TestDisconnectServiceStaysDown(t *testing.T) {
	l := connectedWith(t, nil)
	hooked(t, &comesBack, 200*time.Millisecond)
	ended := make(chan int, 1)
	go func() { ended <- Main(Winterflow, []string{"serve"}, io.Discard, io.Discard) }()
	l.until("the local UI", l.answers)
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "wasn't started again") || !strings.Contains(stderr, "sudo systemctl start winterflow") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if code := <-ended; code != 1 {
		t.Errorf("serve ended with %d, want 1", code)
	}
}

// The server went back to the cloud: the command says so and why, and can be run
// again.
func TestDisconnectGivenUp(t *testing.T) {
	l := connectedWith(t, nil)
	var broken atomic.Bool
	broken.Store(true)
	afterSteps(t, func(step int) error {
		if step == stepOpen && broken.Load() {
			return errors.New("The disk is full")
		}
		return nil
	})
	l.runs(Winterflow)
	l.until("the local UI", l.answers)
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "stays connected to Winterflow cloud") || !strings.Contains(stderr, "The disk is full.") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if l.left() != nil {
		t.Error("it is disconnected")
	}
	broken.Store(false)
	l.until("the local UI again", l.answers)
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr = disconnecting(Winterflow)
	if code != 0 || !strings.Contains(stdout, "The disk is full.") || !l.finished() {
		t.Errorf("once more: exit code %d: %s%s", code, stdout, stderr)
	}
}

// It takes longer than the command waits.
func TestDisconnectTakesLonger(t *testing.T) {
	l := connectedWith(t, nil)
	hooked(t, &disconnectWait, 300*time.Millisecond)
	afterSteps(t, func(step int) error {
		if step == stepTell {
			return errors.New("not yet")
		}
		return nil
	})
	l.runs(Winterflow)
	l.until("the local UI", l.answers)
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "isn't a standalone yet") || !strings.Contains(stderr, "journalctl") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
}

func TestDisconnectOfAStandalone(t *testing.T) {
	dir, _ := standaloneWithCopies(t)
	quickly(t)
	before := kept(t, dir, filepath.Dir(systemEnvFile))
	typing(t, func() (string, error) { t.Error("it asks"); return "", io.EOF })
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "is not connected to Winterflow cloud") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if after := kept(t, dir, filepath.Dir(systemEnvFile)); !maps.Equal(before, after) {
		t.Errorf("changed:\n%q\n%q", before, after)
	}
}

// As ship has it, run from another folder, with paths that count from the
// service's. What restores the database afterwards finds the same one.
func TestDisconnectFindsShipsFolders(t *testing.T) {
	for name, tt := range map[string]struct {
		program       Program
		env, unit     string
		ownUnit, more string
	}{
		"winterflow":       {Winterflow, "winterflow.env", "box", "box", "CLOUD_CONNECTED=true\n"},
		"winterflow-agent": {Agent, "agent.env", "box-agent", "box-agent", ""},
	} {
		t.Run(name, func(t *testing.T) {
			l := connectedWith(t, nil)
			data := filepath.Join(shipRoot, "var/lib/box")
			if err := os.MkdirAll(filepath.Dir(data), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(l.dir, data); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(systemEnvFile); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(shipRoot, "etc/box", tt.env)
			write(t, file, tt.more+"AGENT_DATA_DIR=data\nHUB_CERT_DIR=certs\nWEB_LISTEN_ADDR=127.0.0.1\nWEB_PORT="+l.port+"\n")
			write(t, filepath.Join(shipRoot, "etc/systemd/system", tt.unit+".service"), "")
			runsAt(filepath.Join(shipRoot, "opt/box", tt.program.Name))
			for _, name := range []string{"AGENT_DATA_DIR", "HUB_CERT_DIR", "AGENT_ID"} {
				os.Unsetenv(name)
			}
			t.Chdir(t.TempDir())
			answering(t, theAccount, false)
			code, stdout, stderr := disconnecting(tt.program, "--yes")
			if code != 0 || !strings.Contains(stdout, "sudo systemctl start "+tt.ownUnit+")") {
				t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
			}
			l.at(data)
			if l.left() == nil {
				t.Fatal("it is not disconnected")
			}
			if code := l.serveUntil(t, tt.program, []string{"serve", "-env-file", file}, l.answers); code != 0 {
				t.Fatalf("serve: exit code %d", code)
			}
			write(t, l.db(), "garbage")
			os.Unsetenv("AGENT_DATA_DIR")
			os.Unsetenv("HUB_CERT_DIR")
			if code, stdout, stderr := restoreDB(tt.program, "--yes"); code != 0 || !strings.Contains(stdout, leaverMail) {
				t.Errorf("restore-database: exit code %d: %s%s", code, stdout, stderr)
			}
		})
	}
}

// Nobody is there to ask, and nothing came that answers.
func TestDisconnectWithoutATerminal(t *testing.T) {
	l := connectedWith(t, nil)
	before := l.now()
	for name, tt := range map[string]struct {
		answers string
		args    []string
		want    string
	}{
		"not asked":      {"y\n" + theAccount, nil, "--yes"},
		"nothing":        {"", []string{"--yes"}, "Nothing was changed"},
		"no password":    {leaverMail + "\n", []string{"--yes"}, "Nothing was changed"},
		"once":           {leaverMail + "\n" + leaverPass + "\n", []string{"--yes"}, "Nothing was changed"},
		"no address":     {"sam\n" + leaverPass + "\n" + leaverPass + "\n", []string{"--yes"}, "address"},
		"short":          {leaverMail + "\nabc\nabc\n", []string{"--yes"}, "at least 4 characters"},
		"two passwords":  {leaverMail + "\n" + leaverPass + "\nanother one\n", []string{"--yes"}, "not the same"},
		"too many words": {"", []string{"--yes", "now"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			answering(t, tt.answers, false)
			code, stdout, stderr := disconnecting(Winterflow, tt.args...)
			if tt.want == "" {
				if code != 2 {
					t.Errorf("exit code %d, want 2", code)
				}
				return
			}
			l.unchanged(before, code, stdout, stderr, tt.want)
			for _, secret := range []string{leaverPass, "another one"} {
				if strings.Contains(stdout+stderr, secret) {
					t.Errorf("the password is printed: %s%s", stdout, stderr)
				}
			}
		})
	}
	// The same rules as the registration's: trimmed, in lower case.
	answering(t, "  Sam@Example.com \r\n"+leaverPass+"\r\n"+leaverPass, false)
	if code, stdout, stderr := disconnecting(Winterflow, "--yes"); code != 0 || l.left() == nil || l.left().Email != leaverMail {
		t.Errorf("exit code %d, %+v: %s%s", code, l.left(), stdout, stderr)
	}
}

// What it says before it asks is about this server.
func TestDisconnectQuestion(t *testing.T) {
	l := connectedWith(t, nil)
	question := func() string {
		typing(t, typed("n"))
		_, stdout, _ := disconnecting(Winterflow)
		return stdout
	}
	const whole = `This server will no longer be managed from Winterflow cloud.

Your apps keep running. Their charts, command and alert history, variables and backups stay.
These end:
- managing this server from the cloud, for everybody in your organization
- its recovery keys: you sign in with an email and a password instead
- alert notifications, until you add a channel here
- these Cloudflare addresses, until you connect Cloudflare here: shop.example.com
Web addresses are away for some seconds while Winterflow restarts.
A server with apps can't be connected to the cloud again yet.
Don't install an older release afterwards: it doesn't know a disconnected server.
`
	if got := question(); !strings.Contains(got, whole) {
		t.Errorf("want\n%s\ngot\n%s", whole, got)
	}
	l.addApp("broken", `{`, "nginx")
	if got := question(); !strings.Contains(got, "shop.example.com, and those of the app broken, whose settings can't be read\n") {
		t.Errorf("an app that can't be read:\n%s", got)
	}
	for _, app := range []string{"shop", "broken"} {
		if err := os.RemoveAll(filepath.Join(l.data(), "apps-data", app)); err != nil {
			t.Fatal(err)
		}
	}
	// A former standalone's own channels work again.
	execDB(t, l.db(), `INSERT INTO notification_channels (channel_id, organization_id, name, service, url_encrypted, created_at) SELECT 'c', organization_id, 'n', 'ntfy', 'x', CURRENT_TIMESTAMP FROM organizations`)
	got := question()
	if strings.Contains(got, "Cloudflare") || strings.Contains(got, "until you add a channel") || !strings.Contains(got, "this server's own channels") {
		t.Errorf("without addresses, with a channel:\n%s", got)
	}
	write(t, systemEnvFile, regexp.MustCompile(`WEB_PORT=\d+`).ReplaceAllString(l.read(systemEnvFile), "WEB_PORT=0"))
	if got := question(); !strings.Contains(got, "WEB_PORT=0") {
		t.Errorf("without a UI:\n%s", got)
	}
}

// Not on the screen, in the log, in a file, or in what it says went wrong.
func TestPasswordIsNeverPrinted(t *testing.T) {
	l := connectedWith(t, nil)
	log := captureLog(t)
	// Short enough to turn up in a key file by chance, but for the "#" and "~".
	const wrong, short = "another-password", "#q~"
	_, stop := l.runs(Winterflow)
	l.until("the local UI", l.answers)
	typing(t, typed("y"), typed("not an address"), typed(leaverMail), typed(short), typed(leaverPass), typed(wrong), typed(leaverPass), typed(leaverPass))
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 0 {
		t.Fatalf("exit code %d: %s%s", code, stdout, stderr)
	}
	stop()
	all := files(t, l.dir, filepath.Dir(systemEnvFile))
	all["stdout"], all["stderr"], all["the log"] = stdout, stderr, log()
	for where, content := range all {
		for _, secret := range []string{leaverPass, wrong, short} {
			if strings.Contains(content, secret) {
				t.Errorf("%q is in %s", secret, where)
			}
		}
		if strings.Contains(content, "$argon2id$") && !strings.HasPrefix(where, l.db()) {
			t.Errorf("the hash is in %s", where)
		}
	}
	for _, want := range []string{"The address", "at least 4 characters", "not the same"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("without %q: %s", want, stdout)
		}
	}
	if got := config.NewServerConfig("disconnected").GetWebPort().Port; got == 0 {
		t.Error("the port is gone")
	}
}
