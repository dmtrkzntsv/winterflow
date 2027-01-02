package config

import (
	"cmp"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type ServerConfig struct {
	mode         string
	releaseAsset string
	// restoreCommand is what SetRestoreCommand was given.
	restoreCommand string
}

// NewServerConfig is the configuration of one mode: "standalone",
// "connected" (the same program on a server connected to Winterflow cloud) or
// "distributed" (the control plane's API and hubs).
func NewServerConfig(mode string) *ServerConfig {
	return &ServerConfig{mode: mode, releaseAsset: "winterflow"}
}

// SetReleaseAsset names the release file this binary was built as, which a
// self-update downloads; "winterflow" unless set.
func (c *ServerConfig) SetReleaseAsset(name string) { c.releaseAsset = name }

func (c *ServerConfig) GetReleaseAsset() string { return c.releaseAsset }

// SetRestoreCommand says what people are told to type to restore this server's
// database from a copy.
func (c *ServerConfig) SetRestoreCommand(command string) { c.restoreCommand = command }

func (c *ServerConfig) GetRestoreCommand() string {
	return cmp.Or(c.restoreCommand, "sudo winterflow restore-database")
}

func (c *ServerConfig) GetLogLevel() string {
	return os.Getenv("LOG_LEVEL")
}

// The web port and address were called API_PORT and API_LISTEN_ADDR; installed
// env files still have those names, so they are read when the new one is empty.
const (
	envWebPort          = "WEB_PORT"
	envOldWebPort       = "API_PORT"
	envWebListenAddr    = "WEB_LISTEN_ADDR"
	envOldWebListenAddr = "API_LISTEN_ADDR"

	envWebTLS = "WEB_TLS"

	defaultWebPort          = 8080
	defaultConnectedWebPort = 7443
)

// WebPort is where the web UI and its API listen.
type WebPort struct {
	Port    int    // 0: the UI is off
	Problem string // why a set value is not used, "" when fine
}

// renamedEnv reads a renamed variable: the name the value came from and the
// value. An empty value counts as unset under either name.
func renamedEnv(name, old string) (string, string) {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return name, v
	}
	return old, strings.TrimSpace(os.Getenv(old))
}

