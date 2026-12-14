// Package spa serves the built single-page application from an fs.FS (the
// SPA embedded in the binary) with history-mode fallback: any GET that does
// not map to an existing file and is not an API or internal route is served
// index.html so the client-side router can take over.
package spa

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	webmcp "winterflow/internal/app/web/mcp"
)

// indexFile is the SPA entrypoint served for client-routed paths.
const indexFile = "index.html"

// Handler returns an http.Handler that serves static files from fsys, falling
// back to index.html for unknown paths (SPA history mode). Requests under the
// server-side route groups (/api, /auth, /.well-known, /mcp, /_) are never rewritten to
// index.html — if they reach here they 404 honestly rather than masquerade as
// the SPA shell.
//
// publicOrigin is the instance's public origin (config GetPublicOrigin, ""
// when WEB_URL is not one). Link previews need absolute og:url and og:image
// URLs, which a static index.html cannot know, so with an origin they are
// added to the shell once, here. A loopback origin (the installer's default
// WEB_URL) adds none: it would point other machines at their own localhost.
func Handler(fsys fs.FS, publicOrigin string) http.Handler {
	fileServer := http.FileServerFS(fsys)
	shell, etag := buildShell(fsys, publicOrigin)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only page/asset reads are the SPA's business; other methods on
		// unrouted paths are honest 404s.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}

		// Clean the request path to prevent directory traversal. path.Clean on
		// an absolute-rooted path collapses ".." segments safely.
		upath := r.URL.Path
		if !strings.HasPrefix(upath, "/") {
			upath = "/" + upath
		}
		cleaned := path.Clean(upath)

		// API and internal routes must not fall back to the SPA shell.
		if isReservedPath(cleaned) {
			http.NotFound(w, r)
			return
		}

		// Map the cleaned URL path onto an fs.FS name. path.Clean already
		// collapsed any ".." against the leading "/", but fs.ValidPath
		// re-asserts containment (rooted, no ".."), so the lookup can never
		// escape fsys even if the cleaning above is later weakened.
		name := strings.TrimPrefix(cleaned, "/")
		if name == "" {
			name = "."
		}
		if !fs.ValidPath(name) {
			http.NotFound(w, r)
			return
		}

		if fileExists(fsys, name) {
			if name == indexFile {
				denyFraming(w)
			}
			setCacheControl(w, cleaned)
			fileServer.ServeHTTP(w, r)
			return
		}

		// A missing path that LOOKS like a static asset (has a file extension)
		// must 404, not fall back to the SPA shell: returning index.html (200)
		// for a missing .js/.svg/.png hands HTML to <img>/fetch() consumers and
		// suppresses their error paths. Client routes are extensionless and
		// still fall through to index.html below.
		if path.Ext(cleaned) != "" {
			http.NotFound(w, r)
			return
		}

		// SPA fallback: serve index.html for client-side routes.
		denyFraming(w)
		setCacheControl(w, "/"+indexFile)
		if shell == nil {
			http.ServeFileFS(w, r, fsys, indexFile)
			return
		}
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, indexFile, time.Time{}, bytes.NewReader(shell))
	})
}

// ogImage is the link-preview card under web/public.
const ogImage = "/og.jpg"

// buildShell returns index.html with the absolute link-preview tags added
// before </head>, and its ETag (no-cache revalidates by it). It returns nil
// when there is no reachable origin or no shell to add them to: the file is
// then served as it is.
func buildShell(fsys fs.FS, publicOrigin string) ([]byte, string) {
	if publicOrigin == "" || webmcp.IsLoopbackOrigin(publicOrigin) {
		return nil, ""
	}
	index, err := fs.ReadFile(fsys, indexFile)
	if err != nil {
		return nil, ""
	}
	at := bytes.Index(index, []byte("</head>"))
	if at < 0 {
		return nil, ""
	}
	origin := html.EscapeString(strings.TrimSuffix(publicOrigin, "/"))
	tags := `<meta property="og:url" content="` + origin + `/" />` +
		`<meta property="og:image" content="` + origin + ogImage + `" />` +
		`<meta name="twitter:image" content="` + origin + ogImage + `" />`
	shell := make([]byte, 0, len(index)+len(tags))
	shell = append(shell, index[:at]...)
	shell = append(shell, tags...)
	shell = append(shell, index[at:]...)
	sum := sha256.Sum256(shell)
	return shell, `"` + hex.EncodeToString(sum[:16]) + `"`
}

// denyFraming forbids every other site to frame the shell: a framed
// page (the /oauth/authorize consent screen above all) could be clicked
// through by a signed-in user who does not see it (clickjacking). No page of
// the UI has a reason to be framed.
func denyFraming(w http.ResponseWriter) {
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
}

// setCacheControl picks the caching policy by path. Vite-fingerprinted files
// under /assets/ are content-addressed, so they never change and cache
// forever. Everything else (index.html, icons) keeps its name across deploys
// and must revalidate on every load; no-cache still allows storing —
// revalidation is a cheap 304 via Last-Modified/If-Modified-Since.
func setCacheControl(w http.ResponseWriter, cleaned string) {
	if strings.HasPrefix(cleaned, "/assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
}

// isReservedPath reports whether the path belongs to a server-side route
// group (API, auth, discovery documents, MCP, internal) that must never be served the SPA
// shell.
func isReservedPath(p string) bool {
	for _, prefix := range []string{"/api", "/auth", "/.well-known", "/mcp", "/_"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

// fileExists reports whether name is an existing regular file (not a
// directory). Directories fall through to the SPA fallback so that e.g.
// "/apps" does not accidentally serve a directory listing.
func fileExists(fsys fs.FS, name string) bool {
	info, err := fs.Stat(fsys, name)
	if err != nil {
		return false
	}
	return !info.IsDir()
}
