package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/status"
	"winterflow/pkg/logger"
)

const execRunID = "0d6f3c2e-1b7a-4c8e-9f00-123456789abc"

type allFeatures struct{}

func (allFeatures) ServerHasFeature(context.Context, string, string) (bool, error) { return true, nil }

type fakeCreds map[string]string

func (f fakeCreds) GetCredentials(_ context.Context, userID string) (model.Credentials, error) {
	if e, ok := f[userID]; ok {
		return model.Credentials{Email: e}, nil
	}
	return model.Credentials{}, model.ErrorUserNotFound
}

func newExecHandler(t *testing.T, creds CredentialReader) (*Handler, *fakeDispatcher) {
	t.Helper()
	fd := &fakeDispatcher{}
	h := NewHandler(&Deps{
		Logger:            logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}),
		CommandDispatcher: fd,
		AppRepository:     &fakeAppRepo{},
		StatusCache:       status.NewCache(time.Minute),
		Servers:           &fakeServerAccess{owned: map[string]bool{"s1": true}},
		Features:          allFeatures{},
		Users:             creds,
	})
	return h, fd
}

func jsonPost(path string, body any) *http.Request {
	raw, _ := json.Marshal(body)
	return authed(httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw))))
}

// Every app command route refuses another org's server before dispatching.
func TestExecRoutesForeignServer(t *testing.T) {
	h, fd := newExecHandler(t, nil)
	for name, run := range map[string]func() *httptest.ResponseRecorder{
		"run": func() *httptest.ResponseRecorder {
			return do(h.RunCommand, jsonPost("/api/v1/app/exec/run", map[string]any{"server_id": "s2", "app_id": "a1", "run_id": execRunID, "command": "migrate"}))
		},
		"get-run": func() *httptest.ResponseRecorder {
			return do(h.GetRun, jsonPost("/api/v1/app/exec/get-run", map[string]any{"server_id": "s2", "app_id": "a1", "run_id": execRunID}))
		},
		"stop-run": func() *httptest.ResponseRecorder {
			return do(h.StopRun, jsonPost("/api/v1/app/exec/stop-run", map[string]any{"server_id": "s2", "app_id": "a1", "run_id": execRunID}))
		},
		"get-runs": func() *httptest.ResponseRecorder {
			return do(h.GetRuns, authed(httptest.NewRequest(http.MethodGet, "/api/v1/app/exec/get-runs?server_id=s2&app_id=a1", nil)))
		},
	} {
		if w := run(); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", name, w.Code, w.Body)
		}
	}
	if fd.last.Type != "" {
		t.Fatalf("dispatched %s for a foreign server", fd.last.Type)
	}
}

// started_by is the caller's email (or id), never the body's.
func TestRunCommandSetsStartedBy(t *testing.T) {
	body := map[string]any{"server_id": "s1", "app_id": "a1", "run_id": execRunID, "command": "migrate", "started_by": "mcp:forged"}
	h, fd := newExecHandler(t, fakeCreds{"u1": "owner@example.test"})
	if w := do(h.RunCommand, jsonPost("/api/v1/app/exec/run", body)); w.Code != http.StatusAccepted {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}
	if got := fd.last.Payload.(command.ExecRequest).StartedBy; got != "ui:owner@example.test" {
		t.Fatalf("started_by = %q", got)
	}
	h, fd = newExecHandler(t, fakeCreds{})
	if w := do(h.RunCommand, jsonPost("/api/v1/app/exec/run", body)); w.Code != http.StatusAccepted {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}
	if got := fd.last.Payload.(command.ExecRequest).StartedBy; got != "ui:u1" {
		t.Fatalf("started_by without an email = %q", got)
	}
}

// An agent without the exec feature is a 400 naming the fix.
func TestExecRoutesOldAgent(t *testing.T) {
	fd := &fakeDispatcher{}
	h := NewHandler(&Deps{
		Logger:            logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}),
		CommandDispatcher: fd, AppRepository: &fakeAppRepo{},
		Servers: &fakeServerAccess{owned: map[string]bool{"s1": true}},
	})
	w := do(h.GetRuns, authed(httptest.NewRequest(http.MethodGet, "/api/v1/app/exec/get-runs?server_id=s1&app_id=a1", nil)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "update the server's agent") {
		t.Fatalf("get-runs on an old agent: %d %s", w.Code, w.Body)
	}
	w = do(h.RunCommand, jsonPost("/api/v1/app/exec/run", map[string]any{"server_id": "s1", "app_id": "a1", "run_id": execRunID, "command": "migrate"}))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "update the server's agent") {
		t.Fatalf("run on an old agent: %d %s", w.Code, w.Body)
	}
	if fd.last.Type != "" {
		t.Fatalf("dispatched %s to an old agent", fd.last.Type)
	}
}

// errDispatcher fails every dispatch with err.
type errDispatcher struct{ err error }

func (d errDispatcher) Dispatch(context.Context, port.DispatchInput) (string, error) {
	return "", d.err
}

// A start whose dispatch failed without a rejection may have reached the
// agent (a bus write that timed out after it went through): a 503, which a
// client reads as "may have started", never a 400, which it reads as a
// refusal. A rejection stays a 400 with its message. Other routes keep 400.
func TestRunCommandDispatchFailure(t *testing.T) {
	newH := func(err error) *Handler {
		return NewHandler(&Deps{
			Logger:            logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}),
			CommandDispatcher: errDispatcher{err}, AppRepository: &fakeAppRepo{},
			StatusCache: status.NewCache(time.Minute),
			Servers:     &fakeServerAccess{owned: map[string]bool{"s1": true}},
			Features:    allFeatures{},
		})
	}
	run := map[string]any{"server_id": "s1", "app_id": "a1", "run_id": execRunID, "command": "migrate"}
	stop := map[string]any{"server_id": "s1", "app_id": "a1", "run_id": execRunID}

	h := newH(errors.New("redis: i/o timeout"))
	w := do(h.RunCommand, jsonPost("/api/v1/app/exec/run", run))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "failed to run command") {
		t.Fatalf("run, dispatch failed: %d %s", w.Code, w.Body)
	}
	if w := do(h.StopRun, jsonPost("/api/v1/app/exec/stop-run", stop)); w.Code != http.StatusBadRequest {
		t.Fatalf("stop-run, dispatch failed: %d %s", w.Code, w.Body)
	}

	h = newH(model.Rejected("the server has no hub"))
	w = do(h.RunCommand, jsonPost("/api/v1/app/exec/run", run))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "the server has no hub") {
		t.Fatalf("run, rejected: %d %s", w.Code, w.Body)
	}
}
