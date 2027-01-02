package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appagent "winterflow/internal/app/agent"
	agentruntime "winterflow/internal/app/agent/runtime"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/alertrules"
	"winterflow/internal/infra/auth/password"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/hubfile"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/vars"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/logger"
)

const (
	leaverMail = "sam@example.com"
	leaverPass = "password-of-sam"
	sharedPass = "hunter2"
)

var leaverHash = sync.OnceValue(func() string {
	hash, err := password.Hash(context.Background(), leaverPass)
	if err != nil {
		panic(err)
	}
	return hash
})

// leftServer is a server that was connected to Winterflow cloud as srv-1 and
// whose settings still say so, with a cloud that counts what it is told.
type leftServer struct {
	serveEnv
	t     *testing.T
	port  string
	told  *atomic.Int32
	key   string // the recovery key it had
	agent string // agent.key
}

// newLeftServer makes one that is still connected. leave disconnects it.
func newLeftServer(t *testing.T, env map[string]string) *leftServer {
	t.Helper()
	l := &leftServer{t: t, port: freePort(t), told: &atomic.Int32{}}
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/disconnect" {
			http.NotFound(w, r)
			return
		}
		// From here on there is no way back, which has to be written down before.
		if d, err := serverstate.ReadDisconnected(os.Getenv("AGENT_DATA_DIR")); err != nil || d == nil || !d.Converted {
			t.Errorf("the cloud is told before the file says so: %+v, %v", d, err)
		}
		l.told.Add(1)
	}))
	t.Cleanup(cloud.Close)
	all := map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": l.port, "WEB_LISTEN_ADDR": "127.0.0.1", "WINTERFLOW_API_URL": cloud.URL}
	for name, value := range env {
		all[name] = value
	}
	t.Setenv("ENCRYPTION_KEY", "")
	t.Setenv("JWT_SECRET", "")
	l.serveEnv = newServeEnv(t, all)
	if env["DATABASE_URL"] == "" {
		os.Unsetenv("DATABASE_URL")
	}
	certs, data := l.certs(), l.data()
	if err := os.MkdirAll(certs, 0o700); err != nil {
		t.Fatal(err)
	}
	agentCert(t, certs)
	l.agent = l.read(filepath.Join(certs, cert.AgentKeyFile))
	write(t, hubfile.Path(data), `{"host":"127.0.0.1","port":"1","server_id":"srv-1"}`)
	leftPAT(t) // and with it the database that the local UI had
	l.key = l.newKey()
	ct, err := crypto.Encrypt(l.publicKey(), sharedPass)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := vars.NewStore(filepath.Join(data, "vars")).Apply(command.SyncVarsRequest{Revision: 7, ServerID: "srv-1", ServerName: "box",
		Org: []command.SharedVar{{Name: "PASS", IsSecret: true, Ciphertext: ct}}}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for _, v := range []*time.Duration{&consoleRetry, &disconnectLook} {
		old := *v
		*v = 20 * time.Millisecond
		t.Cleanup(func() { *v = old })
	}
	return l
}

func (l *leftServer) data() string  { return filepath.Join(l.dir, "data") }
func (l *leftServer) certs() string { return filepath.Join(l.dir, "certs") }
func (l *leftServer) db() string    { return config.NewServerConfig("disconnected").DatabasePath() }

func (l *leftServer) read(path string) string {
	l.t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		l.t.Fatal(err)
	}
	return string(raw)
}

func (l *leftServer) publicKey() string {
	l.t.Helper()
	key, err := crypto.PublicKeyPointFromKeyPath(filepath.Join(l.certs(), cert.AgentKeyFile))
	if err != nil {
		l.t.Fatal(err)
	}
	return key
}

func (l *leftServer) newKey() string {
	l.t.Helper()
	key, err := recoverykeys.Generate()
	if err != nil {
		l.t.Fatal(err)
	}
	hash, _ := recoverykeys.Hash(key)
	if err := recoverykeys.New(l.data(), recoverykeys.Of("srv-1")).Create(recoverykeys.Key{ID: "k1", Label: "l", Hash: hash, MadeBy: "cli"}); err != nil {
		l.t.Fatal(err)
	}
	return key
}

// leave disconnects it, as the command does.
func (l *leftServer) leave() {
	l.t.Helper()
	_, err := os.Stat(l.db())
	l.commit(err == nil)
}

// leaveWithout is leave by a command that doesn't say whether there was a
// database.
func (l *leftServer) leaveWithout() { l.t.Helper(); l.commit(false) }

func (l *leftServer) commit(hadDatabase bool) {
	l.t.Helper()
	d := serverstate.Disconnected{ID: "leave-1", ServerID: "srv-1", Email: leaverMail, PasswordHash: leaverHash(), At: time.Now(), HadDatabase: hadDatabase}
	if err := serverstate.Commit(l.data(), d, filepath.Join(l.certs(), cert.AgentKeyFile)); err != nil {
		l.t.Fatal(err)
	}
}

func (l *leftServer) left() *serverstate.Disconnected {
	d, err := serverstate.ReadDisconnected(l.data())
	if err != nil {
		l.t.Error(err)
	}
	return d
}

func (l *leftServer) finished() bool { d := l.left(); return d != nil && d.Finished }

// at goes on with a copy of the server in dir.
func (l *leftServer) at(dir string) {
	l.dir = dir
	l.t.Setenv("AGENT_DATA_DIR", l.data())
	l.t.Setenv("HUB_CERT_DIR", l.certs())
}

// writeSettings writes its settings file. A command that reads it leaves the
// process with its address, so that is in it too.
func (l *leftServer) writeSettings() {
	l.t.Helper()
	write(l.t, systemEnvFile, fmt.Sprintf("AGENT_DATA_DIR=%s\nHUB_CERT_DIR=%s\nCLOUD_CONNECTED=true\nWEB_PORT=%s\nWEB_LISTEN_ADDR=127.0.0.1\n", l.data(), l.certs(), l.port))
}

