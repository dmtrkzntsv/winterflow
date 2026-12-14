package oauthprovidertest

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"winterflow/internal/infra/oauthprovider"
)

// GitHubEmail is one entry of the fake's GET /user/emails.
type GitHubEmail struct {
	Email    string `json:"email"`
	Primary  bool   `json:"primary"`
	Verified bool   `json:"verified"`
}

// GitHub is a fake github.com: the token endpoint (checking the client
// secret and the PKCE verifier), GET /user and GET /user/emails.
type GitHub struct {
	Server   *httptest.Server
	ClientID string
	Secret   string

	mu     sync.Mutex
	ID     int64
	Login  string
	Name   string
	Emails []GitHubEmail
	// EmailsStatus, when set, is GET /user/emails' status (with no body).
	EmailsStatus int
	// TokenError makes the token endpoint answer 200 with this error.
	TokenError string
	codes      map[string]string // code -> PKCE challenge
	tokens     map[string]bool
}

// NewGitHub starts the fake with one user, id 4242, whose primary address
// user@example.test is verified.
func NewGitHub(t testing.TB) *GitHub {
	g := &GitHub{
		ClientID: "gh-client", Secret: "gh-secret",
		ID: 4242, Login: "octo", Name: "Octo Cat",
		Emails: []GitHubEmail{{Email: "user@example.test", Primary: true, Verified: true}},
		codes:  map[string]string{}, tokens: map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/oauth/access_token", g.token)
	mux.HandleFunc("GET /api/user", g.api(g.user))
	mux.HandleFunc("GET /api/user/emails", g.api(g.emails))
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Server.Close)
	return g
}

// Client is a GitHub client pointed at the fake.
func (g *GitHub) Client() *oauthprovider.GitHubClient {
	return oauthprovider.NewGitHubClientAt(oauthprovider.GitHubEndpoints{
		AuthorizeURL: g.Server.URL + "/login/oauth/authorize",
		TokenURL:     g.Server.URL + "/login/oauth/access_token",
		APIURL:       g.Server.URL + "/api",
	}, g.ClientID, g.Secret, nil)
}

// Set changes the fake's state under its lock.
func (g *GitHub) Set(fn func(g *GitHub)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn(g)
}

// IssueCode is the code GitHub would send back after consent to an
// authorization request carrying challenge.
func (g *GitHub) IssueCode(challenge string) string {
	code := randomHex()
	g.mu.Lock()
	g.codes[code] = challenge
	g.mu.Unlock()
	return code
}

func (g *GitHub) token(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	// GitHub answers a refused exchange with 200 and an error field.
	if g.TokenError != "" {
		_ = json.NewEncoder(w).Encode(map[string]string{"error": g.TokenError})
		return
	}
	code := r.PostFormValue("code")
	challenge, ok := g.codes[code]
	delete(g.codes, code)
	switch {
	case r.PostFormValue("client_id") != g.ClientID || r.PostFormValue("client_secret") != g.Secret:
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "incorrect_client_credentials"})
	case !ok:
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"})
	case oauthprovider.PKCEChallenge(r.PostFormValue("code_verifier")) != challenge:
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
	default:
		tok := "gho_" + randomHex()
		g.tokens[tok] = true
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": tok, "token_type": "bearer", "scope": "read:user,user:email"})
	}
}

func (g *GitHub) authorized(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	return len(h) > 7 && h[:7] == "Bearer " && g.tokens[h[7:]]
}

// api serves an API route to a known access token only, under the lock.
func (g *GitHub) api(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if !g.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		fn(w, r)
	}
}

func (g *GitHub) user(w http.ResponseWriter, _ *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]any{"id": g.ID, "login": g.Login, "name": g.Name})
}

func (g *GitHub) emails(w http.ResponseWriter, _ *http.Request) {
	if g.EmailsStatus != 0 {
		w.WriteHeader(g.EmailsStatus)
		return
	}
	_ = json.NewEncoder(w).Encode(g.Emails)
}

func randomHex() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
