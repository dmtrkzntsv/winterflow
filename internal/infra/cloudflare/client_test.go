package cloudflare_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
)

const secretToken = "cf-SECRET-0123456789abcdef"

func newClient(t *testing.T, url string) *cloudflare.Client {
	t.Helper()
	c, err := cloudflare.New(url)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// stub serves one handler and returns a client of it.
func stub(t *testing.T, h http.HandlerFunc) *cloudflare.Client {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return newClient(t, s.URL+"/client/v4")
}

func answer(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func TestZonesPages(t *testing.T) {
	fake := cftest.New(t)
	for i := range 51 {
		fake.AddZone(fmt.Sprintf("z%02d.example.com", i))
	}
	var requests atomic.Int32
	fake.OnRequest(func(method, path string) {
		if method == http.MethodGet && path == "/zones" {
			requests.Add(1)
		}
	})
	zones, err := newClient(t, fake.URL()).Zones(context.Background(), fake.Token)
	if err != nil {
		t.Fatal(err)
	}
	if len(zones) != 51 || requests.Load() != 2 {
		t.Fatalf("zones = %d in %d requests", len(zones), requests.Load())
	}
	z := zones[50]
	if z.ID == "" || z.Name != "z50.example.com" || z.Status != "active" || z.AccountID == "" || z.AccountName == "" {
		t.Fatalf("zone = %+v", z)
	}
}

func TestFindTunnelIgnoresSimilarNames(t *testing.T) {
	ctx := context.Background()
	fake := cftest.New(t)
	c := newClient(t, fake.URL())
	if _, err := c.CreateTunnel(ctx, fake.Token, fake.AccountID, "winterflow-aa11-old"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.FindTunnel(ctx, fake.Token, fake.AccountID, "winterflow-aa11"); !errors.Is(err, cloudflare.ErrNotFound) {
		t.Fatalf("similar name only: err = %v", err)
	}
	id, err := c.CreateTunnel(ctx, fake.Token, fake.AccountID, "winterflow-aa11")
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.FindTunnel(ctx, fake.Token, fake.AccountID, "winterflow-aa11")
	if err != nil || got != id {
		t.Fatalf("find = %q, %v; want %q", got, err, id)
	}
	if err := c.DeleteTunnel(ctx, fake.Token, fake.AccountID, id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.FindTunnel(ctx, fake.Token, fake.AccountID, "winterflow-aa11"); !errors.Is(err, cloudflare.ErrNotFound) {
		t.Fatalf("deleted: err = %v", err)
	}
	if err := c.DeleteTunnel(ctx, fake.Token, fake.AccountID, id); err != nil {
		t.Fatalf("second delete: %v", err)
	}
}

func TestPutConfigEndsWithCatchAll(t *testing.T) {
	ctx := context.Background()
	fake := cftest.New(t)
	c := newClient(t, fake.URL())
	id, err := c.CreateTunnel(ctx, fake.Token, fake.AccountID, "winterflow-aa11")
	if err != nil {
		t.Fatal(err)
	}
	if rules, err := c.GetConfig(ctx, fake.Token, fake.AccountID, id); err != nil || len(rules) != 0 {
		t.Fatalf("never configured = %v, %v", rules, err)
	}
	in := []cloudflare.Rule{{Hostname: "blog.example.com", Service: "http://127.0.0.1:20000"}}
	if err := c.PutConfig(ctx, fake.Token, fake.AccountID, id, in); err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(in), cloudflare.Rule{Service: "http_status:404"})
	stored := fake.Config(id)
	if len(stored) != 2 || stored[0].Hostname != want[0].Hostname || stored[1].Hostname != "" || stored[1].Service != want[1].Service {
		t.Fatalf("stored = %+v", stored)
	}
	got, err := c.GetConfig(ctx, fake.Token, fake.AccountID, id)
	if err != nil || !slices.Equal(got, in) {
		t.Fatalf("get = %+v, %v", got, err)
	}
	// No routes: the catch-all alone.
	if err := c.PutConfig(ctx, fake.Token, fake.AccountID, id, nil); err != nil {
		t.Fatal(err)
	}
	if stored := fake.Config(id); len(stored) != 1 || stored[0].Service != "http_status:404" {
		t.Fatalf("empty = %+v", stored)
	}
}

func TestRecords(t *testing.T) {
	ctx := context.Background()
	fake := cftest.New(t)
	zone := fake.AddZone("example.com")
	c := newClient(t, fake.URL())
	a := fake.AddRecord(zone, model.DNSRecord{Type: "A", Name: "blog.example.com", Content: "203.0.113.7"})
	fake.AddRecord(zone, model.DNSRecord{Type: "TXT", Name: "blog.example.com", Content: "hello"})
	fake.AddRecord(zone, model.DNSRecord{Type: "A", Name: "www.blog.example.com", Content: "203.0.113.7"})
	got, err := c.Records(ctx, fake.Token, zone, "blog.example.com")
	if err != nil || len(got) != 1 || got[0] != a {
		t.Fatalf("records = %+v, %v; want %+v", got, err, a)
	}
	want := model.DNSRecord{
		Type: "CNAME", Name: "blog.example.com", Content: "abc.cfargotunnel.com",
		Proxied: true, Comment: "Managed by Winterflow (aa11)",
	}
	if _, err := c.CreateRecord(ctx, fake.Token, zone, want); !errors.Is(err, cloudflare.ErrConflict) {
		t.Fatalf("beside an A record: err = %v", err)
	}
	made, err := c.ReplaceRecords(ctx, fake.Token, zone, []string{a.ID}, want)
	if err != nil {
		t.Fatal(err)
	}
	if made.ID == "" || made.ModifiedOn == "" || made.Content != want.Content || !made.Proxied || made.Comment != want.Comment {
		t.Fatalf("made = %+v", made)
	}
	if err := c.DeleteRecord(ctx, fake.Token, zone, made.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteRecord(ctx, fake.Token, zone, made.ID); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if left := fake.Records(zone); len(left) != 2 {
		t.Fatalf("left = %+v", left)
	}
}

func TestTunnelToken(t *testing.T) {
	ctx := context.Background()
	fake := cftest.New(t)
	c := newClient(t, fake.URL())
	if err := c.TunnelsReadable(ctx, fake.Token, fake.AccountID); err != nil {
		t.Fatal(err)
	}
	id, err := c.CreateTunnel(ctx, fake.Token, fake.AccountID, "winterflow-aa11")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := c.TunnelToken(ctx, fake.Token, fake.AccountID, id)
	if err != nil || tok == "" {
		t.Fatalf("token = %q, %v", tok, err)
	}
	fake.Permit(cftest.PermTunnelEdit, false)
	if err := c.TunnelsReadable(ctx, fake.Token, fake.AccountID); !errors.Is(err, cloudflare.ErrForbidden) {
		t.Fatalf("err = %v", err)
	}
}

func TestErrorsAreTyped(t *testing.T) {
	fail := func(code int, msg string) string {
		return fmt.Sprintf(`{"success":false,"errors":[{"code":%d,"message":%q}],"result":null}`, code, msg)
	}
	tests := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		is         error
		limited    time.Duration
		uncertain  bool // for a write; a read never is
		text       string
	}{
		{name: "unauthorized", status: 401, body: fail(1000, "Invalid API Token"), is: cloudflare.ErrUnauthorized},
		{name: "forbidden", status: 403, body: fail(10000, "Authentication error"), is: cloudflare.ErrForbidden},
		{name: "not found", status: 404, body: fail(81044, "Record does not exist."), is: cloudflare.ErrNotFound},
		{name: "81053", status: 400, body: fail(81053, "exists"), is: cloudflare.ErrConflict},
		{name: "81057", status: 400, body: fail(81057, "exists"), is: cloudflare.ErrConflict},
		{name: "81058", status: 400, body: fail(81058, "identical"), is: cloudflare.ErrConflict},
		{name: "429", status: 429, retryAfter: "7", body: fail(971, "slow down"), limited: 7 * time.Second},
		{name: "429 without a time", status: 429, body: "slow down", limited: time.Minute},
		{name: "429 for a day", status: 429, retryAfter: "86400", limited: time.Hour},
		{name: "500", status: 500, body: fail(1, "boom"), uncertain: true, text: "boom"},
		{name: "502 page", status: 502, body: "<html>secret page</html>", uncertain: true, text: "502"},
		{name: "other", status: 400, body: fail(9999, "bad\n thing https://example.com/x"), text: "bad thing"},
		{name: "not success", status: 200, body: fail(9999, "refused"), text: "refused"},
		{name: "redirect", status: 302, text: "302"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := stub(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				answer(w, tt.status, tt.body)
			})
			ctx := context.Background()
			_, readErr := c.TunnelToken(ctx, secretToken, "acc", "tun")
			_, writeErr := c.CreateTunnel(ctx, secretToken, "acc", "name")
			for kind, err := range map[string]error{"read": readErr, "write": writeErr} {
				if err == nil {
					t.Fatalf("%s: no error", kind)
				}
				if tt.is != nil && !errors.Is(err, tt.is) {
					t.Errorf("%s: err = %v, want %v", kind, err, tt.is)
				}
				var rl cloudflare.RateLimited
				if got := errors.As(err, &rl); got != (tt.limited != 0) || rl.RetryAfter != tt.limited {
					t.Errorf("%s: rate limited = %v %v", kind, got, rl.RetryAfter)
				}
				var u cloudflare.Uncertain
				if got := errors.As(err, &u); got != (tt.uncertain && kind == "write") {
					t.Errorf("%s: uncertain = %v (%v)", kind, got, err)
				}
				if tt.text != "" && !strings.Contains(err.Error(), tt.text) {
					t.Errorf("%s: err = %q, want %q in it", kind, err, tt.text)
				}
				if s := err.Error(); strings.Contains(s, "secret page") || strings.Contains(s, "https://example.com") {
					t.Errorf("%s: err quotes too much: %q", kind, s)
				}
			}
		})
	}
}

func TestLostAnswerIsUncertain(t *testing.T) {
	ctx := context.Background()
	t.Run("connection lost after the work", func(t *testing.T) {
		fake := cftest.New(t)
		zone := fake.AddZone("example.com")
		c := newClient(t, fake.URL())
		fake.DropAnswer("POST /zones/", 1)
		_, err := c.CreateRecord(ctx, fake.Token, zone, model.DNSRecord{Type: "CNAME", Name: "blog.example.com", Content: "abc.cfargotunnel.com"})
		var u cloudflare.Uncertain
		if !errors.As(err, &u) || u.Err == nil {
			t.Fatalf("err = %v", err)
		}
		if got := fake.Records(zone); len(got) != 1 {
			t.Fatalf("the work was not done: %+v", got)
		}
	})
	t.Run("no answer at all", func(t *testing.T) {
		c := stub(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
		err := c.DeleteRecord(ctx, secretToken, "zone", "rec")
		if !errors.As(err, new(cloudflare.Uncertain)) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("timed out", func(t *testing.T) {
		release := make(chan struct{})
		c := stub(t, func(http.ResponseWriter, *http.Request) { <-release })
		t.Cleanup(func() { close(release) })
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		err := c.PutConfig(short, secretToken, "acc", "tun", nil)
		if !errors.As(err, new(cloudflare.Uncertain)) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		short, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_, err = c.Zones(short, secretToken)
		if err == nil || errors.As(err, new(cloudflare.Uncertain)) {
			t.Fatalf("read: err = %v", err)
		}
	})
	t.Run("unreadable success", func(t *testing.T) {
		for _, body := range []string{"not json", `{"success":true,"result":null}`, `{"success":true,"result":{}}`} {
			c := stub(t, func(w http.ResponseWriter, r *http.Request) { answer(w, 200, body) })
			_, err := c.CreateTunnel(ctx, secretToken, "acc", "name")
			if !errors.As(err, new(cloudflare.Uncertain)) {
				t.Errorf("%s: err = %v", body, err)
			}
		}
	})
}

func TestNoRedirects(t *testing.T) {
	var followed atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Store(true)
		answer(w, 200, `{"success":true,"result":[]}`)
	}))
	defer other.Close()
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	if _, err := c.Zones(context.Background(), secretToken); err == nil {
		t.Fatal("no error")
	}
	if followed.Load() {
		t.Fatal("redirect followed")
	}
}

func TestAnswerCap(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		answer(w, 200, `{"success":true,"result":"`+strings.Repeat("x", 8<<20)+`"}`)
	})
	_, err := c.TunnelToken(context.Background(), secretToken, "acc", "tun")
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v", err)
	}
	err = c.PutConfig(context.Background(), secretToken, "acc", "tun", nil)
	if !errors.As(err, new(cloudflare.Uncertain)) {
		t.Fatalf("write: err = %v", err)
	}
}

