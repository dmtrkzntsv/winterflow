package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/grpc/proto"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/internal/infra/vars"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// testConsole is the input of a connected server's local UI on empty folders.
func testConsole(t *testing.T, serverID string) (ConsoleInput, string) {
	t.Helper()
	data := t.TempDir()
	t.Setenv("AGENT_DATA_DIR", data)
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	return ConsoleInput{
		Cfg: config.NewServerConfig("connected"), ServerID: serverID, Keys: recoverykeys.New(data, recoverykeys.Of(serverID)),
		Vars: func() (sharedvars.Snapshot, error) { return sharedvars.Snapshot{}, nil },
		Log:  logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"}),
	}, filepath.Join(data, ConsoleDBFile)
}

// startConsole answers the local UI's Deps, whose database stop closes.
func startConsole(t *testing.T, in ConsoleInput) (deps *Deps, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	deps, err := BootstrapConsole(ctx, membus.NewBus(in.Log), in)
	if err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() {
		cancel()
		// Closed by its own goroutine: it is once the file opens again.
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			_, err := deps.UserService.CountUsers(context.Background())
			if err != nil {
				conn, err := sqlite.Open(context.Background(), sqlite.Scheme+filepath.Join(in.Cfg.GetAgentDataDir(), ConsoleDBFile))
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			if time.Now().After(deadline) {
				t.Error("the database stays open")
				return
			}
		}
	})
	t.Cleanup(stop)
	return deps, stop
}

func onlyServer(t *testing.T, deps *Deps) model.Server {
	t.Helper()
	servers, err := deps.ServerRepository.GetServers(context.Background(), deps.Console.UserID)
	if err != nil || len(servers) != 1 {
		t.Fatalf("servers = %+v, %v; want one", servers, err)
	}
	return servers[0]
}

// There is one account, the server is its organization's, and nothing waits to
// be claimed. A later start keeps all three.
func TestConsoleAccountAndServer(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	var first string
	for range 2 {
		deps, stop := startConsole(t, in)
		ctx := context.Background()
		if got := onlyServer(t, deps).ID; got != "srv-1" {
			t.Errorf("server id %q, want srv-1", got)
		}
		if n, err := deps.UserService.CountUsers(ctx); err != nil || n != 1 {
			t.Errorf("%d users, %v; want 1", n, err)
		}
		if first == "" {
			first = deps.Console.UserID
		} else if deps.Console.UserID != first {
			t.Errorf("user %q, was %q", deps.Console.UserID, first)
		}
		if _, pending, err := deps.ServerRepository.PendingRegistrationCode(ctx); pending || err != nil {
			t.Errorf("a registration waits to be claimed: %v, %v", pending, err)
		}
		for name, missing := range map[string]bool{
			"sign-in providers": deps.SignIns == nil, "OAuth server": deps.AuthServer == nil, "alerts": deps.AlertNotifier == nil,
			"instances": deps.Instances == nil, "rollouts": deps.Rollouts == nil, "Cloudflare": deps.Cloudflare == nil,
		} {
			if !missing {
				t.Errorf("%s: wired", name)
			}
		}
		stop()
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the database's mode: %v, %v; want 0600", fi.Mode(), err)
	}
}

// Enrolled again, the server may be somebody else's: the sessions end.
func TestConsoleOfAnotherServerIsRemade(t *testing.T) {
	in, _ := testConsole(t, "srv-1")
	deps, stop := startConsole(t, in)
	raw, err := deps.Authn.IssueSession(context.Background(), deps.Console.UserID, "test")
	if err != nil {
		t.Fatal(err)
	}
	stop()

	in.ServerID = "srv-2"
	deps, _ = startConsole(t, in)
	if got := onlyServer(t, deps).ID; got != "srv-2" {
		t.Errorf("server id %q, want srv-2", got)
	}
	if _, err := deps.Authn.Authenticate(context.Background(), raw); err == nil {
		t.Error("a session of the other server still works")
	}
}

