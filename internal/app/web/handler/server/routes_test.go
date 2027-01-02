package server

import (
	"net/http"
	"reflect"
	"slices"
	"testing"

	"winterflow/internal/app/web/api"
)

func TestRoutes(t *testing.T) {
	routes := NewHandler(&Deps{}).Routes(api.Guards{})
	// "METHOD path" -> documents 403 (server_id of another org).
	want := map[string]bool{
		"GET /api/v1/server/get-servers":        false,
		"GET /api/v1/server/get-servers-status": false,
		"GET /api/v1/server/get-public-key":     true,
		"POST /api/v1/server/delete-server":     true,
		"POST /api/v1/server/register":          false,
		"GET /api/v1/server/get-settings":       true,
		"POST /api/v1/server/update-settings":   true,

		"GET /api/v1/server/get-recovery-keys":    true,
		"POST /api/v1/server/create-recovery-key": true,
		"POST /api/v1/server/delete-recovery-key": true,
	}
	// The routes whose answer is the agent's, over SSE.
	accepted := map[string]bool{
		"POST /api/v1/server/update-settings":     true,
		"GET /api/v1/server/get-recovery-keys":    true,
		"POST /api/v1/server/create-recovery-key": true,
		"POST /api/v1/server/delete-recovery-key": true,
	}
	got := map[string]bool{}
	for _, rt := range routes {
		key := rt.Method + " " + rt.Path
		if rt.Handler == nil || rt.Auth != api.User || rt.Accepted != accepted[key] {
			t.Errorf("%s: want a User route with a handler, Accepted %v", key, accepted[key])
		}
		// No role gate: any org member may register a server.
		if len(rt.Middleware) != 0 {
			t.Errorf("%s: %d middleware, want none", key, len(rt.Middleware))
		}
		got[key] = slices.Contains(rt.Errors, http.StatusForbidden)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("routes (path -> 403) = %v\nwant %v", got, want)
	}
}