// powerCut is a copy of the server's files as they are now.
func (l *leftServer) powerCut() string {
	l.t.Helper()
	to, err := os.MkdirTemp("", "winterflow-test-")
	if err != nil {
		l.t.Fatal(err)
	}
	removeAtEnd(l.t, to)
	err = filepath.WalkDir(l.dir, func(path string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // a temporary file of the agent's
		}
		rel, _ := filepath.Rel(l.dir, path)
		switch {
		case err != nil:
			return err
		case e.IsDir():
			return os.MkdirAll(filepath.Join(to, rel), 0o700)
		case !e.Type().IsRegular():
			return nil
		}
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), raw, 0o600)
	})
	if err != nil {
		l.t.Error(err)
	}
	return to
}

func (l *leftServer) call(method, path, body, session string) (status int, answer string, cookies []*http.Cookie) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	req, err := http.NewRequest(method, "https://127.0.0.1:"+l.port+path, strings.NewReader(body))
	if err != nil {
		l.t.Fatal(err)
	}
	req.Header.Set("X-Winterflow-Request", "1")
	req.Header.Set("Content-Type", "application/json")
	if session != "" {
		req.Header.Set("Cookie", session)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error(), nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), resp.Cookies()
}

// listens reports whether anything answers at the UI's address.
func (l *leftServer) listens() bool {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+l.port, time.Second)
	if err == nil {
		conn.Close()
	}
	return err == nil
}

// answers reports whether the UI is there.
func (l *leftServer) answers() bool {
	status, _, _ := l.call("GET", "/api/v1/auth/state", "", "")
	return status == http.StatusOK
}

// isStandalone checks a server whose UI answers: one owner, who signs in with
// the password, sees the server and can't be joined by a registration.
func (l *leftServer) isStandalone() {
	t := l.t
	t.Helper()
	const eve = `{"name":"Eve","email":"eve@example.com","password":"password-of-eve"}`
	if status, body, _ := l.call("GET", "/api/v1/auth/state", "", ""); status != 200 || !strings.Contains(body, `"bootstrap":false`) || !strings.Contains(body, `"registration_enabled":false`) {
		t.Errorf("auth/state: %d %s", status, body)
	}
	if status, body, _ := l.call("POST", "/api/v1/auth/register", eve, ""); status < 400 || status >= 500 {
		t.Errorf("a registration: %d %s", status, body)
	}
	if status, body, _ := l.call("POST", "/api/v1/auth/recover", `{"key":"`+l.key+`"}`, ""); status < 400 || status >= 500 {
		t.Errorf("a recovery key: %d %s", status, body)
	}
	status, body, cookies := l.call("POST", "/api/v1/auth/login", `{"email":"`+leaverMail+`","password":"`+leaverPass+`"}`, "")
	if status != 200 || len(cookies) == 0 {
		t.Errorf("the owner can't sign in: %d %s", status, body)
		return
	}
	if !cookies[0].Secure {
		t.Error("the session's cookie is not Secure")
	}
	session := cookies[0].Name + "=" + cookies[0].Value
	if status, body, _ := l.call("GET", "/api/v1/server/get-servers", "", session); status != 200 || strings.Count(body, `"srv-1"`) == 0 {
		t.Errorf("servers: %d %s", status, body)
	}
	if status, body, _ := l.call("GET", "/api/v1/server/get-public-key?server_id=srv-1", "", session); status != 200 || !strings.Contains(body, l.publicKey()) {
		t.Errorf("public key: %d %s", status, body)
	}
	if status, body, _ := l.call("GET", "/api/v1/org/list-shared-variables", "", session); status != 200 || !strings.Contains(body, "PASS") {
		t.Errorf("shared variables: %d %s", status, body)
	}
	// It couldn't be added again.
	if status, body, _ := l.call("POST", "/api/v1/server/delete-server", `{"server_id":"srv-1"}`, session); status != http.StatusConflict {
		t.Errorf("deleting the server: %d %s", status, body)
	}
	for _, table := range []string{"users", "organizations", "servers"} {
		if n := recorded(t, l.db(), table); n != 1 {
			t.Errorf("%d rows in %s, want 1", n, table)
		}
	}
	if n := recorded(t, l.db(), "server_registrations"); n != 0 {
		t.Errorf("%d servers wait to be claimed", n)
	}
	l.isDone()
}

