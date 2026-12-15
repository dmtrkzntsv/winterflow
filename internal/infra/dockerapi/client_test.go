package dockerapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDaemon serves a Docker-like API on a unix socket. /_ping answers with
// the given API version; every other request goes to handler.
func fakeDaemon(t *testing.T, version string, handler http.HandlerFunc) string {
	t.Helper()
	// Short path: a unix socket path must stay under 108 bytes.
	dir, err := os.MkdirTemp("", "wfd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("API-Version", version)
		_, _ = io.WriteString(w, "OK")
	})
	mux.HandleFunc("/", handler)
	srv := &http.Server{Handler: mux, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

func frame(stream byte, payload string) []byte {
	b := make([]byte, 8+len(payload))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:8], uint32(len(payload)))
	copy(b[8:], payload)
	return b
}

func TestResolveEndpoint(t *testing.T) {
	cases := []struct {
		name       string
		dockerHost string
		context    string
		want       string
		wantErr    error
	}{
		{name: "env unix", dockerHost: "unix:///run/user/1000/docker.sock", want: "/run/user/1000/docker.sock"},
		{name: "context unix", context: "unix:///var/run/docker.sock\n", want: "/var/run/docker.sock"},
		{name: "env tcp", dockerHost: "tcp://1.2.3.4:2375", wantErr: ErrNotUnixSocket},
		{name: "env ssh", dockerHost: "ssh://me@host", wantErr: ErrNotUnixSocket},
		{name: "context tcp", context: "tcp://1.2.3.4:2375", wantErr: ErrNotUnixSocket},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ranArgs []string
			getenv := func(k string) string {
				if k == "DOCKER_HOST" {
					return tc.dockerHost
				}
				return ""
			}
			run := func(_ context.Context, args ...string) (string, error) {
				ranArgs = args
				return tc.context, nil
			}
			got, err := ResolveEndpoint(getenv, run)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if tc.dockerHost != "" && ranArgs != nil {
				t.Fatalf("ran %v although DOCKER_HOST is set", ranArgs)
			}
			if tc.dockerHost == "" {
				want := []string{"context", "inspect", "--format", "{{.Endpoints.docker.Host}}"}
				if !reflect.DeepEqual(ranArgs, want) {
					t.Fatalf("ran %v, want %v", ranArgs, want)
				}
			}
		})
	}
	t.Run("run error", func(t *testing.T) {
		_, err := ResolveEndpoint(func(string) string { return "" }, func(context.Context, ...string) (string, error) {
			return "", errors.New("boom")
		})
		if err == nil || errors.Is(err, ErrNotUnixSocket) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestPingVersion(t *testing.T) {
	for _, v := range []string{"1.41", "1.57"} {
		t.Run(v, func(t *testing.T) {
			var mu sync.Mutex
			var paths []string
			sock := fakeDaemon(t, v, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
				_, _ = io.WriteString(w, `{"Running":false,"ExitCode":0}`)
			})
			c := New(sock)
			// No explicit Ping: the first call pings lazily.
			if _, err := c.ExecInspect(context.Background(), "abc"); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(paths) != 1 || paths[0] != "/v"+v+"/exec/abc/json" {
				t.Fatalf("paths = %v", paths)
			}
		})
	}
	t.Run("too old", func(t *testing.T) {
		sock := fakeDaemon(t, "1.39", func(w http.ResponseWriter, _ *http.Request) {
			t.Error("request sent to a too old daemon")
		})
		c := New(sock)
		err := c.Ping(context.Background())
		if err == nil || !strings.Contains(err.Error(), "too old") {
			t.Fatalf("err = %v", err)
		}
		if _, err := c.ExecInspect(context.Background(), "abc"); err == nil {
			t.Fatal("call on a too old daemon succeeded")
		}
	})
	t.Run("missing header", func(t *testing.T) {
		sock := fakeDaemon(t, "", func(http.ResponseWriter, *http.Request) {})
		if err := New(sock).Ping(context.Background()); err == nil {
			t.Fatal("ping without API-Version succeeded")
		}
	})
}

func TestFindServiceContainer(t *testing.T) {
	var mu sync.Mutex
	var filters string
	answer := `[]`
	sock := fakeDaemon(t, "1.57", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.57/containers/json" {
			http.Error(w, `{"message":"bad path"}`, 404)
			return
		}
		mu.Lock()
		filters = r.URL.Query().Get("filters")
		a := answer
		mu.Unlock()
		_, _ = io.WriteString(w, a)
	})
	c := New(sock)

	mu.Lock()
	answer = `[
		{"Id":"ten","Labels":{"com.docker.compose.container-number":"10"}},
		{"Id":"two","Labels":{"com.docker.compose.container-number":"2"}}
	]`
	mu.Unlock()
	id, err := c.FindServiceContainer(context.Background(), "proj", "web")
	if err != nil {
		t.Fatal(err)
	}
	if id != "two" {
		t.Fatalf("id = %q, want two", id)
	}
	mu.Lock()
	var got map[string][]string
	if err := json.Unmarshal([]byte(filters), &got); err != nil {
		t.Fatalf("filters %q: %v", filters, err)
	}
	mu.Unlock()
	want := map[string][]string{
		"label": {
			"com.docker.compose.project=proj",
			"com.docker.compose.service=web",
			"com.docker.compose.oneoff=False",
		},
		"status": {"running"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filters = %v, want %v", got, want)
	}

	mu.Lock()
	answer = `[]`
	mu.Unlock()
	if _, err := c.FindServiceContainer(context.Background(), "proj", "web"); !errors.Is(err, ErrNoContainer) {
		t.Fatalf("err = %v, want ErrNoContainer", err)
	}
}

