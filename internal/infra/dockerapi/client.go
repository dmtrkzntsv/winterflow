// Package dockerapi is a small Docker Engine API client over the daemon's
// unix socket. The agent uses it only to exec commands in running
// containers (one connection and one goroutine per run instead of a forked
// docker CLI); everything else stays on the CLI. No Docker SDK.
package dockerapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNoContainer is returned by FindServiceContainer when the service has no
// running container.
var ErrNoContainer = errors.New("no running container")

// minAPIMinor is the oldest Engine API accepted: 1.40 (Docker 19.03).
const minAPIMinor = 40

const (
	// maxErrorBody bounds a daemon error answer read for its message.
	maxErrorBody = 64 << 10
	// maxJSONBody bounds a successful JSON answer (a container list).
	maxJSONBody = 8 << 20
)

// Client talks to one Docker daemon over its unix socket. It is safe for
// concurrent use.
type Client struct {
	socket string
	http   *http.Client

	mu      sync.Mutex
	version string // "1.57", set by a successful Ping
}

// New returns a client for the daemon listening on socketPath. It does not
// connect; the first call pings the daemon for its API version.
func New(socketPath string) *Client {
	c := &Client{socket: socketPath}
	c.http = &http.Client{Transport: &http.Transport{
		DialContext:         c.dial,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
		// No Proxy: never route the socket through an environment proxy.
	}}
	return c
}

func (c *Client) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", c.socket)
}

// Ping asks the daemon for its API version and keeps it for the following
// calls' URL prefix, used as the daemon reports it. A daemon below 1.40 is
// refused.
func (c *Client) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker ping: %w", err)
	}
	defer drainClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	v := strings.TrimSpace(resp.Header.Get("API-Version"))
	if err := checkVersion(v); err != nil {
		return err
	}
	c.mu.Lock()
	c.version = v
	c.mu.Unlock()
	return nil
}

func checkVersion(v string) error {
	if v == "" {
		return errors.New("docker ping: no API-Version header")
	}
	majorS, minorS, ok := strings.Cut(v, ".")
	major, err1 := strconv.Atoi(majorS)
	minor, err2 := strconv.Atoi(minorS)
	if !ok || err1 != nil || err2 != nil || major < 0 || minor < 0 {
		return fmt.Errorf("docker ping: invalid API version %q", v)
	}
	if major < 1 || (major == 1 && minor < minAPIMinor) {
		return fmt.Errorf("Docker is too old: API %s, at least 1.%d is needed", v, minAPIMinor)
	}
	return nil
}

// prefix returns the versioned URL prefix, pinging first when no version
// is known yet.
func (c *Client) prefix(ctx context.Context) (string, error) {
	c.mu.Lock()
	v := c.version
	c.mu.Unlock()
	if v == "" {
		if err := c.Ping(ctx); err != nil {
			return "", err
		}
		c.mu.Lock()
		v = c.version
		c.mu.Unlock()
	}
	return "http://docker/v" + v, nil
}

// do sends one versioned request; body, when not nil, is sent as JSON.
// The caller closes the response body.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	prefix, err := c.prefix(ctx)
	if err != nil {
		return nil, err
	}
	u := prefix + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.http.Do(req)
}

// getJSON runs one bounded call and decodes a 2xx answer into out. A 404
// is reported as found == false with a nil error.
func (c *Client) getJSON(ctx context.Context, method, path string, query url.Values, body, out any) (found bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := c.do(ctx, method, path, query, body)
	if err != nil {
		return false, fmt.Errorf("docker %s %s: %w", method, path, err)
	}
	defer drainClose(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false, statusError(resp)
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBody)).Decode(out); err != nil {
			return false, fmt.Errorf("docker %s %s: decode: %w", method, path, err)
		}
	}
	return true, nil
}

