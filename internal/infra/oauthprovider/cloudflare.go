package oauthprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"winterflow/internal/domain/model"
)

// Cloudflare's fixed endpoints. Its ID token names only the subject, so the
// user is read from its API with the access token.
const (
	CloudflareIssuerURL    = "https://dash.cloudflare.com"
	cloudflareAuthorizeURL = "https://dash.cloudflare.com/oauth2/auth"
	cloudflareTokenURL     = "https://dash.cloudflare.com/oauth2/token"
	cloudflareAPIURL       = "https://api.cloudflare.com/client/v4"
	// cloudflareScope reads the user (name and address) and nothing of their
	// accounts. Without offline_access there is no refresh token.
	cloudflareScope = "user-details.read"
)

// CloudflareEndpoints are the URLs a Cloudflare client talks to (tests point
// them at a fake server).
type CloudflareEndpoints struct {
	AuthorizeURL, TokenURL, APIURL string
}

// CloudflareClient signs in with an OAuth client registered at Cloudflare:
// the authorization code flow with PKCE, then GET /user.
type CloudflareClient struct {
	clientID, clientSecret string
	ep                     CloudflareEndpoints
	http                   *http.Client
}

// NewCloudflareClient is a client for Cloudflare.
func NewCloudflareClient(clientID, clientSecret string, hc *http.Client) *CloudflareClient {
	return NewCloudflareClientAt(CloudflareEndpoints{AuthorizeURL: cloudflareAuthorizeURL, TokenURL: cloudflareTokenURL, APIURL: cloudflareAPIURL},
		clientID, clientSecret, hc)
}

// NewCloudflareClientAt is a client for the given endpoints.
func NewCloudflareClientAt(ep CloudflareEndpoints, clientID, clientSecret string, hc *http.Client) *CloudflareClient {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	if hc.CheckRedirect == nil {
		cp := *hc
		cp.CheckRedirect = secureRedirect
		hc = &cp
	}
	ep.APIURL = strings.TrimSuffix(ep.APIURL, "/")
	return &CloudflareClient{clientID: clientID, clientSecret: clientSecret, ep: ep, http: hc}
}

// UsesPKCE: Cloudflare accepts S256 challenges.
func (c *CloudflareClient) UsesPKCE() bool { return true }

// TrustsEmail: Cloudflare does not say whether an address is verified, so
// requiring it would refuse everybody. An address never opens an account: an
// identity is found by its subject, and signing up with an address in use is
// refused. An unverified one can hold an address nobody uses here yet, as an
// account made for a member can too; it never keeps somebody who holds the
// address through another provider from setting a first password for it
// (EmailTakenByOther).
func (c *CloudflareClient) TrustsEmail() bool { return true }

// IssuerURL is recorded on Cloudflare identities.
func (c *CloudflareClient) IssuerURL() string { return CloudflareIssuerURL }

// AuthURL asks for the user's details only. No ID token is requested, so the
// nonce has no use: the state, the flow cookie and PKCE bind the exchange to
// this browser.
func (c *CloudflareClient) AuthURL(_ context.Context, state, _, codeChallenge, redirectURI string) (string, error) {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", cloudflareScope)
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	return c.ep.AuthorizeURL + "?" + q.Encode(), nil
}

// Exchange redeems the code for an access token.
func (c *CloudflareClient) Exchange(ctx context.Context, code, codeVerifier, redirectURI string, _ time.Time) (Tokens, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", codeVerifier)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ep.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, err
	}
	// RFC 6749 section 2.3.1: both halves form-urlencoded first.
	req.SetBasicAuth(url.QueryEscape(c.clientID), url.QueryEscape(c.clientSecret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var body struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	status, err := c.do(req, &body)
	if err != nil {
		return Tokens{}, fmt.Errorf("cloudflare: token endpoint: %w", err)
	}
	if status != http.StatusOK || body.Error != "" {
		return Tokens{}, fmt.Errorf("cloudflare: token endpoint status %d error %q", status, body.Error)
	}
	if body.AccessToken == "" {
		return Tokens{}, errors.New("cloudflare: token response carries no access_token")
	}
	return Tokens{AccessToken: body.AccessToken}, nil
}

// Identify reads the user: its id is the subject, its address can change.
func (c *CloudflareClient) Identify(ctx context.Context, toks Tokens, _ string, _ time.Time) (Claims, error) {
	if toks.AccessToken == "" {
		return Claims{}, errors.New("cloudflare: no access token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ep.APIURL+"/user", nil)
	if err != nil {
		return Claims{}, err
	}
	req.Header.Set("Authorization", "Bearer "+toks.AccessToken)
	var body struct {
		Success bool `json:"success"`
		Result  struct {
			ID        string `json:"id"`
			Email     string `json:"email"`
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
			Suspended bool   `json:"suspended"`
		} `json:"result"`
	}
	status, err := c.do(req, &body)
	if err != nil {
		return Claims{}, fmt.Errorf("cloudflare: GET /user: %w", err)
	}
	u := body.Result
	switch {
	case status != http.StatusOK || !body.Success:
		return Claims{}, fmt.Errorf("cloudflare: GET /user returned status %d", status)
	case u.ID == "":
		return Claims{}, errors.New("cloudflare: /user carries no id")
	case u.Suspended:
		return Claims{}, errors.New("cloudflare: the user is suspended")
	}
	return Claims{Subject: u.ID, Email: u.Email, Name: strings.TrimSpace(u.FirstName + " " + u.LastName)}, nil
}

// UserInfo: Identify already read everything there is.
func (c *CloudflareClient) UserInfo(context.Context, string) (Claims, error) {
	return Claims{}, fmt.Errorf("cloudflare: %w", model.ErrNoUserInfo)
}

// do sends the request and decodes its JSON answer, whatever the status; an
// answer that is not JSON is an error naming the status.
func (c *CloudflareClient) do(req *http.Request, out any) (int, error) {
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("status %d: %w", resp.StatusCode, err)
	}
	return resp.StatusCode, nil
}