// isDone checks the files of a conversion that is finished.
func (l *leftServer) isDone() {
	t := l.t
	t.Helper()
	d := l.left()
	if d == nil || !d.Finished || d.PasswordHash != "" {
		t.Errorf("the disconnect is not finished: %+v", d)
	}
	l.noHash()
	if got := l.read(filepath.Join(l.certs(), cert.AgentKeyFile)); got != l.agent {
		t.Error("agent.key changed")
	}
	if own, err := cert.SelfSigned(filepath.Join(l.certs(), cert.AgentCertFile)); err != nil || !own {
		t.Errorf("agent.crt is still the cloud's: %v", err)
	}
	for _, gone := range []string{hubfile.Path(l.data()), filepath.Join(l.data(), "recovery-keys.json")} {
		if _, err := os.Lstat(gone); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(l.data(), config.EncryptionKeyFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("encryption key: %v, %v", fi, err)
	}
	if mark, err := serverstate.ReadMark(l.certs()); err != nil || mark == nil || mark.State != serverstate.Owned || mark.ServerID != "srv-1" {
		t.Errorf("mark %+v, %v", mark, err)
	}
	for _, c := range localdb.Copies(l.db()) {
		if id, err := localdb.DisconnectID(t.Context(), c.Path); err != nil || d == nil || id != d.ID {
			t.Errorf("the copy %s is from before the disconnect: %q, %v", c.Path, id, err)
		}
	}
	conn, done, err := sqlite.OpenReadOnly(t.Context(), sqlite.Scheme+l.db())
	if err != nil {
		t.Error(err)
		return
	}
	defer done()
	var ct string
	if err := conn.QueryRow(`SELECT ciphertext FROM shared_secret_ciphertexts`).Scan(&ct); err != nil {
		t.Errorf("the shared secret: %v", err)
	} else if plain, err := crypto.DecryptWithPrivateKey(filepath.Join(l.certs(), cert.AgentKeyFile), ct); err != nil || plain != sharedPass {
		t.Errorf("the shared secret reads %q, %v", plain, err)
	}
}

// noHash checks that the password's hash is in no file but the database.
func (l *leftServer) noHash() {
	l.t.Helper()
	for path, content := range files(l.t, l.dir) {
		if strings.Contains(content, leaverHash()) && !strings.HasPrefix(path, l.db()) {
			l.t.Errorf("the password's hash is in %s", path)
		}
	}
}

// afterSteps has f called after each step of a conversion.
func afterSteps(t *testing.T, f func(step int) error) {
	t.Helper()
	old := stepDone
	stepDone = f
	t.Cleanup(func() { stepDone = old })
}

// Wherever the power goes, the next start finishes the conversion, and until it
// is done there is no UI.
func TestConversionEveryCrashPoint(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	type cut struct {
		dir  string
		told bool
	}
	cuts := map[int]cut{0: {l.powerCut(), false}}
	afterSteps(t, func(step int) error {
		if l.listens() {
			t.Errorf("something listens after step %d", step)
		}
		if _, ok := cuts[step]; !ok {
			cuts[step] = cut{l.powerCut(), l.told.Load() > 0}
		}
		return nil
	})
	if code := l.serveUntil(t, Winterflow, []string{"serve"}, l.answers); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	l.isDone()
	if len(cuts) != stepFinish+1 {
		t.Fatalf("%d steps, want %d", len(cuts)-1, stepFinish)
	}
	starts := map[string]string{}
	for step := 0; step <= stepFinish; step++ {
		if got, want := cuts[step].told, step >= stepTell; got != want {
			t.Errorf("after step %d the cloud was told: %v, want %v", step, got, want)
		}
		starts[fmt.Sprintf("after step %d", step)] = cuts[step].dir
	}
	// Inside a step.
	for name, in := range map[string]struct {
		after int
		do    func(l *leftServer) error
	}{
		"marked, not told": {stepCopy, func(l *leftServer) error { return serverstate.MarkConverted(l.data()) }},
		"a certificate without the encryption key": {stepIdentity, func(l *leftServer) error {
			return os.Remove(filepath.Join(l.data(), config.EncryptionKeyFile))
		}},
		"no recovery keys, but hub.json": {stepIdentity, func(l *leftServer) error {
			return os.Remove(filepath.Join(l.data(), "recovery-keys.json"))
		}},
		"converted, without a copy or the mark": {stepTell, func(l *leftServer) error {
			return errors.Join(localdb.KeepCopies(l.db(), 0), os.Remove(filepath.Join(l.certs(), serverstate.MarkFile)))
		}},
		"a temporary file of the last step": {stepKeys, func(l *leftServer) error {
			return os.WriteFile(filepath.Join(l.data(), ".disconnected-42.tmp"), []byte(leaverHash()), 0o600)
		}},
	} {
		l := *l
		l.dir = cuts[in.after].dir
		l.at(l.powerCut())
		if err := in.do(&l); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		starts[name] = l.dir
	}
	for name, dir := range starts {
		t.Run(name, func(t *testing.T) {
			l := *l
			l.t = t
			l.at(dir)
			stepDone = func(step int) error {
				if l.listens() {
					t.Errorf("something listens after step %d", step)
				}
				return nil
			}
			checked := false
			if code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
				if !l.answers() || !l.reports() {
					return false
				}
				l.isStandalone()
				checked = true
				return true
			}); code != 0 || !checked {
				t.Errorf("exit code %d, checked %v", code, checked)
			}
		})
	}
}

// A start without the data disk reads as connected. Its database may be on
// another one: it is the owner's and stays as it is.
func TestStandaloneWithoutItsDataKeepsItsDatabase(t *testing.T) {
	l := newLeftServer(t, map[string]string{"DATABASE_URL": "sqlite://" + t.TempDir() + "/w.sqlite"})
	l.leave()
	l.serveUntil(t, Winterflow, []string{"serve"}, l.answers)
	data := l.data()
	if err := os.Rename(data, data+".away"); err != nil {
		t.Fatal(err)
	}
	log := captureLog(t)
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if l.answers() {
			t.Error("there is a UI")
			return true
		}
		return strings.Contains(log(), "Check that the disk with "+data+" is mounted, then restart Winterflow.")
	})
	if err := os.RemoveAll(data); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(data+".away", data); err != nil {
		t.Fatal(err)
	}
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() {
			return false
		}
		l.isStandalone() // one account, one organization
		return true
	})
}

