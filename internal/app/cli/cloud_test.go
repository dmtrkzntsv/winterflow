package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/transport/bus"
	grpcagent "winterflow/internal/infra/transport/grpc/agent"
	"winterflow/pkg/cert"
	"winterflow/pkg/logger"
)

// removedHub knows no server any more, and counts who asked.
type removedHub struct{ asked atomic.Int32 }

func (r *removedHub) Authorize(context.Context, string, string) (bus.AgentVerdict, string, error) {
	r.asked.Add(1)
	return bus.VerdictUnknown, "", nil
}

// cloudState signs in to the local UI with a new recovery key and answers what
// it says of the connection, nil while it is not up.
func (e serveEnv) cloudState(t *testing.T, port string) func() map[string]string {
	t.Helper()
	key, err := recoverykeys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := recoverykeys.Hash(key)
	if err := recoverykeys.New(filepath.Join(e.dir, "data"), recoverykeys.Of("srv-1")).Create(recoverykeys.Key{ID: "test", Hash: hash}); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"key": key})
	var cookie string
	return func() map[string]string {
		call := func(method, path string, body []byte) *http.Response {
			req, err := http.NewRequest(method, "http://127.0.0.1:"+port+path, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Winterflow-Request", "1")
			req.Header.Set("Cookie", cookie)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil
			}
			return resp
		}
		if cookie == "" {
			resp := call("POST", "/api/v1/auth/recover", body)
			if resp == nil {
				return nil
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil
			}
			cookie, _, _ = strings.Cut(resp.Header.Get("Set-Cookie"), ";")
		}
		resp := call("GET", "/api/v1/console/get-cloud-state", nil)
		if resp == nil {
			return nil
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out struct {
			Data struct{ State, Since, Reason string }
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("get-cloud-state = %d %s", resp.StatusCode, raw)
		}
		return map[string]string{"state": out.Data.State, "since": out.Data.Since, "reason": out.Data.Reason}
	}
}

// dueBackups adds an app with backups that come due one after another, soon and
// for a while, and answers when the scheduler last tried one. Docker fails
// here, so each fails, but it ran.
func (e serveEnv) dueBackups(t *testing.T) (last func() time.Time) {
	t.Helper()
	data, state := filepath.Join(e.dir, "data"), map[string]map[string]any{}
	app := filepath.Join(data, "apps-data", "app-1")
	compose := "services:\n  web:\n    image: nginx\n    volumes: [\"data:/data\"]\nvolumes:\n  data: {}\nx-winterflow:\n  backups:\n"
	var settings []map[string]any
	for i, in := range []int{1, 2, 3, 5, 8, 13, 21, 30, 40, 50} {
		name := fmt.Sprintf("files-%d", i)
		compose += "    - name: " + name + "\n      type: files\n      service: web\n      paths: [/data]\n"
		settings = append(settings, map[string]any{"name": name, "enabled": true, "storage": "disk", "every": "1h"})
		tried := time.Now().Add(-time.Hour + time.Duration(in)*time.Second)
		state["app-1/"+name] = map[string]any{"enabled_at": tried.Add(-time.Hour), "last_attempt": tried}
	}
	write(t, filepath.Join(app, "compose.yml"), compose)
	config, _ := json.Marshal(map[string]any{"name": "shop", "backups": settings})
	write(t, filepath.Join(app, ".winterflow", "config.json"), string(config))
	path := filepath.Join(data, "backups", "state.json")
	raw, _ := json.Marshal(state)
	write(t, path, string(raw))
	return func() (last time.Time) {
		raw, _ := os.ReadFile(path)
		var got map[string]struct {
			LastAttempt time.Time `json:"last_attempt"`
			LastError   string    `json:"last_error"`
		}
		_ = json.Unmarshal(raw, &got)
		for _, b := range got {
			if b.LastError != "" && b.LastAttempt.After(last) {
				last = b.LastAttempt
			}
		}
		return last
	}
}