// GetWebPort is WEB_PORT; unset or unusable it is 7443 on a server that is or was
// connected to Winterflow cloud and 8080 otherwise.
func (c *ServerConfig) GetWebPort() WebPort {
	def := defaultWebPort
	if c.EverConnected() {
		def = defaultConnectedWebPort
	}
	name, v := renamedEnv(envWebPort, envOldWebPort)
	if v == "" {
		return WebPort{Port: def}
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 65535 {
		// The value is not quoted: a misplaced line could put a secret here.
		return WebPort{Port: def, Problem: fmt.Sprintf("%s is not a port from 0 to 65535, so %d is used.", name, def)}
	}
	return WebPort{Port: n}
}

// GetWebListenAddr is the address the web server listens on: WEB_LISTEN_ADDR
// (an IP or host; empty = every interface) joined with the web port.
func (c *ServerConfig) GetWebListenAddr() string {
	_, host := renamedEnv(envWebListenAddr, envOldWebListenAddr)
	return net.JoinHostPort(host, strconv.Itoa(c.GetWebPort().Port))
}

// WebTLS reports whether the web UI serves HTTPS itself: on a server that is
// or was connected to Winterflow cloud, unless WEB_TLS is off. Any other serves
// plain HTTP.
func (c *ServerConfig) WebTLS() bool { return c.EverConnected() && webTLS() != "off" }

func webTLS() string { return strings.ToLower(strings.TrimSpace(os.Getenv(envWebTLS))) }

// WebEnvWarnings names each variable that is set under both its new and its
// old name with different values, where the new name wins, and a WEB_TLS that
// is not used. Like GetWebPort it quotes no value.
func (c *ServerConfig) WebEnvWarnings() []string {
	var out []string
	for _, p := range [][2]string{{envWebPort, envOldWebPort}, {envWebListenAddr, envOldWebListenAddr}} {
		v, old := strings.TrimSpace(os.Getenv(p[0])), strings.TrimSpace(os.Getenv(p[1]))
		if v != "" && old != "" && v != old {
			out = append(out, fmt.Sprintf("%s and %s are both set and differ, so %s is used.", p[0], p[1], p[0]))
		}
	}
	switch v := webTLS(); {
	case c.EverConnected() && v != "" && v != "on" && v != "off":
		out = append(out, envWebTLS+" is neither on nor off, so on is used.")
	case c.IsStandalone() && !c.EverConnected() && v == "on":
		out = append(out, envWebTLS+"=on counts only on a server connected to Winterflow cloud, so this one serves plain HTTP.")
	}
	return out
}

func (c *ServerConfig) GetWebURL() string {
	return os.Getenv("WEB_URL")
}

// GetSecureCookies reports whether auth cookies should carry the Secure flag.
// Secure cookies are only sent over HTTPS (browsers also treat localhost as
// secure), so we derive this from the WEB_URL scheme: https in production,
// off for plain-http dev (e.g. accessing the dev server over http://<host>),
// where a Secure cookie would be silently dropped and every request 401s.
func (c *ServerConfig) GetSecureCookies() bool {
	return strings.HasPrefix(os.Getenv("WEB_URL"), "https://")
}

const sqliteScheme = "sqlite://"

// GetDbURL is DATABASE_URL. Standalone defaults to a local SQLite file;
// the distributed API has no default (Postgres is required). A connected
// server goes on with the SQLite file it had as a standalone; without one, or
// with a Postgres URL, its database is in the agent's data folder. It stays there
// when the server is disconnected.
func (c *ServerConfig) GetDbURL() string {
	v := os.Getenv("DATABASE_URL")
	if c.EverConnected() && !strings.HasPrefix(v, sqliteScheme) {
		return sqliteScheme + filepath.Join(c.GetAgentDataDir(), DatabaseFile)
	}
	if v == "" && c.IsStandalone() {
		return sqliteScheme + DatabaseFile
	}
	return v
}

// DatabaseNamed reports whether DATABASE_URL names a SQLite file, rather than
// GetDbURL its default.
func (c *ServerConfig) DatabaseNamed() bool {
	return strings.HasPrefix(os.Getenv("DATABASE_URL"), sqliteScheme)
}

// DatabaseFile is the name of a server's own database where DATABASE_URL names
// none.
const DatabaseFile = "winterflow.sqlite"

// DatabasePath is the file of the SQLite database, "" for another one.
func (c *ServerConfig) DatabasePath() string {
	path, ok := strings.CutPrefix(c.GetDbURL(), sqliteScheme)
	if !ok {
		return ""
	}
	return path
}

// ValidateDatabaseURL checks the DATABASE_URL scheme against the topology:
// standalone takes sqlite or postgres, the distributed API postgres only.
func (c *ServerConfig) ValidateDatabaseURL() error {
	u := c.GetDbURL()
	isPG := strings.HasPrefix(u, "postgres://") || strings.HasPrefix(u, "postgresql://")
	isSQLite := strings.HasPrefix(u, "sqlite://")
	if c.IsStandalone() {
		if !isPG && !isSQLite {
			return fmt.Errorf("DATABASE_URL must start with sqlite://, postgres:// or postgresql:// in standalone mode")
		}
		return nil
	}
	if !isPG {
		return fmt.Errorf("DATABASE_URL must start with postgres:// or postgresql:// in distributed mode (SQLite is standalone only)")
	}
	return nil
}

// ValidateEnrollment checks that the CA the API signs agent certificates
// with (HUB_CERT_DIR) exists and that its key matches its certificate.
func (c *ServerConfig) ValidateEnrollment() error {
	if _, err := tls.LoadX509KeyPair(c.GetHubCACertPath(), c.GetHubCAKeyPath()); err != nil {
		return fmt.Errorf("enrollment CA (%s, %s): %w", c.GetHubCACertPath(), c.GetHubCAKeyPath(), err)
	}
	return nil
}

func (c *ServerConfig) GetAllowedOrigins() string {
	v := os.Getenv("CORS_ALLOW_ORIGINS")
	if v == "" {
		return "*"
	}
	return v
}

// IsAuthSupported reports whether an OPTIONAL sign-in provider ("google",
// "github", "cloudflare", "apple", "oidc") has every variable it needs, in either topology. The
// local email+password provider is always on and never consulted here.
func (c *ServerConfig) IsAuthSupported(a string) bool {
	switch a {
	case "google":
		gcid, gcs := c.GetGoogleAuth()
		return gcid != "" && gcs != ""
	case "github":
		id, secret := c.GetGitHubAuth()
		return id != "" && secret != ""
	case "cloudflare":
		id, secret := c.GetCloudflareAuth()
		return id != "" && secret != ""
	case "apple":
		a := c.GetAppleAuth()
		return a.ClientID != "" && a.TeamID != "" && a.KeyID != "" && a.PrivateKeyPath != ""
	case "oidc":
		o := c.GetOIDCAuth()
		return o.Issuer != "" && o.ClientID != "" && o.ClientSecret != ""
	}
	return false
}

// IsRegistrationEnabled reports whether self-signup is open. Default on;
// set REGISTRATION_ENABLED=false to close it. The first-user claim step
// ignores this (a fresh instance must never be unclaimable). A connected
// server has no accounts to register, and a disconnected one has its owner.
func (c *ServerConfig) IsRegistrationEnabled() bool {
	if c.EverConnected() {
		return false
	}
	switch strings.ToLower(os.Getenv("REGISTRATION_ENABLED")) {
	case "false", "0":
		return false
	default:
		return true
	}
}

func (c *ServerConfig) GetGoogleAuth() (clientID string, clientSecret string) {
	return os.Getenv("AUTH_GOOGLE_CLIENT_ID"), os.Getenv("AUTH_GOOGLE_CLIENT_SECRET")
}

// GetGitHubAuth reads AUTH_GITHUB_CLIENT_ID and AUTH_GITHUB_CLIENT_SECRET
// (a GitHub OAuth app's).
func (c *ServerConfig) GetGitHubAuth() (clientID string, clientSecret string) {
	return strings.TrimSpace(os.Getenv("AUTH_GITHUB_CLIENT_ID")), os.Getenv("AUTH_GITHUB_CLIENT_SECRET")
}

// GetCloudflareAuth reads AUTH_CLOUDFLARE_CLIENT_ID and
// AUTH_CLOUDFLARE_CLIENT_SECRET (an OAuth client registered at Cloudflare).
func (c *ServerConfig) GetCloudflareAuth() (clientID string, clientSecret string) {
	return strings.TrimSpace(os.Getenv("AUTH_CLOUDFLARE_CLIENT_ID")), strings.TrimSpace(os.Getenv("AUTH_CLOUDFLARE_CLIENT_SECRET"))
}

// AppleAuth is Sign in with Apple's configuration: the Services ID
// (ClientID), the team and key ids, and the path of the .p8 key that signs
// the client secret.
type AppleAuth struct {
	ClientID, TeamID, KeyID, PrivateKeyPath string
}

// GetAppleAuth reads AUTH_APPLE_CLIENT_ID, AUTH_APPLE_TEAM_ID,
// AUTH_APPLE_KEY_ID and AUTH_APPLE_PRIVATE_KEY_PATH.
func (c *ServerConfig) GetAppleAuth() AppleAuth {
	return AppleAuth{
		ClientID:       strings.TrimSpace(os.Getenv("AUTH_APPLE_CLIENT_ID")),
		TeamID:         strings.TrimSpace(os.Getenv("AUTH_APPLE_TEAM_ID")),
		KeyID:          strings.TrimSpace(os.Getenv("AUTH_APPLE_KEY_ID")),
		PrivateKeyPath: strings.TrimSpace(os.Getenv("AUTH_APPLE_PRIVATE_KEY_PATH")),
	}
}

// OIDCAuth is a generic OpenID Connect provider's configuration; Name is
// its button label.
type OIDCAuth struct {
	Issuer, ClientID, ClientSecret, Name string
}

// GetOIDCAuth reads AUTH_OIDC_ISSUER, AUTH_OIDC_CLIENT_ID,
// AUTH_OIDC_CLIENT_SECRET and AUTH_OIDC_NAME (default "SSO").
func (c *ServerConfig) GetOIDCAuth() OIDCAuth {
	name := strings.TrimSpace(os.Getenv("AUTH_OIDC_NAME"))
	if name == "" {
		name = "SSO"
	}
	return OIDCAuth{
		Issuer:       strings.TrimSpace(os.Getenv("AUTH_OIDC_ISSUER")),
		ClientID:     strings.TrimSpace(os.Getenv("AUTH_OIDC_CLIENT_ID")),
		ClientSecret: os.Getenv("AUTH_OIDC_CLIENT_SECRET"),
		Name:         name,
	}
}

// GetPublicOrigin is WEB_URL as the instance's public origin
// ("scheme://host[:port]", host lower-cased), for redirect URIs registered
// with a provider and as the OAuth authorization server's issuer. ok is
// false unless WEB_URL is an https origin with no path, query or fragment
// (a trailing "/" is allowed), or the same over plain http on a loopback
// host (local development).
func (c *ServerConfig) GetPublicOrigin() (origin string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(os.Getenv("WEB_URL")))
	if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	switch u.Scheme {
	case "https":
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", false
		}
	default:
		return "", false
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), true
}

