package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// unsetenv guarantees key is absent for the duration of the test, restoring
// the original value afterwards (t.Setenv registers the restore cleanup).
func unsetenv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	_ = os.Unsetenv(key)
}

func TestIsStandalone(t *testing.T) {
	if !NewServerConfig("standalone").IsStandalone() {
		t.Fatal("standalone mode: IsStandalone() = false, want true")
	}
	if NewServerConfig("distributed").IsStandalone() {
		t.Fatal("distributed mode: IsStandalone() = true, want false")
	}
}

// A connected server runs like a standalone, but nothing may take it for one
// that is open to be claimed.
func TestConnected(t *testing.T) {
	c := NewServerConfig("connected")
	if !c.IsConnected() || !c.IsStandalone() {
		t.Errorf("IsConnected() = %v, IsStandalone() = %v, want both", c.IsConnected(), c.IsStandalone())
	}
	for _, mode := range []string{"standalone", "distributed"} {
		if NewServerConfig(mode).IsConnected() {
			t.Errorf("%s: IsConnected() = true", mode)
		}
	}
	t.Setenv("REGISTRATION_ENABLED", "true")
	if c.IsRegistrationEnabled() {
		t.Error("registration is open")
	}
	t.Setenv("REDIS_TLS", "")
	if !c.GetRedisTLS() {
		t.Error("Redis without TLS")
	}
	t.Setenv("AGENT_DATA_DIR", "/srv/agent")
	for url, want := range map[string]string{
		"sqlite:///srv/wf.sqlite":    "/srv/wf.sqlite", // the standalone's it was
		"sqlite://winterflow.sqlite": "winterflow.sqlite",
		"":                           "/srv/agent/winterflow.sqlite",
		"postgres://u:p@h/db":        "/srv/agent/winterflow.sqlite", // not the local UI's
	} {
		t.Setenv("DATABASE_URL", url)
		if got := c.DatabasePath(); got != want || c.GetDbURL() != "sqlite://"+want {
			t.Errorf("%q: DatabasePath() = %q, GetDbURL() = %q, want %q", url, got, c.GetDbURL(), want)
		}
		if err := c.ValidateDatabaseURL(); err != nil {
			t.Errorf("%q: %v", url, err)
		}
	}
	t.Setenv("DATABASE_URL", "postgres://u:p@h/db")
	if got := NewServerConfig("standalone").DatabasePath(); got != "" {
		t.Errorf("a standalone on Postgres: DatabasePath() = %q", got)
	}
}

func TestGetCloudConnected(t *testing.T) {
	c := NewServerConfig("standalone")
	for v, want := range map[string]bool{"": false, "true": true, "TRUE": true, " 1 ": true, "false": false, "0": false, "x": false} {
		t.Setenv("CLOUD_CONNECTED", v)
		if got := c.GetCloudConnected(); got != want {
			t.Errorf("CLOUD_CONNECTED=%q: %v, want %v", v, got, want)
		}
	}
}

func TestSimpleEnvGetters(t *testing.T) {
	c := NewServerConfig("standalone")
	tests := []struct {
		name string
		env  string
		get  func() string
	}{
		{"GetLogLevel", "LOG_LEVEL", c.GetLogLevel},
		{"GetWebURL", "WEB_URL", c.GetWebURL},
		{"GetHubHost", "HUB_HOST", c.GetHubHost},
		{"GetHubPort", "HUB_PORT", c.GetHubPort},
		{"GetHubCertDir", "HUB_CERT_DIR", c.GetHubCertDir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetenv(t, tt.env)
			if got := tt.get(); got != "" {
				t.Fatalf("%s with %s unset = %q, want empty", tt.name, tt.env, got)
			}
			t.Setenv(tt.env, "some-value")
			if got := tt.get(); got != "some-value" {
				t.Fatalf("%s = %q, want %q", tt.name, tt.get(), "some-value")
			}
		})
	}
}

func TestGetSecureCookies(t *testing.T) {
	c := NewServerConfig("standalone")
	tests := []struct {
		webURL string
		want   bool
	}{
		{"https://app.example.com", true},
		{"http://192.168.1.10:5173", false},
		{"http://localhost:5173", false},
		{"", false},
		{"ftp://example.com", false},
		{"HTTPS://example.com", false}, // scheme comparison is exact
	}
	for _, tt := range tests {
		t.Run(tt.webURL, func(t *testing.T) {
			if tt.webURL == "" {
				unsetenv(t, "WEB_URL")
			} else {
				t.Setenv("WEB_URL", tt.webURL)
			}
			if got := c.GetSecureCookies(); got != tt.want {
				t.Fatalf("GetSecureCookies() with WEB_URL=%q = %v, want %v", tt.webURL, got, tt.want)
			}
		})
	}
}

func TestGetAllowedOrigins(t *testing.T) {
	c := NewServerConfig("standalone")
	unsetenv(t, "CORS_ALLOW_ORIGINS")
	if got := c.GetAllowedOrigins(); got != "*" {
		t.Fatalf("default GetAllowedOrigins() = %q, want *", got)
	}
	t.Setenv("CORS_ALLOW_ORIGINS", "https://a.com,https://b.com")
	if got := c.GetAllowedOrigins(); got != "https://a.com,https://b.com" {
		t.Fatalf("GetAllowedOrigins() = %q, want the env value", got)
	}
}

