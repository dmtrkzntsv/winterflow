package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	webutil "winterflow/internal/app/web/util"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/status"
	"winterflow/pkg/logger"
)

// fakeDispatcher records DispatchInput and returns a canned request id.
type fakeDispatcher struct {
	last port.DispatchInput
}

func (f *fakeDispatcher) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	f.last = in
	return "req-123", nil
}

type fakeAppRepo struct {
	apps []model.App
}

func (f *fakeAppRepo) GetApps(context.Context, string) ([]model.App, error) { return f.apps, nil }
func (f *fakeAppRepo) AppServer(context.Context, string) (string, error)    { return "", nil }
func (f *fakeAppRepo) GetApp(context.Context, string) (model.App, error) {
	return model.App{}, model.ErrAppNotFound
}
func (f *fakeAppRepo) SaveApp(context.Context, model.App) error                      { return nil }
func (f *fakeAppRepo) DeleteApp(context.Context, string, string) error               { return nil }
func (f *fakeAppRepo) RenameApp(context.Context, string, string, string) error       { return nil }
func (f *fakeAppRepo) SyncApps(context.Context, string, []model.App, []string) error { return nil }

// fakeServerAccess owns exactly the servers in `owned` for any user.
type fakeServerAccess struct {
	owned  map[string]bool
	checks int // UserOwnsServer calls
}

func (f *fakeServerAccess) UserOwnsServer(_ context.Context, _, serverID string) (bool, error) {
	f.checks++
	return f.owned[serverID], nil
}

func newHandler(t *testing.T) (*Handler, *fakeDispatcher, *status.Cache) {
	t.Helper()
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	fd := &fakeDispatcher{}
	cache := status.NewCache(time.Minute)
	h := NewHandler(&Deps{
		Logger:            log,
		CommandDispatcher: fd,
		AppRepository:     &fakeAppRepo{apps: []model.App{{ID: "a1", Name: "grafana"}}},
		StatusCache:       cache,
		Servers:           &fakeServerAccess{owned: map[string]bool{"s1": true}},
	})
	return h, fd, cache
}

// authed attaches an authenticated user to the request, mirroring what the
// auth middleware does in production.
func authed(r *http.Request) *http.Request {
	return webutil.WithPrincipal(r, model.Principal{UserID: "u1", Kind: model.TokenSession})
}