// What is left of the server while the data disk is missing says that it is
// connected, so nobody can claim it.
func TestDisconnectedWithoutItsDataStaysConnected(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	if cfg, err := newConfig(Winterflow); err != nil || !cfg.IsDisconnected() || cfg.IsConnected() {
		t.Errorf("with its data: %v", err)
	}
	l.at(t.TempDir())
	if err := os.MkdirAll(l.data(), 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg, err := newConfig(Winterflow); err != nil || !cfg.IsConnected() || cfg.IsDisconnected() {
		t.Errorf("without its data: %v", err)
	}
}

func TestUnreadableFileStopsTheStart(t *testing.T) {
	for name, content := range map[string]string{"not JSON": "{", "no id": `{"server_id":"srv-1","finished":true}`, "no account": `{"id":"a","server_id":"srv-1"}`} {
		for _, p := range []Program{Winterflow, Agent} {
			t.Run(name+", "+p.Name, func(t *testing.T) {
				l := newLeftServer(t, nil)
				write(t, filepath.Join(l.data(), serverstate.DisconnectedFile), content)
				var errs bytes.Buffer
				if code := Main(p, []string{"serve"}, io.Discard, &errs); code == 0 {
					t.Error("it served")
				}
				if l.told.Load() != 0 {
					t.Error("the cloud was told")
				}
			})
		}
	}
}

// The agent's program, which is always connected otherwise, too.
func TestAgentProgramBecomesStandalone(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	if code := l.serveUntil(t, Agent, nil, func() bool {
		if !l.answers() || !l.reports() {
			return false
		}
		l.isStandalone()
		return true
	}); code != 0 {
		t.Errorf("exit code %d", code)
	}
}

func TestDisconnectedKeepsPortAndCertificate(t *testing.T) {
	l := newLeftServer(t, map[string]string{"AGENT_ID": "srv-1"})
	shown := func() string {
		conn, err := tls.Dial("tcp", "127.0.0.1:"+l.port, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			return ""
		}
		defer conn.Close()
		return string(conn.ConnectionState().PeerCertificates[0].Raw)
	}
	before := ""
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool { before = shown(); return before != "" })
	l.leave()
	t.Setenv("AGENT_ID", "a-leftover") // no longer asked
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() {
			return false
		}
		if after := shown(); after != before {
			t.Error("the UI has another certificate")
		}
		l.isStandalone()
		return true
	})
	os.Unsetenv("WEB_PORT")
	if cfg, err := newConfig(Winterflow); err != nil || !cfg.IsDisconnected() || cfg.GetWebPort().Port != config.NewServerConfig("connected").GetWebPort().Port || !cfg.WebTLS() {
		t.Errorf("without WEB_PORT it is another address: %v", err)
	}
}

// A server that runs while it is disconnected ends, for its unit to start it as
// what it is now.
func TestRunningServeSeesTheFile(t *testing.T) {
	l := newLeftServer(t, nil)
	log := captureLog(t)
	done := make(chan int, 1)
	go func() { done <- Main(Winterflow, []string{"serve"}, io.Discard, io.Discard) }()
	for end := time.Now().Add(20 * time.Second); !l.listens() || !l.reports(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it did not start")
		}
	}
	select {
	case code := <-done:
		t.Fatalf("it ended with %d before", code)
	case <-time.After(5 * disconnectLook):
	}
	l.leave()
	select {
	case code := <-done:
		if code != 1 {
			t.Errorf("exit code %d, want 1", code)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it goes on")
	}
	if want := "This server was disconnected from Winterflow cloud. It starts again as a standalone."; !strings.Contains(log(), want) {
		t.Errorf("the log lacks %q:\n%s", want, log())
	}
	if l.finished() || l.told.Load() != 0 {
		t.Error("the connected server did the conversion")
	}
}

// A file that can't be read doesn't end a server that runs: it couldn't start
// again.
func TestRunningServeWithAnUnreadableFile(t *testing.T) {
	l := newLeftServer(t, nil)
	log := captureLog(t)
	wrote := false
	var said time.Time
	code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !wrote && l.listens() {
			write(t, filepath.Join(l.data(), serverstate.DisconnectedFile), "{")
			wrote = true
		}
		if said.IsZero() && strings.Contains(log(), "doesn't start before that is fixed") {
			said = time.Now()
		}
		return !said.IsZero() && time.Since(said) > 10*disconnectLook // it looks again meanwhile
	})
	if code != 0 {
		t.Errorf("exit code %d", code)
	}
}

// An account that can't be made leaves the server as it was.
func TestFailedConversionGoesBackToConnected(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	tries := 0
	// A snapshot of the cloud's variables that nothing can read.
	snapshot := filepath.Join(l.data(), "vars", "snapshot.json")
	good := l.read(snapshot)
	write(t, snapshot, "{")
	afterSteps(t, func(step int) error {
		if step == stepOpen {
			tries++
		}
		return nil
	})
	log := captureLog(t)
	var out bytes.Buffer
	if code := Main(Winterflow, []string{"serve"}, &out, &out); code != 1 {
		t.Fatalf("exit code %d: %s", code, &out)
	}
	if tries != giveUpAfter {
		t.Errorf("given up after %d tries, want %d", tries, giveUpAfter)
	}
	if l.told.Load() != 0 {
		t.Error("the cloud was told")
	}
	if got := log(); !strings.Contains(got, "stays connected to Winterflow cloud") || strings.Contains(got, leaverHash()) {
		t.Errorf("the log:\n%s", got)
	}
	if d, err := serverstate.ReadGivenUp(l.data()); err != nil || d == nil || d.Reason == "" {
		t.Errorf("why is not kept: %+v, %v", d, err)
	}
	l.noHash()
	write(t, snapshot, good)
	code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() || !l.reports() {
			return false
		}
		if status, body, cookies := l.call("POST", "/api/v1/auth/recover", `{"key":"`+l.key+`"}`, ""); status != 200 || len(cookies) == 0 {
			t.Errorf("its recovery key: %d %s", status, body)
		}
		return true
	})
	if cfg, err := newConfig(Winterflow); code != 0 || err != nil || !cfg.IsConnected() {
		t.Errorf("exit code %d, connected %v, %v", code, cfg.IsConnected(), err)
	}
	if _, err := os.Stat(hubfile.Path(l.data())); err != nil || l.read(filepath.Join(l.certs(), cert.AgentKeyFile)) != l.agent {
		t.Errorf("what the connection needs is gone: %v", err)
	}
}

// A database that can't be read may have been converted, so the server doesn't
// go back to connected, although the file doesn't say that it was.
func TestUnknownDatabaseNeverGoesBack(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	if err := localdb.Remove(l.db()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(l.db(), 0o700); err != nil {
		t.Fatal(err)
	}
	log := captureLog(t)
	start := time.Now()
	if code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		return strings.Contains(log(), "isn't a standalone yet") && time.Since(start) > 3*time.Second
	}); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if d := l.left(); d == nil || d.Converted || d.Finished {
		t.Errorf("the disconnect: %+v", d)
	}
}

