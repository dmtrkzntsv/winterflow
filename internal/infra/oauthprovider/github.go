package oauthprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"winterflow/internal/domain/model"
)

// GitHub's fixed endpoints. GitHub is plain OAuth 2.0: no discovery, no ID
// token, so the user is read from its REST API with the access token.
const (
	GitHubIssuerURL    = "https://github.com"
	githubAuthorizeURL = "https://github.com/login/oauth/authorize"
	githubTokenURL     = "https://github.com/login/oauth/access_token"
	githubAPIURL       = "https://api.github.com"
)

// GitHubEndpoints are the URLs a GitHub client talks to (tests point them
// at a fake server).
type GitHubEndpoints struct {
	AuthorizeURL, TokenURL, APIURL string
}

// GitHubClient signs in with a GitHub OAuth app: the authorization code
// flow with PKCE, then GET /user and GET /user/emails.
type GitHubClient struct {
	clientID, clientSecret string
	ep                     GitHubEndpoints
	http                   *http.Client
}

// NewGitHubClient is a client for github.com.
func NewGitHubClient(clientID, clientSecret string, hc *http.Client) *GitHubClient {
	return NewGitHubClientAt(GitHubEndpoints{AuthorizeURL: githubAuthorizeURL, TokenURL: githubTokenURL, APIURL: githubAPIURL},
		clientID, clientSecret, hc)
}

// NewGitHubClientAt is a client for the given endpoints.
func NewGitHubClientAt(ep GitHubEndpoints, clientID, clientSecret string, hc *http.Client) *GitHubClient {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	if hc.CheckRedirect == nil {
		cp := *hc
		cp.CheckRedirect = secureRedirect
		hc = &cp
	}
	ep.APIURL = strings.TrimSuffix(ep.APIURL, "/")
	return &GitHubClient{clientID: clientID, clientSecret: clientSecret, ep: ep, http: hc}
}

// UsesPKCE: GitHub OAuth apps accept S256 challenges.
func (c *GitHubClient) UsesPKCE() bool { return true }

// TrustsEmail: the address must be marked verified by /user/emails.
func (c *GitHubClient) TrustsEmail() bool { return false }

// IssuerURL is recorded on GitHub identities.
func (c *GitHubClient) IssuerURL() string { return GitHubIssuerURL }

// AuthURL asks for the profile and the account's email addresses. GitHub
// has no nonce parameter: the state, the flow cookie and PKCE bind the
// exchange to this browser.
func (c *GitHubClient) AuthURL(_ context.Context, state, _, codeChallenge, redirectURI string) (string, error) {
	q := url.Values{}
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", "read:user user:email")
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	return c.ep.AuthorizeURL + "?" + q.Encode(), nil
}

// Exchange redeems the code for an access token. GitHub answers a refused
// code with status 200 and an error field.
func (c *GitHubClient) Exchange(ctx context.Context, code, codeVerifier, redirectURI string, _ time.Time) (Tokens, error) {
	form := url.Values{}
	form.Set("client_id", c.clientID)
	form.Set("client_secret", c.clientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", codeVerifier)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ep.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return Tokens{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return Tokens{}, fmt.Errorf("github: token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK || body.Error != "" {
		return Tokens{}, fmt.Errorf("github: token endpoint status %d error %q", resp.StatusCode, body.Error)
	}
	if body.AccessToken == "" {
		return Tokens{}, errors.New("github: token response carries no access_token")
	}
	return Tokens{AccessToken: body.AccessToken}, nil
}

// Identify reads the user (its numeric id is the subject; logins can be
// renamed and reused) and its primary address, verified only when GitHub
// says so. An account whose primary address is unverified gets
// EmailVerified false, never another of its addresses.
func (c *GitHubClient) Identify(ctx context.Context, toks Tokens, _ string, _ time.Time) (Claims, error) {
	if toks.AccessToken == "" {
		return Claims{}, errors.New("github: no access token")
	}
	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := c.get(ctx, toks.AccessToken, "/user", &user); err != nil {
		return Claims{}, err
	}
	if user.ID <= 0 {
		return Claims{}, errors.New("github: /user carries no id")
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := c.get(ctx, toks.AccessToken, "/user/emails", &emails); err != nil {
		return Claims{}, err
	}
	cl := Claims{Subject: strconv.FormatInt(user.ID, 10), Name: user.Name}
	if cl.Name == "" {
		cl.Name = user.Login
	}
	for _, e := range emails {
		if e.Primary {
			cl.Email, cl.EmailVerified = e.Email, e.Verified
			break
		}
	}
	return cl, nil
}

// UserInfo: Identify already read everything there is.
func (c *GitHubClient) UserInfo(context.Context, string) (Claims, error) {
	return Claims{}, fmt.Errorf("github: %w", model.ErrNoUserInfo)
}

func (c *GitHubClient) get(ctx context.Context, token, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ep.APIURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github: GET %s returned status %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("github: GET %s: %w", path, err)
	}
	return nil
}
