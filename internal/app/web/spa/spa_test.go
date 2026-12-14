package spa

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func testFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html":         {Data: []byte("<html>shell</html>")},
		"favicon.svg":        {Data: []byte("<svg/>")},
		"assets/app-abc.js":  {Data: []byte("js")},
		"assets/app-abc.css": {Data: []byte("css")},
	}
}

func get(t *testing.T, h http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func TestHandler(t *testing.T) {
	h := Handler(testFS(), "")

	tests := []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantBody   string // substring; empty = don't check
		wantCache  string // exact Cache-Control; empty = don't check
	}{
		{"root serves shell", "GET", "/", 200, "shell", "no-cache"},
		{"client route falls back to shell", "GET", "/apps/some-id", 200, "shell", "no-cache"},
		{"register route falls back", "GET", "/register", 200, "shell", ""},
		{"oauth consent page falls back", "GET", "/oauth/authorize?client_id=x&state=y", 200, "shell", ""},
		{"real asset served immutable", "GET", "/assets/app-abc.js", 200, "js", "public, max-age=31536000, immutable"},
		{"real top-level file served", "GET", "/favicon.svg", 200, "<svg/>", "no-cache"},
		{"missing asset-like path 404s", "GET", "/assets/gone.js", 404, "", ""},
		{"missing extensioned path 404s", "GET", "/logo.png", 404, "", ""},
		{"api path never gets shell", "GET", "/api/v1/nope", 404, "", ""},
		{"api root reserved", "GET", "/api", 404, "", ""},
		{"auth path reserved", "GET", "/auth/google/login", 404, "", ""},
		{"well-known path reserved", "GET", "/.well-known/oauth-authorization-server", 404, "", ""},
		{"internal path reserved", "GET", "/_/nope", 404, "", ""},
		{"mcp path reserved", "GET", "/mcp", 404, "", ""},
		{"mcp subpath reserved", "GET", "/mcp/x", 404, "", ""},
		// http.ServeFileFS itself rejects raw ".." URL paths with 400.
		{"traversal rejected by stdlib", "GET", "/../../etc/passwd", 400, "", ""},
		{"traversal to extensioned file 404s", "GET", "/../../etc/ssl/cert.pem", 404, "", ""},
		{"directory does not list", "GET", "/assets", 200, "shell", ""},
		{"post gets 404 not shell", "POST", "/apps", 404, "", ""},
		{"head works on shell", "HEAD", "/", 200, "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := get(t, h, tt.method, tt.path)
			if w.Code != tt.wantStatus {
				t.Fatalf("%s %s: status = %d, want %d", tt.method, tt.path, w.Code, tt.wantStatus)
			}
			if tt.wantBody != "" && !strings.Contains(w.Body.String(), tt.wantBody) {
				t.Fatalf("%s %s: body %q does not contain %q", tt.method, tt.path, w.Body.String(), tt.wantBody)
			}
			if tt.wantCache != "" && w.Header().Get("Cache-Control") != tt.wantCache {
				t.Fatalf("%s %s: Cache-Control = %q, want %q", tt.method, tt.path, w.Header().Get("Cache-Control"), tt.wantCache)
			}
		})
	}
}

// A shell reply for a route with a dot in it would be wrong only when the dot
// makes it look like a file; extensionless dotted segments (none exist in the
// app today) are an accepted 404 trade-off. This test pins the behavior.
func TestHandler_ExtensionHeuristic(t *testing.T) {
	h := Handler(testFS(), "")
	if w := get(t, h, "GET", "/apps/v1.2"); w.Code != 404 {
		t.Fatalf("dotted path served %d, want 404", w.Code)
	}
}

// TestHandler_ShellDeniesFraming: every shell answer (the consent page, an
// ordinary route, the root) forbids framing (clickjacking).
func TestHandler_ShellDeniesFraming(t *testing.T) {
	h := Handler(testFS(), "")
	for _, p := range []string{"/oauth/authorize?client_id=x&state=y", "/server/s1/app/a1", "/", "/index.html"} {
		w := get(t, h, "GET", p)
		if p == "/index.html" {
			// The file server redirects it to "/"; follow that.
			if w.Code != http.StatusMovedPermanently {
				t.Fatalf("%s: status = %d", p, w.Code)
			}
			continue
		}
		if w.Code != 200 || !strings.Contains(w.Body.String(), "shell") {
			t.Fatalf("%s: status = %d body %q", p, w.Code, w.Body.String())
		}
		if got := w.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("%s: X-Frame-Options = %q, want DENY", p, got)
		}
		if got := w.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
			t.Errorf("%s: Content-Security-Policy = %q", p, got)
		}
		if got := w.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("%s: Cache-Control = %q, want no-cache", p, got)
		}
	}
}

// TestHandler_LinkPreviewTags: with a public origin every shell answer
// carries the absolute og:url and og:image; without one the file is served
// as it is.
func TestHandler_LinkPreviewTags(t *testing.T) {
	fsys := testFS()
	fsys["index.html"] = &fstest.MapFile{Data: []byte("<html><head><title>x</title></head><body>shell</body></html>")}

	h := Handler(fsys, "https://wf.example.com/")
	for _, p := range []string{"/", "/server/s1/app/a1"} {
		w := get(t, h, "GET", p)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "shell") {
			t.Fatalf("%s: status = %d body %q", p, w.Code, body)
		}
		for _, want := range []string{
			`<meta property="og:url" content="https://wf.example.com/" />`,
			`<meta property="og:image" content="https://wf.example.com/og.jpg" />`,
			`<meta name="twitter:image" content="https://wf.example.com/og.jpg" />`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: body %q lacks %q", p, body, want)
			}
		}
		if i, j := strings.Index(body, "og:image"), strings.Index(body, "</head>"); i < 0 || i > j {
			t.Errorf("%s: tags not inside <head>: %q", p, body)
		}
		if w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: headers %v", p, w.Header())
		}
		etag := w.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("%s: no ETag", p)
		}
		req := httptest.NewRequest("GET", p, nil)
		req.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Errorf("%s: revalidation status = %d, want 304", p, rec.Code)
		}
	}

	for _, origin := range []string{"", "http://localhost:8080", "http://127.0.0.1:8080"} {
		w := get(t, Handler(fsys, origin), "GET", "/")
		if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, "shell") || strings.Contains(body, "og:image") {
			t.Errorf("origin %q: status %d body %q, want the shell without og:image", origin, w.Code, body)
		}
	}

	// A shell without </head>, or none at all, is served as it is.
	noHead := testFS()
	noHead["index.html"] = &fstest.MapFile{Data: []byte("<html>shell</html>")}
	if body := get(t, Handler(noHead, "https://wf.example.com"), "GET", "/").Body.String(); body != "<html>shell</html>" {
		t.Errorf("no </head>: body %q", body)
	}
	noIndex := testFS()
	delete(noIndex, "index.html")
	if shell, _ := buildShell(noIndex, "https://wf.example.com"); shell != nil {
		t.Errorf("no index.html: shell %q", shell)
	}
}