// The agent has the database to answer from until just before it closes.
func TestConsoleGivesItsHistory(t *testing.T) {
	in, _ := testConsole(t, "srv-1")
	var source appagent.HistorySource
	var atUnset error
	in.SetHistory = func(s appagent.HistorySource) func() {
		source = s
		return func() {
			_, _, atUnset = s.Runs(context.Background(), time.UnixMilli(0), time.UnixMilli(0), time.Now(), appagent.HistoryKey{}, 1000)
			source = nil
		}
	}
	deps, stop := startConsole(t, in)
	at := time.Now().Add(-10 * time.Minute)
	if _, err := deps.MetricRepository.InsertSample(context.Background(), "srv-1", at, metrics.Values{"cpu": 7}, nil); err != nil {
		t.Fatal(err)
	}
	// The start's rollup may have built longer buckets from it already.
	rows, next, err := source.Metrics(context.Background(), at, time.UnixMilli(0), time.Now(), appagent.HistoryKey{}, 1000)
	if err != nil || next != nil || len(rows) == 0 || rows[0].Tier != 1 || string(rows[0].Data) != `{"cpu":7}` {
		t.Errorf("history = %+v, %v, %v", rows, next, err)
	}
	stop()
	<-deps.Console.Closed
	if source != nil || atUnset != nil {
		t.Errorf("unset: %v; the database was closed before: %v", source == nil, atUnset)
	}
}

func TestConsoleNeedsServerID(t *testing.T) {
	in, path := testConsole(t, "")
	if _, err := BootstrapConsole(context.Background(), membus.NewBus(in.Log), in); err == nil {
		t.Fatal("started without a server id")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a database was made: %v", err)
	}
}

