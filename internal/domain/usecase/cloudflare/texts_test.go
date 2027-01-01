package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/port"
	cf "winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/transport/bus"
)

// What a failed call reads like, to someone who waits for the answer and on a
// page once the worker failed: whole sentences, in Cloudflare's own name.
func TestFailuresReadAsSentences(t *testing.T) {
	ctx := context.Background()
	client := func(h http.HandlerFunc) *cf.Client {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		c, err := cf.New(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	says := func(status int, body string) *cf.Client {
		return client(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		})
	}
	failure := func(status, code int, msg string) *cf.Client {
		return says(status, fmt.Sprintf(`{"success":false,"errors":[{"code":%d,"message":%q}]}`, code, msg))
	}
	read := func(c *cf.Client) error { _, err := c.TunnelToken(ctx, "tok", "acc", "tun"); return err }
	write := func(c *cf.Client) error { return c.PutConfig(ctx, "tok", "acc", "tun", nil) }
	slow := func(call func(context.Context, *cf.Client) error) error {
		release := make(chan struct{})
		c := client(func(http.ResponseWriter, *http.Request) { <-release })
		short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		defer close(release)
		return call(short, c)
	}
	const again = " Winterflow tries again."
	for name, tc := range map[string]struct {
		err          error
		now, retried string // retried "": now and that it is tried again
	}{
		"uncertain write":         {write(failure(500, 1, "Internal failure.")), "Cloudflare didn't confirm the change: Internal failure (HTTP 500).", ""},
		"uncertain write, a page": {write(says(502, "<html>")), "Cloudflare didn't confirm the change: HTTP 502.", ""},
		"uncertain write, no answer": {slow(func(ctx context.Context, c *cf.Client) error { return c.PutConfig(ctx, "tok", "acc", "tun", nil) }),
			"Cloudflare didn't confirm the change: it did not answer in time.", ""},
		"uncertain write, not JSON": {write(says(200, "x")), "Cloudflare didn't confirm the change: the answer is not JSON.", ""},
		"no answer": {slow(func(ctx context.Context, c *cf.Client) error { _, err := c.Zones(ctx, "tok"); return err }),
			"Cloudflare could not be reached: it did not answer in time.", ""},
		"failed read": {read(failure(500, 1, "boom")), "The request to Cloudflare failed: boom (HTTP 500).", ""},
		"refused":     {write(failure(400, 9999, "bad thing")), "The request to Cloudflare failed: bad thing (HTTP 400).", ""},
		"not JSON":    {read(says(200, "x")), "The request to Cloudflare failed: the answer is not JSON.", ""},
		"not found":   {read(failure(404, 7, "Tunnel not found")), "The request to Cloudflare failed: not found: Tunnel not found.", ""},
		"refused token": {read(failure(401, 1000, "Invalid API Token")),
			"Cloudflare does not accept this API token. Check that it was copied whole and has not expired.",
			"Cloudflare no longer accepts the stored API token. It may have expired or been revoked."},
		"rate limit": {read(says(429, "")), "Cloudflare is limiting requests. Try again in 1 minute.",
			"Cloudflare is limiting requests. Winterflow tries again in 1 minute."},
		"missing permission": {missing(false, permDNSEdit), "The Cloudflare API token is missing: Zone: DNS, Edit. Add it to the token at Cloudflare and try again.",
			"The Cloudflare API token is missing: Zone: DNS, Edit. Add it to the token at Cloudflare and try again."},
		"missing permissions": {missing(false, permTunnelEdit, permDNSEdit),
			"The Cloudflare API token is missing: Account: Cloudflare Tunnel, Edit; Zone: DNS, Edit. Add them to the token at Cloudflare and try again.",
			"The Cloudflare API token is missing: Account: Cloudflare Tunnel, Edit; Zone: DNS, Edit. Add them to the token at Cloudflare and try again."},
	} {
		if tc.retried == "" {
			tc.retried = tc.now + again
		}
		if got := reads(ctx, tc.err); got != tc.retried {
			t.Errorf("%s, by the worker:\n got %q\nwant %q", name, got, tc.retried)
		}
		if errors.Is(tc.err, ErrTokenPermissions) {
			if tc.err.Error() != tc.now {
				t.Errorf("%s: %q", name, tc.err)
			}
		} else if got := callError(ctx, tc.err).Error(); got != tc.now {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.now)
		}
	}

	// The system's words for a refused connection are its own.
	gone := httptest.NewServer(nil)
	c, err := cf.New(gone.URL)
	if err != nil {
		t.Fatal(err)
	}
	gone.Close()
	whole := regexp.MustCompile(`^Cloudflare could not be reached: dial tcp .*connection refused\.$`)
	if got := callError(ctx, read(c)).Error(); !whole.MatchString(got) {
		t.Errorf("no connection: %q", got)
	}
}

// What the agent answered is one message, not a message in a message.
func TestAgentFailuresReadAsSentences(t *testing.T) {
	for in, want := range map[string]string{
		"The Cloudflare Tunnel connector could not be started: no space left on device.": "The Cloudflare Tunnel connector could not be started: no space left on device.",
		"the tunnel connector is busy": "The server's agent could not set up the tunnel: the tunnel connector is busy.",
		bus.ErrDeliveryFailed:          "The server's agent could not be reached.",
		"":                             "The server's agent could not set up the tunnel: the agent reported a failure.",
	} {
		if got := agentError(port.CommandResult{Error: in}).Error(); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
}

// With an account connected, a token that is refused is replaced: nothing
// tells its owner to connect the account.
func TestRefusedTokenTextsNameTheToken(t *testing.T) {
	for _, text := range []string{errTokenGone, errTokenLost.Error(), errCannotClean.Error(), errCannotRead.Error()} {
		if low := strings.ToLower(text); strings.Contains(low, "connect again") || strings.Contains(low, "connect the account") || !strings.Contains(low, "replace the") {
			t.Errorf("%q", text)
		}
	}
}
