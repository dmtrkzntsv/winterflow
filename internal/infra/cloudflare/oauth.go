package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// oauthScopes is what publishing needs, as Cloudflare names it, and
// offline_access, without which there is no refresh token.
const oauthScopes = "argotunnel.read argotunnel.write dns.read dns.write zone.read offline_access"

const (
	// maxOAuthAnswer caps an answer, maxOAuthToken a token in it.
	maxOAuthAnswer = 1 << 20
	maxOAuthToken  = 16 << 10
	// defaultTokenLife is assumed when an answer does not say when its access
	// token ends, maxTokenLife the most that is believed.
	defaultTokenLife = time.Hour
	maxTokenLife     = 30 * 24 * time.Hour
)

// ErrInvalidGrant: the refresh token or the code is not accepted (any more).
var ErrInvalidGrant = errors.New("the access was ended")

// Tokens are what a grant gives. Refresh is "" when the answer has none.
type Tokens struct {
	Access, Refresh string
	// Life is how long Access works from now on.
	Life time.Duration
}

// OAuth is the client of Cloudflare's authorization server for one registered
// OAuth client (with a secret, sent as HTTP Basic). No code, token or secret
// is in an error; nothing here logs. Safe for concurrent use.
type OAuth struct {
	base, id, secret, redirect string
	http                       *http.Client
}

// NewOAuth makes the client id of the server at baseURL. redirect is the
// registered address people come back to.
func NewOAuth(baseURL, id, secret, redirect string) (*OAuth, error) {
	base, err := parseBase(baseURL)
	if err != nil {
		return nil, fmt.Errorf("cloudflare OAuth URL: %w", err)
	}
	if id == "" || secret == "" {
		return nil, errors.New("cloudflare OAuth: the client's id and secret are both needed")
	}
	return &OAuth{base: base, id: id, secret: secret, redirect: redirect, http: httpClient()}, nil
}

// AuthorizeURL is where the person allows access. challenge is the PKCE S256
// challenge of the verifier given to Exchange.
func (o *OAuth) AuthorizeURL(state, challenge string) string {
	return o.base + "/oauth2/auth?" + url.Values{
		"response_type": {"code"}, "client_id": {o.id}, "redirect_uri": {o.redirect}, "scope": {oauthScopes},
		"state": {state}, "code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}.Encode()
}

// Exchange turns the code the person came back with into tokens.
func (o *OAuth) Exchange(ctx context.Context, code, verifier string) (Tokens, error) {
	return o.tokens(ctx, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {o.redirect}, "code_verifier": {verifier},
	})
}

// Refresh gets new tokens. The refresh token may be used up by it, whatever
// it answers; ErrInvalidGrant: it is no good.
func (o *OAuth) Refresh(ctx context.Context, refresh string) (Tokens, error) {
	return o.tokens(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
}

// Revoke ends the grant the token belongs to; one already ended is no error.
func (o *OAuth) Revoke(ctx context.Context, token string) error {
	_, err := o.post(ctx, "/oauth2/revoke", url.Values{"token": {token}})
	if errors.Is(err, ErrInvalidGrant) {
		return nil
	}
	return err
}

func (o *OAuth) tokens(ctx context.Context, form url.Values) (Tokens, error) {
	raw, err := o.post(ctx, "/oauth2/token", form)
	if err != nil {
		return Tokens{}, err
	}
	var out struct {
		AccessToken  string  `json:"access_token"`
		RefreshToken string  `json:"refresh_token"`
		TokenType    string  `json:"token_type"`
		ExpiresIn    float64 `json:"expires_in"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return Tokens{}, errors.New("the answer is not what was expected")
	}
	if !usableToken(out.AccessToken) || !strings.EqualFold(out.TokenType, "bearer") {
		return Tokens{}, errors.New("the answer has no usable access token")
	}
	if out.RefreshToken != "" && !usableToken(out.RefreshToken) {
		return Tokens{}, errors.New("the answer has no usable refresh token")
	}
	t := Tokens{Access: out.AccessToken, Refresh: out.RefreshToken, Life: defaultTokenLife}
	if out.ExpiresIn > 0 {
		t.Life = maxTokenLife
		if out.ExpiresIn < maxTokenLife.Seconds() {
			t.Life = time.Duration(out.ExpiresIn * float64(time.Second))
		}
	}
	return t, nil
}

// usableToken: it can be sent in a header.
func usableToken(s string) bool {
	return s != "" && len(s) <= maxOAuthToken && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' })
}

// oauthCode is an error code of an answer; only one of this shape is quoted.
var oauthCode = regexp.MustCompile(`^[a-z_]{1,64}$`)

func (o *OAuth) post(ctx context.Context, path string, form url.Values) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errors.New("the request could not be made")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "winterflow")
	// RFC 6749, 2.3.1: both are form-encoded first.
	req.SetBasicAuth(url.QueryEscape(o.id), url.QueryEscape(o.secret))
	resp, err := o.http.Do(req)
	if err != nil {
		return nil, unreachable(err, "")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthAnswer))
	if err != nil {
		return nil, unreachable(err, "")
	}
	if resp.StatusCode == http.StatusOK {
		return raw, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, RateLimited{RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	}
	// Of the answer only the code is quoted: the rest could hold anything.
	var refused struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &refused)
	switch {
	case refused.Error == "invalid_grant" && resp.StatusCode < 500:
		return nil, ErrInvalidGrant
	case oauthCode.MatchString(refused.Error):
		return nil, fmt.Errorf("%s (HTTP %d)", refused.Error, resp.StatusCode)
	}
	return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
}