func TestCorruptIndexIsSetAsideOnce(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	garbage := bytes.Repeat([]byte("not a database. "), 512)
	spoil := func() {
		t.Helper()
		if err := os.WriteFile(path, garbage, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spoil()
	deps, stop := startConsole(t, in)
	if got := onlyServer(t, deps).ID; got != "srv-1" {
		t.Errorf("server id %q, want srv-1", got)
	}
	if got, err := os.ReadFile(path + ".broken"); err != nil || !bytes.Equal(got, garbage) {
		t.Errorf("the damaged database was not kept: %v", err)
	}
	stop()

	// Damaged again in the same process: the disk, more likely.
	spoil()
	_, err := BootstrapConsole(context.Background(), membus.NewBus(in.Log), in)
	if !sqlite.Corrupt(err) {
		t.Fatalf("error = %v, want that the database is damaged", err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, garbage) {
		t.Error("the database was set aside a second time")
	}
}

// A migration that fails leaves the file as it is: it says something about the
// program, not the disk.
func TestConsoleFailedMigration(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	conn, err := sqlite.Open(context.Background(), sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`CREATE TABLE users (x)`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	_, err = BootstrapConsole(context.Background(), membus.NewBus(in.Log), in)
	if err == nil || !strings.Contains(err.Error(), "migrations") {
		t.Fatalf("error = %v, want the failed migration", err)
	}
	if _, err := os.Stat(path + ".broken"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the database was set aside: %v", err)
	}
}

// DATABASE_URL may still name the database of a standalone that was connected.
func TestConsoleOwnDatabase(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	old := filepath.Join(t.TempDir(), "winterflow.sqlite")
	conn, err := db.Open(in.Log, sqlite.Scheme+old)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Shutdown(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(old)
	if err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{sqlite.Scheme + old, "postgres://127.0.0.1:1/none"} {
		t.Setenv("DATABASE_URL", url)
		_, stop := startConsole(t, in)
		if _, err := os.Stat(path); err != nil {
			t.Errorf("no database of its own: %v", err)
		}
		stop()
	}
	if after, err := os.ReadFile(old); err != nil || !bytes.Equal(before, after) {
		t.Errorf("DATABASE_URL's database changed: %v", err)
	}
}

// commandLog runs nothing and notes the types of the commands it was sent.
type commandLog struct {
	mu    sync.Mutex
	types []string
}

func (c *commandLog) Dispatch(_ context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.types = append(c.types, req.Type)
	return &proto.ResponseEnvelope{Base: &proto.BaseResponse{ResponseCode: proto.ResponseCode_RESPONSE_CODE_SERVER_ERROR}}
}

func (c *commandLog) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.types)
}

// The cloud owns the shared variables. An API pushes its own set at every
// connect and whenever the agent reports another revision; the local one, whose
// database is empty, would erase them.
func TestVariablesSurviveEmptyDatabase(t *testing.T) {
	in, _ := testConsole(t, "srv-1")
	dir := filepath.Join(in.Cfg.GetAgentDataDir(), "vars")
	store := vars.NewStore(dir)
	if _, err := store.Apply(command.SyncVarsRequest{Revision: 7, ServerID: "srv-1", OrgID: "org-1",
		Org: []command.SharedVar{{Name: "SMTP_HOST", Value: "mail.example.com"}}}); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(dir, "snapshot.json")
	before, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := membus.NewBus(in.Log)
	sent := &commandLog{}
	if err := appagent.NewInProcessBridge(b, in.Cfg, sent, in.Log).Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := BootstrapConsole(ctx, b, in); err != nil {
		t.Fatal(err)
	}
	publish := func(kind bus.EventKind, v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Publish(ctx, in.Cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: "srv-1", Kind: kind, Payload: raw}); err != nil {
			t.Fatal(err)
		}
	}
	rev := int64(7)
	publish(bus.EventCapabilities, capabilitiesEvent{Capabilities: map[string]string{"public_key": "K"},
		Features: map[string]bool{command.FeatureSettings: true, command.FeatureSettingsServer: true}})
	for range 3 {
		publish(bus.EventAppsStatus, command.GetAppsStatusResponse{VarsRevision: &rev, IndexRev: &command.IndexRev{Epoch: 1, Seq: 1}})
	}
	// The lists and the settings are read, so the events did arrive.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		got := sent.all()
		if slices.Contains(got, string(command.TypeAppsList)) && slices.Contains(got, string(command.TypeSettingsGet)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("commands = %v, want the lists and the settings read", got)
		}
	}
	time.Sleep(200 * time.Millisecond)
	for _, typ := range sent.all() {
		switch command.Type(typ) {
		case command.TypeVarsSync, command.TypeVarsReload, command.TypeTunnelSet:
			t.Errorf("sent %s", typ)
		}
	}
	if after, err := os.ReadFile(snapshot); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the snapshot changed: %v", err)
	}
}

// fillConsole adds n sessions and answers them.
func fillConsole(t *testing.T, deps *Deps, n int) (sessions []string) {
	t.Helper()
	for range n {
		raw, err := deps.Authn.IssueSession(context.Background(), deps.Console.UserID, strings.Repeat("x", 200))
		if err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, raw)
	}
	return sessions
}

