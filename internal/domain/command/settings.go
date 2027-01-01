package command

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The agent's settings: {AGENT_DATA_DIR}/settings.json, one section per
// feature. exec bounds app command runs; backups, monitoring, ports and
// ingress are the server's own options.

// FeatureSettingsServer marks an agent that knows the backups, monitoring,
// ports and ingress sections.
const FeatureSettingsServer = "settings_server"

// ExecSettings is the settings file's exec section.
type ExecSettings struct {
	TimeoutSeconds int   `json:"timeout_seconds"`
	OutputBytes    int64 `json:"output_bytes"` // output kept per run
	PerApp         int   `json:"per_app"`      // live runs per app
	PerServer      int   `json:"per_server"`   // live runs on the server
}

// Exec settings bounds.
const (
	MaxExecTimeoutSeconds = 86400
	MinExecOutputBytes    = 64 << 10
	MaxExecOutputBytes    = 64 << 20
	MaxExecPerApp         = 50
	MaxExecPerServer      = 50
)

// DefaultExecSettings are the exec settings when the file has none.
func DefaultExecSettings() ExecSettings {
	return ExecSettings{TimeoutSeconds: 300, OutputBytes: 1 << 20, PerApp: 5, PerServer: 50}
}

func (s ExecSettings) Validate() error {
	if s.TimeoutSeconds < 1 || s.TimeoutSeconds > MaxExecTimeoutSeconds {
		return fmt.Errorf("timeout_seconds must be 1..%d", MaxExecTimeoutSeconds)
	}
	if s.OutputBytes < MinExecOutputBytes || s.OutputBytes > MaxExecOutputBytes {
		return fmt.Errorf("output_bytes must be %d..%d", MinExecOutputBytes, MaxExecOutputBytes)
	}
	if s.PerApp < 1 || s.PerApp > MaxExecPerApp {
		return fmt.Errorf("per_app must be 1..%d", MaxExecPerApp)
	}
	if s.PerServer < 1 || s.PerServer > MaxExecPerServer {
		return fmt.Errorf("per_server must be 1..%d", MaxExecPerServer)
	}
	return nil
}

// Server settings bounds.
const (
	MaxRetentionDays       = 36500
	MinDiskIntervalMinutes = 5
	MaxDiskIntervalMinutes = 525600
	MaxPort                = 65535
	MaxACMEEmailBytes      = 254
	MaxRateLimitRPS        = 100000
	MaxRateLimitBurst      = 1000000
	MaxTrustedProxies      = 200
)

// BackupSettings is the settings file's backups section.
type BackupSettings struct {
	// RetentionDays is how long backup copies are kept; 0 keeps them all.
	RetentionDays int `json:"retention_days" required:"true"`
}

// DefaultBackupSettings are the backups settings when the file has none.
func DefaultBackupSettings() BackupSettings { return BackupSettings{RetentionDays: 180} }

func (s BackupSettings) Validate() error {
	if s.RetentionDays < 0 || s.RetentionDays > MaxRetentionDays {
		return fmt.Errorf("retention_days must be 0..%d", MaxRetentionDays)
	}
	return nil
}

// MonitoringSettings is the settings file's monitoring section.
type MonitoringSettings struct {
	Enabled bool `json:"enabled" required:"true"`
	// DiskIntervalMinutes is how often disk usage is scanned; 0 turns the
	// scan off.
	DiskIntervalMinutes int `json:"disk_interval_minutes" required:"true"`
}

// DefaultMonitoringSettings are the monitoring settings when the file has none.
func DefaultMonitoringSettings() MonitoringSettings {
	return MonitoringSettings{Enabled: true, DiskIntervalMinutes: 60}
}

func (s MonitoringSettings) Validate() error {
	m := s.DiskIntervalMinutes
	if m != 0 && (m < MinDiskIntervalMinutes || m > MaxDiskIntervalMinutes) {
		return fmt.Errorf("disk_interval_minutes must be 0 (off) or %d..%d", MinDiskIntervalMinutes, MaxDiskIntervalMinutes)
	}
	return nil
}

// PortSettings is the settings file's ports section: the range host ports
// for exposed app ports are taken from.
type PortSettings struct {
	Low  int `json:"low" required:"true"`
	High int `json:"high" required:"true"`
}

// DefaultPortSettings are the ports settings when the file has none.
func DefaultPortSettings() PortSettings { return PortSettings{Low: 20000, High: 29999} }