func TestGetRedisCredentials(t *testing.T) {
	c := NewServerConfig("distributed")

	t.Setenv("REDIS_ADDR", "redis:6379")
	t.Setenv("REDIS_PASSWORD", "s3cret")
	t.Setenv("REDIS_DB", "3")
	addr, pass, db := c.GetRedisCredentials()
	if addr != "redis:6379" || pass != "s3cret" || db != 3 {
		t.Fatalf("GetRedisCredentials() = (%q, %q, %d), want (redis:6379, s3cret, 3)", addr, pass, db)
	}

	// Unset or malformed REDIS_DB falls back to db 0.
	for _, bad := range []string{"", "not-a-number", "3.5"} {
		if bad == "" {
			unsetenv(t, "REDIS_DB")
		} else {
			t.Setenv("REDIS_DB", bad)
		}
		if _, _, db := c.GetRedisCredentials(); db != 0 {
			t.Fatalf("REDIS_DB=%q: db = %d, want 0", bad, db)
		}
	}
}

func TestAgentDataDirs(t *testing.T) {
	c := NewServerConfig("standalone")

	unsetenv(t, "AGENT_DATA_DIR")
	if got := c.GetAgentDataDir(); got != "data" {
		t.Fatalf("default GetAgentDataDir() = %q, want data", got)
	}
	if got := c.GetAppsDir(); got != "data/apps" {
		t.Fatalf("default GetAppsDir() = %q, want data/apps", got)
	}

	t.Setenv("AGENT_DATA_DIR", "/opt/winterflow")
	if got := c.GetAgentDataDir(); got != "/opt/winterflow" {
		t.Fatalf("GetAgentDataDir() = %q, want /opt/winterflow", got)
	}
	if got := c.GetAppsDir(); got != "/opt/winterflow/apps" {
		t.Fatalf("GetAppsDir() = %q, want /opt/winterflow/apps", got)
	}
}

func TestCertPathsDeriveFromCertDir(t *testing.T) {
	c := NewServerConfig("distributed")
	t.Setenv("HUB_CERT_DIR", "/etc/wf/certs")
	tests := []struct {
		name string
		get  func() string
		want string
	}{
		{"hub CA cert", c.GetHubCACertPath, "/etc/wf/certs/ca.crt"},
		{"hub CA key", c.GetHubCAKeyPath, "/etc/wf/certs/ca.key"},
		{"hub cert", c.GetHubCertPath, "/etc/wf/certs/hub.crt"},
		{"hub key", c.GetHubKeyPath, "/etc/wf/certs/hub.key"},
		{"agent cert", c.GetAgentCertPath, "/etc/wf/certs/agent.crt"},
		{"agent key", c.GetAgentKeyPath, "/etc/wf/certs/agent.key"},
	}
	for _, tt := range tests {
		if got := tt.get(); got != tt.want {
			t.Fatalf("%s = %q, want %q", tt.name, tt.get(), tt.want)
		}
	}
}

func TestGetAgentCACertPath(t *testing.T) {
	c := NewServerConfig("distributed")
	t.Setenv("HUB_CERT_DIR", "/etc/wf/certs")

	// Default: same CA the hub uses.
	unsetenv(t, "AGENT_CA_CERT_PATH")
	if got := c.GetAgentCACertPath(); got != "/etc/wf/certs/ca.crt" {
		t.Fatalf("default GetAgentCACertPath() = %q, want /etc/wf/certs/ca.crt", got)
	}

	// Explicit override for deployments shipping the CA separately.
	t.Setenv("AGENT_CA_CERT_PATH", "/tmp/other-ca.crt")
	if got := c.GetAgentCACertPath(); got != "/tmp/other-ca.crt" {
		t.Fatalf("override GetAgentCACertPath() = %q, want /tmp/other-ca.crt", got)
	}
}

