package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"winterflow/internal/domain/model"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
)

// wantState checks the state; reason is a part of its text, "" for none.
func wantState(t *testing.T, a *Agent, state string, since time.Time, reason string) {
	t.Helper()
	got := a.CloudState()
	if got.State != state || !got.Since.Equal(since) {
		t.Errorf("state = %q since %v, want %q since %v", got.State, got.Since, state, since)
	}
	if (reason == "") != (got.Reason == "") || !strings.Contains(got.Reason, reason) {
		t.Errorf("reason = %q, want %q", got.Reason, reason)
	}
}

// The state follows the connection, and its time moves only when it does.
func TestCloudStateFollowsTheConnection(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "down")
	a, _, ctx, cancel, advance := migratingClock(t, "env-hub:50051", false)
	if got := a.CloudState().State; got != model.CloudConnecting {
		t.Errorf("before the start: %q", got)
	}
	start, n := a.now(), 0
	var ended time.Time
	a.bringUp = func(context.Context) (<-chan struct{}, func() error, error) {
		switch n++; n {
		case 1:
			wantState(t, a, model.CloudConnecting, start, "")
			return nil, nil, unavailable
		case 2:
			wantState(t, a, model.CloudConnecting, start, "")
			return nil, nil, errDenied
		case 3:
			wantState(t, a, model.CloudConnecting, start, "")
			up, done := a.now(), make(chan struct{})
			go func() {
				defer close(done)
				for deadline := time.Now().Add(15 * time.Second); a.CloudState().State != model.CloudConnected && time.Now().Before(deadline); {
					time.Sleep(time.Millisecond)
				}
				wantState(t, a, model.CloudConnected, up, "")
				advance(time.Hour)
				ended = a.now()
			}()
			return done, func() error { return nil }, nil
		}
		wantState(t, a, model.CloudConnecting, ended, "")
		if n == 5 {
			cancel()
		}
		return nil, nil, unavailable
	}
	if err := a.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("%d attempts, want 5", n)
	}
}

// A server that the cloud does not know any more asks neither a hub nor the API
// again, and says what to do.
func TestRefusedForGood(t *testing.T) {
	a, api, ctx, _ := migrating(t, "env-hub:50051", false)
	dials := 0
	a.bringUp = func(context.Context) (<-chan struct{}, func() error, error) {
		dials++
		return nil, nil, errDenied
	}
	if err := a.Run(ctx); !errors.Is(err, ErrRevoked) {
		t.Fatalf("Run = %v, want ErrRevoked", err)
	}
	asked := api.count()
	wantState(t, a, model.CloudRefused, a.now(), "restart")
	if dials != maxDenials || asked != 0 {
		t.Errorf("%d dials and %d questions to the API, want %d and 0", dials, asked, maxDenials)
	}
}

// identified is an agent with the files of a connected server, and a count of
// what it dialed.
func identified(t *testing.T) (a *Agent, api *fakeAPI, ctx context.Context, cancel context.CancelFunc, certs string, dials *int) {
	t.Helper()
	certs = t.TempDir()
	t.Setenv("HUB_CERT_DIR", certs)
	t.Setenv("AGENT_CA_CERT_PATH", "")
	if _, err := cert.EnsureHubPKI(certs, []string{"localhost"}); err != nil {
		t.Fatal(err)
	}
	if err := cert.IssueAgentCert(certs, certs, "a"); err != nil {
		t.Fatal(err)
	}
	a, api, ctx, cancel = migrating(t, "env-hub:50051", false)
	cfg := config.NewServerConfig("connected")
	a.identity = func() string { return identityProblem(cfg, "a") }
	a.hubStore.refreshedAt = time.Time{} // so that the API is asked at the start
	dials = new(int)
	a.bringUp = func(context.Context) (<-chan struct{}, func() error, error) {
		*dials++
		cancel()
		return nil, nil, errors.New("script over")
	}
	return a, api, ctx, cancel, certs, dials
}

