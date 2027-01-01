package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/model"
	uc "winterflow/internal/domain/usecase/cloudflare"
	"winterflow/pkg/logger"
)

type orgs struct{}

func (orgs) PrimaryOrganizationID(context.Context, string) (string, error) { return "org-1", nil }

// servers: the user is a member of the server's organization (owns), which is
// (in) or is not the one the call acts for.
type servers struct {
	owns, in bool
	err      error
}

func (s servers) UserOwnsServer(context.Context, string, string) (bool, error) { return s.owns, nil }
func (s servers) ServerInOrg(context.Context, string, string) (bool, error)    { return s.in, s.err }

// broken fails every connect with an error that is not for the user; any
// other call panics (nil).
type broken struct{ Publishing }

func (broken) Connect(context.Context, string, string, string) (uc.ConnectResult, error) {
	return uc.ConnectResult{}, errors.New("database is gone")
}

var testLog = logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "cloudflare-test"})

func serve(h http.HandlerFunc, method, target, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, webutil.WithPrincipal(httptest.NewRequest(method, target, strings.NewReader(body)),
		model.Principal{UserID: "u1", Kind: model.TokenSession}))
	return w
}

// A server is refused unless it is the organization's the call acts for;
// the usecase is never reached.
func TestServerRoutesFailClosed(t *testing.T) {
	for name, access := range map[string]Servers{
		"unwired":                       nil,
		"another organization's":        servers{},
		"the user's other organization": servers{owns: true},
		"lookup failed":                 servers{owns: true, in: true, err: errors.New("db down")},
	} {
		h := NewHandler(&Deps{Logger: testLog, Users: orgs{}, Servers: access, Cloudflare: broken{}})
		const body = `{"server_id":"s1","app_id":"a1","hostname":"blog.example.com","records":[]}`
		for route, w := range map[string]*httptest.ResponseRecorder{
			"check-hostname":   serve(h.CheckHostname, http.MethodGet, "/?server_id=s1&hostname=blog.example.com", ""),
			"get-publications": serve(h.GetPublications, http.MethodGet, "/?server_id=s1", ""),
			"replace-records":  serve(h.ReplaceRecords, http.MethodPost, "/", body),
			"publish-hostname": serve(h.PublishHostname, http.MethodPost, "/", body),
			"retry":            serve(h.Retry, http.MethodPost, "/", body),
		} {
			if w.Code != http.StatusForbidden {
				t.Errorf("%s: %s = %d %s, want 403", name, route, w.Code, w.Body)
			}
		}
	}
}

func TestMissingFields(t *testing.T) {
	h := NewHandler(&Deps{Logger: testLog, Users: orgs{}, Servers: servers{owns: true, in: true}, Cloudflare: broken{}})
	for what, w := range map[string]*httptest.ResponseRecorder{
		"token is required":     serve(h.Connect, http.MethodPost, "/", `{}`),
		"server_id is required": serve(h.Retry, http.MethodPost, "/", `{}`),
		"hostname is required":  serve(h.ReleaseHostname, http.MethodPost, "/", `{}`),
		"app_id is required":    serve(h.PublishHostname, http.MethodPost, "/", `{"server_id":"s1","hostname":"blog.example.com"}`),
	} {
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), what) {
			t.Errorf("%d %s, want %q", w.Code, w.Body, what)
		}
	}
}

func TestConnectNeverEchoesTheToken(t *testing.T) {
	h := NewHandler(&Deps{Logger: testLog, Users: orgs{}, Cloudflare: broken{}})
	for _, body := range []string{`{"token":"made-up-token"}`, `{"token":"made-up-token"`, `{"token":["made-up-token"]}`} {
		w := serve(h.Connect, http.MethodPost, "/", body)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "made-up") || strings.Contains(w.Body.String(), "database") {
			t.Errorf("connect %s = %d %s", body, w.Code, w.Body)
		}
	}
}
