package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	appagent "winterflow/internal/app/agent"
	"winterflow/internal/app/web"
	"winterflow/internal/app/web/middleware/authn"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/recoverykeys"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
)

// TestConsoleForeignServer: the local UI of a connected server answers 403 for
// any other server on every route it has, before anything reaches the agent.
func TestConsoleForeignServer(t *testing.T) {
	t.Setenv("AGENT_DATA_DIR", t.TempDir())
	t.Setenv("HUB_CERT_DIR", t.TempDir())
	const own, foreign = "11111111-1111-7111-8111-111111111111", "22222222-2222-7222-8222-222222222222"
	ctx, cancel := context.WithCancel(context.Background())
	cfg := config.NewServerConfig("connected")
	b := membus.NewBus(testLog)
	agent := newFakeAgent()
	if err := appagent.NewInProcessBridge(b, cfg, agent, testLog).Start(ctx); err != nil {
		t.Fatal(err)
	}
	deps, err := bootstrap.BootstrapConsole(ctx, b, bootstrap.ConsoleInput{
		Cfg: cfg, ServerID: own, Keys: recoverykeys.New(cfg.GetAgentDataDir()), Log: testLog,
		Vars: func() (sharedvars.Snapshot, error) { return sharedvars.Snapshot{}, nil },
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		eventually(t, func() bool { // closed before its folder goes
			_, err := deps.UserService.CountUsers(context.Background())
			return err != nil
		})
	})
	session, err := deps.Authn.IssueSession(ctx, deps.Console.UserID, "test")
	if err != nil {
		t.Fatal(err)
	}
	handler := web.NewConsoleServer(ctx, deps).Handler
	do := func(k call) *httptest.ResponseRecorder {
		var body []byte
		if k.Body != nil {
			body, _ = json.Marshal(k.Body)
		}
		req := httptest.NewRequest(k.Method, k.Path+"?"+k.Query.Encode(), bytes.NewReader(body))
		req.AddCookie(&http.Cookie{Name: authn.CookieName, Value: session})
		req.Header.Set(authn.CSRFHeader, "1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	off := func(rec *httptest.ResponseRecorder) bool {
		return rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), "managed in Winterflow cloud")
	}
	refused := 0
	for key, p := range probes {
		if p.valid == nil {
			continue
		}
		rec := do(p.valid(foreign))
		if off(rec) {
			continue
		}
		if refused++; rec.Code != http.StatusForbidden {
			t.Errorf("%s for another server = %d %s, want 403", key, rec.Code, rec.Body)
		}
	}
	if refused < 40 {
		t.Errorf("only %d routes are on", refused)
	}
	if n := agent.count(); n != 0 {
		t.Errorf("%d commands reached the agent for another server", n)
	}
	for key, p := range probes { // it is the server that was refused
		if p.valid == nil {
			continue
		}
		if rec := do(p.valid(own)); rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
			t.Errorf("%s for this server = %d %s", key, rec.Code, rec.Body)
		}
	}
}