func TestErrorNeverHasToken(t *testing.T) {
	for name, pad := range map[string]int{"short": 0, "across the cut": 285} {
		for _, status := range []int{400, 401, 403, 404, 500} {
			c := stub(t, func(w http.ResponseWriter, r *http.Request) {
				msg := strings.Repeat("a", pad) + " " + r.Header.Get("Authorization")
				answer(w, status, fmt.Sprintf(`{"success":false,"errors":[{"code":1,"message":%q}]}`, msg))
			})
			_, err := c.CreateTunnel(context.Background(), secretToken, "acc", "name")
			if err == nil || strings.Contains(err.Error(), "cf-SEC") {
				t.Errorf("%s %d: err = %v", name, status, err)
			}
		}
	}
}

// An id is one path segment: it must not steer the token to another endpoint.
func TestIDsStayInTheirSegment(t *testing.T) {
	var path atomic.Value
	var requests atomic.Int32
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		path.Store(r.URL.EscapedPath())
		answer(w, 200, `{"success":true,"result":"tok"}`)
	})
	ctx := context.Background()
	if _, err := c.TunnelToken(ctx, secretToken, "../zones?x=", "t"); err != nil {
		t.Fatal(err)
	}
	if got := path.Load(); got != "/client/v4/accounts/..%2Fzones%3Fx=/cfd_tunnel/t/token" {
		t.Fatalf("path = %v", got)
	}
	for _, id := range []string{"", ".", ".."} {
		if err := c.DeleteRecord(ctx, secretToken, "zone", id); err == nil || errors.Is(err, cloudflare.ErrNotFound) {
			t.Errorf("%q: err = %v", id, err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestNewRefusesPlainHTTP(t *testing.T) {
	for _, ok := range []string{
		"https://api.cloudflare.com/client/v4",
		"http://127.0.0.1:8080/client/v4", "http://localhost:1", "http://[::1]:1",
	} {
		if _, err := cloudflare.New(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "http://api.example.com/client/v4", "http://203.0.113.7", "ftp://127.0.0.1",
		"https://", "https://user:pw@api.example.com", "https://api.example.com/v4?x=1", "https://api.example.com/v4#f",
	} {
		if _, err := cloudflare.New(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A 404 that is not Cloudflare's own (a proxy, a wrong base URL) says
// nothing about the resource: a delete must not read it as done.
func TestForeignNotFoundIsNotGone(t *testing.T) {
	ctx := context.Background()
	for _, body := range []string{"<html>not found</html>", `{"message":"no route"}`, ""} {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) { answer(w, 404, body) })
		for name, err := range map[string]error{
			"record": c.DeleteRecord(ctx, secretToken, "zone", "rec"),
			"tunnel": c.DeleteTunnel(ctx, secretToken, "acc", "tun"),
		} {
			if err == nil || errors.Is(err, cloudflare.ErrNotFound) {
				t.Errorf("%s %q: err = %v", name, body, err)
			}
		}
	}
}

func TestDeleteCascadesAndRecordsHaveAutomaticTTL(t *testing.T) {
	ctx := context.Background()
	var seen []string
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		answer(w, 200, `{"success":true,"result":{"id":"r1"}}`)
	})
	if err := c.DeleteTunnel(ctx, secretToken, "acc", "tun"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateRecord(ctx, secretToken, "zone", model.DNSRecord{Type: "CNAME", Name: "a.example.com", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "DELETE /client/v4/accounts/acc/cfd_tunnel/tun?cascade=true " || !strings.Contains(seen[1], `"ttl":1`) {
		t.Fatalf("seen = %q", seen)
	}
}

// A 2xx that says neither "done" nor why not leaves a change unknown.
func TestSuccessNotSaidIsUncertain(t *testing.T) {
	ctx := context.Background()
	for _, body := range []string{`{}`, `null`, `{"status":"ok"}`, `{"success":false}`} {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) { answer(w, 200, body) })
		if err := c.PutConfig(ctx, secretToken, "acc", "tun", nil); !errors.As(err, new(cloudflare.Uncertain)) {
			t.Errorf("write %s: err = %v", body, err)
		}
		_, err := c.GetConfig(ctx, secretToken, "acc", "tun")
		if err == nil || errors.As(err, new(cloudflare.Uncertain)) {
			t.Errorf("read %s: err = %v", body, err)
		}
	}
}

func TestServerErrorWithConflictCodeIsUncertain(t *testing.T) {
	for _, code := range []int{81053, 81057, 81058} {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) {
			answer(w, 500, fmt.Sprintf(`{"success":false,"errors":[{"code":%d,"message":"exists"}]}`, code))
		})
		_, err := c.CreateRecord(context.Background(), secretToken, "zone", model.DNSRecord{})
		if !errors.As(err, new(cloudflare.Uncertain)) || errors.Is(err, cloudflare.ErrConflict) {
			t.Errorf("%d: err = %v", code, err)
		}
	}
}

func TestNotFoundNeedsACode(t *testing.T) {
	for _, body := range []string{
		`{"success":false,"errors":[{}]}`, `{"errors":[{"message":"no route"}]}`, `{"errors":["no route"]}`,
	} {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) { answer(w, 404, body) })
		if err := c.DeleteRecord(context.Background(), secretToken, "zone", "rec"); err == nil {
			t.Errorf("%s: read as gone", body)
		}
	}
}

