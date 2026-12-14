package oauthlogin_test

import (
	"net/http"
	"net/url"
	"testing"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/oauthlogin"
	"winterflow/internal/infra/oauthprovider"
	"winterflow/internal/infra/oauthprovider/oauthprovidertest"
)

// githubHarness is the sign-in routes with GitHub (a fake github.com) in
// the github slot.
func githubHarness(t *testing.T) (*harness, *oauthprovidertest.GitHub) {
	t.Helper()
	gh := oauthprovidertest.NewGitHub(t)
	return newHarnessWith(t, model.ProviderGitHub, oauthprovidertest.New(t), gh.Client()), gh
}

// githubFlow is start + callback as c, GitHub answering with a code bound
// to the request's PKCE challenge.
func githubFlow(h *harness, gh *oauthprovidertest.GitHub, c *http.Client, q url.Values) (string, *http.Response) {
	h.t.Helper()
	aq := h.start(c, q)
	if aq.Get("code_challenge") == "" || aq.Get("code_challenge_method") != "S256" {
		h.t.Fatalf("authorization request without a PKCE challenge: %v", aq)
	}
	code := gh.IssueCode(aq.Get("code_challenge"))
	resp := h.do(c, http.MethodGet, "/auth/oauth/github/callback", url.Values{"code": {code}, "state": {aq.Get("state")}}, "")
	if resp.StatusCode != http.StatusFound {
		h.t.Fatalf("callback = %d, want 302", resp.StatusCode)
	}
	return resp.Header.Get("Location"), resp
}

func TestGitHubLoginCreatesThenSignsIn(t *testing.T) {
	h, gh := githubHarness(t)
	h.open = true

	loc, resp := githubFlow(h, gh, h.client(), url.Values{"return_to": {"/apps"}})
	if loc != "/apps" {
		t.Fatalf("redirect = %q, want /apps", loc)
	}
	uid := h.sessionUser(resp)
	if uid == "" {
		t.Fatal("no session")
	}
	ids := h.identities(uid)
	if len(ids) != 1 || ids[0].Provider != model.ProviderGitHub || ids[0].Subject != "4242" ||
		ids[0].Email != "user@example.test" || ids[0].Issuer != oauthprovider.GitHubIssuerURL {
		t.Fatalf("identities = %+v", ids)
	}

	// The same GitHub account later, with another primary address: the
	// same user, the new address recorded.
	gh.Set(func(g *oauthprovidertest.GitHub) {
		g.Emails = []oauthprovidertest.GitHubEmail{{Email: "new@example.test", Primary: true, Verified: true}}
	})
	_, resp = githubFlow(h, gh, h.client(), nil)
	if got := h.sessionUser(resp); got != uid {
		t.Fatalf("session user = %q, want %q", got, uid)
	}
	if n := h.countUsers(); n != 1 {
		t.Fatalf("users = %d, want 1", n)
	}
	if ids := h.identities(uid); ids[0].Email != "new@example.test" {
		t.Fatalf("identity email = %q", ids[0].Email)
	}
}

func TestGitHubLoginUnverifiedPrimaryRefused(t *testing.T) {
	h, gh := githubHarness(t)
	h.open = true
	gh.Set(func(g *oauthprovidertest.GitHub) {
		g.Emails = []oauthprovidertest.GitHubEmail{
			{Email: "verified@example.test", Verified: true},
			{Email: "primary@example.test", Primary: true},
		}
	})
	loc, resp := githubFlow(h, gh, h.client(), nil)
	if want := "/login?error=" + oauthlogin.ErrCodeEmailUnverified; loc != want {
		t.Fatalf("redirect = %q, want %q", loc, want)
	}
	if h.sessionUser(resp) != "" || h.countUsers() != 0 {
		t.Fatal("an unverified address signed in or created an account")
	}
}

func TestGitHubLoginExistingAddressRefused(t *testing.T) {
	h, gh := githubHarness(t)
	h.open = true
	h.passwordUser("user@example.test")
	loc, resp := githubFlow(h, gh, h.client(), nil)
	if want := "/login?error=" + oauthlogin.ErrCodeAccountExists; loc != want {
		t.Fatalf("redirect = %q, want %q", loc, want)
	}
	if h.sessionUser(resp) != "" {
		t.Fatal("signed in to an account by its address")
	}
}

func TestGitHubLinkToSignedInUser(t *testing.T) {
	h, gh := githubHarness(t)
	u := h.passwordUser("pat@example.test")
	c := h.signedIn(u.ID)
	resp := h.do(c, http.MethodGet, "/auth/oauth/github/start", url.Values{"mode": {"link"}, "return_to": {"/settings/account"}}, "")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("start = %d", resp.StatusCode)
	}
	at, _ := url.Parse(resp.Header.Get("Location"))
	aq := at.Query()
	resp = h.do(c, http.MethodGet, "/auth/oauth/github/callback",
		url.Values{"code": {gh.IssueCode(aq.Get("code_challenge"))}, "state": {aq.Get("state")}}, "")
	if loc := resp.Header.Get("Location"); loc != "/settings/account" {
		t.Fatalf("redirect = %q", loc)
	}
	if ids := h.identities(u.ID); len(ids) != 1 || ids[0].Provider != model.ProviderGitHub || ids[0].Subject != "4242" {
		t.Fatalf("identities = %+v", ids)
	}
}

func TestGitHubTokenErrorIsProviderError(t *testing.T) {
	h, gh := githubHarness(t)
	h.open = true
	gh.Set(func(g *oauthprovidertest.GitHub) { g.TokenError = "bad_verification_code" })
	loc, _ := githubFlow(h, gh, h.client(), nil)
	if want := "/login?error=" + oauthlogin.ErrCodeProvider; loc != want {
		t.Fatalf("redirect = %q, want %q", loc, want)
	}
	// The token comes, the user cannot be read.
	gh.Set(func(g *oauthprovidertest.GitHub) { g.TokenError, g.EmailsStatus = "", http.StatusForbidden })
	loc, resp := githubFlow(h, gh, h.client(), nil)
	if want := "/login?error=" + oauthlogin.ErrCodeProvider; loc != want || h.sessionUser(resp) != "" {
		t.Fatalf("redirect = %q, want %q", loc, want)
	}
}