// EncryptionKeyEnv names the secret alert notification channel URLs are
// encrypted with at rest.
const EncryptionKeyEnv = "ENCRYPTION_KEY"

// LegacyEncryptionKeyEnv is the variable ENCRYPTION_KEY was called before
// sessions became opaque tokens. It is still read when ENCRYPTION_KEY is
// unset, so an upgraded install keeps decrypting what it stored.
const LegacyEncryptionKeyEnv = "JWT_SECRET"

// EncryptionKey is the resolved ENCRYPTION_KEY.
type EncryptionKey struct {
	// Value is the key; empty when neither variable is set.
	Value string
	// FromLegacy is set when Value came from JWT_SECRET (ENCRYPTION_KEY
	// unset): the caller should warn that the name is deprecated.
	FromLegacy bool
	// LegacyIgnored is set when both are set to different values: JWT_SECRET
	// is ignored, and the caller should say so.
	LegacyIgnored bool
	// Problem says why there is no Value although there should be one.
	Problem string
}

// EncryptionKeyFile, in the agent's data folder, is the encryption key of a
// server that was disconnected from Winterflow cloud and has none in its
// settings, which the disconnect doesn't change.
const EncryptionKeyFile = "encryption.key"

// EncryptionKeyPath is where that file is.
func (c *ServerConfig) EncryptionKeyPath() string {
	return filepath.Join(c.GetAgentDataDir(), EncryptionKeyFile)
}

