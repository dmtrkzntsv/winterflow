package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// lockedBuffer is a log the test reads while goroutines write it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// removeAtEnd removes dir, a folder the agent writes in, after the test. The
// agent's goroutines end by themselves shortly after the test's stop, and
// one may still write, or make the folder again, while it is removed: it is
// removed until it stays away for 50 ms. Call it after the last t.Setenv, so
// that the real environment is back only once they have ended.
func removeAtEnd(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		for gone, tries := 0, 0; gone < 5; tries++ {
			if tries == 200 {
				t.Errorf("%s can't be removed", dir)
				return
			}
			if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
				gone++
			} else {
				gone = 0
				_ = os.RemoveAll(dir)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// serveEnv is a folder and an environment to serve in without the machine's
// Docker, hub, API or catalog: a docker that only notes its calls and fails (or
// succeeds, once there is a file calls.ok), and addresses where nothing listens.
type serveEnv struct{ dir, calls string }

func newServeEnv(t *testing.T, env map[string]string) serveEnv {
	t.Helper()
	cleanEnv(t)
	t.Chdir(t.TempDir())
	bin := t.TempDir()
	dir, err := os.MkdirTemp("", "winterflow-test-")
	if err != nil {
		t.Fatal(err)
	}
	e := serveEnv{dir: dir, calls: filepath.Join(bin, "calls")}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >>"+e.calls+"\n[ -e "+e.calls+".ok ]\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"PATH":               bin,
		"DOCKER_HOST":        "unix://" + filepath.Join(bin, "none.sock"),
		"AGENT_DATA_DIR":     filepath.Join(dir, "data"),
		"HUB_CERT_DIR":       filepath.Join(dir, "certs"),
		"DATABASE_URL":       "sqlite://" + e.database(),
		"INGRESS_ENABLED":    "false",
		"HUB_HOST":           "127.0.0.1",
		"HUB_PORT":           "1",
		"WINTERFLOW_API_URL": "http://127.0.0.1:1",
		"CATALOG_URL":        "",
		"WEB_PORT":           "0", // never the real one
	} {
		t.Setenv(name, value)
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
	removeAtEnd(t, dir)
	return e
}

func (e serveEnv) database() string { return filepath.Join(e.dir, "winterflow.sqlite") }

// console is the local UI's database of an older release.
func (e serveEnv) console() string { return filepath.Join(e.dir, "data", "console.sqlite") }

// serveUntil runs the program until up answers true, stops it with SIGTERM as
// systemd does, and answers its exit code.
func (e serveEnv) serveUntil(t *testing.T, p Program, args []string, up func() bool) int {
	t.Helper()
	return e.serveWithin(t, 20*time.Second, p, args, up)
}

// serveWithin is serveUntil for what takes longer.
func (e serveEnv) serveWithin(t *testing.T, atMost time.Duration, p Program, args []string, up func() bool) int {
	t.Helper()
	done := make(chan int, 1)
	go func() { done <- Main(p, args, io.Discard, io.Discard) }()
	for deadline := time.Now().Add(atMost); !up(); time.Sleep(5 * time.Millisecond) {
		select {
		case code := <-done:
			t.Fatalf("it ended with %d before the stop", code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("it did not start")
		}
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		return code
	case <-time.After(20 * time.Second):
		t.Fatal("it did not end after the stop")
		return -1
	}
}

// reports says that the agent works: its status reporter, which starts last,
// asked Docker for every app's containers.
func (e serveEnv) reports() bool {
	raw, _ := os.ReadFile(e.calls)
	return strings.Contains(string(raw), "ps --all --no-trunc")
}

// A hub that takes the agent and drops it again does not have the state sent
// each time, but the last stream always gets it, and the first at once.
func TestAnnouncesAreSpaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var mu sync.Mutex // the calls come from timers
		var at []time.Duration
		call := spaced(ctx, 10*time.Second, func() {
			mu.Lock()
			defer mu.Unlock()
			at = append(at, time.Since(start))
		})
		called := func() []time.Duration {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(at)
		}
		for range 13 { // at 0 s, 1 s, ... 12 s
			call()
			synctest.Wait()
			time.Sleep(time.Second)
		}
		time.Sleep(time.Minute)
		call() // long after the last one
		call()
		time.Sleep(time.Minute)
		if want := []time.Duration{0, 10 * time.Second, 20 * time.Second, 73 * time.Second, 83 * time.Second}; !slices.Equal(called(), want) {
			t.Errorf("called at %v, want %v", called(), want)
		}
		call()
		call()
		cancel()
		time.Sleep(time.Minute)
		if n := len(called()); n != 6 {
			t.Errorf("called %d times, want none after the end", n)
		}
	})
}

