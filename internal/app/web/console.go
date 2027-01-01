package web

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"winterflow/internal/app/web/api"
	"winterflow/internal/app/web/middleware/authn"
	logmw "winterflow/internal/app/web/middleware/logger"
	"winterflow/internal/app/web/middleware/realip"
	"winterflow/internal/app/web/util"
	"winterflow/internal/infra/bootstrap"
)

// inCloud answers every route the local UI of a connected server lacks.
const inCloud = "This is managed in Winterflow cloud."

// The routes of a connected server's local API. Whatever is not named here is
// off. A new route of a group in consoleTags is on by itself, so the golden file
// of TestConsoleRoutes is where somebody has to decide whether the agent owns
// what it changes.
var (
	// consoleTags are the groups the agent owns as a whole.
	consoleTags = map[string]bool{
		"apps":     true,
		"backups":  true,
		"domains":  true,
		"storages": true,
		"metrics":  true, // the processes too
		"system":   true, // the health probe and the event stream
	}
	// consoleRoutes are single routes of groups that are the cloud's in part.
	consoleRoutes = map[string]bool{
		"GET /api/v1/auth/state":   true,
		"POST /api/v1/auth/logout": true,

		"GET /api/v1/network/list":     true,
		"POST /api/v1/network/create":  true,
		"POST /api/v1/network/delete":  true,
		"GET /api/v1/registry/list":    true,
		"POST /api/v1/registry/create": true,
		"POST /api/v1/registry/delete": true,
		"GET /api/v1/volume/list":      true,
		"POST /api/v1/volume/create":   true,
		"POST /api/v1/volume/delete":   true,

		"GET /api/v1/server/get-servers":          true,
		"GET /api/v1/server/get-servers-status":   true,
		"GET /api/v1/server/get-public-key":       true,
		"GET /api/v1/server/get-settings":         true,
		"POST /api/v1/server/update-settings":     true,
		"GET /api/v1/server/get-recovery-keys":    true,
		"POST /api/v1/server/create-recovery-key": true,
		"POST /api/v1/server/delete-recovery-key": true,

		// Shared variables are for reading, from the agent's snapshot.
		"GET /api/v1/org/list-shared-variables":    true,
		"GET /api/v1/server/list-shared-variables": true,
	}
)

func onConsole(rt api.Route) bool {
	return consoleTags[rt.Tag] || consoleRoutes[rt.Method+" "+rt.Path]
}

const (
	consoleHeaderTimeout = 10 * time.Second
	consoleIdleTimeout   = 2 * time.Minute
)

// NewConsoleServer is the local UI and API of a server connected to Winterflow
// cloud (bootstrap.BootstrapConsole). It differs from NewServer in what it
// leaves out: every route not allowed above, every credential but the session
// cookie, and any access from another origin, whatever CORS_ALLOW_ORIGINS says.
// The caller listens, since a taken port must not end the agent.
func NewConsoleServer(ctx context.Context, d *bootstrap.Deps) *http.Server {
	s := Server{Logger: d.Log, Cfg: d.Cfg, Deps: d, Router: chi.NewRouter()}
	s.Router.Use(logmw.WithLogger(s.Logger))
	s.Router.Use(middleware.RequestID)
	s.Router.Use(realip.Middleware)
	s.Router.Use(middleware.Recoverer)
	s.Router.Use(cookieOnly)

	var on, off []api.Route
	allowed := map[string]bool{} // paths
	for _, rt := range routeTable(d, newGuards()) {
		if onConsole(rt) {
			on = append(on, rt)
			allowed[rt.Path] = true
		} else {
			off = append(off, rt)
		}
	}
	api.Register(s.Router, on, authn.Middleware(d.Authn, authn.Options{}))
	for _, rt := range off {
		if allowed[rt.Path] {
			s.Router.MethodFunc(rt.Method, rt.Path, refuseCloudRoute)
		} else {
			s.Router.HandleFunc(rt.Path, refuseCloudRoute)
		}
	}
	s.serveUI()

	return &http.Server{
		Handler:           s.Router,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: consoleHeaderTimeout,
		IdleTimeout:       consoleIdleTimeout,
		// Every browser that doesn't trust the certificate yet would
		// otherwise leave a line in the log.
		ErrorLog: slog.NewLogLogger(d.Log.Logger.Handler(), slog.LevelDebug),
	}
}

func refuseCloudRoute(w http.ResponseWriter, _ *http.Request) {
	util.ErrorStatus(w, http.StatusNotFound, inCloud)
}

// cookieOnly drops the Authorization header, so that nothing behind it can
// take a token from there.
func cookieOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("Authorization")
		next.ServeHTTP(w, r)
	})
}