func do(h http.HandlerFunc, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func decodeRequestID(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Data struct {
			RequestID string `json:"request_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", w.Body.String(), err)
	}
	return body.Data.RequestID
}

func TestAgentBoundHandlersReturn202WithRequestID(t *testing.T) {
	cases := []struct {
		name    string
		handler func(*Handler) http.HandlerFunc
		request *http.Request
	}{
		{
			"control",
			func(h *Handler) http.HandlerFunc { return h.ControlApp },
			httptest.NewRequest("POST", "/api/v1/app/control-app",
				strings.NewReader(`{"server_id":"s1","app_id":"a1","action":"start"}`)),
		},
		{
			"delete",
			func(h *Handler) http.HandlerFunc { return h.DeleteApp },
			httptest.NewRequest("POST", "/api/v1/app/delete-app",
				strings.NewReader(`{"server_id":"s1","app_id":"a1"}`)),
		},
		{
			"rename",
			func(h *Handler) http.HandlerFunc { return h.RenameApp },
			httptest.NewRequest("POST", "/api/v1/app/rename-app",
				strings.NewReader(`{"server_id":"s1","app_id":"a1","name":"n"}`)),
		},
		{
			"get-app",
			func(h *Handler) http.HandlerFunc { return h.GetApp },
			httptest.NewRequest("GET", "/api/v1/app/get-app?server_id=s1&app_id=a1&revision=2", nil),
		},
		{
			"get-logs",
			func(h *Handler) http.HandlerFunc { return h.GetLogs },
			httptest.NewRequest("GET", "/api/v1/app/get-logs?server_id=s1&app_id=a1&tail=50&since=10", nil),
		},
		{
			"refresh",
			func(h *Handler) http.HandlerFunc { return h.RefreshApps },
			httptest.NewRequest("POST", "/api/v1/app/refresh-apps?server_id=s1", nil),
		},
		{
			"get-revisions",
			func(h *Handler) http.HandlerFunc { return h.GetRevisions },
			httptest.NewRequest("GET", "/api/v1/app/get-revisions?server_id=s1&app_id=a1", nil),
		},
		{
			"image-tags",
			func(h *Handler) http.HandlerFunc { return h.GetImageTags },
			httptest.NewRequest("GET", "/api/v1/image/get-tags?server_id=s1&image=nginx", nil),
		},
		{
			"rollback",
			func(h *Handler) http.HandlerFunc { return h.RollbackApp },
			httptest.NewRequest("POST", "/api/v1/app/rollback-app",
				strings.NewReader(`{"server_id":"s1","app_id":"a1","hash":"abc123"}`)),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, fd, _ := newHandler(t)
			w := do(tc.handler(h), authed(tc.request))
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
			}
			if id := decodeRequestID(t, w); id != "req-123" {
				t.Fatalf("request_id = %q", id)
			}
			if fd.last.UserID != "u1" || fd.last.AgentID != "s1" {
				t.Fatalf("dispatched as %+v", fd.last)
			}
		})
	}
}

func TestDeleteAppPassesDeleteVolumes(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want command.DeleteAppRequest
	}{
		{"set", `{"server_id":"s1","app_id":"a1","delete_volumes":true}`, command.DeleteAppRequest{AppID: "a1", DeleteVolumes: true}},
		{"omitted", `{"server_id":"s1","app_id":"a1"}`, command.DeleteAppRequest{AppID: "a1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, fd, _ := newHandler(t)
			r := authed(httptest.NewRequest("POST", "/x", strings.NewReader(tc.body)))
			if w := do(h.DeleteApp, r); w.Code != http.StatusAccepted {
				t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
			}
			if got, ok := fd.last.Payload.(command.DeleteAppRequest); !ok || got != tc.want {
				t.Fatalf("payload = %#v, want %#v", fd.last.Payload, tc.want)
			}
		})
	}
}

// Every route that names an app must refuse a path-like id with 400 before
// dispatching (the agent re-checks, but a command that can only be refused
// should never leave the API).
func TestAppRoutesRejectPathLikeIDs(t *testing.T) {
	routes := []struct {
		name string
		fn   func(*Handler) http.HandlerFunc
		req  func(id string) *http.Request
	}{
		{"delete", func(h *Handler) http.HandlerFunc { return h.DeleteApp }, func(id string) *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"s1","app_id":`+strconv.Quote(id)+`,"delete_volumes":true}`))
		}},
		{"control", func(h *Handler) http.HandlerFunc { return h.ControlApp }, func(id string) *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"s1","app_id":`+strconv.Quote(id)+`,"action":"start"}`))
		}},
		{"rename", func(h *Handler) http.HandlerFunc { return h.RenameApp }, func(id string) *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"s1","app_id":`+strconv.Quote(id)+`,"name":"n"}`))
		}},
		{"rollback", func(h *Handler) http.HandlerFunc { return h.RollbackApp }, func(id string) *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"s1","app_id":`+strconv.Quote(id)+`,"hash":"abc"}`))
		}},
		{"get-app", func(h *Handler) http.HandlerFunc { return h.GetApp }, func(id string) *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=s1&app_id="+url.QueryEscape(id), nil)
		}},
		{"get-revisions", func(h *Handler) http.HandlerFunc { return h.GetRevisions }, func(id string) *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=s1&app_id="+url.QueryEscape(id), nil)
		}},
		{"get-logs", func(h *Handler) http.HandlerFunc { return h.GetLogs }, func(id string) *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=s1&app_id="+url.QueryEscape(id), nil)
		}},
		{"save-app", func(h *Handler) http.HandlerFunc { return h.SaveApp }, func(id string) *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"s1","app":{"id":`+strconv.Quote(id)+`,"name":"demo"},"config":{"name":"demo"}}`))
		}},
	}
	for _, rt := range routes {
		for _, id := range []string{".", "..", "/", "a/..", "../..", "x/../..", "a/b"} {
			h, fd, _ := newHandler(t)
			if w := do(rt.fn(h), authed(rt.req(id))); w.Code != http.StatusBadRequest {
				t.Errorf("%s app_id %q: status = %d, want 400", rt.name, id, w.Code)
			}
			if fd.last.Payload != nil {
				t.Errorf("%s app_id %q must not be dispatched", rt.name, id)
			}
		}
	}
}

