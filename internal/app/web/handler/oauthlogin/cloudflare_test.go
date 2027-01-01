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

func cloudflareHarness(t *testing.T) (*harness, *oauthprovidertest.Cloudflare) {
	t.Helper()
	cf := oauthprovidertest.NewCloudflare(t)
	return newHarnessWith(t, model.ProviderCloudflare, oauthprovidertest.New(t), cf.Client()), cf
}

// cloudflareFlow is start + callback as c, Cloudflare answering with a code
// bound to the request's PKCE challenge.
func cloudflareFlow(h *harness, cf *oauthprovidertest.Cloudflare, c *http.Client, q url.Values) (string, *http.Response) {
	h.t.Helper()
	resp := h.do(c, http.MethodGet, "/auth/oauth/cloudflare/start", q, "")
	if resp.StatusCode != http.StatusFound {
		h.t.Fatalf("start = %d, want 302", resp.StatusCode)
	}
	at, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		h.t.Fatal(err)
	}
	aq := at.Query()
	resp = h.do(c, http.MethodGet, "/auth/oauth/cloudflare/callback",
		url.Values{"code": {cf.IssueCode(aq.Get("code_challenge"))}, "state": {aq.Get("state")}}, "")
	if resp.StatusCode != http.StatusFound {
		h.t.Fatalf("callback = %d, want 302", resp.StatusCode)
	}
	return resp.Header.Get("Location"), resp
}

// The Cloudflare user id is the account, whatever its address becomes.
func TestCloudflareLoginCreatesThenSignsIn(t *testing.T) {
	h, cf := cloudflareHarness(t)
	h.open = true
	loc, resp := cloudflareFlow(h, cf, h.client(), url.Values{"return_to": {"/apps"}})
	uid := h.sessionUser(resp)
	if loc != "/apps" || uid == "" {
		t.Fatalf("redirect = %q, user %q", loc, uid)
	}
	ids := h.identities(uid)
	if len(ids) != 1 || ids[0].Provider != model.ProviderCloudflare || ids[0].Subject != "c0ffee" ||
		ids[0].Email != "user@example.test" || ids[0].Issuer != oauthprovider.CloudflareIssuerURL {
		t.Fatalf("identities = %+v", ids)
	}
	cf.Set(func(f *oauthprovidertest.Cloudflare) { f.User.Email = "new@example.test" })
	h.open = false
	_, resp = cloudflareFlow(h, cf, h.client(), nil)
	if got := h.sessionUser(resp); got != uid || h.countUsers() != 1 {
		t.Fatalf("session user = %q of %d, want %q", got, h.countUsers(), uid)
	}
}

// Cloudflare does not vouch for addresses: one never leads to an account that
// has it, nor to a new account while registration is closed.
func TestCloudflareAddressOpensNothing(t *testing.T) {
	h, cf := cloudflareHarness(t)
	h.open = true
	owner := h.passwordUser("user@example.test")
	loc, resp := cloudflareFlow(h, cf, h.client(), nil)
	if loc != "/login?error="+oauthlogin.ErrCodeAccountExists || h.sessionUser(resp) != "" {
		t.Fatalf("an address in use: %q", loc)
	}
	// An account signed in with Cloudflare that takes the address later stays
	// itself.
	cf.Set(func(f *oauthprovidertest.Cloudflare) { f.User.Email = "other@example.test" })
	_, resp = cloudflareFlow(h, cf, h.client(), nil)
	uid := h.sessionUser(resp)
	cf.Set(func(f *oauthprovidertest.Cloudflare) { f.User.Email = "user@example.test" })
	if _, resp = cloudflareFlow(h, cf, h.client(), nil); uid == "" || uid == owner.ID || h.sessionUser(resp) != uid {
		t.Fatalf("user %q, want %q", h.sessionUser(resp), uid)
	}
	cf.Set(func(f *oauthprovidertest.Cloudflare) { f.User.ID, f.User.Email = "beef", "third@example.test" })
	h.open = false
	loc, resp = cloudflareFlow(h, cf, h.client(), nil)
	if loc != "/login?error="+oauthlogin.ErrCodeRegistrationClosed || h.sessionUser(resp) != "" {
		t.Fatalf("registration closed: %q", loc)
	}
}

func TestCloudflareLinkToSignedInUser(t *testing.T) {
	h, cf := cloudflareHarness(t)
	u := h.passwordUser("pat@example.test")
	loc, _ := cloudflareFlow(h, cf, h.signedIn(u.ID), url.Values{"mode": {"link"}, "return_to": {"/settings/account"}})
	if ids := h.identities(u.ID); loc != "/settings/account" || len(ids) != 1 || ids[0].Subject != "c0ffee" {
		t.Fatalf("redirect %q, identities %+v", loc, ids)
	}
}

func TestCloudflareFailuresSignNobodyIn(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*oauthprovidertest.Cloudflare)
		code   string
	}{
		"token refused": {func(f *oauthprovidertest.Cloudflare) { f.TokenError = "invalid_grant" }, oauthlogin.ErrCodeProvider},
		"user refused":  {func(f *oauthprovidertest.Cloudflare) { f.UserStatus = http.StatusForbidden }, oauthlogin.ErrCodeProvider},
		"no address":    {func(f *oauthprovidertest.Cloudflare) { f.User.Email = "" }, oauthlogin.ErrCodeEmailRequired},
	} {
		h, cf := cloudflareHarness(t)
		h.open = true
		cf.Set(tc.change)
		loc, resp := cloudflareFlow(h, cf, h.client(), nil)
		if loc != "/login?error="+tc.code || h.sessionUser(resp) != "" || h.countUsers() != 0 {
			t.Errorf("%s: redirect %q", name, loc)
		}
	}
}
