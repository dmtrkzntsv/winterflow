package cftest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The OAuth client people can connect with. Its redirect address is whatever
// the first authorization names.
const (
	OAuthClientID     = "cftest-client"
	OAuthClientSecret = "cftest-client-secret"
)

// oauthScopes are the scopes the client is registered with.
var oauthScopes = []string{"argotunnel.read", "argotunnel.write", "dns.read", "dns.write", "zone.read", "offline_access"}

// oauthCode is a code nobody used yet.
type oauthCode struct {
	challenge, redirect string
	offline             bool
}

// oauthGrant is what a person allowed. Only its newest refresh token works,
// and only once; one used again ends the grant.
type oauthGrant struct {
	access, refresh string
	used            []string
	ended           bool
}

// oauth is the authorization server's state, under the Server's lock.
type oauth struct {
	codes     map[string]oauthCode
	grants    []*oauthGrant
	life      time.Duration
	refreshes int
	noRefresh bool
}

// OAuthURL is the authorization server's address for cloudflare.NewOAuth.
func (s *Server) OAuthURL() string { return strings.TrimSuffix(s.url, prefix) }

// SetTokenLife sets what the next access tokens say about their end (an hour
// unless set). They are accepted until ExpireAccess.
func (s *Server) SetTokenLife(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauth.life = d
}

// WithoutRefresh leaves the refresh token out of the next exchanges, as for a
// client registered without that grant.
func (s *Server) WithoutRefresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauth.noRefresh = true
}

// ExpireAccess ends every access token; the refresh tokens still work.
func (s *Server) ExpireAccess() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.oauth.grants {
		g.access = ""
	}
}

// EndGrants takes away what every person allowed, as they can at Cloudflare.
func (s *Server) EndGrants() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.oauth.grants {
		g.ended = true
	}
}

// Grants counts the grants that were not ended, Refreshes the renewals.
func (s *Server) Grants() (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.oauth.grants {
		if !g.ended {
			n++
		}
	}
	return n
}

func (s *Server) Refreshes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.oauth.refreshes
}

// OAuthTokens are every token given out so far, for checks that none leaks.
func (s *Server) OAuthTokens() (out []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.oauth.grants {
		out = append(out, g.access, g.refresh)
		out = append(out, g.used...)
	}
	return slices.DeleteFunc(out, func(t string) bool { return t == "" })
}

// grantOf is the grant whose access token authorizes the request. The caller
// holds the lock.
func (s *Server) grantOf(authorization string) *oauthGrant {
	token, ok := strings.CutPrefix(authorization, "Bearer ")
	for _, g := range s.oauth.grants {
		if ok && token != "" && g.access == token && !g.ended {
			return g
		}
	}
	return nil
}

