package oauthprovider_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/oauthprovider"
	"winterflow/internal/infra/oauthprovider/oauthprovidertest"
)

func TestGitHubAuthURL(t *testing.T) {
	c := oauthprovider.NewGitHubClient("cid", "secret", nil)
	raw, err := c.AuthURL(context.Background(), "st", "nonce", "chal", "https://wf.example.test/auth/oauth/github/callback")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme+"://"+u.Host+u.Path != "https://github.com/login/oauth/authorize" {
		t.Fatalf("endpoint = %s", raw)
	}
	q := u.Query()
	for k, want := range map[string]string{
		"client_id": "cid", "state": "st", "scope": "read:user user:email",
		"code_challenge": "chal", "code_challenge_method": "S256",
		"redirect_uri": "https://wf.example.test/auth/oauth/github/callback",
	} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	if !c.UsesPKCE() || c.TrustsEmail() || c.IssuerURL() != oauthprovider.GitHubIssuerURL {
		t.Error("UsesPKCE/TrustsEmail/IssuerURL")
	}
	if _, err := c.UserInfo(context.Background(), "tok"); !errors.Is(err, model.ErrNoUserInfo) {
		t.Errorf("UserInfo err = %v, want ErrNoUserInfo", err)
	}
}

func TestGitHubExchangeAndIdentify(t *testing.T) {
	ctx := context.Background()
	g := oauthprovidertest.NewGitHub(t)
	c := g.Client()
	verifier := "verifier-verifier-verifier-verifier-verifier"
	signIn := func() (model.ProviderClaims, error) {
		t.Helper()
		toks, err := c.Exchange(ctx, g.IssueCode(oauthprovider.PKCEChallenge(verifier)), verifier, "https://cb", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return c.Identify(ctx, toks, "", time.Now())
	}

	cl, err := signIn()
	if err != nil {
		t.Fatal(err)
	}
	if cl.Subject != "4242" || cl.Email != "user@example.test" || !cl.EmailVerified || cl.Name != "Octo Cat" {
		t.Fatalf("claims = %+v", cl)
	}

	// The primary address decides, even when another is verified; no name
	// falls back to the login.
	g.Set(func(g *oauthprovidertest.GitHub) {
		g.Name = ""
		g.Emails = []oauthprovidertest.GitHubEmail{
			{Email: "other@example.test", Verified: true},
			{Email: "primary@example.test", Primary: true, Verified: false},
		}
	})
	cl, err = signIn()
	if err != nil {
		t.Fatal(err)
	}
	if cl.Email != "primary@example.test" || cl.EmailVerified || cl.Name != "octo" {
		t.Fatalf("claims = %+v", cl)
	}

	// No primary address: no email.
	g.Set(func(g *oauthprovidertest.GitHub) { g.Emails = nil })
	if cl, err = signIn(); err != nil || cl.Email != "" {
		t.Fatalf("claims = %+v, err %v", cl, err)
	}
}

func TestGitHubExchangeRejections(t *testing.T) {
	ctx := context.Background()
	g := oauthprovidertest.NewGitHub(t)
	c := g.Client()
	verifier := "verifier-verifier-verifier-verifier-verifier"

	// A wrong verifier (GitHub: 200 with an error field).
	if _, err := c.Exchange(ctx, g.IssueCode(oauthprovider.PKCEChallenge(verifier)), "wrong", "https://cb", time.Now()); err == nil ||
		!strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("wrong verifier: err = %v", err)
	}
	// An unknown code.
	if _, err := c.Exchange(ctx, "nope", verifier, "https://cb", time.Now()); err == nil {
		t.Fatal("unknown code accepted")
	}
	// A wrong secret.
	bad := oauthprovider.NewGitHubClientAt(oauthprovider.GitHubEndpoints{
		AuthorizeURL: g.Server.URL, TokenURL: g.Server.URL + "/login/oauth/access_token", APIURL: g.Server.URL + "/api",
	}, g.ClientID, "wrong", nil)
	if _, err := bad.Exchange(ctx, g.IssueCode(oauthprovider.PKCEChallenge(verifier)), verifier, "https://cb", time.Now()); err == nil {
		t.Fatal("wrong secret accepted")
	}
	// An access token GitHub does not know.
	if _, err := c.Identify(ctx, model.ProviderTokens{AccessToken: "gho_unknown"}, "", time.Now()); err == nil {
		t.Fatal("unknown access token accepted")
	}
	if _, err := c.Identify(ctx, model.ProviderTokens{}, "", time.Now()); err == nil {
		t.Fatal("no access token accepted")
	}
	// A user without an id.
	g.Set(func(g *oauthprovidertest.GitHub) { g.ID = 0 })
	toks, err := c.Exchange(ctx, g.IssueCode(oauthprovider.PKCEChallenge(verifier)), verifier, "https://cb", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Identify(ctx, toks, "", time.Now()); err == nil {
		t.Fatal("user without id accepted")
	}
}

// TestGitHubBrokenAnswers: whatever GitHub (or the network) answers that
// is not a usable token or document fails the step, never yields claims.
func TestGitHubBrokenAnswers(t *testing.T) {
	ctx := context.Background()
	answer := func(body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	at := func(token, api string) *oauthprovider.GitHubClient {
		return oauthprovider.NewGitHubClientAt(oauthprovider.GitHubEndpoints{AuthorizeURL: "https://x", TokenURL: token, APIURL: api}, "id", "s", nil)
	}
	toks := model.ProviderTokens{AccessToken: "tok"}
	for name, url := range map[string]string{
		"not json": answer("<html>"), "no access token": answer(`{"token_type":"bearer"}`),
		"unreachable": closed.URL, "bad url": "http://bad\x7f",
	} {
		if _, err := at(url, "").Exchange(ctx, "c", "v", "https://cb", time.Now()); err == nil {
			t.Errorf("exchange, %s: accepted", name)
		}
	}
	for name, url := range map[string]string{
		"not json": answer("<html>"), "unreachable": closed.URL, "bad url": "http://bad\x7f",
	} {
		if _, err := at("", url).Identify(ctx, toks, "", time.Now()); err == nil {
			t.Errorf("identify, %s: accepted", name)
		}
	}

	// /user answers, /user/emails fails.
	g := oauthprovidertest.NewGitHub(t)
	g.Set(func(g *oauthprovidertest.GitHub) { g.EmailsStatus = http.StatusForbidden })
	c := g.Client()
	verifier := "verifier-verifier-verifier-verifier-verifier"
	tk, err := c.Exchange(ctx, g.IssueCode(oauthprovider.PKCEChallenge(verifier)), verifier, "https://cb", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Identify(ctx, tk, "", time.Now()); err == nil || !strings.Contains(err.Error(), "/user/emails") {
		t.Fatalf("emails refused: err = %v", err)
	}
}
