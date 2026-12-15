package dockerapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotUnixSocket is returned when the docker CLI talks to a daemon that is
// not on a local unix socket (tcp://, ssh://, npipe://...).
var ErrNotUnixSocket = errors.New("docker endpoint is not a unix socket")

// ResolveEndpoint returns the socket path the docker CLI would use:
// DOCKER_HOST if set, else the current context's host. run executes the
// docker CLI with the given arguments (without "docker" itself) and returns
// its stdout; it is called once, with
// `context inspect --format {{.Endpoints.docker.Host}}`, which honours
// DOCKER_CONTEXT and the CLI's configured current context. The fork is
// bounded by 30 s.
func ResolveEndpoint(getenv func(string) string, run func(ctx context.Context, args ...string) (string, error)) (string, error) {
	host := strings.TrimSpace(getenv("DOCKER_HOST"))
	if host == "" {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		out, err := run(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		if err != nil {
			return "", fmt.Errorf("docker context inspect: %w", err)
		}
		host = strings.TrimSpace(out)
		if host == "" {
			return "", errors.New("docker context inspect: empty endpoint")
		}
	}
	path, ok := strings.CutPrefix(host, "unix://")
	if !ok || path == "" {
		return "", fmt.Errorf("%w: %s", ErrNotUnixSocket, host)
	}
	return path, nil
}

// callTimeout bounds every daemon call except the exec output stream.
const callTimeout = 30 * time.Second
