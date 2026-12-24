package command

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"
)

func validIngress() IngressSettings {
	s := DefaultIngressSettings()
	return s
}

func TestSettingsBounds(t *testing.T) {
	type check struct {
		name string
		err  error
	}
	backup := func(days int) error { return BackupSettings{RetentionDays: days}.Validate() }
	disk := func(m int) error {
		return MonitoringSettings{Enabled: true, DiskIntervalMinutes: m}.Validate()
	}
	ports := func(lo, hi int) error { return PortSettings{Low: lo, High: hi}.Validate() }
	ingress := func(f func(*IngressSettings)) error {
		s := validIngress()
		f(&s)
		return s.Validate()
	}
	proxies := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("10.0.%d.%d", i/250, i%250)
		}
		return out
	}
	long := strings.Repeat("a", 255-len("@b.co")) + "@b.co"

	ok := []check{
		{"retention 0", backup(0)},
		{"retention 36500", backup(36500)},
		{"disk 0", disk(0)},
		{"disk 5", disk(5)},
		{"disk 525600", disk(525600)},
		{"ports 1..65535", ports(1, 65535)},
		{"ports equal", ports(20000, 20000)},
		{"burst 1", ingress(func(s *IngressSettings) { s.RateLimitBurst = 1 })},
		{"burst 1000000", ingress(func(s *IngressSettings) { s.RateLimitBurst = 1000000 })},
		{"rps 0", ingress(func(s *IngressSettings) { s.RateLimitRPS = 0 })},
		{"rps 0.5", ingress(func(s *IngressSettings) { s.RateLimitRPS = 0.5 })},
		{"rps 100000", ingress(func(s *IngressSettings) { s.RateLimitRPS = 100000 })},
		{"200 proxies", ingress(func(s *IngressSettings) { s.TrustedProxies = proxies(200) })},
		{"proxy forms", ingress(func(s *IngressSettings) {
			s.TrustedProxies = []string{"10.0.0.1", "10.0.0.0/8", "::1", "0.0.0.0/0", "::/0"}
		})},
		{"no proxies", ingress(func(s *IngressSettings) { s.TrustedProxies = nil })},
		{"email empty", ingress(func(s *IngressSettings) { s.ACMEEmail = "" })},
		{"email plain", ingress(func(s *IngressSettings) { s.ACMEEmail = "a@b.co" })},
		{"email 254 bytes", ingress(func(s *IngressSettings) { s.ACMEEmail = long[1:] })},
		{"defaults", func() error {
			for _, err := range []error{
				DefaultBackupSettings().Validate(), DefaultMonitoringSettings().Validate(),
				DefaultPortSettings().Validate(), DefaultIngressSettings().Validate(),
			} {
				if err != nil {
					return err
				}
			}
			return nil
		}()},
	}
	for _, c := range ok {
		if c.err != nil {
			t.Errorf("%s: unexpected error %v", c.name, c.err)
		}
	}

	bad := []check{
		{"retention -1", backup(-1)},
		{"retention 36501", backup(36501)},
		{"disk -1", disk(-1)},
		{"disk 4", disk(4)},
		{"disk 1", disk(1)},
		{"disk 525601", disk(525601)},
		{"ports low 0", ports(0, 10)},
		{"ports high 65536", ports(1, 65536)},
		{"ports low 65536", ports(65536, 65536)},
		{"ports high 0", ports(1, 0)},
		{"ports low > high", ports(30000, 29999)},
		{"burst 0", ingress(func(s *IngressSettings) { s.RateLimitBurst = 0 })},
		{"burst 1000001", ingress(func(s *IngressSettings) { s.RateLimitBurst = 1000001 })},
		{"rps NaN", ingress(func(s *IngressSettings) { s.RateLimitRPS = math.NaN() })},
		{"rps Inf", ingress(func(s *IngressSettings) { s.RateLimitRPS = math.Inf(1) })},
		{"rps -1", ingress(func(s *IngressSettings) { s.RateLimitRPS = -1 })},
		{"rps 100001", ingress(func(s *IngressSettings) { s.RateLimitRPS = 100001 })},
		{"201 proxies", ingress(func(s *IngressSettings) { s.TrustedProxies = proxies(201) })},
		{"proxy nope", ingress(func(s *IngressSettings) { s.TrustedProxies = []string{"10.0.0.1", "nope"} })},
		{"proxy empty", ingress(func(s *IngressSettings) { s.TrustedProxies = []string{""} })},
		{"proxy with a zone", ingress(func(s *IngressSettings) { s.TrustedProxies = []string{"fe80::1%eth0"} })},
		{"email with name", ingress(func(s *IngressSettings) { s.ACMEEmail = "A <a@b.co>" })},
		{"email list", ingress(func(s *IngressSettings) { s.ACMEEmail = "a@b.co,c@d.co" })},
		{"email placeholder", ingress(func(s *IngressSettings) { s.ACMEEmail = "{env.X}@b.co" })},
		{"email closing brace", ingress(func(s *IngressSettings) { s.ACMEEmail = "a}@b.co" })},
		{"email 255 bytes", ingress(func(s *IngressSettings) { s.ACMEEmail = long })},
		{"email no at", ingress(func(s *IngressSettings) { s.ACMEEmail = "nope" })},
	}
	for _, c := range bad {
		if c.err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

func TestTrustsEveryone(t *testing.T) {
	for proxies, want := range map[string]bool{
		"":                     false,
		"10.0.0.0/8,::1":       false,
		"0.0.0.0/0":            true,
		"10.0.0.1,::/0":        true,
		"nope,192.168.0.0/16":  false,
		"192.168.0.1/0":        true,
		"2001:db8::/0,1.2.3.4": true,
	} {
		var list []string
		if proxies != "" {
			list = strings.Split(proxies, ",")
		}
		if got := TrustsEveryone(list); got != want {
			t.Errorf("TrustsEveryone(%q) = %v, want %v", proxies, got, want)
		}
	}
}

func TestSaveRequestValidate(t *testing.T) {
	if err := (SettingsSaveRequest{}).Validate(); err == nil {
		t.Error("an empty save was accepted")
	}
	if err := (SettingsSaveRequest{Bases: map[string]string{"backups": "x"}}).Validate(); err == nil {
		t.Error("a save with bases only was accepted")
	}
	exec := DefaultExecSettings()
	if err := (SettingsSaveRequest{Exec: &exec}).Validate(); err != nil {
		t.Errorf("exec save: %v", err)
	}
	b := BackupSettingsInput{RetentionDays: 7}
	if err := (SettingsSaveRequest{Backups: &b}).Validate(); err != nil {
		t.Errorf("backups save: %v", err)
	}
	p := PortSettingsInput{Low: 5, High: 4}
	err := (SettingsSaveRequest{Backups: &b, Ports: &p}).Validate()
	if err == nil || !strings.HasPrefix(err.Error(), "ports: ") {
		t.Errorf("bad ports: err = %v, want a ports: prefix", err)
	}
	i := IngressSettingsInput(DefaultIngressSettings())
	i.ACMEEmail = "{env.X}@b.co"
	if err := (SettingsSaveRequest{Ingress: &i}).Validate(); err == nil || !strings.HasPrefix(err.Error(), "ingress: ") {
		t.Errorf("bad ingress: err = %v", err)
	}
	m := MonitoringSettingsInput{Enabled: true, DiskIntervalMinutes: 3}
	if err := (SettingsSaveRequest{Monitoring: &m}).Validate(); err == nil || !strings.HasPrefix(err.Error(), "monitoring: ") {
		t.Errorf("bad monitoring: err = %v", err)
	}
	bad := ExecSettings{}
	if err := (SettingsSaveRequest{Exec: &bad}).Validate(); err == nil || !strings.HasPrefix(err.Error(), "exec: ") {
		t.Errorf("bad exec: err = %v", err)
	}
}

func TestSaveRequestServerSections(t *testing.T) {
	exec := DefaultExecSettings()
	if (SettingsSaveRequest{Exec: &exec}).ServerSections() {
		t.Error("exec alone is not a server section")
	}
	b := BackupSettingsInput(DefaultBackupSettings())
	m := MonitoringSettingsInput(DefaultMonitoringSettings())
	p := PortSettingsInput(DefaultPortSettings())
	i := IngressSettingsInput(DefaultIngressSettings())
	for name, r := range map[string]SettingsSaveRequest{
		"backups": {Backups: &b}, "monitoring": {Monitoring: &m},
		"ports": {Ports: &p}, "ingress": {Ingress: &i},
	} {
		if !r.ServerSections() {
			t.Errorf("%s is a server section", name)
		}
	}
}

// Every key of a new section must be given, never null, and nothing else;
// the error names the key. exec stays as lenient as it was.
func TestSaveRequestNeedsEveryKey(t *testing.T) {
	sections := map[string]map[string]string{
		"backups":    {"retention_days": `0`},
		"monitoring": {"enabled": `false`, "disk_interval_minutes": `0`},
		"ports":      {"low": `20000`, "high": `29999`},
		"ingress": {
			"enabled": `false`, "acme_email": `""`, "rate_limit_rps": `0`,
			"rate_limit_burst": `100`, "trusted_proxies": `[]`,
		},
	}
	body := func(section string, keys map[string]string) string {
		parts := make([]string, 0, len(keys))
		for k, v := range keys {
			parts = append(parts, fmt.Sprintf("%q:%s", k, v))
		}
		return fmt.Sprintf(`{%q:{%s}}`, section, strings.Join(parts, ","))
	}
	without := func(keys map[string]string, drop string) map[string]string {
		out := map[string]string{}
		for k, v := range keys {
			if k != drop {
				out[k] = v
			}
		}
		return out
	}
	for section, keys := range sections {
		var r SettingsSaveRequest
		if err := json.Unmarshal([]byte(body(section, keys)), &r); err != nil {
			t.Errorf("%s with explicit zero values: %v", section, err)
		} else if err := r.Validate(); err != nil {
			t.Errorf("%s with explicit zero values: validate: %v", section, err)
		}
		for key := range keys {
			for what, in := range map[string]map[string]string{
				"missing": without(keys, key),
				"null":    func() map[string]string { m := without(keys, key); m[key] = "null"; return m }(),
			} {
				var r SettingsSaveRequest
				err := json.Unmarshal([]byte(body(section, in)), &r)
				if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), section) {
					t.Errorf("%s.%s %s: err = %v, want one naming it", section, key, what, err)
				}
			}
		}
		extra := without(keys, "")
		extra["surplus"] = `1`
		var r2 SettingsSaveRequest
		if err := json.Unmarshal([]byte(body(section, extra)), &r2); err == nil || !strings.Contains(err.Error(), "surplus") {
			t.Errorf("%s with an extra key: err = %v", section, err)
		}
	}

	// The values decode as given.
	var r SettingsSaveRequest
	in := `{"ingress":{"enabled":true,"acme_email":"a@b.co","rate_limit_rps":0.5,"rate_limit_burst":3,"trusted_proxies":["10.0.0.0/8"]},
		"ports":{"low":1,"high":2},"bases":{"ingress":"abc"}}`
	if err := json.Unmarshal([]byte(in), &r); err != nil {
		t.Fatal(err)
	}
	if r.Ingress == nil || !r.Ingress.Enabled || r.Ingress.ACMEEmail != "a@b.co" || r.Ingress.RateLimitRPS != 0.5 ||
		r.Ingress.RateLimitBurst != 3 || len(r.Ingress.TrustedProxies) != 1 || r.Ports == nil || r.Ports.High != 2 ||
		r.Bases["ingress"] != "abc" || r.Backups != nil || r.Exec != nil {
		t.Errorf("decoded %+v", r)
	}

	// A null section beside a valid one is refused; an unknown section too.
	for _, in := range []string{
		`{"ports":{"low":1,"high":2},"ingress":null}`,
		`{"backups":null}`,
		`{"ports":{"low":1,"high":2},"nonsense":{}}`,
	} {
		var r SettingsSaveRequest
		if err := json.Unmarshal([]byte(in), &r); err == nil {
			t.Errorf("%s accepted", in)
		}
	}

	// exec as before: null reads as absent, missing keys as zero.
	for in, want := range map[string]*ExecSettings{
		`{"exec":null}`:                  nil,
		`{"exec":{"timeout_seconds":9}}`: {TimeoutSeconds: 9},
	} {
		var r SettingsSaveRequest
		if err := json.Unmarshal([]byte(in), &r); err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if (r.Exec == nil) != (want == nil) || (want != nil && *r.Exec != *want) {
			t.Errorf("%s: exec = %+v", in, r.Exec)
		}
	}

	// A request built in Go with no proxies still sends a list.
	i := IngressSettingsInput(DefaultIngressSettings())
	i.TrustedProxies = nil
	out, err := json.Marshal(SettingsSaveRequest{Ingress: &i})
	if err != nil {
		t.Fatal(err)
	}
	var back SettingsSaveRequest
	if err := json.Unmarshal(out, &back); err != nil {
		t.Errorf("round trip of %s: %v", out, err)
	}
}