// GetEncryptionKey is ENCRYPTION_KEY, the secret alert notification channel
// URLs are encrypted with at rest. When it is unset it falls back to the
// legacy JWT_SECRET: the key derivation is the same, so channels stored
// before the rename still open. After both comes EncryptionKeyFile. It is never
// made here: a new one would leave everything that was stored unreadable.
func (c *ServerConfig) GetEncryptionKey() EncryptionKey {
	key, legacy := os.Getenv(EncryptionKeyEnv), os.Getenv(LegacyEncryptionKeyEnv)
	switch {
	case key != "":
		return EncryptionKey{Value: key, LegacyIgnored: legacy != "" && legacy != key}
	case legacy != "":
		return EncryptionKey{Value: legacy, FromLegacy: true}
	case c.IsDisconnected():
		raw, err := os.ReadFile(c.EncryptionKeyPath())
		if err == nil && strings.TrimSpace(string(raw)) == "" {
			err = errors.New(c.EncryptionKeyPath() + " is empty")
		}
		if err != nil {
			return EncryptionKey{Problem: fmt.Sprintf("The encryption key can't be read: %v. Put the file back, or set %s.", err, EncryptionKeyEnv)}
		}
		return EncryptionKey{Value: strings.TrimSpace(string(raw))}
	}
	return EncryptionKey{}
}

