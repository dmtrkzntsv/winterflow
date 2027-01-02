package web

import (
	"context"
	"log/slog"
	"net"
	"net/http"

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

// consoleRoutes are the routes of a connected server's local API. Every other one
// is off, so a new route is too until somebody decides that the agent owns what
// it changes.
var consoleRoutes = map[string]bool{
	// The rules are for reading. The notification channels are not here at all.
	"POST /api/v1/alerts/archive-events": true,
	"GET /api/v1/alerts/get-active":      true,
	"GET /api/v1/alerts/get-events":      true,
	"GET /api/v1/alerts/get-overrides":   true,
	"GET /api/v1/alerts/get-rules":       true,
	"POST /api/v1/alerts/restore-events": true,

	"POST /api/v1/app/control-app":          true,
	"POST /api/v1/app/delete-app":           true,
	"POST /api/v1/app/delete-restore-point": true,
	"GET /api/v1/app/exec/get-history":      true,
	"POST /api/v1/app/exec/get-run":         true,
	"GET /api/v1/app/exec/get-runs":         true,
	"POST /api/v1/app/exec/run":             true,
	"POST /api/v1/app/exec/stop-run":        true,
	"GET /api/v1/app/get-app":               true,
	"GET /api/v1/app/get-apps":              true,
	"GET /api/v1/app/get-apps-status":       true,
	"GET /api/v1/app/get-logs":              true,
	"GET /api/v1/app/get-revisions":         true,
	"GET /api/v1/app/list-restore-points":   true,
	"POST /api/v1/app/refresh-apps":         true,
	"POST /api/v1/app/rename-app":           true,
	"POST /api/v1/app/restore-backup":       true,
	"POST /api/v1/app/rollback-app":         true,
	"POST /api/v1/app/run-backup":           true,
	"POST /api/v1/app/save-app":             true,
	"POST /api/v1/app/update-backups":       true,

	"POST /api/v1/auth/logout":  true,
	"POST /api/v1/auth/recover": true,
	"GET /api/v1/auth/state":    true,

	"GET /api/v1/console/get-cloud-state": true,

	"POST /api/v1/domain/create":     true,
	"POST /api/v1/domain/delete":     true,
	"GET /api/v1/domain/get-domains": true,
	"GET /api/v1/domain/list":        true,
	"GET /api/v1/domains/check":      true,

	"GET /api/v1/image/get-tags": true,

	"GET /api/v1/metrics/app":      true,
	"GET /api/v1/metrics/overview": true,
	"GET /api/v1/metrics/server":   true,

	"POST /api/v1/network/create": true,
	"POST /api/v1/network/delete": true,
	"GET /api/v1/network/list":    true,

	// For reading, from the agent's snapshot.
	"GET /api/v1/org/list-shared-variables": true,

	"POST /api/v1/registry/create": true,
	"POST /api/v1/registry/delete": true,
	"GET /api/v1/registry/list":    true,

	"POST /api/v1/server/create-recovery-key": true,
	"POST /api/v1/server/delete-recovery-key": true,
	"GET /api/v1/server/get-processes":        true,
	"GET /api/v1/server/get-public-key":       true,
	"GET /api/v1/server/get-recovery-keys":    true,
	"GET /api/v1/server/get-servers":          true,
	"GET /api/v1/server/get-servers-status":   true,
	"GET /api/v1/server/get-settings":         true,
	// For reading, from the agent's snapshot.
	"GET /api/v1/server/list-shared-variables": true,
	"POST /api/v1/server/update-settings":      true,

	"POST /api/v1/storage/delete":      true,
	"GET /api/v1/storage/get-storages": true,
	"GET /api/v1/storage/list":         true,
	"POST /api/v1/storage/save":        true,
	"POST /api/v1/storage/test":        true,

	"POST /api/v1/volume/create": true,
	"POST /api/v1/volume/delete": true,
	"GET /api/v1/volume/list":    true,

	"GET /_/health":   true,
	"GET /api/v1/sse": true,
}

func onConsole(rt api.Route) bool { return consoleRoutes[rt.Method+" "+rt.Path] }

// NewConsoleServer is the local UI and API of a server connected to Winterflow
// cloud (bootstrap.BootstrapConsole). It differs from NewServer in what it
// leaves out: every route not allowed above, every credential but the session
// cookie, and any access from another origin, whatever CORS_ALLOW_ORIGINS says.
// The caller listens, since a taken port must not end the agent, and limits the
// connections (LimitConsole), which also ends those whose visitor takes nothing.
func NewConsoleServer(ctx context.Context, d *bootstrap.Deps) *http.Server {
	s := Server{Logger: d.Log, Cfg: d.Cfg, Deps: d, Router: chi.NewRouter()}
	s.Router.Use(bodyDeadline)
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
	api.Register(s.Router, on, authn.Middleware(d.Console.Sessions, authn.Options{SessionsOnly: true}))
	for _, rt := range off {
		if allowed[rt.Path] {
			s.Router.MethodFunc(rt.Method, rt.Path, refuseCloudRoute)
		} else {
			s.Router.HandleFunc(rt.Path, refuseCloudRoute)
		}
	}
	s.serveUI()
	return s.consoleServer(ctx)
}

// NewDisconnectedServer is the UI and API of a server that left Winterflow cloud
// (bootstrap.BootstrapLocal): NewServer's routes and sign-in, at the address and
// within the limits of the local UI it had. The caller listens, as for
// NewConsoleServer.
func NewDisconnectedServer(ctx context.Context, d *bootstrap.Deps) *http.Server {
	s := Server{Logger: d.Log, Cfg: d.Cfg, Deps: d, Router: chi.NewRouter()}
	s.Router.Use(bodyDeadline)
	s.registerMiddleware()
	s.registerRoutes()
	return s.consoleServer(ctx)
}

// consoleServer is the HTTP server for whoever can reach this machine.
func (s *Server) consoleServer(ctx context.Context) *http.Server {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Server{
		Handler:           s.Router,
		Protocols:         &protocols,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: consoleHeaderTimeout,
		IdleTimeout:       consoleIdleTimeout,
		MaxHeaderBytes:    consoleHeaderBytes,
		// Every browser that doesn't trust the certificate yet would
		// otherwise leave a line in the log.
		ErrorLog: slog.NewLogLogger(s.Logger.Logger.Handler(), slog.LevelDebug),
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