var consent = template.Must(template.New("consent").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>Fake Cloudflare</title>
<meta name="viewport" content="width=device-width"><style>body{font:16px system-ui;max-width:32rem;margin:15vh auto;padding:0 1rem}a{margin-right:1rem}</style></head>
<body><h1>Fake Cloudflare</h1><p>Winterflow asks for access to the demo account.</p>
<p><a href="{{.Allow}}">Allow</a> <a href="{{.Deny}}">Deny</a></p></body></html>`))

// authorize shows the consent page; with decision=allow or deny it answers
// as if a person had chosen.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	back, err := url.Parse(q.Get("redirect_uri"))
	scopes := strings.Fields(q.Get("scope"))
	unknown := slices.ContainsFunc(scopes, func(sc string) bool { return !slices.Contains(oauthScopes, sc) })
	if err != nil || !back.IsAbs() || q.Get("client_id") != OAuthClientID || q.Get("response_type") != "code" || unknown ||
		q.Get("state") == "" || q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		http.Error(w, "invalid authorization request", http.StatusBadRequest)
		return
	}
	decision := q.Get("decision")
	if decision == "" {
		to := func(d string) string {
			q.Set("decision", d)
			return "/oauth2/auth?" + q.Encode()
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = consent.Execute(w, map[string]string{"Allow": to("allow"), "Deny": to("deny")})
		return
	}
	out := url.Values{"state": {q.Get("state")}}
	if decision == "allow" {
		s.mu.Lock()
		code := "cftest-code-" + s.newID()
		s.oauth.codes[code] = oauthCode{q.Get("code_challenge"), q.Get("redirect_uri"), slices.Contains(scopes, "offline_access") && !s.oauth.noRefresh}
		s.mu.Unlock()
		out.Set("code", code)
	} else {
		out.Set("error", "access_denied")
	}
	back.RawQuery = out.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

// serveOAuth serves the authorization server's paths; false for any other.
func (s *Server) serveOAuth(w http.ResponseWriter, r *http.Request) bool {
	var do func(url.Values) (int, any)
	switch r.Method + " " + r.URL.Path {
	case "GET /oauth2/auth":
		s.authorize(w, r)
		return true
	case "POST /oauth2/token":
		do = s.oauthToken
	case "POST /oauth2/revoke":
		do = s.oauthRevoke
	default:
		return false
	}
	status, out := http.StatusUnauthorized, any(oauthError("invalid_client"))
	id, secret, _ := r.BasicAuth()
	err := r.ParseForm()
	s.mu.Lock()
	in := s.injected(r.Method + " " + r.URL.Path)
	switch {
	case in != nil && in.status != 0:
		status, out = in.status, oauthError("server_error")
	case err == nil && id == OAuthClientID && secret == OAuthClientSecret:
		status, out = do(r.PostForm)
	}
	s.mu.Unlock()
	if in != nil && in.status == 0 {
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
	return true
}

func oauthError(code string) map[string]string {
	return map[string]string{"error": code, "error_description": "a text that is not to be quoted"}
}

func (s *Server) oauthToken(form url.Values) (int, any) {
	invalid := func() (int, any) { return http.StatusBadRequest, oauthError("invalid_grant") }
	var g *oauthGrant
	offline := true
	switch form.Get("grant_type") {
	case "authorization_code":
		c, ok := s.oauth.codes[form.Get("code")]
		delete(s.oauth.codes, form.Get("code"))
		sum := sha256.Sum256([]byte(form.Get("code_verifier")))
		if !ok || form.Get("redirect_uri") != c.redirect || base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge {
			return invalid()
		}
		g, offline = &oauthGrant{}, c.offline
		s.oauth.grants = append(s.oauth.grants, g)
	case "refresh_token":
		token := form.Get("refresh_token")
		s.oauth.refreshes++
		for _, have := range s.oauth.grants {
			if slices.Contains(have.used, token) {
				have.ended = true
			}
			if token != "" && have.refresh == token && !have.ended {
				g = have
			}
		}
		if g == nil {
			return invalid()
		}
		g.used = append(g.used, g.refresh)
	default:
		return http.StatusBadRequest, oauthError("unsupported_grant_type")
	}
	g.access = "cftest-access-" + s.newID()
	out := map[string]any{"access_token": g.access, "token_type": "bearer", "expires_in": int(s.oauth.life / time.Second)}
	if offline {
		g.refresh = "cftest-refresh-" + s.newID()
		out["refresh_token"] = g.refresh
	}
	return http.StatusOK, out
}

func (s *Server) oauthRevoke(form url.Values) (int, any) {
	token := form.Get("token")
	for _, g := range s.oauth.grants {
		if token != "" && (g.refresh == token || g.access == token || slices.Contains(g.used, token)) {
			g.ended = true
		}
	}
	return http.StatusOK, struct{}{}
}

// Allow takes the browser's part at Cloudflare: it follows an authorization
// address, decides, and answers the query the browser comes back with.
func (s *Server) Allow(authorizeURL string, allow bool) (url.Values, error) {
	decision := "deny"
	if allow {
		decision = "allow"
	}
	c := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(authorizeURL + "&decision=" + decision)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	back, err := resp.Location()
	if err != nil {
		return nil, fmt.Errorf("cftest: the authorization was refused (HTTP %d)", resp.StatusCode)
	}
	return back.Query(), nil
}