// DefaultCloudflareAPIURL is Cloudflare's API.
const DefaultCloudflareAPIURL = "https://api.cloudflare.com/client/v4"

// GetCloudflareAPIURL is CLOUDFLARE_API_URL, the Cloudflare API publishing
// through a tunnel talks to; default DefaultCloudflareAPIURL. A trailing
// slash is dropped.
func (c *ServerConfig) GetCloudflareAPIURL() string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("CLOUDFLARE_API_URL")), "/"); v != "" {
		return v
	}
	return DefaultCloudflareAPIURL
}

// DefaultCloudflareOAuthURL is Cloudflare's authorization server.
const DefaultCloudflareOAuthURL = "https://dash.cloudflare.com"

// CloudflareOAuth is the OAuth client people connect Cloudflare with.
type CloudflareOAuth struct{ URL, ClientID, ClientSecret string }

// GetCloudflareOAuth is CLOUDFLARE_OAUTH_CLIENT_ID, CLOUDFLARE_OAUTH_CLIENT_SECRET
// and CLOUDFLARE_OAUTH_URL (default DefaultCloudflareOAuthURL). Without the
// first two people connect with an API token only.
func (c *ServerConfig) GetCloudflareOAuth() CloudflareOAuth {
	o := CloudflareOAuth{
		URL:          strings.TrimSpace(os.Getenv("CLOUDFLARE_OAUTH_URL")),
		ClientID:     strings.TrimSpace(os.Getenv("CLOUDFLARE_OAUTH_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv("CLOUDFLARE_OAUTH_CLIENT_SECRET")),
	}
	if o.URL == "" {
		o.URL = DefaultCloudflareOAuthURL
	}
	return o
}

func (c *ServerConfig) GetRedisCredentials() (addr, pass string, db int) {
	addr, pass = os.Getenv("REDIS_ADDR"), os.Getenv("REDIS_PASSWORD")
	db, err := strconv.Atoi(os.Getenv("REDIS_DB"))
	if err != nil {
		db = 0
	}
	return addr, pass, db
}

// GetRedisUsername is the Redis ACL user to connect as (REDIS_USERNAME);
// empty means the default user. A hub connects as its own user,
// hub:<hub_id>, created by the API when the hub enrolls.
func (c *ServerConfig) GetRedisUsername() string {
	return os.Getenv("REDIS_USERNAME")
}

// GetRedisTLS reports whether Redis connections use TLS. REDIS_TLS wins;
// otherwise on, and off for a standalone that is not connected (which never
// builds a Redis client anyway).
func (c *ServerConfig) GetRedisTLS() bool {
	switch strings.ToLower(os.Getenv("REDIS_TLS")) {
	case "true", "1":
		return true
	case "false", "0":
		return false
	}
	return !c.IsStandalone() || c.IsConnected()
}

// GetRedisCACertPath is the CA that signed Redis's certificate; default the
// Winterflow CA.
func (c *ServerConfig) GetRedisCACertPath() string {
	if v := os.Getenv("REDIS_CA_CERT_PATH"); v != "" {
		return v
	}
	return c.GetHubCACertPath()
}

// Bus channel names are fixed. Standalone's in-process bridge uses the plain
// request queue; in the distributed topology each hub reads its own
// HubRequestQueue.
func (c *ServerConfig) GetBusRequestQueue() string  { return "bus:requests" }
func (c *ServerConfig) GetBusResponseQueue() string { return "bus:responses" }

// GetBusEventsQueue is the channel agents push unsolicited events onto
// (heartbeat liveness, app/server status).
func (c *ServerConfig) GetBusEventsQueue() string { return "bus:events" }

// HubRequestQueue is the API->hub command queue of one hub.
func (c *ServerConfig) HubRequestQueue(hubID string) string { return "bus:requests:" + hubID }

// GetHubRequestsChannel carries hub->API requests (agent auth, enrollment).
func (c *ServerConfig) GetHubRequestsChannel() string { return "hub:requests" }

// GetHubBroadcastChannel carries API->all-hubs messages.
func (c *ServerConfig) GetHubBroadcastChannel() string { return "hub:broadcast" }

// HubResponsesChannel carries API->hub replies for one hub.
func HubResponsesChannel(hubID string) string { return "hub:responses:" + hubID }

// GetAgentDataDir is the root under which the agent stores app revisions and
// rendered deployments. Defaults to "data" (relative to the working directory)
// to match the repo layout; override with AGENT_DATA_DIR in production
// (v1 used /opt/winterflow).
func (c *ServerConfig) GetAgentDataDir() string {
	if v := os.Getenv("AGENT_DATA_DIR"); v != "" {
		return v
	}
	return DefaultAgentDataDir
}

// DefaultAgentDataDir is GetAgentDataDir without AGENT_DATA_DIR.
const DefaultAgentDataDir = "data"

// GetAppsDataDir holds the canonical per-app deployment folders (each one a
// git repository): {dataDir}/apps-data/{appID}/. The sibling GetAppsDir holds
// human-readable symlinks into it.
func (c *ServerConfig) GetAppsDataDir() string {
	return path.Join(c.GetAgentDataDir(), "apps-data")
}

// GetAppsDir holds the rendered, ready-to-run deployments:
// {dataDir}/apps/{appID}/.
func (c *ServerConfig) GetAppsDir() string {
	return path.Join(c.GetAgentDataDir(), "apps")
}

func (c *ServerConfig) GetHubHost() string {
	return os.Getenv("HUB_HOST")
}

func (c *ServerConfig) GetHubPort() string {
	return os.Getenv("HUB_PORT")
}

// DefaultWinterflowAPIURL is the API an agent asks where to connect when
// WINTERFLOW_API_URL is unset.
const DefaultWinterflowAPIURL = "https://api.winterflow.dev"

// GetWinterflowAPIURL is the API origin the agent asks which hub to connect
// to (POST /api/v1/agent/hub). Enrollment writes it to the agent's env file;
// default DefaultWinterflowAPIURL. A trailing slash is dropped.
func (c *ServerConfig) GetWinterflowAPIURL() string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("WINTERFLOW_API_URL")), "/"); v != "" {
		return v
	}
	return DefaultWinterflowAPIURL
}

