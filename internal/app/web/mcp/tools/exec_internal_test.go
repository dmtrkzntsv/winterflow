package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	appuc "winterflow/internal/domain/usecase/app"
	"winterflow/pkg/logger"
)

type fakePATs []model.AccessToken

func (f fakePATs) ListPATs(context.Context, string) ([]model.AccessToken, error) { return f, nil }

type fakeApps struct {
	apps []model.ConnectedApp
	err  error
}

func (f fakeApps) ListConnectedApps(context.Context, string) ([]model.ConnectedApp, error) {
	return f.apps, f.err
}

// TestStartedBy: an OAuth token names its client, a PAT its name, anything
// else (or a failed lookup) the session.
func TestStartedBy(t *testing.T) {
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "mcp-tools"})
	apps := fakeApps{apps: []model.ConnectedApp{{GrantID: "g1", ClientName: "Claude Code"}, {GrantID: "g2", ClientName: "Codex"}}}
	pats := fakePATs{{ID: "t1", Name: "laptop"}}
	for name, c := range map[string]struct {
		p    model.Principal
		apps fakeApps
		want string
	}{
		"oauth":          {model.Principal{Kind: model.TokenOAuth, TokenID: "x", GrantID: "g2"}, apps, "mcp:Codex"},
		"oauth no match": {model.Principal{Kind: model.TokenOAuth, TokenID: "x", GrantID: "g9"}, apps, "mcp:session"},
		"oauth error":    {model.Principal{Kind: model.TokenOAuth, TokenID: "x", GrantID: "g1"}, fakeApps{err: errors.New("db")}, "mcp:session"},
		"pat":            {model.Principal{Kind: model.TokenPAT, TokenID: "t1"}, apps, "mcp:laptop"},
		"pat no match":   {model.Principal{Kind: model.TokenPAT, TokenID: "t2"}, apps, "mcp:session"},
		"session":        {model.Principal{Kind: model.TokenSession, TokenID: "s1"}, apps, "mcp:session"},
	} {
		tl := &tools{Deps: Deps{Log: log, PATs: pats, ConnectedApps: c.apps}}
		ctx := webutil.WithPrincipal(httptest.NewRequest("POST", "/mcp", nil), c.p).Context()
		if got, user := tl.startedBy(ctx, "u1"); got != c.want || user != "" {
			t.Errorf("%s: started_by = %q (user %q), want %q", name, got, user, c.want)
		}
	}
	// The signed-in user's email comes with the client's name; a failed
	// lookup leaves it out.
	ctx := webutil.WithPrincipal(httptest.NewRequest("POST", "/mcp", nil), model.Principal{Kind: model.TokenPAT, TokenID: "t1"}).Context()
	tl := &tools{Deps: Deps{Log: log, PATs: pats, Credentials: fakeCredentials{email: "ana@example.com"}}}
	if by, user := tl.startedBy(ctx, "u1"); by != "mcp:laptop" || user != "ana@example.com" {
		t.Fatalf("started_by = %q, user %q", by, user)
	}
	tl.Credentials = fakeCredentials{err: errors.New("db")}
	if by, user := tl.startedBy(ctx, "u1"); by != "mcp:laptop" || user != "" {
		t.Fatalf("a failed lookup: started_by = %q, user %q", by, user)
	}
}

type fakeCredentials struct {
	email string
	err   error
}

func (f fakeCredentials) GetCredentials(context.Context, string) (model.Credentials, error) {
	return model.Credentials{Email: f.email}, f.err
}

// runningAgent answers every exec.get with a running run and no output,
// counting the reads.
type runningAgent struct {
	mu    sync.Mutex
	reads int
}

func (a *runningAgent) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	a.mu.Lock()
	a.reads++
	a.mu.Unlock()
	raw, _ := json.Marshal(command.ExecGetResponse{Run: command.Run{Status: command.RunRunning}})
	if in.OnResult != nil {
		in.OnResult(port.CommandResult{Success: true, Payload: raw})
	}
	return "req", nil
}

func (a *runningAgent) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reads
}

type allFeatures struct{}

func (allFeatures) ServerHasFeature(context.Context, string, string) (bool, error) { return true, nil }

// TestFollowStopsWhenContextEnds: the caller's context ending ends the
// follow loop at once, long before its deadline, and no read follows.
func TestFollowStopsWhenContextEnds(t *testing.T) {
	prev := execPollInterval
	execPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { execPollInterval = prev })
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "mcp-tools"})
	agent := &runningAgent{}
	tl := &tools{Deps: Deps{Log: log, Apps: appuc.NewUseCase(&appuc.Deps{
		CommandDispatcher: agent, Features: allFeatures{}, Log: log,
	})}}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	f, err := tl.follow(ctx, "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: "run-00000001"},
		time.Now().Add(time.Minute))
	if err != nil || !f.read || time.Since(start) > 2*time.Second {
		t.Fatalf("follow = %+v, %v after %s", f, err, time.Since(start))
	}
	n := agent.count()
	time.Sleep(200 * time.Millisecond)
	if n < 2 || agent.count() != n {
		t.Fatalf("reads: %d, then %d after the context ended", n, agent.count())
	}
}

// TestFollowReadsNothingPastDeadline: a deadline already passed sends no
// read (no feature lookup on an expired context).
func TestFollowReadsNothingPastDeadline(t *testing.T) {
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "mcp-tools"})
	agent := &runningAgent{}
	tl := &tools{Deps: Deps{Log: log, Apps: appuc.NewUseCase(&appuc.Deps{
		CommandDispatcher: agent, Features: allFeatures{}, Log: log,
	})}}
	f, err := tl.follow(context.Background(), "srv-1", command.ExecGetRequest{AppID: "app-1", RunID: "run-00000001"},
		time.Now().Add(-time.Second))
	if err != nil || f.tried || f.read || agent.count() != 0 {
		t.Fatalf("follow = %+v, %v, %d reads", f, err, agent.count())
	}
}