// A server that was removed in the cloud lives on: the process stays, nothing
// is dialed again, the scheduled backups run and the local UI says what is
// wrong.
func TestServerRemovedInTheCloud(t *testing.T) {
	backoff := grpcagent.DeniedBackoff
	t.Cleanup(func() { grpcagent.DeniedBackoff = backoff })
	grpcagent.DeniedBackoff = []time.Duration{time.Millisecond}
	for name, withUI := range map[string]bool{"local UI": true, "WEB_PORT=0": false} {
		t.Run(name, func(t *testing.T) {
			port := "0"
			if withUI {
				port = freePort(t)
			}
			e := newServeEnv(t, map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": port,
				"WEB_LISTEN_ADDR": "127.0.0.1", "WEB_TLS": "off", "HUB_PORT": freePort(t), "HUB_PUBLIC_ADDR": "hub.example.com:50051"})
			cloud := &removedHub{}
			h := newTestHubWith(t, cloud)
			h.serve()
			logs := captureLog(t)
			lastBackup := e.dueBackups(t)
			state := e.cloudState(t, port)
			var refused time.Time
			code := e.serveWithin(t, 90*time.Second, Agent, nil, func() bool {
				switch {
				case !strings.Contains(logs(), "Winterflow cloud no longer accepts this server"):
					return false
				case refused.IsZero():
					refused = time.Now()
				}
				if withUI {
					got := state()
					if got == nil {
						return false
					}
					if got["state"] != "refused" || !strings.Contains(got["reason"], "restart the Winterflow service") || got["since"] == "" {
						t.Fatalf("state = %v", got)
					}
				}
				return lastBackup().After(refused)
			})
			if code != 0 {
				t.Errorf("exit code %d after a stop, want 0", code)
			}
			if got := cloud.asked.Load(); got != 5 {
				t.Errorf("the hub was asked %d times, want 5", got)
			}
		})
	}
}

// Without its certificate the server has no way to say who it is. It makes up no
// other identity and dials nobody, but its local UI is there.
func TestServerWithoutCertificate(t *testing.T) {
	for name, tt := range map[string]struct{ file, want string }{
		"missing": {"", "certificate is missing"},
		"damaged": {"not a certificate", "certificate is damaged"},
	} {
		t.Run(name, func(t *testing.T) {
			var dialed atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dialed.Add(1) }))
			defer api.Close()
			hub, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer hub.Close()
			go func() {
				for {
					conn, err := hub.Accept()
					if err != nil {
						return
					}
					dialed.Add(1)
					_ = conn.Close()
				}
			}()
			_, hubPort, _ := net.SplitHostPort(hub.Addr().String())
			port := freePort(t)
			e := newServeEnv(t, map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": port,
				"WEB_LISTEN_ADDR": "127.0.0.1", "WEB_TLS": "off", "HUB_PORT": hubPort, "WINTERFLOW_API_URL": api.URL})
			certFile := filepath.Join(e.dir, "certs", "agent.crt")
			if tt.file != "" {
				write(t, certFile, tt.file)
			}
			state := e.cloudState(t, port)
			var got map[string]string
			if code := e.serveUntil(t, Agent, nil, func() bool { got = state(); return got != nil && e.reports() }); code != 0 {
				t.Errorf("exit code %d, want 0", code)
			}
			if got["state"] != "off" || !strings.Contains(got["reason"], tt.want) || strings.Contains(got["reason"], e.dir) {
				t.Errorf("state = %v, want off and %q", got, tt.want)
			}
			if n := dialed.Load(); n != 0 {
				t.Errorf("%d connections, want none", n)
			}
			if raw, err := os.ReadFile(certFile); string(raw) != tt.file || tt.file == "" && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("agent.crt = %q, %v", raw, err)
			}
			if _, err := os.Stat(filepath.Join(e.dir, "data", "agent-id")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("an identity was made up: %v", err)
			}
		})
	}
}

// Nor is an id made up when none is known at all.
func TestServerWithoutAnyID(t *testing.T) {
	e := newServeEnv(t, map[string]string{"CLOUD_CONNECTED": "true"})
	logs := captureLog(t)
	if code := e.serveUntil(t, Agent, nil, func() bool { return e.reports() && strings.Contains(logs(), "certificate is missing") }); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "data", "agent-id")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an identity was made up: %v", err)
	}
}

// The refusal is logged at once and every hour until the stop.
func TestRefusalIsRepeatedInTheLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &lockedBuffer{}
		log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(logs, nil))}
		ctx, stop := context.WithCancel(t.Context())
		ended, done := make(chan error, 1), make(chan int, 1)
		go func() {
			done <- waitForAgent(ctx, ended, func(context.Context) error { return nil }, log)
		}()
		count := func() int {
			synctest.Wait()
			return strings.Count(logs.String(), "Winterflow cloud no longer accepts this server")
		}
		time.Sleep(3 * time.Hour)
		if n := count(); n != 0 {
			t.Errorf("logged %d times before the refusal", n)
		}
		ended <- grpcagent.ErrRevoked
		if n := count(); n != 1 {
			t.Errorf("logged %d times at once, want 1", n)
		}
		time.Sleep(3*time.Hour + time.Minute)
		if n := count(); n != 4 {
			t.Errorf("logged %d times after three hours, want 4", n)
		}
		stop()
		if code := <-done; code != 0 {
			t.Errorf("exit code %d, want 0", code)
		}
	})
}