func TestIsAuthSupported(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		provider string
		env      map[string]string
		want     bool
	}{
		{
			name:     "google enabled in standalone with credentials",
			mode:     "standalone",
			provider: "google",
			env:      map[string]string{"AUTH_GOOGLE_CLIENT_ID": "id", "AUTH_GOOGLE_CLIENT_SECRET": "sec"},
			want:     true,
		},
		{
			name:     "google enabled in distributed with credentials",
			mode:     "distributed",
			provider: "google",
			env:      map[string]string{"AUTH_GOOGLE_CLIENT_ID": "id", "AUTH_GOOGLE_CLIENT_SECRET": "sec"},
			want:     true,
		},
		{
			name:     "google disabled in distributed with missing secret",
			mode:     "distributed",
			provider: "google",
			env:      map[string]string{"AUTH_GOOGLE_CLIENT_ID": "id"},
			want:     false,
		},
		{
			name:     "github enabled with both variables",
			mode:     "distributed",
			provider: "github",
			env:      map[string]string{"AUTH_GITHUB_CLIENT_ID": "id", "AUTH_GITHUB_CLIENT_SECRET": "sec"},
			want:     true,
		},
		{
			name:     "github disabled without the secret",
			mode:     "standalone",
			provider: "github",
			env:      map[string]string{"AUTH_GITHUB_CLIENT_ID": "id"},
			want:     false,
		},
		{
			name:     "cloudflare enabled with both variables",
			mode:     "distributed",
			provider: "cloudflare",
			env:      map[string]string{"AUTH_CLOUDFLARE_CLIENT_ID": "id", "AUTH_CLOUDFLARE_CLIENT_SECRET": "sec"},
			want:     true,
		},
		{
			name:     "cloudflare disabled without the secret",
			mode:     "standalone",
			provider: "cloudflare",
			env:      map[string]string{"AUTH_CLOUDFLARE_CLIENT_ID": "id"},
			want:     false,
		},
		{
			name:     "apple needs all four variables",
			mode:     "standalone",
			provider: "apple",
			env:      map[string]string{"AUTH_APPLE_CLIENT_ID": "id", "AUTH_APPLE_TEAM_ID": "t", "AUTH_APPLE_KEY_ID": "k"},
			want:     false,
		},
		{
			name:     "apple enabled",
			mode:     "standalone",
			provider: "apple",
			env: map[string]string{"AUTH_APPLE_CLIENT_ID": "id", "AUTH_APPLE_TEAM_ID": "t", "AUTH_APPLE_KEY_ID": "k",
				"AUTH_APPLE_PRIVATE_KEY_PATH": "/k.p8"},
			want: true,
		},
		{
			name:     "oidc needs a secret",
			mode:     "distributed",
			provider: "oidc",
			env:      map[string]string{"AUTH_OIDC_ISSUER": "https://idp", "AUTH_OIDC_CLIENT_ID": "id"},
			want:     false,
		},
		{
			name:     "oidc enabled",
			mode:     "distributed",
			provider: "oidc",
			env:      map[string]string{"AUTH_OIDC_ISSUER": "https://idp", "AUTH_OIDC_CLIENT_ID": "id", "AUTH_OIDC_CLIENT_SECRET": "s"},
			want:     true,
		},
		{
			name:     "env provider no longer exists",
			mode:     "standalone",
			provider: "env",
			env:      map[string]string{"AUTH_ENV_USERNAME": "admin", "AUTH_ENV_PASSWORD": "pw"},
			want:     false,
		},
		{
			name:     "unknown provider unsupported",
			mode:     "standalone",
			provider: "gitlab",
			want:     false,
		},
	}
	authVars := []string{"AUTH_GOOGLE_CLIENT_ID", "AUTH_GOOGLE_CLIENT_SECRET", "AUTH_ENV_USERNAME", "AUTH_ENV_PASSWORD",
		"AUTH_APPLE_CLIENT_ID", "AUTH_APPLE_TEAM_ID", "AUTH_APPLE_KEY_ID", "AUTH_APPLE_PRIVATE_KEY_PATH",
		"AUTH_OIDC_ISSUER", "AUTH_OIDC_CLIENT_ID", "AUTH_OIDC_CLIENT_SECRET",
		"AUTH_GITHUB_CLIENT_ID", "AUTH_GITHUB_CLIENT_SECRET",
		"AUTH_CLOUDFLARE_CLIENT_ID", "AUTH_CLOUDFLARE_CLIENT_SECRET"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range authVars {
				unsetenv(t, k)
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			c := NewServerConfig(tt.mode)
			if got := c.IsAuthSupported(tt.provider); got != tt.want {
				t.Fatalf("IsAuthSupported(%q) in %s mode = %v, want %v", tt.provider, tt.mode, got, tt.want)
			}
		})
	}
}

func TestGetAuthCredentialPairs(t *testing.T) {
	c := NewServerConfig("distributed")
	t.Setenv("AUTH_GOOGLE_CLIENT_ID", "gid")
	t.Setenv("AUTH_GOOGLE_CLIENT_SECRET", "gsec")
	if id, sec := c.GetGoogleAuth(); id != "gid" || sec != "gsec" {
		t.Fatalf("GetGoogleAuth() = (%q, %q), want (gid, gsec)", id, sec)
	}
}

func TestGetOIDCAuthNameDefault(t *testing.T) {
	c := NewServerConfig("standalone")
	unsetenv(t, "AUTH_OIDC_NAME")
	if got := c.GetOIDCAuth().Name; got != "SSO" {
		t.Fatalf("default AUTH_OIDC_NAME = %q, want SSO", got)
	}
	t.Setenv("AUTH_OIDC_NAME", " Keycloak ")
	if got := c.GetOIDCAuth().Name; got != "Keycloak" {
		t.Fatalf("AUTH_OIDC_NAME = %q, want Keycloak", got)
	}
}