// recorded counts the rows of a table in the database at path, which may be
// open.
func recorded(t *testing.T, path, table string) (n int) {
	t.Helper()
	conn, done, err := sqlite.OpenReadOnly(context.Background(), sqlite.Scheme+path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if err != nil {
		return 0 // being made
	}
	defer done()
	_ = conn.QueryRow("SELECT count(*) FROM " + table).Scan(&n)
	return n
}

// addOwner makes a database as a standalone with an account and a server leaves
// it.
func addOwner(t *testing.T, path string) {
	t.Helper()
	d, err := db.Open(dbtest.Log, sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.SeedServer(t, d, dbtest.ID(1), dbtest.ID(11))
	r, err := userrepo.New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.BootstrapLocalAdmin(t.Context(), "Ann", "ann@example.com", "password-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

// With WEB_PORT=0 nothing listens, connected or not, and the server's history is
// recorded all the same: what the agent reports lands in the database, samples
// too.
func TestPortZeroStillRecords(t *testing.T) {
	sampleSoon(t)
	connected := map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1"}
	for name, tt := range map[string]struct {
		program Program
		args    []string
		env     map[string]string
	}{
		"standalone":   {Winterflow, []string{"serve"}, nil},
		"connected":    {Winterflow, []string{"serve"}, connected},
		"agent":        {Agent, nil, connected},
		"agent, named": {Agent, []string{"serve"}, connected},
	} {
		t.Run(name, func(t *testing.T) {
			e := newServeEnv(t, tt.env)
			if tt.env == nil {
				addOwner(t, e.database())
			}
			before := listeners(t)
			code := e.serveUntil(t, tt.program, tt.args, func() bool {
				if !e.reports() || recorded(t, e.database(), "server_capabilities") == 0 || recorded(t, e.database(), "metric_samples") == 0 {
					return false
				}
				if got := listeners(t); got != before {
					t.Errorf("%d listening sockets, were %d", got, before)
				}
				return true
			})
			if code != 0 {
				t.Errorf("exit code %d, want 0", code)
			}
			for _, file := range []string{e.console(), filepath.Join(e.dir, "certs", "console.key")} {
				if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s was made: %v", file, err)
				}
			}
		})
	}
}

// sampleSoon has the agent measure at once.
func sampleSoon(t *testing.T) {
	t.Helper()
	old := appagent.SampleEvery
	appagent.SampleEvery = 50 * time.Millisecond
	t.Cleanup(func() { appagent.SampleEvery = old })
}

// A standalone whose database can't be opened runs its agent all the same, and
// nothing listens, so nobody can register. Once the database is there it goes on
// with it, in the same process.
func TestStandaloneWithoutItsDatabase(t *testing.T) {
	old := databaseRetry
	databaseRetry = 20 * time.Millisecond
	t.Cleanup(func() { databaseRetry = old })
	sampleSoon(t)
	for _, port := range []string{"0", "a free one"} {
		for name, tt := range map[string]struct {
			spoil, repair func(t *testing.T, e serveEnv)
			want          string
		}{
			"missing": {
				func(t *testing.T, e serveEnv) {
					if err := os.Rename(e.database(), e.database()+".away"); err != nil {
						t.Fatal(err)
					}
				},
				func(t *testing.T, e serveEnv) {
					if _, err := os.Lstat(e.database()); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("a database was made: %v", err)
					}
					if err := os.Rename(e.database()+".away", e.database()); err != nil {
						t.Fatal(err)
					}
				}, "is missing"},
			"not a database": {
				func(t *testing.T, e serveEnv) {
					if err := os.Rename(e.database(), e.database()+".away"); err != nil {
						t.Fatal(err)
					}
					write(t, e.database(), strings.Repeat("no", 4096))
				},
				func(t *testing.T, e serveEnv) {
					if err := os.Rename(e.database()+".away", e.database()); err != nil {
						t.Fatal(err)
					}
				}, "is damaged"},
		} {
			t.Run("port "+port+", "+name, func(t *testing.T) {
				number := port
				if number != "0" {
					number = freePort(t)
				}
				e := newServeEnv(t, map[string]string{"WEB_PORT": number, "WEB_LISTEN_ADDR": "127.0.0.1"})
				addOwner(t, e.database())
				if err := serverstate.WriteMark(filepath.Join(e.dir, "certs"), serverstate.Mark{State: serverstate.Owned}); err != nil {
					t.Fatal(err)
				}
				tt.spoil(t, e)
				answers := func() bool {
					conn, err := net.DialTimeout("tcp", "127.0.0.1:"+number, time.Second)
					if err == nil {
						conn.Close()
					}
					return err == nil
				}
				log := captureLog(t)
				repaired := false
				code := e.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
					if !repaired {
						if !e.reports() || !strings.Contains(log(), "The database can't be used") {
							return false
						}
						if answers() {
							t.Error("something listens without a database")
						}
						tt.repair(t, e)
						repaired = true
					}
					return recorded(t, e.database(), "metric_samples") > 0 && answers() == (number != "0")
				})
				if code != 0 {
					t.Errorf("exit code %d, want 0", code)
				}
				if got := log(); strings.Count(got, "The database can't be used") != 1 || !strings.Contains(got, tt.want) {
					t.Errorf("want the reason once, with %q:\n%s", tt.want, got)
				}
			})
		}
	}
}