func TestTokenCodesAreUnauthorized(t *testing.T) {
	ctx := context.Background()
	for _, status := range []int{200, 400, 403, 404} {
		for _, code := range []int{1000, 6003, 9109} {
			c := stub(t, func(w http.ResponseWriter, r *http.Request) {
				answer(w, status, fmt.Sprintf(`{"success":false,"errors":[{"code":1,"message":"first"},{"code":%d}]}`, code))
			})
			err := c.DeleteRecord(ctx, secretToken, "zone", "rec")
			if !errors.Is(err, cloudflare.ErrUnauthorized) || errors.As(err, new(cloudflare.Uncertain)) {
				t.Errorf("%d code %d: err = %v", status, code, err)
			}
		}
	}
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		answer(w, 500, `{"success":false,"errors":[{"code":1000,"message":"x"}]}`)
	})
	err := c.DeleteRecord(ctx, secretToken, "zone", "rec")
	if errors.Is(err, cloudflare.ErrUnauthorized) || !errors.As(err, new(cloudflare.Uncertain)) {
		t.Errorf("500: err = %v", err)
	}
}

func TestRevokedVariants(t *testing.T) {
	for name, revoke := range map[string]func(*cftest.Server){
		"401":            func(s *cftest.Server) { s.Revoke() },
		"403 9109":       func(s *cftest.Server) { s.RevokeAs(http.StatusForbidden, 9109) },
		"400 6003, 1000": func(s *cftest.Server) { s.RevokeAs(http.StatusBadRequest, 6003, 1000) },
	} {
		fake := cftest.New(t)
		revoke(fake)
		if _, err := newClient(t, fake.URL()).Zones(context.Background(), fake.Token); !errors.Is(err, cloudflare.ErrUnauthorized) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// records answers a page of n records.
func records(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf(`{"id":"r%d","type":"A","name":"a.example.com"}`, i)
	}
	return `{"success":true,"result":[` + strings.Join(items, ",") + `]}`
}

func TestListingWithoutTotalPages(t *testing.T) {
	var requests atomic.Int32
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		n := 100
		if requests.Add(1) == 3 {
			n = 7
		}
		answer(w, 200, records(n))
	})
	got, err := c.Records(context.Background(), secretToken, "zone", "a.example.com")
	if err != nil || len(got) != 207 || requests.Load() != 3 {
		t.Fatalf("%d records in %d requests, %v", len(got), requests.Load(), err)
	}
}