// GetHubPublicAddr is the host:port agents dial to reach this hub.
func (c *ServerConfig) GetHubPublicAddr() string {
	return strings.TrimSpace(os.Getenv("HUB_PUBLIC_ADDR"))
}

// GetHubID identifies a hub on the bus: the host part of HUB_PUBLIC_ADDR,
// lower-cased (host names are case-insensitive; the API's hub join derives
// the same id for the hub's certificate).
func (c *ServerConfig) GetHubID() string {
	host, _, err := net.SplitHostPort(c.GetHubPublicAddr())
	if err != nil {
		return ""
	}
	return strings.ToLower(host)
}

// GetHubCapacity is how many agents this hub should carry (default 1000).
func (c *ServerConfig) GetHubCapacity() int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("HUB_CAPACITY")))
	if err != nil || n < 1 {
		return 1000
	}
	return n
}

// GetHubAccepting reports whether new agents may be assigned to this hub
// (default true; HUB_ACCEPTING=false drains it of new enrollments).
func (c *ServerConfig) GetHubAccepting() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HUB_ACCEPTING"))) {
	case "false", "0", "no", "off":
		return false
	}
	return true
}

// ValidateHub checks HUB_PUBLIC_ADDR is a host:port.
func (c *ServerConfig) ValidateHub() error {
	host, port, err := net.SplitHostPort(c.GetHubPublicAddr())
	if err != nil || host == "" || port == "" {
		return fmt.Errorf("HUB_PUBLIC_ADDR must be host:port (got %q)", c.GetHubPublicAddr())
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("HUB_PUBLIC_ADDR has an invalid port %q", port)
	}
	return nil
}

// IsMetricsEnabled reports METRICS_ENABLED: default on, false (or 0) turns
// it off. The agent's own switch is its monitoring setting, copied from
// this variable once; whether the API stores metrics is StoresMetrics.
func (c *ServerConfig) IsMetricsEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("METRICS_ENABLED"))) {
	case "false", "0", "no", "off":
		return false
	default:
		return true
	}
}