// A database on a disk that isn't there is waited for, also when only something
// else than the file's word says that there was one: with a new one in its place
// nobody could sign in once the disk is back.
func TestMissingDatabaseIsWaitedFor(t *testing.T) {
	for name, before := range map[string]func(l *leftServer){
		"the disconnect says so": func(l *leftServer) { l.leave() },
		"the mark says so": func(l *leftServer) {
			l.leaveWithout()
			if err := serverstate.WriteMark(l.certs(), serverstate.Mark{ServerID: "srv-1", State: serverstate.Owned}); err != nil {
				t.Fatal(err)
			}
		},
		"it was converted": func(l *leftServer) {
			l.leaveWithout()
			if err := serverstate.MarkConverted(l.data()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			disk := filepath.Join(t.TempDir(), "disk")
			l := newLeftServer(t, map[string]string{"DATABASE_URL": "sqlite://" + disk + "/w.sqlite"})
			before(l)
			away := disk + ".away"
			if err := os.Rename(disk, away); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(disk, 0o700); err != nil { // where it is mounted
				t.Fatal(err)
			}
			log := captureLog(t)
			start, back := time.Now(), false
			if code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
				if back {
					return l.answers()
				}
				if l.listens() {
					t.Error("there is a UI")
				}
				if !l.reports() || time.Since(start) < 3*time.Second { // more than five tries
					return false
				}
				got := log()
				for _, want := range []string{"settings problem", "The database " + disk + "/w.sqlite is missing", "mount it", "touch " + disk + "/w.sqlite - and"} {
					if !strings.Contains(got, want) {
						t.Errorf("the log lacks %q:\n%s", want, got)
					}
				}
				if d := l.left(); d == nil || d.Finished || l.told.Load() != 0 {
					t.Errorf("it didn't wait: %+v, told %d", d, l.told.Load())
				}
				if made, _ := os.ReadDir(disk); len(made) != 0 {
					t.Errorf("made in its place: %v", made)
				}
				if err := os.Remove(disk); err != nil {
					t.Error(err)
				}
				if err := os.Rename(away, disk); err != nil {
					t.Error(err)
				}
				back = true
				return false
			}); code != 0 {
				t.Errorf("exit code %d", code)
			}
			l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
				if !l.answers() {
					return false
				}
				l.isStandalone()
				return true
			})
		})
	}
}

// Who knows that the disk never comes back can go on without the history, as the
// message says.
func TestMissingDatabaseCanBeGivenUp(t *testing.T) {
	l := newLeftServer(t, map[string]string{"DATABASE_URL": "sqlite://" + t.TempDir() + "/w.sqlite"})
	l.leave()
	if err := localdb.Remove(l.db()); err != nil {
		t.Fatal(err)
	}
	log := captureLog(t)
	made := false
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !made && strings.Contains(log(), "is missing") {
			write(t, l.db(), "")
			made = true
		}
		if !l.answers() {
			return false
		}
		if !made {
			t.Error("a new database was made by itself")
		}
		l.isStandalone()
		return true
	})
}

// A server that never had a database, such as one without the local UI of an
// older release, gets one.
func TestServerWithoutADatabaseGetsOne(t *testing.T) {
	l := newLeftServer(t, nil)
	if err := localdb.Remove(l.db()); err != nil {
		t.Fatal(err)
	}
	l.leave()
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() {
			return false
		}
		l.isStandalone()
		return true
	})
}

// A conversion that is committed is never given up, although neither the file nor
// the mark says so yet: the database alone knows.
func TestCommittedConversionNeverGoesBack(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	var tries atomic.Int32
	afterSteps(t, func(step int) error {
		if step == stepConvert && tries.Add(1) <= giveUpAfter+2 {
			return errors.New("the disk is full")
		}
		return nil
	})
	if code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() {
			return false
		}
		l.isStandalone()
		return true
	}); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if tries.Load() <= giveUpAfter+2 {
		t.Errorf("%d tries", tries.Load())
	}
}

// Only a server without a converted database, and without one that is merely
// away, may be connected again.
func TestMayGiveUp(t *testing.T) {
	for name, tt := range map[string]struct {
		do   func(l *leftServer) error
		want bool
	}{
		"not converted":       {func(l *leftServer) error { l.leave(); return nil }, true},
		"none was ever there": {func(l *leftServer) error { l.leaveWithout(); return localdb.Remove(l.db()) }, true},
		"it is away":          {func(l *leftServer) error { l.leave(); return localdb.Remove(l.db()) }, false},
		"the mark says it has an owner": {func(l *leftServer) error {
			l.leave()
			return serverstate.WriteMark(l.certs(), serverstate.Mark{ServerID: "srv-1", State: serverstate.Owned})
		}, false},
		"the mark can't be read": {func(l *leftServer) error {
			l.leave()
			return os.WriteFile(filepath.Join(l.certs(), serverstate.MarkFile), []byte("{"), 0o600)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftServer(t, nil)
			if err := tt.do(l); err != nil {
				t.Fatal(err)
			}
			c := &conversion{cfg: config.NewServerConfig("disconnected"), log: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})}
			if got := c.mayGiveUp(t.Context()); got != tt.want {
				t.Errorf("%v, want %v", got, tt.want)
			}
		})
	}
}

// A panic while it is looked up whether the server may go back doesn't end the
// agent, and doesn't bring it back.
func TestPanicWhileGivingUpKeepsTheAgent(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	old := disconnectID
	var asked atomic.Int32
	disconnectID = func(context.Context, string) (string, error) { asked.Add(1); panic("the driver") }
	t.Cleanup(func() { disconnectID = old })
	afterSteps(t, func(step int) error {
		if step == stepOpen && asked.Load() < 2 {
			return errors.New("the disk is full")
		}
		return nil
	})
	log := captureLog(t)
	if code := l.serveUntil(t, Winterflow, []string{"serve"}, l.answers); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if !strings.Contains(log(), "making this server a standalone panicked") || strings.Contains(log(), "the local UI panicked") {
		t.Errorf("the log:\n%s", log())
	}
	l.isDone()
}