// What the server identifies itself with is missing or can't be used: nothing
// is dialed or asked and no other identity is made. Once it is there, the
// connection is.
func TestOffWithoutIdentity(t *testing.T) {
	put := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tt := range map[string]struct {
		spoil func(t *testing.T, certs string)
		want  string
	}{
		"no certificate":      {func(t *testing.T, certs string) { _ = os.Remove(filepath.Join(certs, "agent.crt")) }, "Check that the disk with its data is mounted. If it is, connect the server to Winterflow cloud again"},
		"damaged certificate": {func(t *testing.T, certs string) { put(t, filepath.Join(certs, "agent.crt"), "secret junk") }, "certificate is damaged"},
		"unreadable certificate": {func(t *testing.T, certs string) {
			path := filepath.Join(certs, "agent.crt")
			_ = os.Remove(path)
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}, "certificate can't be read"},
		"self-signed certificate": {func(t *testing.T, certs string) {
			_ = os.Remove(filepath.Join(certs, "agent.crt"))
			_ = os.Remove(filepath.Join(certs, "agent.key"))
			if _, _, err := cert.EnsureAgentIdentity(certs, "a"); err != nil {
				t.Fatal(err)
			}
		}, "certificate is missing"},
		"no key":      {func(t *testing.T, certs string) { _ = os.Remove(filepath.Join(certs, "agent.key")) }, "key"},
		"no CA":       {func(t *testing.T, certs string) { _ = os.Remove(filepath.Join(certs, "ca.crt")) }, "ca.crt"},
		"junk for CA": {func(t *testing.T, certs string) { put(t, filepath.Join(certs, "ca.crt"), "junk") }, "ca.crt"},
		"another server's": {func(t *testing.T, certs string) {
			_ = os.Remove(filepath.Join(certs, "agent.crt"))
			if err := cert.IssueAgentCert(certs, certs, "b"); err != nil {
				t.Fatal(err)
			}
		}, "Restart the Winterflow service"},
	} {
		t.Run(name, func(t *testing.T) {
			a, api, ctx, cancel, certs, dials := identified(t)
			tt.spoil(t, certs)
			files := func() (names []string) {
				entries, _ := os.ReadDir(certs)
				for _, e := range entries {
					names = append(names, e.Name())
				}
				return names
			}
			before := files()
			start, looks := a.now(), 0
			sleep := a.sleep
			a.sleep = func(ctx context.Context, d time.Duration) bool {
				if looks++; looks == 20 {
					cancel()
				}
				return sleep(ctx, d)
			}
			if err := a.Run(ctx); err != nil {
				t.Errorf("Run = %v", err)
			}
			wantState(t, a, model.CloudOff, start, tt.want)
			reason := a.CloudState().Reason
			if strings.Contains(reason, certs) || strings.Contains(reason, "junk") || !strings.HasSuffix(reason, ".") {
				t.Errorf("reason = %q", reason)
			}
			if *dials != 0 || api.count() != 0 {
				t.Errorf("%d dials and %d questions to the API, want none", *dials, api.count())
			}
			if after := files(); strings.Join(after, " ") != strings.Join(before, " ") {
				t.Errorf("files = %v, were %v", after, before)
			}
		})
	}
}

// A disk that is mounted late is no reason to restart the service.
func TestOffUntilTheFilesAreThere(t *testing.T) {
	a, api, ctx, cancel, certs, dials := identified(t)
	path := filepath.Join(certs, "agent.crt")
	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	sleep, looks := a.sleep, 0
	a.sleep = func(ctx context.Context, d time.Duration) bool {
		switch looks++; looks {
		case 3:
			if err := os.Rename(path+".away", path); err != nil {
				t.Error(err)
			}
		case 20:
			cancel()
		}
		return sleep(ctx, d)
	}
	if err := a.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if *dials != 1 || api.count() != 1 {
		t.Errorf("%d dials and %d questions to the API, want one each", *dials, api.count())
	}
	if got := a.CloudState(); got.State != model.CloudConnecting || got.Reason != "" {
		t.Errorf("state = %+v", got)
	}
}

// A removed server and one refused by mistake need different things, and the
// text says both.
func TestRefusedReasonSaysWhatToDo(t *testing.T) {
	for _, want := range []string{"mistake, restart", "removed", "winterflow connect --reenroll", "then restart"} {
		if !strings.Contains(RefusedReason, want) {
			t.Errorf("%q is not in: %s", want, RefusedReason)
		}
	}
}

// No id was known at the start, and the certificate came later, as from a disk
// that was mounted late: nobody connected the server again.
func TestCertificateThatCameLate(t *testing.T) {
	_, _, _, _, _, _ = identified(t)
	got := identityProblem(config.NewServerConfig("connected"), "")
	if !strings.Contains(got, "not there when Winterflow started") || !strings.Contains(got, "Restart the Winterflow service") || strings.Contains(got, "again") {
		t.Errorf("reason = %q", got)
	}
}