func TestExecCreateSendsSpec(t *testing.T) {
	var mu sync.Mutex
	var body map[string]any
	var path string
	sock := fakeDaemon(t, "1.57", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path = r.Method + " " + r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"Id":"exec1"}`)
	})
	id, err := New(sock).ExecCreate(context.Background(), "ctr1", ExecSpec{
		Cmd:        []string{"sh", "-c", "echo hi"},
		Env:        []string{"WF_RUN_ID=r1"},
		User:       "1000",
		WorkingDir: "/srv",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "exec1" {
		t.Fatalf("id = %q", id)
	}
	mu.Lock()
	defer mu.Unlock()
	if path != "POST /v1.57/containers/ctr1/exec" {
		t.Fatalf("path = %q", path)
	}
	want := map[string]any{
		"AttachStdin":  false,
		"AttachStdout": true,
		"AttachStderr": true,
		"Tty":          false,
		"Cmd":          []any{"sh", "-c", "echo hi"},
		"Env":          []any{"WF_RUN_ID=r1"},
		"User":         "1000",
		"WorkingDir":   "/srv",
	}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("body = %v, want %v", body, want)
	}
}

func TestExecCreateDaemonError(t *testing.T) {
	sock := fakeDaemon(t, "1.57", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"message":"container ctr1 is not running"}`)
	})
	_, err := New(sock).ExecCreate(context.Background(), "ctr1", ExecSpec{Cmd: []string{"true"}})
	if err == nil || !strings.Contains(err.Error(), "container ctr1 is not running") {
		t.Fatalf("err = %v", err)
	}
}

// recorder notes, for every write, whether started had been called.
type recorder struct {
	mu            sync.Mutex
	buf           strings.Builder
	started       int
	writeBeforeSt bool
}

func (r *recorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started == 0 {
		r.writeBeforeSt = true
	}
	return r.buf.Write(p)
}

func (r *recorder) start() {
	r.mu.Lock()
	r.started++
	r.mu.Unlock()
}

// streamHandler answers an exec start: upgraded (101 on a hijacked
// connection) or plain (200 streamed body), then writes raw.
func streamHandler(t *testing.T, upgrade bool, raw []byte, hold <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/exec/ex1/start") {
			http.Error(w, `{"message":"bad request"}`, 400)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["Detach"] != false || body["Tty"] != false {
			t.Errorf("start body = %v", body)
		}
		if upgrade {
			if r.Header.Get("Upgrade") != "tcp" || !strings.EqualFold(r.Header.Get("Connection"), "Upgrade") {
				t.Errorf("missing upgrade headers: %v", r.Header)
			}
			conn, bw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = bw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_, _ = bw.Write(raw)
			_ = bw.Flush()
			if hold != nil {
				<-hold
			}
			return
		}
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = w.Write(raw)
		w.(http.Flusher).Flush()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}
	}
}

