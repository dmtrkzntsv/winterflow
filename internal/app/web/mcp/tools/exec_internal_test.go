package tools

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/model"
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
		if got := tl.startedBy(ctx, "u1"); got != c.want {
			t.Errorf("%s: started_by = %q, want %q", name, got, c.want)
		}
	}
}