func TestGetPublicOrigin(t *testing.T) {
	c := NewServerConfig("standalone")
	cases := []struct {
		web, origin string
		ok          bool
	}{
		{"https://wf.example.com", "https://wf.example.com", true},
		{"https://wf.example.com/", "https://wf.example.com", true},
		{"https://wf.example.com:8443", "https://wf.example.com:8443", true},
		{"http://localhost:8080", "http://localhost:8080", true},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080", true},
		{"http://[::1]:8080", "http://[::1]:8080", true},
		{"http://wf.example.com", "", false},
		{"https://wf.example.com/app", "", false},
		{"https://wf.example.com/?x=1", "", false},
		{"https://user@wf.example.com", "", false},
		{"ftp://wf.example.com", "", false},
		{"", "", false},
		{"HTTPS://WF.Example.COM/", "https://wf.example.com", true},
		{"https://wf.example.com:/", "", false},
		{"https://wf.example.com/?", "", false},
		{"https://:8443", "", false},
	}
	for _, tc := range cases {
		t.Setenv("WEB_URL", tc.web)
		origin, ok := c.GetPublicOrigin()
		if origin != tc.origin || ok != tc.ok {
			t.Errorf("WEB_URL=%q: GetPublicOrigin() = (%q, %v), want (%q, %v)", tc.web, origin, ok, tc.origin, tc.ok)
		}
	}
}

func TestGetGitHubReleasesURL(t *testing.T) {
	c := NewServerConfig("standalone")
	unsetenv(t, "GITHUB_RELEASES_URL")
	want := "https://github.com/dmtrkzntsv/winterflow/releases/download"
	if got := c.GetGitHubReleasesURL(); got != want {
		t.Fatalf("default GetGitHubReleasesURL() = %q, want %q", got, want)
	}
	t.Setenv("GITHUB_RELEASES_URL", "https://mirror.internal/releases")
	if got := c.GetGitHubReleasesURL(); got != "https://mirror.internal/releases" {
		t.Fatalf("override GetGitHubReleasesURL() = %q", got)
	}
}

func TestIsRegistrationEnabled(t *testing.T) {
	c := NewServerConfig("standalone")
	cases := map[string]bool{"": true, "true": true, "1": true, "false": false, "0": false, "FALSE": false}
	for val, want := range cases {
		if val == "" {
			unsetenv(t, "REGISTRATION_ENABLED")
		} else {
			t.Setenv("REGISTRATION_ENABLED", val)
		}
		if got := c.IsRegistrationEnabled(); got != want {
			t.Errorf("REGISTRATION_ENABLED=%q: got %v, want %v", val, got, want)
		}
	}
}

func TestIngressPortIssues(t *testing.T) {
	c := NewServerConfig("standalone")
	for _, tt := range []struct {
		http, https string // "" means unset
		want        string
	}{
		{"", "", ""},
		{"8080", "8443", ""},
		{"junk", "", "INGRESS_HTTP_PORT"},
		{"0", "70000", "INGRESS_HTTP_PORT,INGRESS_HTTPS_PORT"},
		{"80", "-1", "INGRESS_HTTPS_PORT"},
	} {
		for env, val := range map[string]string{"INGRESS_HTTP_PORT": tt.http, "INGRESS_HTTPS_PORT": tt.https} {
			if val == "" {
				unsetenv(t, env)
			} else {
				t.Setenv(env, val)
			}
		}
		if got := strings.Join(c.IngressPortIssues(), ","); got != tt.want {
			t.Errorf("%q/%q: issues %q, want %q", tt.http, tt.https, got, tt.want)
		}
	}
}

func TestGetIngressPorts(t *testing.T) {
	c := NewServerConfig("standalone")
	tests := []struct {
		name string
		env  string
		get  func() int
		val  string // "" means unset
		want int
	}{
		{"http unset defaults to 80", "INGRESS_HTTP_PORT", c.GetIngressHTTPPort, "", 80},
		{"http override", "INGRESS_HTTP_PORT", c.GetIngressHTTPPort, "8080", 8080},
		{"http malformed falls back to 80", "INGRESS_HTTP_PORT", c.GetIngressHTTPPort, "junk", 80},
		{"https unset defaults to 443", "INGRESS_HTTPS_PORT", c.GetIngressHTTPSPort, "", 443},
		{"https override", "INGRESS_HTTPS_PORT", c.GetIngressHTTPSPort, "8443", 8443},
		{"https malformed falls back to 443", "INGRESS_HTTPS_PORT", c.GetIngressHTTPSPort, "junk", 443},
		{"http above 65535 falls back to 80", "INGRESS_HTTP_PORT", c.GetIngressHTTPPort, "70000", 80},
		{"https zero falls back to 443", "INGRESS_HTTPS_PORT", c.GetIngressHTTPSPort, "0", 443},
		{"http highest port", "INGRESS_HTTP_PORT", c.GetIngressHTTPPort, "65535", 65535},
		{"https padded", "INGRESS_HTTPS_PORT", c.GetIngressHTTPSPort, " 8443 ", 8443},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.val == "" {
				unsetenv(t, tt.env)
			} else {
				t.Setenv(tt.env, tt.val)
			}
			if got := tt.get(); got != tt.want {
				t.Errorf("%s=%q: got %d, want %d", tt.env, tt.val, got, tt.want)
			}
		})
	}
}