// What comes before the UI may panic too, and is tried again.
func TestPanicBeforeTheUI(t *testing.T) {
	l := newLeftServer(t, nil)
	cfg := config.NewServerConfig("connected")
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, ui := newConnected(ctx, cfg, nil, log)
	calls := 0
	ui.before = func(context.Context) bool {
		if calls++; calls < 3 {
			panic("a bug")
		}
		return false
	}
	select {
	case <-ui.start(ctx):
	case <-time.After(20 * time.Second):
		t.Fatal("it did not go on")
	}
	if calls != 3 || l.listens() {
		t.Errorf("%d calls, listens %v", calls, l.listens())
	}
	if _, why := ui.database(); why != errConsoleBug.Error() {
		t.Errorf("the reason is %q", why)
	}
}

// What a power cut left of a disconnect has the password's hash, and the server
// is still connected.
func TestConnectedStartForgetsACutDisconnect(t *testing.T) {
	l := newLeftServer(t, nil)
	temp := filepath.Join(l.data(), ".disconnected-42.tmp")
	write(t, temp, leaverHash())
	if code := l.serveUntil(t, Winterflow, []string{"serve"}, l.answers); code != 0 {
		t.Errorf("exit code %d", code)
	}
	l.noHash()
	if cfg, err := newConfig(Winterflow); err != nil || !cfg.IsConnected() {
		t.Errorf("it is no longer connected: %v", err)
	}
}

// The command that the message names makes a file that the server can use.
func TestEmptyFileCommand(t *testing.T) {
	as := "sudo touch "
	if os.Geteuid() != 0 {
		u, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		as = "sudo -u " + u.Username + " touch "
	}
	dir := t.TempDir() + "/it's here"
	if got := emptyFileCommand(dir+"/w.sqlite", os.Geteuid()); !strings.HasSuffix(got, " && "+as+shellWord(dir+"/w.sqlite")) || !strings.Contains(got, shellWord(dir)+" && ") {
		t.Errorf("without the folder: %s", got)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := emptyFileCommand(dir+"/w.sqlite", os.Geteuid()); got != as+shellWord(dir+"/w.sqlite") {
		t.Errorf("with it: %s", got)
	}
}

// Once the cloud was told, no number of failures brings the connection back.
func TestUnreadableDatabaseNeverGoesBack(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	afterSteps(t, func(step int) error {
		if step == stepTell {
			return errors.New("the power went")
		}
		return nil
	})
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool { return l.told.Load() > 0 })
	snapshot := filepath.Join(l.data(), "vars", "snapshot.json")
	good, variables := l.read(l.db()), l.read(snapshot)
	for name, spoil := range map[string]func(){
		"a folder in its place": func() {
			if err := os.Mkdir(l.db(), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		// It is waited for.
		"gone, with all copies": func() { write(t, snapshot, "{") },
	} {
		t.Run(name, func(t *testing.T) {
			if err := localdb.Remove(l.db()); err != nil {
				t.Fatal(err)
			}
			spoil()
			for i := range 5 {
				log := captureLog(t)
				if code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
					return l.reports() && strings.Contains(log(), "isn't a standalone yet")
				}); code != 0 {
					t.Errorf("start %d: exit code %d", i, code)
				}
				if l.listens() {
					t.Error("there is a UI")
				}
			}
			// And in one process: more than five tries.
			log := captureLog(t)
			start := time.Now()
			l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
				return strings.Contains(log(), "isn't a standalone yet") && time.Since(start) > 3*time.Second
			})
			if d := l.left(); d == nil || d.Finished || !d.Converted {
				t.Errorf("the disconnect: %+v", d)
			}
			if err := localdb.Remove(l.db()); err != nil { // the folder too
				t.Fatal(err)
			}
			write(t, snapshot, variables)
		})
	}
	write(t, l.db(), good)
	stepDone = func(int) error { return nil }
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() {
			return false
		}
		l.isStandalone()
		return true
	})
}

// However often the UI and its database fail, the agent is made once.
func TestFailingUIKeepsOneRuntime(t *testing.T) {
	l := newLeftServer(t, nil)
	l.leave()
	taken, err := net.Listen("tcp", "127.0.0.1:"+l.port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { taken.Close() })
	l.reportsOnce(func(log func() string) bool { return strings.Contains(log(), "is already taken") }, func() { taken.Close() })

	// Then a database that can't be opened.
	away := l.db() + ".away"
	if err := os.Rename(l.db(), away); err != nil {
		t.Fatal(err)
	}
	l.reportsOnce(func(log func() string) bool { return strings.Contains(log(), "its database can't be used") }, func() {
		if l.listens() {
			t.Error("there is a UI without a database")
		}
		if err := os.Rename(away, l.db()); err != nil {
			t.Fatal(err)
		}
	})
}

// reportsOnce serves until failed, repairs, and checks that the same process
// goes on with the same agent.
func (l *leftServer) reportsOnce(failed func(log func() string) bool, repair func()) {
	t := l.t
	t.Helper()
	if err := os.WriteFile(l.calls, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var made atomic.Int32
	old := newRuntime
	newRuntime = func(ctx context.Context, cfg *config.ServerConfig, sink appagent.EventSink, log *logger.Logger) *agentruntime.Runtime {
		made.Add(1)
		return old(ctx, cfg, sink, log)
	}
	defer func() { newRuntime = old }()
	log := captureLog(t)
	var since time.Time
	repaired := false
	code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !failed(log) || !l.reports() {
			return false
		}
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since) < 500*time.Millisecond { // many more attempts
			return false
		}
		if !repaired {
			repair()
			repaired = true
		}
		return l.answers()
	})
	if code != 0 {
		t.Errorf("exit code %d", code)
	}
	if n := made.Load(); n != 1 {
		t.Errorf("%d agents were made, want 1", n)
	}
	l.isDone()
}

