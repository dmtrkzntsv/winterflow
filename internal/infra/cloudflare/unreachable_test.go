package cloudflare

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

// A request without an answer says why, and nothing of what was asked.
func TestUnreachable(t *testing.T) {
	const token = "secret-token"
	for name, tc := range map[string]struct {
		err  error
		text string
	}{
		"no connection": {&url.Error{Op: "Get", URL: "https://api.example.com/zones", Err: errors.New("dial tcp: connection refused")}, "dial tcp: connection refused"},
		"a timeout":     {&url.Error{Op: "Get", URL: "https://api.example.com/zones", Err: context.DeadlineExceeded}, "it did not answer in time"},
		"the token":     {&url.Error{Op: "Get", URL: "https://api.example.com/" + token, Err: errors.New("bad " + token)}, "bad [token]"},
	} {
		err := Uncertain{unreachable(tc.err, token)}
		var u Unreachable
		if !errors.As(err, &u) || u.Text != tc.text {
			t.Errorf("%s: %q", name, u.Text)
		}
		if errors.Is(tc.err, context.DeadlineExceeded) != errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: the deadline is lost or made up", name)
		}
		for e := error(err); e != nil; e = errors.Unwrap(e) {
			if strings.Contains(e.Error(), token) {
				t.Errorf("%s: %q quotes the token", name, e)
			}
		}
	}
}