func (s PortSettings) Validate() error {
	if s.Low < 1 || s.Low > MaxPort {
		return fmt.Errorf("low must be 1..%d", MaxPort)
	}
	if s.High < 1 || s.High > MaxPort {
		return fmt.Errorf("high must be 1..%d", MaxPort)
	}
	if s.Low > s.High {
		return errors.New("low must not be above high")
	}
	return nil
}

// IngressSettings is the settings file's ingress section.
type IngressSettings struct {
	Enabled bool `json:"enabled" required:"true"`
	// ACMEEmail is the account address for certificates; empty for none.
	ACMEEmail string `json:"acme_email" required:"true"`
	// RateLimitRPS is each client IP's request rate; 0 is no limit.
	RateLimitRPS   float64 `json:"rate_limit_rps" required:"true"`
	RateLimitBurst int     `json:"rate_limit_burst" required:"true"`
	// TrustedProxies are the IPs and CIDRs whose forwarded headers are
	// believed; always encoded as a list, and a save refuses null.
	TrustedProxies []string `json:"trusted_proxies" required:"true" nullable:"false"`
}

// DefaultIngressSettings are the ingress settings when the file has none.
func DefaultIngressSettings() IngressSettings {
	return IngressSettings{RateLimitRPS: 50, RateLimitBurst: 100, TrustedProxies: []string{}}
}

func (s IngressSettings) Validate() error {
	if err := validateACMEEmail(s.ACMEEmail); err != nil {
		return err
	}
	if !(s.RateLimitRPS >= 0 && s.RateLimitRPS <= MaxRateLimitRPS) { // also refuses NaN
		return fmt.Errorf("rate_limit_rps must be 0 (no limit) up to %d", MaxRateLimitRPS)
	}
	if s.RateLimitBurst < 1 || s.RateLimitBurst > MaxRateLimitBurst {
		return fmt.Errorf("rate_limit_burst must be 1..%d", MaxRateLimitBurst)
	}
	if len(s.TrustedProxies) > MaxTrustedProxies {
		return fmt.Errorf("trusted_proxies holds at most %d entries", MaxTrustedProxies)
	}
	for _, p := range s.TrustedProxies {
		if _, ok := parseProxy(p); !ok {
			return fmt.Errorf("trusted_proxies: %q is not an IP address or CIDR", p)
		}
	}
	return nil
}

// MarshalJSON writes trusted_proxies as a list, also when it is nil.
func (s IngressSettings) MarshalJSON() ([]byte, error) {
	type plain IngressSettings
	if s.TrustedProxies == nil {
		s.TrustedProxies = []string{}
	}
	return json.Marshal(plain(s))
}

// validateACMEEmail accepts empty or one plain address. Braces are refused:
// Caddy expands {env.X} and {file.X} in the email.
func validateACMEEmail(s string) error {
	if s == "" {
		return nil
	}
	if len(s) > MaxACMEEmailBytes {
		return fmt.Errorf("acme_email must be at most %d bytes", MaxACMEEmailBytes)
	}
	if strings.ContainsAny(s, "{}") {
		return errors.New("acme_email must not contain { or }")
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s {
		return errors.New("acme_email must be one plain address, like name@example.com")
	}
	return nil
}

// parseProxy reads an IP address or a CIDR as a prefix. An address with a
// zone (fe80::1%eth0) is refused, as Caddy refuses it.
func parseProxy(s string) (netip.Prefix, bool) {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p, true
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(a, a.BitLen()), true
}

// TrustsEveryone reports whether proxies hold a /0 of either family, which
// believes every client's forwarded headers.
func TrustsEveryone(proxies []string) bool {
	for _, s := range proxies {
		if p, ok := parseProxy(s); ok && p.Bits() == 0 {
			return true
		}
	}
	return false
}

// Request-side sections: every key must be given, not null, and nothing
// else, since a save replaces the whole section and a missing key must
// never read as false or 0.
type (
	BackupSettingsInput     BackupSettings
	MonitoringSettingsInput MonitoringSettings
	PortSettingsInput       PortSettings
	IngressSettingsInput    IngressSettings
)

func (s *BackupSettingsInput) UnmarshalJSON(data []byte) error {
	return decodeSection(data, (*BackupSettings)(s), "retention_days")
}

func (s *MonitoringSettingsInput) UnmarshalJSON(data []byte) error {
	return decodeSection(data, (*MonitoringSettings)(s), "enabled", "disk_interval_minutes")
}

func (s *PortSettingsInput) UnmarshalJSON(data []byte) error {
	return decodeSection(data, (*PortSettings)(s), "low", "high")
}

func (s *IngressSettingsInput) UnmarshalJSON(data []byte) error {
	type plain IngressSettings // without IngressSettings' methods
	return decodeSection(data, (*plain)(s),
		"enabled", "acme_email", "rate_limit_rps", "rate_limit_burst", "trusted_proxies")
}

// ClosedSchema marks the request-side sections as refusing unknown keys
// in the API's documentation.
func (BackupSettingsInput) ClosedSchema()     {}
func (MonitoringSettingsInput) ClosedSchema() {}
func (PortSettingsInput) ClosedSchema()       {}
func (IngressSettingsInput) ClosedSchema()    {}

// MarshalJSON writes trusted_proxies as a list, also when it is nil.
func (s IngressSettingsInput) MarshalJSON() ([]byte, error) {
	return IngressSettings(s).MarshalJSON()
}

// decodeSection decodes one object into into, refusing a key that is
// missing, null or not in keys, by name.
func decodeSection(data []byte, into any, keys ...string) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("must be an object")
	}
	known := make(map[string]bool, len(keys))
	for _, k := range keys {
		known[k] = true
		v, ok := raw[k]
		if !ok {
			return fmt.Errorf("%s is required", k)
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return fmt.Errorf("%s must not be null", k)
		}
	}
	if extra := unknownKeys(raw, known); len(extra) > 0 {
		return fmt.Errorf("unknown key %s", extra[0])
	}
	return json.Unmarshal(data, into)
}

