package bootstrap

import (
	"strings"
	"testing"

	cf "winterflow/internal/infra/cloudflare"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

func TestNewCloudflareOAuth(t *testing.T) {
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"})
	for name, c := range map[string]struct {
		id, secret, web, url string
		on                   bool
	}{
		"set up":       {"id", "secret", "https://winterflow.example.com", "", true},
		"on localhost": {"id", "secret", "http://localhost:3000", "http://127.0.0.1:9000", true},
		"not set up":   {"", "", "https://winterflow.example.com", "", false},
		"no secret":    {"id", "", "https://winterflow.example.com", "", false},
		"no id":        {"", "secret", "https://winterflow.example.com", "", false},
		"plain http":   {"id", "secret", "http://winterflow.example.com", "", false},
		"no web url":   {"id", "secret", "", "", false},
		"a bad server": {"id", "secret", "https://winterflow.example.com", "http://cloudflare.example.com", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CLOUDFLARE_OAUTH_CLIENT_ID", c.id)
			t.Setenv("CLOUDFLARE_OAUTH_CLIENT_SECRET", c.secret)
			t.Setenv("CLOUDFLARE_OAUTH_URL", c.url)
			t.Setenv("WEB_URL", c.web)
			got := newCloudflareOAuth(coreOptions{}, config.NewServerConfig("standalone"), log)
			if (got != nil) != c.on {
				t.Fatalf("client = %v", got != nil)
			}
			if got != nil && !strings.Contains(got.AuthorizeURL("s", "c"), "redirect_uri=http") {
				t.Error("no redirect")
			}
		})
	}
	given := &cf.OAuth{}
	if newCloudflareOAuth(coreOptions{cloudflareOAuth: given}, nil, nil) != given {
		t.Error("the given client is not used")
	}
}