func TestIsMetricsEnabled(t *testing.T) {
	c := NewServerConfig("standalone")
	cases := map[string]bool{"": true, "true": true, "1": true, "false": false, "FALSE": false, "0": false, "off": false, "junk": true}
	for val, want := range cases {
		if val == "" {
			unsetenv(t, "METRICS_ENABLED")
		} else {
			t.Setenv("METRICS_ENABLED", val)
		}
		if got := c.IsMetricsEnabled(); got != want {
			t.Errorf("METRICS_ENABLED=%q: got %v, want %v", val, got, want)
		}
	}
}

// A standalone API stores metrics whatever METRICS_ENABLED says (the
// agent's monitoring setting is the switch there); the distributed API
// follows the variable.
func TestStoresMetrics(t *testing.T) {
	standalone, api := NewServerConfig("standalone"), NewServerConfig("distributed")
	unsetenv(t, "METRICS_ENABLED")
	if !standalone.StoresMetrics() || !api.StoresMetrics() {
		t.Fatal("unset: both store")
	}
	t.Setenv("METRICS_ENABLED", "false")
	if !standalone.StoresMetrics() || api.StoresMetrics() {
		t.Fatal("METRICS_ENABLED=false: standalone stores, distributed does not")
	}
}

func TestAllowsPrivateAlertTargets(t *testing.T) {
	standalone, api := NewServerConfig("standalone"), NewServerConfig("distributed")
	unsetenv(t, "ALERTS_ALLOW_PRIVATE_TARGETS")
	if !standalone.AllowsPrivateAlertTargets() || api.AllowsPrivateAlertTargets() {
		t.Fatal("defaults: standalone allows, distributed refuses")
	}
	t.Setenv("ALERTS_ALLOW_PRIVATE_TARGETS", "true")
	if !api.AllowsPrivateAlertTargets() {
		t.Error("true did not allow on the distributed API")
	}
	t.Setenv("ALERTS_ALLOW_PRIVATE_TARGETS", "off")
	if standalone.AllowsPrivateAlertTargets() {
		t.Error("off did not refuse in standalone")
	}
	t.Setenv("ALERTS_ALLOW_PRIVATE_TARGETS", "junk")
	if !standalone.AllowsPrivateAlertTargets() || api.AllowsPrivateAlertTargets() {
		t.Error("an unknown value must keep the topology default")
	}
}

func TestCatalogConfig(t *testing.T) {
	c := NewServerConfig("distributed")
	unsetenv(t, "CATALOG_URL")
	unsetenv(t, "CATALOG_PUBLIC_KEY")
	unsetenv(t, "CATALOG_REFRESH")
	if c.GetCatalogURL() != DefaultCatalogURL || c.GetCatalogPublicKey() != DefaultCatalogPublicKey || c.GetCatalogRefresh() != 24*time.Hour {
		t.Fatalf("defaults = %q %q %v", c.GetCatalogURL(), c.GetCatalogPublicKey(), c.GetCatalogRefresh())
	}
	// Set but empty switches the catalog off; an empty key is the default.
	t.Setenv("CATALOG_URL", "")
	t.Setenv("CATALOG_PUBLIC_KEY", " ")
	if c.GetCatalogURL() != "" || c.GetCatalogPublicKey() != DefaultCatalogPublicKey {
		t.Fatalf("empty = %q %q", c.GetCatalogURL(), c.GetCatalogPublicKey())
	}
	t.Setenv("CATALOG_URL", " http://127.0.0.1:8080/catalog.json ")
	t.Setenv("CATALOG_PUBLIC_KEY", "a2V5")
	if c.GetCatalogURL() != "http://127.0.0.1:8080/catalog.json" || c.GetCatalogPublicKey() != "a2V5" {
		t.Fatalf("set = %q %q", c.GetCatalogURL(), c.GetCatalogPublicKey())
	}
	for v, want := range map[string]time.Duration{
		"6h": 6 * time.Hour, "1m": 5 * time.Minute, "soon": 24 * time.Hour, "-1h": 24 * time.Hour, "0": 24 * time.Hour,
	} {
		t.Setenv("CATALOG_REFRESH", v)
		if got := c.GetCatalogRefresh(); got != want {
			t.Errorf("CATALOG_REFRESH=%s: %v, want %v", v, got, want)
		}
	}
}

func TestGetDbURLStandaloneDefault(t *testing.T) {
	unsetenv(t, "DATABASE_URL")
	if got := NewServerConfig("standalone").GetDbURL(); got != "sqlite://winterflow.sqlite" {
		t.Fatalf("standalone default = %q", got)
	}
	if got := NewServerConfig("distributed").GetDbURL(); got != "" {
		t.Fatalf("distributed unset = %q, want empty", got)
	}
	t.Setenv("DATABASE_URL", "postgres://x/y")
	if got := NewServerConfig("standalone").GetDbURL(); got != "postgres://x/y" {
		t.Fatalf("explicit = %q", got)
	}
}

