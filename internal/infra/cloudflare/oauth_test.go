package cloudflare_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
)

const (
	redirect = "https://winterflow.example.com/auth/cloudflare/callback"
	verifier = "a-verifier-of-made-up-characters-0123456789-abc"
)

func newOAuth(t *testing.T, url, secret string) *cloudflare.OAuth {
	t.Helper()
	o, err := cloudflare.NewOAuth(url, cftest.OAuthClientID, secret, redirect)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func code(t *testing.T, fake *cftest.Server, o *cloudflare.OAuth) string {
	t.Helper()
	sum := sha256.Sum256([]byte(verifier))
	q, err := fake.Allow(o.AuthorizeURL("the-state", base64.RawURLEncoding.EncodeToString(sum[:])), true)
	if err != nil || q.Get("state") != "the-state" {
		t.Fatalf("Allow = %v, %v", q, err)
	}
	return q.Get("code")
}

func TestOAuthGrant(t *testing.T) {
	fake := cftest.New(t)
	fake.AddZone("example.com")
	fake.SetTokenLife(20 * time.Minute)
	o, api, ctx := newOAuth(t, fake.OAuthURL(), cftest.OAuthClientSecret), newClient(t, fake.URL()), context.Background()
	first, err := o.Exchange(ctx, code(t, fake, o), verifier)
	if err != nil || first.Access == "" || first.Refresh == "" || first.Life != 20*time.Minute {
		t.Fatalf("Exchange: %v, life %s", err, first.Life)
	}
	if zones, err := api.Zones(ctx, first.Access); err != nil || len(zones) != 1 {
		t.Fatalf("Zones = %v, %v", zones, err)
	}
	next, err := o.Refresh(ctx, first.Refresh)
	if err != nil || next.Access == first.Access || next.Refresh == first.Refresh {
		t.Fatalf("Refresh: %v", err)
	}
	if err := o.Revoke(ctx, next.Refresh); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Refresh(ctx, next.Refresh); !errors.Is(err, cloudflare.ErrInvalidGrant) {
		t.Errorf("after Revoke: %v", err)
	}
	if err := o.Revoke(ctx, next.Refresh); err != nil {
		t.Errorf("Revoke again: %v", err)
	}
}

func TestOAuthExchangeRefused(t *testing.T) {
	fake := cftest.New(t)
	o, ctx := newOAuth(t, fake.OAuthURL(), cftest.OAuthClientSecret), context.Background()
	if _, err := o.Exchange(ctx, code(t, fake, o), "another-verifier"); !errors.Is(err, cloudflare.ErrInvalidGrant) {
		t.Errorf("another verifier: %v", err)
	}
	_, err := newOAuth(t, fake.OAuthURL(), "wrong").Exchange(ctx, code(t, fake, o), verifier)
	if err == nil || errors.Is(err, cloudflare.ErrInvalidGrant) || !strings.Contains(err.Error(), "invalid_client") {
		t.Errorf("another secret: %v", err)
	}
}

// Whatever the server answers, no secret and none of its text is in the error.
func TestOAuthAnswers(t *testing.T) {
	const good = `"token_type":"Bearer","access_token":"a-SECRET"`
	for name, c := range map[string]struct {
		status  int
		body    string
		invalid bool
		life    time.Duration // 0: an error
	}{
		"no life":                     {200, `{` + good + `}`, false, time.Hour},
		"a life in fraction":          {200, `{` + good + `,"expires_in":60.5}`, false, 60500 * time.Millisecond},
		"an endless life":             {200, `{` + good + `,"expires_in":1e300}`, false, 30 * 24 * time.Hour},
		"not JSON":                    {200, `SECRET`, false, 0},
		"no token":                    {200, `{"token_type":"bearer"}`, false, 0},
		"another type":                {200, `{"token_type":"mac","access_token":"a-SECRET"}`, false, 0},
		"a token with a line":         {200, `{"token_type":"bearer","access_token":"a-SECRET\nx"}`, false, 0},
		"a refresh token with a line": {200, `{` + good + `,"refresh_token":"SECRET\n"}`, false, 0},
		"ended":                       {400, `{"error":"invalid_grant","error_description":"SECRET"}`, true, 0},
		"an odd code":                 {400, `{"error":"SECRET <b>"}`, false, 0},
		"down":                        {503, `{"error":"invalid_grant"}`, false, 0},
		"a redirect":                  {302, ``, false, 0},
		"limited":                     {429, `{}`, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if id, secret, _ := r.BasicAuth(); id != cftest.OAuthClientID || secret != "client-SECRET%2B" {
					t.Errorf("client = %s %s", id, secret)
				}
				w.Header().Set("Retry-After", "7")
				answer(w, c.status, c.body)
			}))
			defer s.Close()
			got, err := newOAuth(t, s.URL, "client-SECRET+").Refresh(context.Background(), "refresh-SECRET")
			if (err == nil) != (c.life != 0) || got.Life != c.life || errors.Is(err, cloudflare.ErrInvalidGrant) != c.invalid {
				t.Errorf("life %s, err %v", got.Life, err)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the error quotes a secret: %v", err)
			}
			var limited cloudflare.RateLimited
			if errors.As(err, &limited) != (c.status == 429) || (c.status == 429 && limited.RetryAfter != 7*time.Second) {
				t.Errorf("err = %#v", err)
			}
		})
	}
	s := httptest.NewServer(nil)
	s.Close()
	_, err := newOAuth(t, s.URL, "x").Refresh(context.Background(), "refresh-SECRET")
	var gone cloudflare.Unreachable
	if !errors.As(err, &gone) || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("unreachable: %v", err)
	}
}

func TestNewOAuthRefuses(t *testing.T) {
	for name, c := range map[string][3]string{
		"plain http": {"http://cloudflare.example.com", "id", "secret"},
		"no id":      {"https://dash.cloudflare.com", "", "secret"},
		"no secret":  {"https://dash.cloudflare.com", "id", ""},
	} {
		if _, err := cloudflare.NewOAuth(c[0], c[1], c[2], redirect); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