func TestSaveAppAccepts(t *testing.T) {
	h, fd, _ := newHandler(t)
	body := `{"server_id":"s1","app":{"name":"demo"},"config":{"name":"demo"},"files":[{"name":"compose.yml","content":"x","encrypted":false}],"variables":[]}`
	r := authed(httptest.NewRequest("POST", "/api/v1/app/save-app", strings.NewReader(body)))
	w := do(h.SaveApp, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	if fd.last.AgentID != "s1" {
		t.Fatalf("dispatched to %q", fd.last.AgentID)
	}
}

// TestHandlersRejectForeignServer fixates the ownership check: a server_id
// outside the caller's organizations must be refused with 403 on EVERY
// server-addressed route, and nothing may be dispatched to the agent.
func TestHandlersRejectForeignServer(t *testing.T) {
	cases := []struct {
		name    string
		handler func(*Handler) http.HandlerFunc
		request func() *http.Request
	}{
		{"save", func(h *Handler) http.HandlerFunc { return h.SaveApp }, func() *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"other","app":{"name":"d"},"config":{}}`))
		}},
		{"control", func(h *Handler) http.HandlerFunc { return h.ControlApp }, func() *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"other","app_id":"a1","action":"start"}`))
		}},
		{"delete", func(h *Handler) http.HandlerFunc { return h.DeleteApp }, func() *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"other","app_id":"a1"}`))
		}},
		{"rename", func(h *Handler) http.HandlerFunc { return h.RenameApp }, func() *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"other","app_id":"a1","name":"n"}`))
		}},
		{"rollback", func(h *Handler) http.HandlerFunc { return h.RollbackApp }, func() *http.Request {
			return httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"other","app_id":"a1","hash":"abc"}`))
		}},
		{"get-app", func(h *Handler) http.HandlerFunc { return h.GetApp }, func() *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=other&app_id=a1", nil)
		}},
		{"get-logs", func(h *Handler) http.HandlerFunc { return h.GetLogs }, func() *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=other&app_id=a1", nil)
		}},
		{"get-revisions", func(h *Handler) http.HandlerFunc { return h.GetRevisions }, func() *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=other&app_id=a1", nil)
		}},
		{"image-tags", func(h *Handler) http.HandlerFunc { return h.GetImageTags }, func() *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=other&image=nginx", nil)
		}},
		{"refresh", func(h *Handler) http.HandlerFunc { return h.RefreshApps }, func() *http.Request {
			return httptest.NewRequest("POST", "/x?server_id=other", nil)
		}},
		{"get-apps", func(h *Handler) http.HandlerFunc { return h.GetApps }, func() *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=other", nil)
		}},
		{"get-apps-status", func(h *Handler) http.HandlerFunc { return h.GetAppsStatus }, func() *http.Request {
			return httptest.NewRequest("GET", "/x?server_id=other", nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, fd, _ := newHandler(t)
			if w := do(tc.handler(h), authed(tc.request())); w.Code != http.StatusForbidden {
				t.Fatalf("foreign server must be 403, got %d body %s", w.Code, w.Body.String())
			}
			if fd.last.AgentID != "" {
				t.Fatalf("command must not be dispatched, got %+v", fd.last)
			}
		})
	}
}

// TestHandlersFailClosedWithoutServerAccess: a handler wired without the
// ownership checker must deny, not allow.
func TestHandlersFailClosedWithoutServerAccess(t *testing.T) {
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	h := NewHandler(&Deps{
		Logger:            log,
		CommandDispatcher: &fakeDispatcher{},
		AppRepository:     &fakeAppRepo{},
		StatusCache:       status.NewCache(time.Minute),
	})
	r := authed(httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"s1","app_id":"a1","action":"start"}`)))
	if w := do(h.ControlApp, r); w.Code != http.StatusForbidden {
		t.Fatalf("nil ServerAccess must fail closed with 403, got %d", w.Code)
	}
}

func TestHandlersRejectUnauthenticated(t *testing.T) {
	h, _, _ := newHandler(t)
	r := httptest.NewRequest("POST", "/api/v1/app/control-app",
		strings.NewReader(`{"server_id":"s1","app_id":"a1","action":"start"}`))
	if w := do(h.ControlApp, r); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated must be 401, got %d", w.Code)
	}
}

func TestHandlersRejectInvalidInput(t *testing.T) {
	h, _, _ := newHandler(t)

	// Malformed body.
	r := authed(httptest.NewRequest("POST", "/x", strings.NewReader(`{`)))
	if w := do(h.ControlApp, r); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed body: status %d", w.Code)
	}
	// Missing fields.
	r = authed(httptest.NewRequest("POST", "/x", strings.NewReader(`{"server_id":"s1"}`)))
	if w := do(h.DeleteApp, r); w.Code != http.StatusBadRequest {
		t.Fatalf("missing app_id: status %d", w.Code)
	}
	// Rollback without a hash.
	r = authed(httptest.NewRequest("POST", "/x",
		strings.NewReader(`{"server_id":"s1","app_id":"a1"}`)))
	if w := do(h.RollbackApp, r); w.Code != http.StatusBadRequest {
		t.Fatalf("missing hash: status %d", w.Code)
	}
	// Invalid control action.
	r = authed(httptest.NewRequest("POST", "/x",
		strings.NewReader(`{"server_id":"s1","app_id":"a1","action":"explode"}`)))
	if w := do(h.ControlApp, r); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid action: status %d", w.Code)
	}
}

func TestGetAppsReturnsRepoList(t *testing.T) {
	h, _, _ := newHandler(t)
	r := authed(httptest.NewRequest("GET", "/api/v1/app/get-apps?server_id=s1", nil))
	w := do(h.GetApps, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var body struct {
		Data struct {
			Apps []model.App `json:"apps"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data.Apps) != 1 || body.Data.Apps[0].Name != "grafana" {
		t.Fatalf("apps = %+v", body.Data.Apps)
	}
}

func TestGetAppsStatusReadsCache(t *testing.T) {
	h, _, cache := newHandler(t)
	cache.SetAppStatus("s1", nil, nil, time.Now())

	r := authed(httptest.NewRequest("GET", "/api/v1/app/get-apps-status?server_id=s1", nil))
	w := do(h.GetAppsStatus, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
}

func TestGetAppsValidationMiddlewareRequiresServerID(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mw := GetAppsValidationMiddleware(next)

	w := httptest.NewRecorder()
	mw.ServeHTTP(w, httptest.NewRequest("GET", "/x", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing server_id: status %d", w.Code)
	}

	w = httptest.NewRecorder()
	mw.ServeHTTP(w, httptest.NewRequest("GET", "/x?server_id=s1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("valid request blocked: status %d", w.Code)
	}
}
