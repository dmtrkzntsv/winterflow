package oauthprovider_test

import (
	"context"
	"errors"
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

const cfVerifier = "verifier-verifier-verifier-verifier-verifier"

func TestCloudflareAuthURL(t *testing.T) {
	c := oauthprovider.NewCloudflareClient("cid", "secret", nil)
	raw, err := c.AuthURL(context.Background(), "st", "nonce", "chal", "https://wf.example.test/auth/oauth/cloudflare/callback")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme+"://"+u.Host+u.Path != "https://dash.cloudflare.com/oauth2/auth" {
		t.Fatalf("endpoint = %s", raw)
	}
	q := u.Query()
	// The scope reads who the person is and nothing of their accounts.
	for k, want := range map[string]string{
		"response_type": "code", "client_id": "cid", "state": "st", "scope": "user-details.read",
		"code_challenge": "chal", "code_challenge_method": "S256",
		"redirect_uri": "https://wf.example.test/auth/oauth/cloudflare/callback",
	} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	if !c.UsesPKCE() || c.IssuerURL() != oauthprovider.CloudflareIssuerURL {
		t.Error("UsesPKCE/IssuerURL")
	}
	if _, err := c.UserInfo(context.Background(), "tok"); !errors.Is(err, model.ErrNoUserInfo) {
		t.Errorf("UserInfo err = %v, want ErrNoUserInfo", err)
	}
}

func TestCloudflareExchangeAndIdentify(t *testing.T) {
	ctx := context.Background()
	f := oauthprovidertest.NewCloudflare(t)
	c := f.Client()
	toks, err := c.Exchange(ctx, f.IssueCode(oauthprovider.PKCEChallenge(cfVerifier)), cfVerifier, "https://cb", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cl, err := c.Identify(ctx, toks, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Cloudflare does not say that the address is verified.
	if cl != (model.ProviderClaims{Subject: "c0ffee", Email: "user@example.test", Name: "Una User"}) {
		t.Fatalf("claims = %+v", cl)
	}
	for name, change := range map[string]func(*oauthprovidertest.Cloudflare){
		"no id":     func(f *oauthprovidertest.Cloudflare) { f.User.ID = "" },
		"suspended": func(f *oauthprovidertest.Cloudflare) { f.User.ID, f.User.Suspended = "c0ffee", true },
		"forbidden": func(f *oauthprovidertest.Cloudflare) { f.User.Suspended, f.UserStatus = false, http.StatusForbidden },
	} {
		f := oauthprovidertest.NewCloudflare(t)
		f.Set(change)
		c := f.Client()
		toks, err := c.Exchange(ctx, f.IssueCode(oauthprovider.PKCEChallenge(cfVerifier)), cfVerifier, "https://cb", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if cl, err := c.Identify(ctx, toks, "", time.Now()); err == nil {
			t.Errorf("%s: accepted as %+v", name, cl)
		}
	}
}

func TestCloudflareRejections(t *testing.T) {
	ctx := context.Background()
	f := oauthprovidertest.NewCloudflare(t)
	c := f.Client()
	code := func() string { return f.IssueCode(oauthprovider.PKCEChallenge(cfVerifier)) }
	if _, err := c.Exchange(ctx, code(), "wrong", "https://cb", time.Now()); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("wrong verifier: %v", err)
	}
	if _, err := c.Exchange(ctx, "nope", cfVerifier, "https://cb", time.Now()); err == nil {
		t.Error("unknown code accepted")
	}
	if _, err := f.ClientWith("wrong").Exchange(ctx, code(), cfVerifier, "https://cb", time.Now()); err == nil || !strings.Contains(err.Error(), "invalid_client") {
		t.Errorf("wrong secret: %v", err)
	}
	for _, token := range []string{"", "unknown"} {
		if _, err := c.Identify(ctx, model.ProviderTokens{AccessToken: token}, "", time.Now()); err == nil {
			t.Errorf("access token %q accepted", token)
		}
	}
}

// TestCloudflareBrokenAnswers: an answer that is not a usable token or user
// fails the step, never yields claims.
func TestCloudflareBrokenAnswers(t *testing.T) {
	ctx := context.Background()
	answer := func(body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for name, at := range map[string]string{
		"not json": answer("<html>"), "empty": answer("{}"), "unreachable": closed.URL, "bad url": "http://bad\x7f",
	} {
		c := oauthprovider.NewCloudflareClientAt(oauthprovider.CloudflareEndpoints{AuthorizeURL: "https://x", TokenURL: at, APIURL: at}, "id", "s", nil)
		if _, err := c.Exchange(ctx, "c", "v", "https://cb", time.Now()); err == nil {
			t.Errorf("exchange, %s: accepted", name)
		}
		if _, err := c.Identify(ctx, model.ProviderTokens{AccessToken: "tok"}, "", time.Now()); err == nil {
			t.Errorf("identify, %s: accepted", name)
		}
	}
}