// FindServiceContainer returns the id of the compose service's running
// container with the lowest container number. One-off (`compose run`)
// containers are never picked. ErrNoContainer when none runs.
func (c *Client) FindServiceContainer(ctx context.Context, project, service string) (string, error) {
	filters, err := json.Marshal(map[string][]string{
		"label": {
			"com.docker.compose.project=" + project,
			"com.docker.compose.service=" + service,
			"com.docker.compose.oneoff=False",
		},
		"status": {"running"},
	})
	if err != nil {
		return "", err
	}
	var list []struct {
		ID     string            `json:"Id"`
		Labels map[string]string `json:"Labels"`
	}
	found, err := c.getJSON(ctx, http.MethodGet, "/containers/json", url.Values{"filters": {string(filters)}}, nil, &list)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("docker container list: not found")
	}
	best, bestN := "", math.MaxInt
	for _, ct := range list {
		n, err := strconv.Atoi(ct.Labels["com.docker.compose.container-number"])
		if err != nil {
			n = math.MaxInt
		}
		if best == "" || n < bestN {
			best, bestN = ct.ID, n
		}
	}
	if best == "" {
		return "", fmt.Errorf("%w for service %s", ErrNoContainer, service)
	}
	return best, nil
}

// ExecSpec is what an exec runs: the argv, extra environment ("K=V"), and
// optionally the user and working directory (empty: the image's).
type ExecSpec struct {
	Cmd, Env   []string
	User       string
	WorkingDir string
}

// ExecCreate creates (does not start) an exec in the container with stdout
// and stderr attached, no stdin and no TTY, and returns its id.
func (c *Client) ExecCreate(ctx context.Context, containerID string, spec ExecSpec) (string, error) {
	body := struct {
		AttachStdin  bool
		AttachStdout bool
		AttachStderr bool
		Tty          bool
		Cmd          []string
		Env          []string
		User         string
		WorkingDir   string
	}{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          spec.Cmd,
		Env:          spec.Env,
		User:         spec.User,
		WorkingDir:   spec.WorkingDir,
	}
	var out struct {
		ID string `json:"Id"`
	}
	found, err := c.getJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(containerID)+"/exec", nil, body, &out)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("docker exec create: no such container %s", containerID)
	}
	if out.ID == "" {
		return "", errors.New("docker exec create: no id in answer")
	}
	return out.ID, nil
}

// ExecState is an exec's state as the daemon reports it.
type ExecState struct {
	Running bool
	// ExitCode is nil until the process has exited (the daemon reports null
	// before then).
	ExitCode *int
	// Found is false when the daemon no longer knows the exec.
	Found bool
}

// Ended reports that the exec ran and is over. A created-but-not-yet-started
// exec is !Running with a nil ExitCode: not ended.
func (s ExecState) Ended() bool { return s.Found && !s.Running && s.ExitCode != nil }

// ExecInspect reads an exec's state; an unknown exec is Found == false with
// a nil error.
func (c *Client) ExecInspect(ctx context.Context, execID string) (ExecState, error) {
	var out struct {
		Running  bool
		ExitCode *int
	}
	found, err := c.getJSON(ctx, http.MethodGet, "/exec/"+url.PathEscape(execID)+"/json", nil, nil, &out)
	if err != nil || !found {
		return ExecState{}, err
	}
	return ExecState{Running: out.Running, ExitCode: out.ExitCode, Found: true}, nil
}

// ContainerRunning reports whether the container exists and runs; an
// unknown container is false with a nil error.
func (c *Client) ContainerRunning(ctx context.Context, id string) (bool, error) {
	var out struct {
		State struct{ Running bool }
	}
	found, err := c.getJSON(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &out)
	if err != nil || !found {
		return false, err
	}
	return out.State.Running, nil
}

// statusError turns a non-2xx answer into an error carrying the daemon's
// message.
func statusError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var e struct {
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(b))
	if json.Unmarshal(b, &e) == nil && e.Message != "" {
		msg = e.Message
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return fmt.Errorf("docker: %s (HTTP %d)", msg, resp.StatusCode)
}

func drainClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxErrorBody))
	_ = body.Close()
}