func TestListingThatNeverEnds(t *testing.T) {
	var requests atomic.Int32
	page := records(100)
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		answer(w, 200, page)
	})
	_, err := c.Records(context.Background(), secretToken, "zone", "a.example.com")
	if err == nil || !strings.Contains(err.Error(), "too many pages") || requests.Load() != 200 {
		t.Fatalf("err = %v after %d requests", err, requests.Load())
	}
}

// A listing that answers 404 says nothing about the tunnel.
func TestFindTunnelNeedsTheListing(t *testing.T) {
	fake := cftest.New(t)
	c := newClient(t, fake.URL())
	fake.FailAs("/cfd_tunnel", 1, 404, 1003)
	if _, err := c.FindTunnel(context.Background(), fake.Token, fake.AccountID, "winterflow-aa11"); err == nil || errors.Is(err, cloudflare.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

// Refusing calls nothing, and says of no change that it may have been made.
func TestRefusing(t *testing.T) {
	why := errors.New("not configured")
	c := cloudflare.Refusing(why)
	ctx := context.Background()
	_, zones := c.Zones(ctx, "token")
	_, create := c.CreateTunnel(ctx, "token", "acc", "name")
	for name, err := range map[string]error{"read": zones, "create": create, "delete": c.DeleteTunnel(ctx, "token", "acc", "id")} {
		var uncertain cloudflare.Uncertain
		if !errors.Is(err, why) || errors.As(err, &uncertain) {
			t.Errorf("%s = %v", name, err)
		}
	}
}