func TestTrustedProxiesEncodeAsList(t *testing.T) {
	s := DefaultIngressSettings()
	s.TrustedProxies = nil
	for _, v := range []any{s, &s, Settings{Ingress: &s}} {
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out), `"trusted_proxies":[]`) {
			t.Errorf("%s: trusted_proxies is not a list", out)
		}
	}
	// Settings reads what a newer agent answers, unknown keys included.
	var set Settings
	if err := json.Unmarshal([]byte(`{"exec":{"per_app":2},"ports":{"low":1,"high":2,"later":true},"future":{}}`), &set); err != nil {
		t.Fatalf("lenient read: %v", err)
	}
	if set.Ports == nil || set.Ports.High != 2 || set.Exec.PerApp != 2 || set.Backups != nil {
		t.Errorf("read %+v", set)
	}
}

func TestExternalText(t *testing.T) {
	got := ExternalText("acme:\x00 error\r\n see https://example.com/doc?x=1 for\tdetails\x7f")
	if strings.ContainsAny(got, "\x00\r\n\t\x7f") {
		t.Errorf("control characters kept: %q", got)
	}
	if strings.Contains(got, "example.com") || strings.Contains(got, "https") {
		t.Errorf("URL kept: %q", got)
	}
	if !strings.Contains(got, "acme:") || !strings.Contains(got, "details") {
		t.Errorf("text lost: %q", got)
	}
	// 301 bytes ending in a two-byte rune that straddles the cut.
	long := strings.Repeat("a", 299) + "é"
	got = ExternalText(long)
	if len(got) > 300 || !utf8.ValidString(got) || got != strings.Repeat("a", 299) {
		t.Errorf("cut to %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	if got := ExternalText(strings.Repeat("b", 300)); len(got) != 300 {
		t.Errorf("300 bytes cut to %d", len(got))
	}
	if got := ExternalText("bad \xff byte"); !utf8.ValidString(got) {
		t.Errorf("invalid UTF-8 kept: %q", got)
	}
}

func TestRevIgnoresItself(t *testing.T) {
	r := SettingsResponse{
		Settings: Settings{Exec: DefaultExecSettings()},
		Problems: []Problem{{ID: "ingress.running", Section: "ingress", Key: "enabled", Severity: SeverityError, Message: "Ingress isn't running."}},
	}
	a := r.WithRev()
	if len(a.Rev) != 16 {
		t.Fatalf("rev %q is not 16 hex", a.Rev)
	}
	if b := a.WithRev(); b.Rev != a.Rev {
		t.Errorf("rev depends on itself: %q then %q", a.Rev, b.Rev)
	}
	r.Problems = []Problem{{ID: "ingress.running", Section: "ingress", Key: "enabled", Severity: SeverityError, Message: "Ingress stopped."}}
	if c := r.WithRev(); c.Rev == a.Rev {
		t.Error("a changed problem message keeps the rev")
	}
}

func TestSettingsSaveOffBridge(t *testing.T) {
	if !TypeSettingsSave.OffBridge() {
		t.Error("settings.save should run off the bridge")
	}
	if !TypeSettingsSave.OutlivesStream() {
		t.Error("settings.save should outlive its stream")
	}
	if TypeSettingsSave.Detached() {
		t.Error("settings.save answers at once: it is not detached")
	}
	if TypeSettingsGet.OffBridge() || TypeSettingsGet.OutlivesStream() {
		t.Error("settings.get stays on the bridge and the stream")
	}
}

func TestExternalSentence(t *testing.T) {
	for in, want := range map[string]string{
		"boom":            "It failed: boom.",
		"Boom. ":          "It failed: Boom.",
		"see https://x/":  "It failed: see.",
		"see: https://x/": "It failed: see.",
		"":                "It failed.",
		"https://x/":      "It failed.",
	} {
		if got := ExternalSentence("It failed", in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	// Whole, it passes ExternalText unchanged.
	long := ExternalSentence("It failed", strings.Repeat("\u00e9 ", 400))
	if len(long) > MaxExternalTextBytes || !strings.HasSuffix(long, ".") || ExternalText(long) != long {
		t.Errorf("%d bytes: %q", len(long), long)
	}
}