// A damaged database that no copy can replace is used as it always was, which
// the server reports, and nobody gets a copy of it.
func TestStandaloneOnADamagedDatabase(t *testing.T) {
	old := copyLook
	copyLook = 5 * time.Millisecond
	t.Cleanup(func() { copyLook = old })
	e := newServeEnv(t, nil)
	addOwner(t, e.database())
	conn, done, err := sqlite.OpenReadOnly(t.Context(), sqlite.Scheme+e.database())
	if err != nil {
		t.Fatal(err)
	}
	var root int64
	err = conn.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name = 'metric_samples'`).Scan(&root)
	done()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(e.database())
	if err != nil {
		t.Fatal(err)
	}
	copy(raw[(root-1)*4096:], bytes.Repeat([]byte{0xa5}, 4096))
	if err := os.WriteFile(e.database(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	request, answer := filepath.Join(e.dir, "data", serverstate.CopyRequestFile), filepath.Join(e.dir, "data", serverstate.CopyAnswerFile)
	write(t, request, "")
	log := captureLog(t)
	e.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if _, err := os.Lstat(request); err == nil {
			return false
		}
		// An answer may be from before it was open, whatever is recorded by now.
		if raw, _ := os.ReadFile(answer); !strings.Contains(string(raw), "it is damaged") {
			write(t, request, "")
			return false
		}
		return recorded(t, e.database(), "server_problems WHERE problem_id = 'database.damaged' AND severity = 'error'") > 0
	})
	if got := log(); !strings.Contains(got, "there is no sound copy of it") {
		t.Errorf("the log doesn't say so:\n%s", got)
	}
	if copies, _ := filepath.Glob(e.database() + ".*"); len(copies) != 0 {
		t.Errorf("made: %v", copies)
	}
}

// The reason is repeated every hour, and a server that stops doesn't wait.
func TestDatabaseReasonIsRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buf := &lockedBuffer{}
		log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(buf, nil))}
		ctx, stop := context.WithTimeout(t.Context(), 150*time.Minute)
		defer stop()
		tries := 0
		s := &standalone{}
		if deps := s.open(ctx, func() (*bootstrap.Deps, error) { tries++; return nil, errors.New("It is gone") }, log); deps != nil {
			t.Error("there is a database")
		}
		if n := strings.Count(buf.String(), "It is gone."); n != 3 {
			t.Errorf("logged %d times in two and a half hours, want 3", n)
		}
		if tries > 30 {
			t.Errorf("tried %d times", tries)
		}
		if d, why := s.database(); d != nil || !strings.Contains(why, "It is gone.") {
			t.Errorf("database() = %v, %q", d, why)
		}
	})
}

// Two of them would write one database.
func TestServeTwice(t *testing.T) {
	e := newServeEnv(t, nil)
	release, err := serverstate.Lock(filepath.Join(e.dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	logs := captureLog(t)
	if code := Main(Winterflow, []string{"serve"}, io.Discard, io.Discard); code != 1 || !strings.Contains(logs(), "another process runs this server") {
		t.Errorf("exit code %d:\n%s", code, logs())
	}
	if _, err := os.Stat(e.database()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a database was made: %v", err)
	}
}

// A start that read the settings just before connect changed them comes up
// connected, with the standalone's database. Under systemd, which loaded the old
// settings, it ends and is started again.
func TestStartThatOverlapsConnect(t *testing.T) {
	for name, tt := range map[string]struct{ settings, systemd bool }{
		"the settings and hub.json": {true, false}, "hub.json alone": {false, false}, "systemd loaded the settings": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newServeEnv(t, nil)
			path := filepath.Join(e.dir, "elsewhere.sqlite")
			addOwner(t, path)
			os.Unsetenv("DATABASE_URL")
			content := "DATABASE_URL=sqlite://" + path + "\n"
			write(t, systemEnvFile, content)
			if tt.systemd {
				asSystemdService(t)
			}
			beforeLock = func() {
				if tt.settings {
					write(t, systemEnvFile, content+"CLOUD_CONNECTED=true\n")
				}
				write(t, filepath.Join(e.dir, "data", "hub.json"), `{"host":"127.0.0.1","port":"1","server_id":"srv-1"}`)
			}
			t.Cleanup(func() { beforeLock = func() {} })
			logs := captureLog(t)
			if tt.systemd {
				if code := Main(Winterflow, []string{"serve"}, io.Discard, io.Discard); code != 1 || !strings.Contains(logs(), "has to start again with its new settings") {
					t.Errorf("exit code %d:\n%s", code, logs())
				}
				return
			}
			if code := e.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
				return e.reports() && strings.Contains(logs(), "history is still recorded")
			}); code != 0 {
				t.Errorf("exit code %d", code)
			}
			if recorded(t, path, "servers WHERE server_id = 'srv-1'") != 1 {
				t.Error("the standalone's server was not taken over")
			}
			if second, _ := filepath.Glob(filepath.Join(e.dir, "data", "*.sqlite")); len(second) != 0 {
				t.Errorf("another database: %v", second)
			}
		})
	}
}

// A lock that can't be taken keeps the database closed, not the agent.
func TestConnectedWithoutALock(t *testing.T) {
	e := newConsoleEnv(t, nil)
	var ok atomic.Bool
	released := make(chan struct{})
	e.ui.lock = func() (func(), error) {
		if !ok.Load() {
			return nil, errors.New("no permission")
		}
		return func() { close(released) }, nil
	}
	ctx, stop := context.WithCancel(e.ctx)
	e.done = e.ui.start(ctx)
	e.waitFor("the problem", func() bool { return strings.Contains(e.problem("console.running"), "no permission.") })
	if _, err := os.Stat(e.database()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the database was opened: %v", err)
	}
	ok.Store(true)
	e.waitFor("the local UI", func() bool { return e.info().Enabled })
	stop()
	select {
	case <-released:
	case <-time.After(20 * time.Second):
		t.Error("the lock was not let go")
	}
}

// listeners counts this process's listening TCP sockets.
func listeners(t *testing.T) int {
	t.Helper()
	own := map[string]bool{}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("needs /proc")
	}
	for _, fd := range fds {
		if link, err := os.Readlink("/proc/self/fd/" + fd.Name()); err == nil {
			own[link] = true
		}
	}
	n := 0
	for _, table := range []string{"/proc/self/net/tcp", "/proc/self/net/tcp6"} {
		raw, _ := os.ReadFile(table)
		for _, line := range strings.Split(string(raw), "\n") {
			if f := strings.Fields(line); len(f) > 9 && f[3] == "0A" && own["socket:["+f[9]+"]"] {
				n++
			}
		}
	}
	return n
}

// A connected server answers on its web port, whatever the program is called,
// with the database of the standalone it may have been.
func TestServeConnected(t *testing.T) {
	for name, tt := range map[string]struct {
		program Program
		args    []string
		tls     string
	}{
		"winterflow":                {Winterflow, []string{"serve"}, ""},
		"agent":                     {Agent, nil, ""},
		"agent, behind a TLS proxy": {Agent, nil, "off"},
	} {
		t.Run(name, func(t *testing.T) {
			port := freePort(t)
			e := newServeEnv(t, map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": port,
				"WEB_LISTEN_ADDR": "127.0.0.1", "WEB_TLS": tt.tls})
			url := "https://127.0.0.1:" + port
			if tt.tls == "off" {
				url = "http://127.0.0.1:" + port
			}
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
			code := e.serveUntil(t, tt.program, tt.args, func() bool {
				if !e.reports() {
					return false
				}
				resp, err := client.Get(url + "/api/v1/server/get-servers")
				if err != nil {
					return false
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("get-servers = %d, want 401", resp.StatusCode)
				}
				return true
			})
			if code != 0 {
				t.Errorf("exit code %d, want 0", code)
			}
			if _, err := os.Stat(e.database()); err != nil {
				t.Errorf("no database: %v", err)
			}
			if others, _ := filepath.Glob(filepath.Join(e.dir, "data", "*.sqlite")); len(others) != 0 {
				t.Errorf("another database: %v", others)
			}
		})
	}
}

// A local UI that can't end now, here because it waits for its database, does not
// hold up the agent's end.
func TestStopDoesNotWaitForTheConsole(t *testing.T) {
	e := newServeEnv(t, map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": freePort(t), "WEB_LISTEN_ADDR": "127.0.0.1", "WEB_TLS": "off"})
	old := consoleWait
	consoleWait = 20 * time.Millisecond
	t.Cleanup(func() { consoleWait = old })
	logs := captureLog(t)
	// Held, it is waited for 5 s.
	held, err := sqlite.Open(context.Background(), sqlite.Scheme+e.database(), sqlite.Hardy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	if _, err := held.Exec("CREATE TABLE x (y)"); err != nil {
		t.Fatal(err)
	}
	opens := func() (n int) {
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skip("needs /proc")
		}
		for _, fd := range fds {
			if link, _ := os.Readlink("/proc/self/fd/" + fd.Name()); link == e.database() {
				n++
			}
		}
		return n
	}
	before := opens()
	if code := e.serveUntil(t, Winterflow, []string{"serve"}, func() bool { return e.reports() && opens() > before }); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if !strings.Contains(logs(), "The local UI did not end in time.") {
		t.Errorf("it waited for the local UI:\n%s", logs())
	}
}

// The log says what is lost with the web UI off.
func TestRunWithoutWebWarns(t *testing.T) {
	e := newServeEnv(t, map[string]string{"WEB_PORT": "0"})
	logs := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runStandalone(ctx, config.NewServerConfig("standalone"), &logger.Logger{Logger: slog.New(slog.NewTextHandler(logs, nil))})
	}()
	for deadline := time.Now().Add(20 * time.Second); !e.reports() && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if !strings.Contains(logs.String(), "level=WARN msg=\"WEB_PORT=0 switches the web UI off") {
		t.Errorf("no warning:\n%s", logs.String())
	}
}

func TestServeStandalone(t *testing.T) {
	port := freePort(t)
	e := newServeEnv(t, map[string]string{"WEB_PORT": port, "WEB_LISTEN_ADDR": "127.0.0.1"})
	code := e.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		resp, err := http.Get("http://127.0.0.1:" + port + "/api/v1/auth/state")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK && e.reports()
	})
	if code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if _, err := os.Stat(e.database()); err != nil {
		t.Errorf("no database: %v", err)
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func TestServeFlags(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	for _, p := range []Program{Winterflow, Agent} {
		if code := Main(p, []string{"serve", "-h"}, io.Discard, io.Discard); code != 0 {
			t.Errorf("%s serve -h: exit code %d, want 0", p.Name, code)
		}
		if code := Main(p, []string{"serve", "--nope"}, io.Discard, io.Discard); code != 2 {
			t.Errorf("%s serve --nope: exit code %d, want 2", p.Name, code)
		}
		if code := Main(p, []string{"serve", "--env-file", "missing.env"}, io.Discard, io.Discard); code != 1 {
			t.Errorf("%s serve with a missing env file: exit code %d, want 1", p.Name, code)
		}
	}
}

// Whatever ends the connection, only a stop ends the agent.
func TestWaitForAgent(t *testing.T) {
	logs := &lockedBuffer{}
	log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(logs, nil))}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	failed := make(chan error, 1)
	failed <- errors.New("other")
	done := make(chan int, 1)
	go func() { done <- waitForAgent(ctx, failed, func(context.Context) error { return nil }, log) }()
	select {
	case code := <-done:
		t.Fatalf("another error ended it with %d", code)
	case <-time.After(50 * time.Millisecond):
	}
	stop()
	if code := <-done; code != 0 {
		t.Errorf("a stop: exit code %d, want 0", code)
	}

	if code := waitForAgent(stopped, nil, func(context.Context) error { return errors.New("close") }, log); code != 1 {
		t.Errorf("a failed stop: exit code %d, want 1", code)
	}
}

// captureLog sends what the program logs, which goes to stdout, to a file.
func captureLog(t *testing.T) (read func() string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = f
	t.Cleanup(func() { os.Stdout = old; f.Close() })
	return func() string {
		raw, _ := os.ReadFile(f.Name())
		return string(raw)
	}
}

// Without its settings or its data folder nobody knows whether the server is
// connected, and started with the defaults anybody could claim it.
func TestServeRefusesWhatItCannotRead(t *testing.T) {
	for name, tt := range map[string]struct {
		program Program
		args    []string
		setup   func(t *testing.T, e serveEnv)
		want    string
	}{
		"data folder": {Winterflow, nil, func(t *testing.T, e serveEnv) { write(t, filepath.Join(e.dir, "data"), "") }, "can't be checked"},
		"./.env":      {Winterflow, nil, func(t *testing.T, _ serveEnv) { write(t, ".env", brokenEnv) }, ".env is not a valid settings file"},
		"./.env, with a good fallback": {Winterflow, nil, func(t *testing.T, _ serveEnv) {
			write(t, ".env", brokenEnv)
			write(t, systemEnvFile, "WF_TEST_FROM=system\n")
		}, ".env is not a valid settings file"},
		"the installer's file":             {Winterflow, nil, func(t *testing.T, _ serveEnv) { write(t, systemEnvFile, brokenEnv) }, "is not a valid settings file"},
		"the installer's file, unreadable": {Winterflow, nil, func(t *testing.T, _ serveEnv) { write(t, filepath.Join(systemEnvFile, "x"), "") }, "is a directory"},
		"named file":                       {Winterflow, []string{"--env-file", "my.env"}, func(t *testing.T, _ serveEnv) { write(t, "my.env", brokenEnv) }, "my.env is not a valid settings file"},
		"named file, agent":                {Agent, []string{"--env-file", "my.env"}, func(t *testing.T, _ serveEnv) { write(t, "my.env", brokenEnv) }, "my.env is not a valid settings file"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newServeEnv(t, map[string]string{"WEB_PORT": "0"})
			tt.setup(t, e)
			logs := captureLog(t)
			var out lockedBuffer
			done := make(chan int, 1)
			go func() { done <- Main(tt.program, append([]string{"serve"}, tt.args...), &out, &out) }()
			select {
			case code := <-done:
				if code != 1 {
					t.Errorf("exit code %d, want 1", code)
				}
			case <-time.After(3 * time.Second):
				t.Error("it started")
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				<-done
			}
			if got := logs() + out.String(); !strings.Contains(got, tt.want) || strings.Contains(got, secret) {
				t.Errorf("want %q and no secret in:\n%s", tt.want, got)
			}
			if _, err := os.Stat(e.database()); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a database was made: %v", err)
			}
		})
	}
}

// The units have systemd load the installer's file, not a ./.env in the data
// folder, which alone may say that the server is connected.
func TestServiceStopsAtItsOwnBrokenEnvFile(t *testing.T) {
	for name, system := range map[string]string{"good": "WF_TEST_FROM=system\n", "broken": brokenEnv} {
		t.Run("installer's file "+name, func(t *testing.T) {
			newServeEnv(t, map[string]string{"WEB_PORT": "0"})
			asSystemdService(t)
			write(t, ".env", brokenEnv)
			write(t, systemEnvFile, system)
			logs := captureLog(t)
			done := make(chan int, 1)
			go func() { done <- Main(Winterflow, []string{"serve"}, io.Discard, io.Discard) }()
			select {
			case code := <-done:
				if code != 1 {
					t.Errorf("exit code %d, want 1", code)
				}
			case <-time.After(3 * time.Second):
				t.Error("it started")
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				<-done
			}
			if got := logs(); !strings.Contains(got, ".env is not a valid settings file") || !strings.Contains(got, "-env-file") {
				t.Errorf("log:\n%s", got)
			}
		})
	}
}

// The agent is always connected: it goes on with the process's own settings.
func TestAgentServesWithABrokenEnvFile(t *testing.T) {
	e := newServeEnv(t, nil)
	write(t, ".env", brokenEnv)
	logs := captureLog(t)
	if code := e.serveUntil(t, Agent, nil, e.reports); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if strings.Contains(logs(), secret) {
		t.Errorf("the secret is in the log:\n%s", logs())
	}
}

// The service user may not be allowed to read the env file, and systemd takes
// lines godotenv does not. Those services start with what systemd loaded.
func TestServiceStartsWithoutReadingItsEnvFile(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T){
		"broken":     func(t *testing.T) { write(t, systemEnvFile, brokenEnv) },
		"unreadable": func(t *testing.T) { write(t, filepath.Join(systemEnvFile, "x"), "") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newServeEnv(t, map[string]string{"WEB_PORT": "0"})
			asSystemdService(t)
			setup(t)
			logs := captureLog(t)
			if code := e.serveUntil(t, Winterflow, []string{"serve"}, e.reports); code != 0 {
				t.Errorf("exit code %d, want 0", code)
			}
			if got := logs(); !strings.Contains(got, "the settings systemd loaded are used") || strings.Contains(got, secret) {
				t.Errorf("want the line that says so and no secret in:\n%s", got)
			}
		})
	}
}

// A copy of a damaged database would be one too.
func TestNoCopyOnRequestOfADamagedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "winterflow.sqlite")
	addUser(t, path)
	conn, err := db.Open(dbtest.Log, "sqlite://"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Shutdown()
	d := &bootstrap.Database{Conn: conn, Path: path}
	if _, err := rehearsalCopy(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	made := path + serverstate.RehearsalSuffix
	if err := os.Remove(made); err != nil {
		t.Fatal(err)
	}
	d.Damaged = true
	if _, err := rehearsalCopy(t.Context(), d); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("error %v", err)
	}
	if _, err := os.Stat(made); err == nil {
		t.Error("a copy was made")
	}
}

// Whoever reads the environment while it is restored finds what stays the same.
func TestRestoreEnv(t *testing.T) {
	t.Setenv("WF_TEST_KEPT", "a=b")
	t.Setenv("WF_TEST_CHANGED", "old")
	t.Setenv("WF_TEST_GONE", "")
	os.Unsetenv("WF_TEST_GONE")
	env := os.Environ()
	ctx, cancel := context.WithCancel(t.Context())
	missed := make(chan int, 1)
	go func() {
		n := 0
		for ctx.Err() == nil {
			if os.Getenv("WF_TEST_KEPT") != "a=b" {
				n++
			}
		}
		missed <- n
	}()
	for range 200 {
		os.Setenv("WF_TEST_CHANGED", "new")
		os.Setenv("WF_TEST_GONE", "here")
		restoreEnv(env)
	}
	cancel()
	if n := <-missed; n > 0 {
		t.Errorf("a variable that stays was missing %d times", n)
	}
	if _, ok := os.LookupEnv("WF_TEST_GONE"); ok || os.Getenv("WF_TEST_CHANGED") != "old" {
		t.Errorf("the environment is not as it was: %q", os.Environ())
	}
}