// AllowsPrivateAlertTargets reports whether alert notifications may go to
// loopback, private and link-local addresses (a LAN ntfy, Gotify or mail
// server). Default: allowed in standalone (the box's own network is the
// point), refused by the distributed API, whose self-registered orgs must
// not reach its internal network. ALERTS_ALLOW_PRIVATE_TARGETS=true/false
// overrides either default.
func (c *ServerConfig) AllowsPrivateAlertTargets() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ALERTS_ALLOW_PRIVATE_TARGETS"))) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return c.IsStandalone()
	}
}

// The ingress port variables; they stay in env.
const (
	envIngressHTTPPort  = "INGRESS_HTTP_PORT"
	envIngressHTTPSPort = "INGRESS_HTTPS_PORT"
)

// ingressPort reads a port variable: ok is false when it is set but not a
// port from 1 to 65535.
func ingressPort(name string) (port int, set, ok bool) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return 0, false, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		return 0, true, false
	}
	return n, true, true
}

func ingressPortOr(name string, fallback int) int {
	if p, set, ok := ingressPort(name); set && ok {
		return p
	}
	return fallback
}

// GetIngressHTTPPort is the embedded proxy's HTTP port (default 80, also
// for a value that is not a port).
func (c *ServerConfig) GetIngressHTTPPort() int { return ingressPortOr(envIngressHTTPPort, 80) }

// GetIngressHTTPSPort is the embedded proxy's HTTPS port (default 443, also
// for a value that is not a port).
func (c *ServerConfig) GetIngressHTTPSPort() int { return ingressPortOr(envIngressHTTPSPort, 443) }

// IngressPortIssues names the ingress port variables that are set but not
// a port from 1 to 65535, so their default is used.
func (c *ServerConfig) IngressPortIssues() []string {
	var out []string
	for _, name := range []string{envIngressHTTPPort, envIngressHTTPSPort} {
		if _, _, ok := ingressPort(name); !ok {
			out = append(out, name)
		}
	}
	return out
}

func (c *ServerConfig) GetHubCertDir() string {
	return os.Getenv("HUB_CERT_DIR")
}

func (c *ServerConfig) GetHubCACertFilename() string {
	return "ca.crt"
}

func (c *ServerConfig) GetHubCACertPath() string {
	return path.Join(c.GetHubCertDir(), c.GetHubCACertFilename())
}

func (c *ServerConfig) GetHubCAKeyFilename() string {
	return "ca.key"
}

func (c *ServerConfig) GetHubCAKeyPath() string {
	return path.Join(c.GetHubCertDir(), c.GetHubCAKeyFilename())
}

func (c *ServerConfig) GetHubCertFilename() string {
	return "hub.crt"
}

func (c *ServerConfig) GetHubCertPath() string {
	return path.Join(c.GetHubCertDir(), c.GetHubCertFilename())
}

func (c *ServerConfig) GetHubKeyFilename() string {
	return "hub.key"
}

func (c *ServerConfig) GetHubKeyPath() string {
	return path.Join(c.GetHubCertDir(), c.GetHubKeyFilename())
}

func (c *ServerConfig) GetAgentCertFilename() string {
	return "agent.crt"
}

func (c *ServerConfig) GetAgentCertPath() string {
	return path.Join(c.GetHubCertDir(), c.GetAgentCertFilename())
}

func (c *ServerConfig) GetAgentKeyFilename() string {
	return "agent.key"
}

func (c *ServerConfig) GetAgentKeyPath() string {
	return path.Join(c.GetHubCertDir(), c.GetAgentKeyFilename())
}

// GetAgentCACertPath returns the path to the CA certificate the agent uses to
// verify the hub. It is the same CA that signs the hub's server certificate;
// an explicit AGENT_CA_CERT_PATH overrides it for deployments that ship the CA
// separately from the hub cert directory.
func (c *ServerConfig) GetAgentCACertPath() string {
	if p := os.Getenv("AGENT_CA_CERT_PATH"); p != "" {
		return p
	}
	return c.GetHubCACertPath()
}

