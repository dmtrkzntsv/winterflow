package agentleave

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"winterflow/internal/app/web/api"
	"winterflow/internal/domain/usecase/agentauth"
	"winterflow/pkg/agentsig"
	"winterflow/pkg/logger"
)

type fakeLeaver struct {
	err error
	got []any
}

func (f *fakeLeaver) Disconnect(_ context.Context, serverID string, ts int64, nonce, sig string) error {
	f.got = []any{serverID, ts, nonce, sig}
	return f.err
}

func TestDisconnect(t *testing.T) {
	const good = `{"server_id":"srv-1","timestamp":1700000000,"nonce":"n1"}`
	long := strings.Repeat("x", maxField+1)
	for name, tc := range map[string]struct {
		body, sig string
		err       error
		want      int
	}{
		"good":          {body: good, sig: "c2ln", want: http.StatusOK},
		"malformed":     {body: "{", sig: "c2ln", want: http.StatusBadRequest},
		"no server":     {body: `{"timestamp":1,"nonce":"n"}`, sig: "c2ln", want: http.StatusBadRequest},
		"no nonce":      {body: `{"server_id":"s","timestamp":1}`, sig: "c2ln", want: http.StatusBadRequest},
		"long server":   {body: `{"server_id":"` + long + `","timestamp":1,"nonce":"n"}`, sig: "c2ln", want: http.StatusBadRequest},
		"long body":     {body: `{"server_id":"` + strings.Repeat("x", maxBody) + `"}`, sig: "c2ln", want: http.StatusBadRequest},
		"no signature":  {body: good, want: http.StatusUnauthorized},
		"bad signature": {body: good, sig: "c2ln", err: agentauth.ErrUnauthorized, want: http.StatusUnauthorized},
		"stale":         {body: good, sig: "c2ln", err: agentauth.ErrStaleRequest, want: http.StatusBadRequest},
		"db down":       {body: good, sig: "c2ln", err: errors.New("boom"), want: http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			uc := &fakeLeaver{err: tc.err}
			h := NewHandler(&Deps{Logger: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "fatal"}), Leaver: uc})
			r := httptest.NewRequest(http.MethodPost, DisconnectPath, strings.NewReader(tc.body))
			if tc.sig != "" {
				r.Header.Set(agentsig.Header, tc.sig)
			}
			w := httptest.NewRecorder()
			h.Disconnect(w, r)
			if w.Code != tc.want || strings.Contains(w.Body.String(), "boom") {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body)
			}
			if name == "good" && (uc.got[0] != "srv-1" || uc.got[1] != int64(1700000000) || uc.got[2] != "n1" || uc.got[3] != "c2ln") {
				t.Fatalf("usecase got %v", uc.got)
			}
		})
	}
}

func TestRouteIsPublicAndThrottled(t *testing.T) {
	limit := func(next http.Handler) http.Handler { return next }
	routes := NewHandler(&Deps{}).Routes(api.Guards{EnrollLimit: limit})
	if len(routes) != 1 || routes[0].Auth != api.Public || routes[0].Tag != "enroll" || len(routes[0].Middleware) != 1 || routes[0].Middleware[0] == nil {
		t.Fatalf("routes = %+v", routes)
	}
}