// A database that is cut short under the running API makes its requests fail.
// Were it mapped into memory, the signal would end the agent too, so this runs
// in a process of its own.
func TestTruncatedDatabaseKeepsProcess(t *testing.T) {
	if os.Getenv("CONSOLE_CHILD") != "" {
		in, path := testConsole(t, "srv-1")
		deps, stop := startConsole(t, in)
		sessions := fillConsole(t, deps, 12000) // more than SQLite keeps in memory
		stop()
		deps, _ = startConsole(t, in)
		if _, err := os.Stat(path + "-shm"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("-shm, which is always mapped: %v", err)
		}
		for _, suffix := range []string{"", "-wal"} {
			if err := os.Truncate(path+suffix, 4096); err != nil && suffix == "" {
				t.Fatal(err)
			}
		}
		failed := 0
		for _, raw := range sessions {
			if _, err := deps.Authn.Authenticate(context.Background(), raw); err != nil {
				failed++
			}
		}
		if failed == 0 {
			t.Fatal("nothing noticed the damage, so this tests nothing")
		}
		if t.Failed() {
			os.Exit(1)
		}
		println("still here")
		os.Exit(0) // the test's own end would open the file again
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTruncatedDatabaseKeepsProcess$", "-test.v")
	cmd.Env = append(os.Environ(), "CONSOLE_CHILD=1")
	out, err := cmd.CombinedOutput()
	if !strings.Contains(string(out), "still here") || strings.Contains(string(out), "SIGBUS") || err != nil {
		t.Errorf("the process ended: %v\n%.3000s", err, out)
	}
}

// Damage that opening the file does not meet is found as well.
func TestPartlyDamagedDatabaseIsSetAside(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	deps, stop := startConsole(t, in)
	fillConsole(t, deps, 2000)
	stop()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	half := raw[len(raw)/2:]
	for i := range half {
		half[i] = 0xa5
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	deps, _ = startConsole(t, in)
	if _, err := os.Stat(path + ".broken"); err != nil {
		t.Errorf("not set aside: %v", err)
	}
	session, err := deps.Authn.IssueSession(context.Background(), deps.Console.UserID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deps.Authn.Authenticate(context.Background(), session); err != nil {
		t.Errorf("a session of the new database: %v", err)
	}
}

// A sound database that something else still has open, such as what a panic left
// behind, is not taken for a damaged one.
func TestDatabaseInUseIsNotSetAside(t *testing.T) {
	in, path := testConsole(t, "srv-1")
	deps, stop := startConsole(t, in)
	session, err := deps.Authn.IssueSession(context.Background(), deps.Console.UserID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BootstrapConsole(t.Context(), membus.NewBus(in.Log), in); err == nil || sqlite.Corrupt(err) {
		t.Errorf("opened twice: %v, want an error that is not damage", err)
	}
	if _, err := os.Stat(path + ".broken"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("set aside: %v", err)
	}
	stop()
	deps, _ = startConsole(t, in)
	if _, err := deps.Authn.Authenticate(context.Background(), session); err != nil {
		t.Errorf("the session is gone: %v", err)
	}
}

// TestConsoleGoroutinesAreGuarded: whatever can run in the local UI's core starts
// its goroutines through pkg/guard. An unguarded one ends the agent when it
// panics.
func TestConsoleGoroutinesAreGuarded(t *testing.T) {
	// Files of parts a connected server does not have (WithoutCloudOwned).
	// The in-memory bus's goroutine only waits and closes.
	elsewhere := map[string]bool{
		"alerts.go": true, "catalog.go": true, "rollouts.go": true, "cloudflare.go": true, "standalone.go": true,
		"agentauth/responder.go": true, "cloudflare/worker.go": true, "cloudflare/pass.go": true,
		"cloudflare/reports.go": true, "rollouts/worker.go": true, "mem/bus/bus.go": true,
	}
	unguarded := regexp.MustCompile(`(?m)^\s*go (func\b|\w+[.(]).*$`)
	timer := regexp.MustCompile(`AfterFunc\(.*func\(\) \{\n.*\n`)
	files := 0
	for _, root := range []string{".", "../../domain", "../db", "../transport/bus", "../transport/dispatch", "../transport/mem", "../recoverykeys",
		"../../app/web", "../../app/agent/inprocess.go"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "dbtest") {
				return err
			}
			for name := range elsewhere {
				if path == name || strings.HasSuffix(path, "/"+name) {
					return nil
				}
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			for _, m := range unguarded.FindAllString(string(raw), -1) {
				t.Errorf("%s: %s", path, strings.TrimSpace(m))
			}
			for _, m := range timer.FindAllString(string(raw), -1) {
				if !strings.Contains(m, "defer guard.Recover(") {
					t.Errorf("%s: %s", path, strings.TrimSpace(m))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 100 {
		t.Errorf("only %d files read", files)
	}
}
