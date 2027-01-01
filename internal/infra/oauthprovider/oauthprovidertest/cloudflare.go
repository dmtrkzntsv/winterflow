package oauthprovidertest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"winterflow/internal/infra/oauthprovider"
)

// CloudflareUser is the fake's GET /user.
type CloudflareUser struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Suspended bool   `json:"suspended"`
}

// Cloudflare is a fake Cloudflare: the token endpoint (checking the client's
// Basic credentials and the PKCE verifier) and GET /user.
type Cloudflare struct {
	Server   *httptest.Server
	ClientID string
	Secret   string

	mu   sync.Mutex
	User CloudflareUser
	// UserStatus, when set, is GET /user's status, without success.
	UserStatus int
	// TokenError makes the token endpoint answer 400 with this error.
	TokenError string
	codes      map[string]string // code -> PKCE challenge
	tokens     map[string]bool
}

// NewCloudflare starts the fake with one user, user@example.test.
func NewCloudflare(t testing.TB) *Cloudflare {
	c := &Cloudflare{
		ClientID: "cf-client", Secret: "cf-secret/+:",
		User:  CloudflareUser{ID: "c0ffee", Email: "user@example.test", FirstName: "Una", LastName: "User"},
		codes: map[string]string{}, tokens: map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/token", c.token)
	mux.HandleFunc("GET /client/v4/user", c.user)
	c.Server = httptest.NewServer(mux)
	t.Cleanup(c.Server.Close)
	return c
}

// Client is a Cloudflare client pointed at the fake.
func (c *Cloudflare) Client() *oauthprovider.CloudflareClient { return c.ClientWith(c.Secret) }

// ClientWith is Client with another secret.
func (c *Cloudflare) ClientWith(secret string) *oauthprovider.CloudflareClient {
	return oauthprovider.NewCloudflareClientAt(oauthprovider.CloudflareEndpoints{
		AuthorizeURL: c.Server.URL + "/oauth2/auth",
		TokenURL:     c.Server.URL + "/oauth2/token",
		APIURL:       c.Server.URL + "/client/v4",
	}, c.ClientID, secret, nil)
}

// Set changes the fake's state under its lock.
func (c *Cloudflare) Set(fn func(c *Cloudflare)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
}

// IssueCode is the code Cloudflare would send back after consent to an
// authorization request carrying challenge.
func (c *Cloudflare) IssueCode(challenge string) string {
	code := randomHex()
	c.mu.Lock()
	c.codes[code] = challenge
	c.mu.Unlock()
	return code
}

func (c *Cloudflare) token(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	refuse := func(status int, code string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	id, secret, _ := r.BasicAuth()
	code := r.PostFormValue("code")
	challenge, ok := c.codes[code]
	delete(c.codes, code)
	switch {
	case c.TokenError != "":
		refuse(http.StatusBadRequest, c.TokenError)
	case id != url.QueryEscape(c.ClientID) || secret != url.QueryEscape(c.Secret):
		refuse(http.StatusUnauthorized, "invalid_client")
	case !ok || r.PostFormValue("grant_type") != "authorization_code" ||
		oauthprovider.PKCEChallenge(r.PostFormValue("code_verifier")) != challenge:
		refuse(http.StatusBadRequest, "invalid_grant")
	default:
		tok := randomHex()
		c.tokens[tok] = true
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "bearer", "expires_in": 3600})
	}
}

func (c *Cloudflare) user(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := r.Header.Get("Authorization")
	status := c.UserStatus
	if len(h) <= 7 || h[:7] != "Bearer " || !c.tokens[h[7:]] {
		status = http.StatusUnauthorized
	}
	if status != 0 {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "result": nil})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": c.User})
}