// A later step that fails leaves the agent alone and is tried again.
func TestLaterFailureKeepsTheAgent(t *testing.T) {
	for step := stepCopy; step <= stepFinish-1; step++ {
		t.Run(fmt.Sprintf("step %d", step), func(t *testing.T) {
			l := newLeftServer(t, nil)
			l.leave()
			var failed atomic.Int32
			afterSteps(t, func(at int) error {
				if at == step && failed.Add(1) <= giveUpAfter+2 {
					return errors.New("the disk is full")
				}
				return nil
			})
			log := captureLog(t)
			if code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
				if n := failed.Load(); n > 0 && n <= giveUpAfter && l.listens() {
					t.Error("there is a UI before the end")
				}
				return l.answers() && l.reports()
			}); code != 0 {
				t.Errorf("exit code %d", code)
			}
			if got := log(); !strings.Contains(got, "the disk is full") || strings.Count(got, "isn't a standalone yet") != 1 {
				t.Errorf("want the reason once:\n%s", got)
			}
			if l.told.Load() != 1 {
				t.Errorf("the cloud was told %d times by one process", l.told.Load())
			}
			l.isDone()
		})
	}
}

// The database breaks between its conversion and the first copy of it: the copy
// from before is restored and converted again.
func TestDamagedAfterConversionIsConvertedAgain(t *testing.T) {
	l := newLeftServer(t, nil)
	copyNow(t, l.db())
	l.leave()
	dir := ""
	afterSteps(t, func(step int) error {
		if step == stepConvert && dir == "" {
			dir = l.powerCut()
		}
		return nil
	})
	l.serveUntil(t, Winterflow, []string{"serve"}, l.answers)
	l.at(dir)
	if copies := localdb.Copies(l.db()); len(copies) == 0 {
		t.Fatal("there is no older copy")
	}
	for _, side := range []string{"-wal", "-shm"} {
		_ = os.Remove(l.db() + side)
	}
	raw := l.read(l.db())
	write(t, l.db(), raw[:len(raw)/3])
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() {
			return false
		}
		l.isStandalone()
		return true
	})
}

// copyNow makes a copy of the database at path, which nobody has open.
func copyNow(t *testing.T, path string) {
	t.Helper()
	d, err := db.Open(dbtest.Log, sqlite.Scheme+path)
	if err != nil {
		t.Fatal(err)
	}
	if err := localdb.Copy(t.Context(), d, path); err != nil {
		t.Fatal(err)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

// A copy from before the disconnect has the cloud's account and not the owner's.
func TestRestoreNeedsTheDisconnectsID(t *testing.T) {
	l := newLeftServer(t, nil)
	l.writeSettings()
	before := l.dir + "/before"
	copyNow(t, l.db())
	if err := os.Rename(l.db()+".copy-1", before); err != nil {
		t.Fatal(err)
	}
	l.leave()
	if code, _, stderr := restoreDB(Winterflow, "--yes"); code != 1 || !strings.Contains(stderr, "isn't a standalone's yet") {
		t.Errorf("before the conversion: exit code %d: %s", code, stderr)
	}
	l.serveUntil(t, Winterflow, []string{"serve"}, l.answers)
	good := l.read(l.db() + ".copy-1")

	write(t, l.db()+".copy-1", l.read(before))
	kept := l.read(l.db())
	code, stdout, stderr := restoreDB(Winterflow, "--yes")
	if code != 1 || !strings.Contains(stderr, "before this server was disconnected") {
		t.Errorf("a copy from before: exit code %d: %s%s", code, stdout, stderr)
	}
	if l.read(l.db()) != kept {
		t.Error("the database changed")
	}

	write(t, l.db()+".copy-1", good)
	write(t, l.db(), "not a database")
	for _, p := range []Program{Winterflow} {
		if code, stdout, stderr := restoreDB(p, "--yes"); code != 0 || !strings.Contains(stdout, leaverMail) {
			t.Fatalf("its own copy: exit code %d: %s%s", code, stdout, stderr)
		}
	}
	l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() {
			return false
		}
		l.isStandalone()
		return true
	})
}