// Connected again by hand, a server may keep the AGENT_ID line of its earlier
// connection. A key that the old process made under that id while the new
// certificate came still opens nothing after the restart, and one that the
// command line makes does.
func TestKeyOfTheEarlierConnection(t *testing.T) {
	port := freePort(t)
	e := newServeEnv(t, map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-0", "WEB_PORT": port,
		"WEB_LISTEN_ADDR": "127.0.0.1", "WEB_TLS": "off"})
	newTestHub(t) // makes the certificate of srv-1
	data, certs := filepath.Join(e.dir, "data"), filepath.Join(e.dir, "certs")
	old, err := recoverykeys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := recoverykeys.Hash(old)
	if err := recoverykeys.New(data, recoverykeys.Of("srv-0")).Create(recoverykeys.Key{ID: "late", Hash: hash}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "server.env")
	write(t, file, "CLOUD_CONNECTED=true\nAGENT_ID=srv-0\nAGENT_DATA_DIR="+data+"\nHUB_CERT_DIR="+certs+"\n")
	var made string
	signIn := func(key string) int {
		body, _ := json.Marshal(map[string]string{"key": key})
		req, err := http.NewRequest("POST", "http://127.0.0.1:"+port+"/api/v1/auth/recover", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Winterflow-Request", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	e.serveUntil(t, Agent, nil, func() bool {
		code := signIn(old)
		if code == 0 || code == http.StatusServiceUnavailable {
			return false
		}
		if code != http.StatusUnauthorized {
			t.Errorf("the earlier connection's key = %d, want 401", code)
		}
		resp, err := http.Get("http://127.0.0.1:" + port + "/api/v1/auth/state")
		if err != nil {
			t.Fatal(err)
		}
		state, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || !bytes.Contains(state, []byte(`"usable_keys":false`)) {
			t.Errorf("auth/state with only the earlier key: %s %v", state, err)
		}
		var out, errs bytes.Buffer
		if code := recoveryKey(Agent, []string{"list", "--env-file", file}, &out, &errs); code != 0 || !strings.Contains(out.String(), "has no recovery keys") {
			t.Errorf("list = %d %s%s", code, &out, &errs)
		}
		out.Reset()
		if code := recoveryKey(Agent, []string{"--env-file", file}, &out, &errs); code != 0 {
			t.Fatalf("recovery-key = %d %s", code, &errs)
		}
		made = keyRE.FindString(out.String())
		if code := signIn(made); code != http.StatusOK {
			t.Errorf("the key made here = %d, want 200", code)
		}
		return true
	})
}

// Connected again, the service goes on with its earlier connection until it is
// restarted. A key that the command line makes meanwhile is for the new one, so
// the refused sign-in says what is missing, not that the key is wrong.
func TestKeyMadeBeforeTheRestart(t *testing.T) {
	port := freePort(t)
	e := newServeEnv(t, map[string]string{"CLOUD_CONNECTED": "true", "AGENT_ID": "srv-1", "WEB_PORT": port,
		"WEB_LISTEN_ADDR": "127.0.0.1", "WEB_TLS": "off"})
	newTestHub(t) // makes the certificate of srv-1
	data, certs := filepath.Join(e.dir, "data"), filepath.Join(e.dir, "certs")
	file := filepath.Join(t.TempDir(), "server.env")
	write(t, file, "CLOUD_CONNECTED=true\nAGENT_ID=srv-1\nAGENT_DATA_DIR="+data+"\nHUB_CERT_DIR="+certs+"\n")
	call := func(method, path string, body []byte) (int, string) {
		req, err := http.NewRequest(method, "http://127.0.0.1:"+port+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Winterflow-Request", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, ""
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	signIn := func(key string) (int, string) {
		body, _ := json.Marshal(map[string]string{"key": key})
		return call("POST", "/api/v1/auth/recover", body)
	}
	const restart = "Restart the Winterflow service"
	e.serveUntil(t, Agent, nil, func() bool {
		if code, _ := call("GET", "/api/v1/auth/state", nil); code != http.StatusOK {
			return false
		}
		if code, body := signIn("WFR-"); code != http.StatusUnauthorized || strings.Contains(body, restart) {
			t.Errorf("a wrong key = %d %s", code, body)
		}
		if err := cert.IssueAgentCert(certs, certs, "srv-2"); err != nil {
			t.Fatal(err)
		}
		var out, errs bytes.Buffer
		if code := recoveryKey(Agent, []string{"--env-file", file}, &out, &errs); code != 0 {
			t.Fatalf("recovery-key = %d %s", code, &errs)
		}
		if code, body := signIn(keyRE.FindString(out.String())); code != http.StatusUnauthorized || !strings.Contains(body, restart) {
			t.Errorf("the new connection's key = %d %s, want 401 and %q", code, body, restart)
		}
		// Nor does the page say that the server has no key.
		if _, body := call("GET", "/api/v1/auth/state", nil); !strings.Contains(body, `"usable_keys":true`) {
			t.Errorf("auth/state = %s", body)
		}
		return true
	})
}