func TestExecStartDemux(t *testing.T) {
	good := append(append(frame(1, "a"), frame(2, "b")...), frame(1, "c")...)
	shortHeader := append(frame(1, "a"), 1, 0, 0)
	shortPayload := append(frame(1, "a"), frame(2, "bbbb")[:10]...)
	for _, mode := range []struct {
		name    string
		upgrade bool
	}{{"101", true}, {"200", false}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("demux", func(t *testing.T) {
				sock := fakeDaemon(t, "1.57", streamHandler(t, mode.upgrade, good, nil))
				rec := &recorder{}
				if err := New(sock).ExecStart(context.Background(), "ex1", rec, rec.start); err != nil {
					t.Fatal(err)
				}
				if rec.buf.String() != "abc" {
					t.Fatalf("output = %q", rec.buf.String())
				}
				if rec.started != 1 || rec.writeBeforeSt {
					t.Fatalf("started = %d, write before started = %v", rec.started, rec.writeBeforeSt)
				}
			})
			for name, raw := range map[string][]byte{"short header": shortHeader, "short payload": shortPayload} {
				t.Run(name, func(t *testing.T) {
					sock := fakeDaemon(t, "1.57", streamHandler(t, mode.upgrade, raw, nil))
					rec := &recorder{}
					err := New(sock).ExecStart(context.Background(), "ex1", rec, rec.start)
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
					}
					if !strings.HasPrefix(rec.buf.String(), "a") {
						t.Fatalf("output = %q", rec.buf.String())
					}
				})
			}
			t.Run("cancel", func(t *testing.T) {
				hold := make(chan struct{})
				t.Cleanup(func() { close(hold) })
				sock := fakeDaemon(t, "1.57", streamHandler(t, mode.upgrade, frame(1, "a"), hold))
				ctx, cancel := context.WithCancel(context.Background())
				rec := &recorder{}
				done := make(chan error, 1)
				go func() { done <- New(sock).ExecStart(ctx, "ex1", rec, rec.start) }()
				deadline := time.Now().Add(5 * time.Second)
				for {
					rec.mu.Lock()
					got := rec.buf.String()
					rec.mu.Unlock()
					if got == "a" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("no output before cancel")
					}
					time.Sleep(5 * time.Millisecond)
				}
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("err = %v, want context.Canceled", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("ExecStart did not end on cancel")
				}
			})
		})
	}
	for _, code := range []int{http.StatusConflict, http.StatusInternalServerError} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			sock := fakeDaemon(t, "1.57", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = io.WriteString(w, `{"message":"exec ex1 refused"}`)
			})
			rec := &recorder{}
			err := New(sock).ExecStart(context.Background(), "ex1", rec, rec.start)
			if err == nil || !strings.Contains(err.Error(), "exec ex1 refused") {
				t.Fatalf("err = %v", err)
			}
			if rec.started != 0 {
				t.Fatal("started called on a refused start")
			}
		})
	}
	t.Run("system error frame", func(t *testing.T) {
		raw := append(frame(1, "a"), frame(3, "oci runtime failed")...)
		sock := fakeDaemon(t, "1.57", streamHandler(t, true, raw, nil))
		rec := &recorder{}
		err := New(sock).ExecStart(context.Background(), "ex1", rec, rec.start)
		if err == nil || !strings.Contains(err.Error(), "oci runtime failed") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("long system error frame", func(t *testing.T) {
		raw := frame(3, strings.Repeat("x", 5000))
		sock := fakeDaemon(t, "1.57", streamHandler(t, true, raw, nil))
		rec := &recorder{}
		err := New(sock).ExecStart(context.Background(), "ex1", rec, rec.start)
		if err == nil {
			t.Fatal("no error")
		}
		if msg := err.Error(); !strings.Contains(msg, "xxx") || len(msg) > maxErrorFrame+64 {
			t.Fatalf("err of %d bytes: %.80s", len(msg), msg)
		}
	})
	t.Run("oversized frame", func(t *testing.T) {
		raw := make([]byte, 8)
		raw[0] = 1
		binary.BigEndian.PutUint32(raw[4:], 16<<20+1)
		sock := fakeDaemon(t, "1.57", streamHandler(t, true, raw, nil))
		rec := &recorder{}
		if err := New(sock).ExecStart(context.Background(), "ex1", rec, rec.start); err == nil {
			t.Fatal("oversized frame accepted")
		}
	})
}

func TestExecInspect(t *testing.T) {
	var mu sync.Mutex
	answer := ""
	sock := fakeDaemon(t, "1.57", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		a := answer
		mu.Unlock()
		if a == "404" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"No such exec instance: ex1"}`)
			return
		}
		_, _ = io.WriteString(w, a)
	})
	c := New(sock)
	inspect := func(a string) ExecState {
		t.Helper()
		mu.Lock()
		answer = a
		mu.Unlock()
		st, err := c.ExecInspect(context.Background(), "ex1")
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := inspect(`{"Running":true,"ExitCode":null,"Pid":42}`); !st.Found || !st.Running || st.Ended() {
		t.Fatalf("running: %+v ended=%v", st, st.Ended())
	}
	if st := inspect(`{"Running":false,"ExitCode":null,"Pid":0}`); !st.Found || st.Ended() {
		t.Fatalf("created: %+v ended=%v", st, st.Ended())
	}
	st := inspect(`{"Running":false,"ExitCode":3,"Pid":42}`)
	if !st.Ended() || st.ExitCode == nil || *st.ExitCode != 3 {
		t.Fatalf("exited: %+v", st)
	}
	if st := inspect("404"); st.Found {
		t.Fatalf("404: %+v", st)
	}
}

func TestContainerRunning(t *testing.T) {
	var mu sync.Mutex
	answer := ""
	sock := fakeDaemon(t, "1.57", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		a := answer
		mu.Unlock()
		if a == "404" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"No such container: c1"}`)
			return
		}
		_, _ = io.WriteString(w, a)
	})
	c := New(sock)
	for a, want := range map[string]bool{
		`{"State":{"Running":true}}`:  true,
		`{"State":{"Running":false}}`: false,
		"404":                         false,
	} {
		mu.Lock()
		answer = a
		mu.Unlock()
		got, err := c.ContainerRunning(context.Background(), "c1")
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s: got %v", a, got)
		}
	}
}