// The connector of the cloud's tunnel leads to apps that the cloud no longer
// manages.
func TestTunnelIsRemovedAfterwards(t *testing.T) {
	l := newLeftServer(t, nil)
	token, err := crypto.Encrypt(l.publicKey(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(l.data(), "tunnel", "tunnel.json")
	write(t, state, `{"epoch":5,"tunnel_id":"t1","token":"`+token+`","image":"old","metrics_port":20555,"ports":[]}`)
	gone := l.calls + ".gone"
	write(t, filepath.Join(filepath.Dir(l.calls), "docker"), `#!/bin/sh
echo "$*" >>`+l.calls+`
case "$*" in
ps*) [ -e `+gone+` ] || echo '{"ID":"c0ffee","Names":"winterflow-cloudflared","State":"running","Image":"old","Labels":"dev.winterflow.tunnel=t1"}' ;;
"container inspect"*) [ ! -e `+gone+` ] && echo 'c0ffee old {"dev.winterflow.tunnel":"t1"}' || { echo "No such container" >&2; exit 1; } ;;
"rm -f c0ffee") : >`+gone+` ;;
info*) echo '[]' ;;
*) exit 1 ;;
esac
`)
	if err := os.Chmod(filepath.Join(filepath.Dir(l.calls), "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	l.leave()
	if code := l.serveWithin(t, 90*time.Second, Winterflow, []string{"serve"}, func() bool {
		if _, err := os.Stat(gone); err != nil {
			return false
		}
		raw, _ := os.ReadFile(state)
		return !strings.Contains(string(raw), `"tunnel_id"`)
	}); code != 0 {
		t.Errorf("exit code %d", code)
	}
}

func TestConnectRefusesDisconnected(t *testing.T) {
	for _, when := range []string{"just left", "a standalone"} {
		t.Run(when, func(t *testing.T) {
			l := newLeftServer(t, nil)
			l.leave()
			if when != "just left" {
				l.serveUntil(t, Winterflow, []string{"serve"}, l.answers)
			}
			l.writeSettings()
			asked := false
			url := whenAsked(t, claimedAPI(t), func() { asked = true })
			before := kept(t, l.dir, filepath.Dir(systemEnvFile))
			agent := []string{"enroll", "--url", url, "--cert-dir", l.certs(), "--data-dir", l.data(), "--env-out", filepath.Join(t.TempDir(), "env")}
			for _, more := range [][]string{nil, {"--reenroll"}, {"--reenroll", "--new-owner"}, {"--reenroll", "--new-key", "--yes"}} {
				os.Unsetenv("AGENT_ID")
				if code, stdout, stderr := connectAt(url, more...); code != 1 || stderr != inUseText {
					t.Errorf("connect %q: exit code %d: %s%s", more, code, stdout, stderr)
				}
				if len(more) > 1 && more[1] == "--new-owner" {
					more = append(more, "--database", l.db())
				}
				var out, errs bytes.Buffer
				if code := Main(Agent, append(agent, more...), &out, &errs); code != 1 || errs.String() != inUseText {
					t.Errorf("enroll %q: exit code %d: %s%s", more, code, &out, &errs)
				}
			}
			if asked {
				t.Error("a code was asked for")
			}
			if after := kept(t, l.dir, filepath.Dir(systemEnvFile)); len(after) != len(before) {
				t.Errorf("%d files, were %d", len(after), len(before))
			} else {
				for path, content := range before {
					if after[path] != content {
						t.Errorf("%s changed", path)
					}
				}
			}
			code, stdout, stderr := recovery(t, Winterflow)
			if code != 1 || !strings.Contains(stderr, "Sign in to it with your password.") {
				t.Errorf("recovery-key: exit code %d: %s%s", code, stdout, stderr)
			}
		})
	}
}

// While the server is connected its local UI only shows the cloud's alert rules;
// once it left, its owner changes them and makes the channels.
func TestAlertRulesBelongToWhoeverRunsTheServer(t *testing.T) {
	l := newLeftServer(t, nil)
	if _, err := alertrules.New(filepath.Join(l.data(), "alerts")).Apply(command.AlertsSyncRequest{Revision: 1, ServerID: "srv-1",
		Rules: []command.AlertRuleCopy{{ID: "cloud-cpu", TargetKind: "server", Metric: "cpu", Threshold: 90, DurationMinutes: 5, Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	writes := map[string]string{
		"save-rule":      `{"target_kind":"server","metric":"memory","threshold":80,"duration_minutes":5,"channel_ids":null,"enabled":true}`,
		"save-channel":   `{"name":"Pager","url":"generic://192.0.2.1/hook","fields":{},"is_default":true,"enabled":true}`,
		"save-override":  `{"rule_id":"cloud-cpu","server_id":"srv-1","disabled":true}`,
		"delete-channel": `{"id":"nobody"}`,
		"delete-rule":    `{"id":"cloud-cpu"}`,
	}
	rules := func(session string) string {
		t.Helper()
		status, body, _ := l.call("GET", "/api/v1/alerts/get-rules", "", session)
		if status != http.StatusOK {
			t.Errorf("get-rules: %d %s", status, body)
		}
		return body
	}
	signIn := func(path, body string) string {
		t.Helper()
		status, answer, cookies := l.call("POST", path, body, "")
		if status != http.StatusOK || len(cookies) == 0 {
			t.Fatalf("%s: %d %s", path, status, answer)
		}
		return cookies[0].Name + "=" + cookies[0].Value
	}
	session := ""
	code := l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if session == "" {
			if !l.answers() {
				return false
			}
			session = signIn("/api/v1/auth/recover", `{"key":"`+l.key+`"}`)
		}
		if !strings.Contains(rules(session), "cloud-cpu") { // taken beside the start
			return false
		}
		for name, body := range writes {
			if status, answer, _ := l.call("POST", "/api/v1/alerts/"+name, body, session); status != http.StatusNotFound || !strings.Contains(answer, "Winterflow cloud") {
				t.Errorf("connected, %s: %d %s", name, status, answer)
			}
		}
		if status, _, _ := l.call("GET", "/api/v1/alerts/get-channels", "", session); status != http.StatusNotFound {
			t.Errorf("connected, get-channels: %d", status)
		}
		return true
	})
	if code != 0 {
		t.Errorf("connected: exit code %d", code)
	}
	l.leave()
	code = l.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		if !l.answers() {
			return false
		}
		session := signIn("/api/v1/auth/login", `{"email":"`+leaverMail+`","password":"`+leaverPass+`"}`)
		if got := rules(session); strings.Count(got, `"metric"`) != 1 || !strings.Contains(got, "cloud-cpu") {
			t.Errorf("the rules after it left: %s", got)
		}
		for _, name := range []string{"save-rule", "save-channel", "save-override", "delete-rule"} {
			if status, answer, _ := l.call("POST", "/api/v1/alerts/"+name, writes[name], session); status != http.StatusOK {
				t.Errorf("%s: %d %s", name, status, answer)
			}
		}
		if got := rules(session); strings.Count(got, `"metric"`) != 1 || !strings.Contains(got, `"memory"`) {
			t.Errorf("the rules after the owner changed them: %s", got)
		}
		if status, body, _ := l.call("GET", "/api/v1/alerts/get-channels", "", session); status != http.StatusOK || !strings.Contains(body, "Pager") {
			t.Errorf("get-channels: %d %s", status, body)
		}
		return true
	})
	if code != 0 {
		t.Errorf("disconnected: exit code %d", code)
	}
	// Its start took back what its agent doesn't do any more.
	if n := recorded(t, l.db(), "server_features WHERE is_enabled AND name IN ('alerts_sync', 'history')"); n != 0 {
		t.Errorf("%d features of a connected server are left", n)
	}
}