func TestValidateDatabaseURL(t *testing.T) {
	tests := []struct {
		mode, url string
		wantErr   bool
	}{
		{"standalone", "sqlite://winterflow.sqlite", false},
		{"standalone", "postgres://u@h/db", false},
		{"standalone", "mysql://u@h/db", true},
		{"distributed", "postgres://u@h/db", false},
		{"distributed", "postgresql://u@h/db", false},
		{"distributed", "sqlite://x.sqlite", true},
		{"distributed", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.mode+"/"+tt.url, func(t *testing.T) {
			t.Setenv("DATABASE_URL", tt.url)
			err := NewServerConfig(tt.mode).ValidateDatabaseURL()
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func writeCA(t *testing.T, certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestValidateEnrollment(t *testing.T) {
	c := NewServerConfig("distributed")

	dir := t.TempDir()
	t.Setenv("HUB_CERT_DIR", dir)
	if err := c.ValidateEnrollment(); err == nil {
		t.Fatal("empty dir: want error")
	}

	writeCA(t, c.GetHubCACertPath(), c.GetHubCAKeyPath())
	if err := c.ValidateEnrollment(); err != nil {
		t.Fatalf("valid pair: %v", err)
	}

	if err := os.Remove(c.GetHubCAKeyPath()); err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateEnrollment(); err == nil {
		t.Fatal("missing key: want error")
	}

	other := t.TempDir()
	writeCA(t, filepath.Join(other, "c.pem"), filepath.Join(other, "k.pem"))
	kb, _ := os.ReadFile(filepath.Join(other, "k.pem"))
	if err := os.WriteFile(c.GetHubCAKeyPath(), kb, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateEnrollment(); err == nil {
		t.Fatal("mismatched pair: want error")
	}
}

func TestHubConfig(t *testing.T) {
	c := NewServerConfig("distributed")
	t.Setenv("HUB_PUBLIC_ADDR", "hub-01.winterflow.dev:50051")
	if got := c.GetHubPublicAddr(); got != "hub-01.winterflow.dev:50051" {
		t.Fatalf("addr = %q", got)
	}
	if got := c.GetHubID(); got != "hub-01.winterflow.dev" {
		t.Fatalf("id = %q", got)
	}
	t.Setenv("HUB_PUBLIC_ADDR", "Hub-01.WinterFlow.dev:50051")
	if got := c.GetHubID(); got != "hub-01.winterflow.dev" {
		t.Fatalf("mixed-case id = %q, want lower case", got)
	}
	t.Setenv("HUB_PUBLIC_ADDR", "hub-01.winterflow.dev:50051")
	if err := c.ValidateHub(); err != nil {
		t.Fatalf("ValidateHub: %v", err)
	}

	unsetenv(t, "HUB_CAPACITY")
	if got := c.GetHubCapacity(); got != 1000 {
		t.Fatalf("default capacity = %d", got)
	}
	t.Setenv("HUB_CAPACITY", "0")
	if got := c.GetHubCapacity(); got != 1000 {
		t.Fatalf("capacity 0 = %d", got)
	}
	t.Setenv("HUB_CAPACITY", "250")
	if got := c.GetHubCapacity(); got != 250 {
		t.Fatalf("capacity 250 = %d", got)
	}

	unsetenv(t, "HUB_ACCEPTING")
	if !c.GetHubAccepting() {
		t.Fatal("default accepting = false")
	}
	t.Setenv("HUB_ACCEPTING", "false")
	if c.GetHubAccepting() {
		t.Fatal("accepting=false ignored")
	}

	t.Setenv("HUB_PUBLIC_ADDR", "nohost")
	if err := c.ValidateHub(); err == nil {
		t.Fatal("nohost: want error")
	}
	t.Setenv("HUB_PUBLIC_ADDR", "")
	if err := c.ValidateHub(); err == nil {
		t.Fatal("empty: want error")
	}
}

func TestChannels(t *testing.T) {
	t.Setenv("REGION", "eu")
	t.Setenv("HUB_PUBLIC_ADDR", "hub-01.winterflow.dev:50051")
	c := NewServerConfig("distributed")
	checks := map[string][2]string{
		"request":   {c.GetBusRequestQueue(), "bus:requests"},
		"response":  {c.GetBusResponseQueue(), "bus:responses"},
		"events":    {c.GetBusEventsQueue(), "bus:events"},
		"hubqueue":  {c.HubRequestQueue(c.GetHubID()), "bus:requests:hub-01.winterflow.dev"},
		"hubreq":    {c.GetHubRequestsChannel(), "hub:requests"},
		"broadcast": {c.GetHubBroadcastChannel(), "hub:broadcast"},
		"hubresp":   {HubResponsesChannel("h1"), "hub:responses:h1"},
	}
	for name, v := range checks {
		if v[0] != v[1] {
			t.Errorf("%s = %q, want %q", name, v[0], v[1])
		}
	}
}

func TestRedisTLSDefaults(t *testing.T) {
	t.Setenv("REDIS_TLS", "")
	if !NewServerConfig("distributed").GetRedisTLS() {
		t.Fatal("distributed must default to TLS")
	}
	if NewServerConfig("standalone").GetRedisTLS() {
		t.Fatal("standalone must default to no TLS")
	}
	t.Setenv("REDIS_TLS", "false")
	if NewServerConfig("distributed").GetRedisTLS() {
		t.Fatal("REDIS_TLS=false must turn TLS off")
	}
	t.Setenv("REDIS_CA_CERT_PATH", "")
	c := NewServerConfig("distributed")
	if c.GetRedisCACertPath() != c.GetHubCACertPath() {
		t.Fatal("CA path must default to the hub CA")
	}
	t.Setenv("REDIS_CA_CERT_PATH", "/x/ca.pem")
	if c.GetRedisCACertPath() != "/x/ca.pem" {
		t.Fatal("REDIS_CA_CERT_PATH override ignored")
	}
}

// webEnv sets the variables of the web UI's address and TLS; a name that is
// left out is unset.
func webEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range []string{"WEB_PORT", "API_PORT", "WEB_LISTEN_ADDR", "API_LISTEN_ADDR", "WEB_TLS"} {
		if v, ok := env[name]; ok {
			t.Setenv(name, v)
			continue
		}
		unsetenv(t, name)
	}
}

func TestGetWebPort(t *testing.T) {
	c := NewServerConfig("standalone")
	tests := []struct {
		name    string
		env     map[string]string
		want    int
		problem string // the variable a problem names, "" for none
		warned  bool
	}{
		{name: "unset", want: 8080},
		{name: "new name", env: map[string]string{"WEB_PORT": "9000"}, want: 9000},
		{name: "old name alone", env: map[string]string{"API_PORT": "9000"}, want: 9000},
		{name: "both differ", env: map[string]string{"WEB_PORT": "9000", "API_PORT": "9001"}, want: 9000, warned: true},
		{name: "both equal", env: map[string]string{"WEB_PORT": "9000", "API_PORT": "9000"}, want: 9000},
		{name: "off", env: map[string]string{"WEB_PORT": "0"}, want: 0},
		{name: "empty counts as unset", env: map[string]string{"WEB_PORT": "", "API_PORT": "9000"}, want: 9000},
		{name: "both empty", env: map[string]string{"WEB_PORT": "", "API_PORT": ""}, want: 8080},
		{name: "not a number", env: map[string]string{"WEB_PORT": "abc"}, want: 8080, problem: "WEB_PORT"},
		{name: "negative", env: map[string]string{"WEB_PORT": "-1"}, want: 8080, problem: "WEB_PORT"},
		{name: "too big", env: map[string]string{"WEB_PORT": "70000"}, want: 8080, problem: "WEB_PORT"},
		{name: "bad old name", env: map[string]string{"API_PORT": "abc"}, want: 8080, problem: "API_PORT"},
		{name: "bad new name beats good old one", env: map[string]string{"WEB_PORT": "abc", "API_PORT": "9000"}, want: 8080, problem: "WEB_PORT", warned: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webEnv(t, tt.env)
			got := c.GetWebPort()
			if got.Port != tt.want {
				t.Errorf("port = %d, want %d", got.Port, tt.want)
			}
			if tt.problem == "" {
				if got.Problem != "" {
					t.Errorf("problem = %q, want none", got.Problem)
				}
			} else {
				want := tt.problem + " is not a port from 0 to 65535, so 8080 is used."
				if got.Problem != want {
					t.Errorf("problem = %q, want %q", got.Problem, want)
				}
			}
			var want []string
			if tt.warned {
				want = []string{"WEB_PORT and API_PORT are both set and differ, so WEB_PORT is used."}
			}
			if w := c.WebEnvWarnings(); !slices.Equal(w, want) {
				t.Errorf("warnings = %q, want %q", w, want)
			}
		})
	}
}

func TestGetWebListenAddr(t *testing.T) {
	c := NewServerConfig("distributed")
	tests := []struct {
		name   string
		env    map[string]string
		want   string
		warned bool
	}{
		{name: "default", want: ":8080"},
		{name: "address", env: map[string]string{"WEB_LISTEN_ADDR": "127.0.0.1"}, want: "127.0.0.1:8080"},
		{name: "ipv6", env: map[string]string{"WEB_LISTEN_ADDR": " ::1 ", "WEB_PORT": "9000"}, want: "[::1]:9000"},
		{name: "old names alone", env: map[string]string{"API_LISTEN_ADDR": "127.0.0.1", "API_PORT": "9000"}, want: "127.0.0.1:9000"},
		{name: "both differ", env: map[string]string{"WEB_LISTEN_ADDR": "127.0.0.1", "API_LISTEN_ADDR": "10.0.0.1"}, want: "127.0.0.1:8080", warned: true},
		{name: "empty counts as unset", env: map[string]string{"WEB_LISTEN_ADDR": "", "API_LISTEN_ADDR": "127.0.0.1"}, want: "127.0.0.1:8080"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webEnv(t, tt.env)
			if got := c.GetWebListenAddr(); got != tt.want {
				t.Errorf("address = %q, want %q", got, tt.want)
			}
			var want []string
			if tt.warned {
				want = []string{"WEB_LISTEN_ADDR and API_LISTEN_ADDR are both set and differ, so WEB_LISTEN_ADDR is used."}
			}
			if w := c.WebEnvWarnings(); !slices.Equal(w, want) {
				t.Errorf("warnings = %q, want %q", w, want)
			}
		})
	}
}

// A connected server has a default port of its own; what is set counts alike.
func TestGetWebPortConnected(t *testing.T) {
	c := NewServerConfig("connected")
	for _, tt := range []struct {
		env     map[string]string
		want    int
		problem string
	}{
		{want: 7443},
		{env: map[string]string{"WEB_PORT": "9000"}, want: 9000},
		{env: map[string]string{"API_PORT": "8080"}, want: 8080},
		{env: map[string]string{"WEB_PORT": "0"}, want: 0},
		{env: map[string]string{"WEB_PORT": "abc"}, want: 7443, problem: "WEB_PORT is not a port from 0 to 65535, so 7443 is used."},
	} {
		webEnv(t, tt.env)
		if got := c.GetWebPort(); got.Port != tt.want || got.Problem != tt.problem {
			t.Errorf("%v: %+v, want %d %q", tt.env, got, tt.want, tt.problem)
		}
	}
	webEnv(t, nil)
	if got := c.GetWebListenAddr(); got != ":7443" {
		t.Errorf("address %q", got)
	}
	if got := NewServerConfig("distributed").GetWebPort().Port; got != 8080 {
		t.Errorf("the distributed API's port is %d", got)
	}
}

func TestWebTLS(t *testing.T) {
	const bad = "WEB_TLS is neither on nor off, so on is used."
	const alone = "WEB_TLS=on counts only on a server connected to Winterflow cloud, so this one serves plain HTTP."
	for _, tt := range []struct {
		mode, value string // "" is unset
		want        bool
		warning     string
	}{
		{"connected", "", true, ""},
		{"connected", "on", true, ""},
		{"connected", " OFF ", false, ""},
		{"connected", "s3cret", true, bad},
		{"connected", "false", true, bad},
		{"standalone", "", false, ""},
		{"standalone", "off", false, ""},
		{"standalone", "on", false, alone},
		{"distributed", "", false, ""},
		{"distributed", "on", false, ""}, // does not read it
	} {
		webEnv(t, map[string]string{"WEB_TLS": tt.value})
		c := NewServerConfig(tt.mode)
		var want []string
		if tt.warning != "" {
			want = []string{tt.warning}
		}
		if got, w := c.WebTLS(), c.WebEnvWarnings(); got != tt.want || !slices.Equal(w, want) {
			t.Errorf("%s, WEB_TLS=%q: %v %q, want %v %q", tt.mode, tt.value, got, w, tt.want, want)
		}
	}
}

func TestGetWinterflowAPIURL(t *testing.T) {
	c := NewServerConfig("distributed")
	t.Setenv("WINTERFLOW_API_URL", "")
	if got := c.GetWinterflowAPIURL(); got != "https://api.winterflow.dev" {
		t.Fatalf("default = %q", got)
	}
	t.Setenv("WINTERFLOW_API_URL", " https://api.example.com/ ")
	if got := c.GetWinterflowAPIURL(); got != "https://api.example.com" {
		t.Fatalf("set = %q", got)
	}
}

func TestGetRedisUsername(t *testing.T) {
	t.Setenv("REDIS_USERNAME", "")
	if got := NewServerConfig("distributed").GetRedisUsername(); got != "" {
		t.Fatalf("unset REDIS_USERNAME = %q, want empty (default user)", got)
	}
	t.Setenv("REDIS_USERNAME", "hub:hub-01.winterflow.dev")
	if got := NewServerConfig("distributed").GetRedisUsername(); got != "hub:hub-01.winterflow.dev" {
		t.Fatalf("GetRedisUsername() = %q", got)
	}
}

func TestGetEncryptionKey(t *testing.T) {
	c := NewServerConfig("standalone")
	tests := []struct {
		name, key, legacy string
		want              EncryptionKey
	}{
		{"neither", "", "", EncryptionKey{}},
		{"encryption key", "new", "", EncryptionKey{Value: "new"}},
		{"legacy fallback", "", "old", EncryptionKey{Value: "old", FromLegacy: true}},
		{"both equal", "same", "same", EncryptionKey{Value: "same"}},
		{"both differ: legacy ignored", "new", "old", EncryptionKey{Value: "new", LegacyIgnored: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetenv(t, EncryptionKeyEnv)
			unsetenv(t, LegacyEncryptionKeyEnv)
			if tt.key != "" {
				t.Setenv(EncryptionKeyEnv, tt.key)
			}
			if tt.legacy != "" {
				t.Setenv(LegacyEncryptionKeyEnv, tt.legacy)
			}
			if got := c.GetEncryptionKey(); got != tt.want {
				t.Fatalf("GetEncryptionKey() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestGetCloudflareAPIURL(t *testing.T) {
	cfg := NewServerConfig("standalone")
	t.Setenv("CLOUDFLARE_API_URL", "")
	if got := cfg.GetCloudflareAPIURL(); got != "https://api.cloudflare.com/client/v4" {
		t.Errorf("default = %q", got)
	}
	t.Setenv("CLOUDFLARE_API_URL", " http://127.0.0.1:9/client/v4/ ")
	if got := cfg.GetCloudflareAPIURL(); got != "http://127.0.0.1:9/client/v4" {
		t.Errorf("set = %q", got)
	}
}