func unknownKeys(raw map[string]json.RawMessage, known map[string]bool) []string {
	var out []string
	for k := range raw {
		if !known[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Settings is the agent's settings file, one section per feature. A nil
// section was not reported (an agent that does not know it). Reads are
// lenient: a newer agent may answer keys this build does not know.
type Settings struct {
	Exec       ExecSettings        `json:"exec"`
	Backups    *BackupSettings     `json:"backups,omitempty"`
	Monitoring *MonitoringSettings `json:"monitoring,omitempty"`
	Ports      *PortSettings       `json:"ports,omitempty"`
	Ingress    *IngressSettings    `json:"ingress,omitempty"`
}

// SettingsGetRequest asks for every section, defaults filled in.
type SettingsGetRequest struct{}

// SettingsSaveRequest replaces the sections given; nil sections are kept.
// Bases sends back, per section, the base the change was made against (a
// hash of the section's stored values), so a section changed meanwhile is
// refused.
type SettingsSaveRequest struct {
	Exec       *ExecSettings            `json:"exec,omitempty"`
	Backups    *BackupSettingsInput     `json:"backups,omitempty"`
	Monitoring *MonitoringSettingsInput `json:"monitoring,omitempty"`
	Ports      *PortSettingsInput       `json:"ports,omitempty"`
	Ingress    *IngressSettingsInput    `json:"ingress,omitempty"`
	Bases      map[string]string        `json:"bases,omitempty"`
}

// strictSections are the save's sections that refuse null.
var strictSections = []string{"backups", "monitoring", "ports", "ingress"}

// UnmarshalJSON refuses an unknown top-level key and one of the server
// sections given as null; "exec": null reads as absent.
func (r *SettingsSaveRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	known := map[string]bool{"exec": true, "bases": true}
	for _, s := range strictSections {
		known[s] = true
		if v, ok := raw[s]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return fmt.Errorf("%s must not be null", s)
		}
	}
	if extra := unknownKeys(raw, known); len(extra) > 0 {
		return fmt.Errorf("unknown section %s", extra[0])
	}
	type plain SettingsSaveRequest
	var out plain
	for _, s := range append([]string{"exec", "bases"}, strictSections...) {
		v, ok := raw[s]
		if !ok {
			continue
		}
		var err error
		switch s {
		case "exec":
			err = json.Unmarshal(v, &out.Exec)
		case "bases":
			err = json.Unmarshal(v, &out.Bases)
		case "backups":
			err = json.Unmarshal(v, &out.Backups)
		case "monitoring":
			err = json.Unmarshal(v, &out.Monitoring)
		case "ports":
			err = json.Unmarshal(v, &out.Ports)
		case "ingress":
			err = json.Unmarshal(v, &out.Ingress)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", s, err)
		}
	}
	*r = SettingsSaveRequest(out)
	return nil
}

// Validate needs at least one section and checks each one's bounds.
func (r SettingsSaveRequest) Validate() error {
	if r.Exec == nil && !r.ServerSections() {
		return errors.New("no settings section given")
	}
	checks := []struct {
		name string
		set  bool
		run  func() error
	}{
		{"exec", r.Exec != nil, func() error { return r.Exec.Validate() }},
		{"backups", r.Backups != nil, func() error { return BackupSettings(*r.Backups).Validate() }},
		{"monitoring", r.Monitoring != nil, func() error { return MonitoringSettings(*r.Monitoring).Validate() }},
		{"ports", r.Ports != nil, func() error { return PortSettings(*r.Ports).Validate() }},
		{"ingress", r.Ingress != nil, func() error { return IngressSettings(*r.Ingress).Validate() }},
	}
	for _, c := range checks {
		if !c.set {
			continue
		}
		if err := c.run(); err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
	}
	return nil
}

// ServerSections reports whether the save carries any section but exec.
func (r SettingsSaveRequest) ServerSections() bool {
	return r.Backups != nil || r.Monitoring != nil || r.Ports != nil || r.Ingress != nil
}

// Severity is how bad a settings problem is: error (something isn't
// working), warning (it works but differs from what was asked) or info
// (nothing is wrong).
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// Problem is something wrong with the agent's settings or what they run.
// ID stays the same while Message changes; Section is a settings section or
// "file"; Key may be empty. Messages hold no times or counters.
type Problem struct {
	ID       string   `json:"id"`
	Section  string   `json:"section"`
	Key      string   `json:"key,omitempty"`
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
}

// MaxExternalTextBytes bounds text quoted from Caddy or a certificate
// authority.
const MaxExternalTextBytes = 300

var externalURL = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S*`)

// ExternalText makes text from Caddy or a certificate authority fit a
// problem: control characters become spaces, URLs are removed, runs of
// spaces collapse, and it is cut to 300 bytes on a character.
func ExternalText(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = externalURL.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= MaxExternalTextBytes {
		return s
	}
	cut := MaxExternalTextBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " ")
}

// ExternalSentence is "lead: text." with text as ExternalText leaves it, the
// whole within its bound, so passing it on through ExternalText changes
// nothing. Without a lead it is the text as a sentence.
func ExternalSentence(lead, text string) string {
	s := strings.TrimRight(ExternalText(text), ".: ")
	switch {
	case s == "":
		s = lead
	case lead != "":
		s = lead + ": " + s
	}
	for len(s) >= MaxExternalTextBytes {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return strings.TrimRight(s, " ") + "."
}

// IngressStatus is what the ingress runs now.
type IngressStatus struct {
	Running   bool `json:"running"`
	HTTPPort  int  `json:"http_port"`
	HTTPSPort int  `json:"https_port"`
}

// MonitoringStatus is what runs now, not what is stored.
type MonitoringStatus struct {
	Metrics  bool `json:"metrics"`
	DiskScan bool `json:"disk_scan"`
}

// SettingsResponse answers settings.get and settings.save. Warning is set
// when the file could not be read and defaults were answered (kept for an
// older API). Problems, Bases (a hash of each section's stored values),
// Rev and the running state come from agents that know the server
// sections; an older agent leaves them out.
type SettingsResponse struct {
	Settings   Settings          `json:"settings"`
	Warning    string            `json:"warning,omitempty"`
	Problems   []Problem         `json:"problems,omitempty"`
	Bases      map[string]string `json:"bases,omitempty"`
	Rev        string            `json:"rev,omitempty"`
	Ingress    *IngressStatus    `json:"ingress,omitempty"`
	Monitoring *MonitoringStatus `json:"monitoring,omitempty"`
}

// WithRev sets Rev to the first 16 hex digits of the SHA-256 of the answer
// encoded with Rev empty, so it names everything but itself.
func (r SettingsResponse) WithRev() SettingsResponse {
	r.Rev = ""
	data, err := json.Marshal(r)
	if err != nil { // only a value JSON cannot hold; Rev stays empty
		return r
	}
	sum := sha256.Sum256(data)
	r.Rev = hex.EncodeToString(sum[:])[:16]
	return r
}

// AgentSettingsEvent is the agent.settings event: the settings' rev and
// whether metrics and the disk scan are running.
type AgentSettingsEvent struct {
	Rev      string `json:"rev"`
	Metrics  bool   `json:"metrics"`
	DiskScan bool   `json:"disk_scan"`
}