// StoresMetrics reports whether the API stores resource metrics and serves
// their charts. A standalone API always does: its agent's monitoring
// setting is the switch, so an old METRICS_ENABLED line cannot override it.
// The distributed API follows IsMetricsEnabled, the operator's option.
func (c *ServerConfig) StoresMetrics() bool {
	return c.IsStandalone() || c.IsMetricsEnabled()
}

// IsStandalone reports whether the agent, the API and the web UI are one
// process on one server, connected to Winterflow cloud or not.
func (c *ServerConfig) IsStandalone() bool {
	return c.mode == "standalone" || c.EverConnected()
}

// IsConnected reports whether that server is connected to Winterflow cloud,
// so its owner is known and nobody may claim it.
func (c *ServerConfig) IsConnected() bool {
	return c.mode == "connected"
}

// IsDisconnected reports whether that server is a standalone that left
// Winterflow cloud (serverstate.DisconnectedFile). It has an owner, keeps the
// address and the database it had, and may never be claimed either.
func (c *ServerConfig) IsDisconnected() bool {
	return c.mode == "disconnected"
}

// EverConnected reports whether the server is or was connected to Winterflow
// cloud: what stays the same when it leaves. Nobody may claim such a server.
func (c *ServerConfig) EverConnected() bool { return c.IsConnected() || c.IsDisconnected() }

// GetCloudConnected is CLOUD_CONNECTED, one of the signs that a server is
// connected to Winterflow cloud; IsConnected is the answer.
func (c *ServerConfig) GetCloudConnected() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CLOUD_CONNECTED"))) {
	case "true", "1":
		return true
	}
	return false
}

// DefaultCatalogURL is where winterflow.io publishes the catalog feed.
const DefaultCatalogURL = "https://winterflow.io/catalog/catalog.json"

// DefaultCatalogPublicKey verifies the published catalog feed: the ed25519
// public key (standard base64) whose private half signs winterflow.io's
// build of the feed.
const DefaultCatalogPublicKey = "QAyhWPQDK0IS8UvVtNA3X/vXwSisba2Lx/7bxI3CG0E="

// minCatalogRefresh keeps CATALOG_REFRESH from polling the feed more than
// every 5 minutes.
const minCatalogRefresh = 5 * time.Minute

// GetCatalogURL is the catalog feed the API syncs (api, standalone).
// Unset is DefaultCatalogURL; set but empty switches the catalog off.
func (c *ServerConfig) GetCatalogURL() string {
	if v, ok := os.LookupEnv("CATALOG_URL"); ok {
		return strings.TrimSpace(v)
	}
	return DefaultCatalogURL
}

// GetCatalogPublicKey is the key the feed's signature must verify against
// (api, standalone; default DefaultCatalogPublicKey).
func (c *ServerConfig) GetCatalogPublicKey() string {
	if v := strings.TrimSpace(os.Getenv("CATALOG_PUBLIC_KEY")); v != "" {
		return v
	}
	return DefaultCatalogPublicKey
}

// GetCatalogRefresh is how often the API syncs the catalog feed (api,
// standalone): a Go duration, default 24h; an unparsable or non-positive
// value is 24h, anything under 5m is raised to 5m.
func (c *ServerConfig) GetCatalogRefresh() time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("CATALOG_REFRESH")))
	if err != nil || d <= 0 {
		return 24 * time.Hour
	}
	return max(d, minCatalogRefresh)
}

// GetGitHubReleasesURL is the base URL self-update binaries are downloaded
// from. The expected layout is {base}/{vX.Y.Z}/{asset}-{os}-{arch} where asset
// is "winterflow" or "agent" (GetReleaseAsset): the asset naming produced by
// .goreleaser.yaml and consumed by scripts/install.sh. Override with
// GITHUB_RELEASES_URL.
func (c *ServerConfig) GetGitHubReleasesURL() string {
	if v := os.Getenv("GITHUB_RELEASES_URL"); v != "" {
		return v
	}
	return "https://github.com/dmtrkzntsv/winterflow/releases/download"
}
