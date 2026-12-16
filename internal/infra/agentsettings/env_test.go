package agentsettings

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
)

func envOf(vars map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := vars[k]
		return v, ok
	}
}

func TestFromEnvMatchesToday(t *testing.T) {
	def := defaultValues()
	type check func(Values) any
	retention := func(v Values) any { return v.Backups.RetentionDays }
	metrics := func(v Values) any { return v.Monitoring.Enabled }
	disk := func(v Values) any { return v.Monitoring.DiskIntervalMinutes }
	ports := func(v Values) any { return v.Ports }
	ingress := func(v Values) any { return v.Ingress.Enabled }
	email := func(v Values) any { return v.Ingress.ACMEEmail }
	rps := func(v Values) any { return v.Ingress.RateLimitRPS }
	burst := func(v Values) any { return v.Ingress.RateLimitBurst }
	proxies := func(v Values) any { return v.Ingress.TrustedProxies }

	many := make([]string, 205)
	for i := range many {
		many[i] = fmt.Sprintf("10.0.%d.%d", i/250, i%250)
	}

	cases := []struct {
		name, env string
		set       bool // false: the variable is unset
		get       check
		want      any
		changed   bool
	}{
		{"retention unset", EnvBackupRetentionDays + "", false, retention, 180, false},
		{"retention blank", EnvBackupRetentionDays, true, retention, 180, false},
		{"retention good", EnvBackupRetentionDays, true, retention, 30, false},
		{"retention zero", EnvBackupRetentionDays, true, retention, 0, false},
		{"retention max", EnvBackupRetentionDays, true, retention, 36500, false},
		{"retention above", EnvBackupRetentionDays, true, retention, 36500, true},
		{"retention just above", EnvBackupRetentionDays, true, retention, 36500, true},
		{"retention negative", EnvBackupRetentionDays, true, retention, 180, true},
		{"retention garbage", EnvBackupRetentionDays, true, retention, 180, true},
		{"retention spaced", EnvBackupRetentionDays, true, retention, 180, true},

		{"metrics unset", EnvMetricsEnabled, false, metrics, true, false},
		{"metrics blank", EnvMetricsEnabled, true, metrics, true, false},
		{"metrics off", EnvMetricsEnabled, true, metrics, false, false},
		{"metrics on", EnvMetricsEnabled, true, metrics, true, false},
		{"metrics garbage", EnvMetricsEnabled, true, metrics, true, true},

		{"disk unset", EnvMetricsDiskInterval, false, disk, 60, false},
		{"disk blank", EnvMetricsDiskInterval, true, disk, 60, false},
		{"disk zero", EnvMetricsDiskInterval, true, disk, 0, false},
		{"disk 0s", EnvMetricsDiskInterval, true, disk, 0, false},
		{"disk good", EnvMetricsDiskInterval, true, disk, 120, false},
		{"disk seconds rounded up", EnvMetricsDiskInterval, true, disk, 6, false},
		{"disk under 5m", EnvMetricsDiskInterval, true, disk, 5, true},
		{"disk above a year", EnvMetricsDiskInterval, true, disk, 525600, true},
		{"disk overflow", EnvMetricsDiskInterval, true, disk, 60, true},
		{"disk negative", EnvMetricsDiskInterval, true, disk, 60, true},
		{"disk garbage", EnvMetricsDiskInterval, true, disk, 60, true},

		{"ports unset", EnvExposePortRange, false, ports, def.Ports, false},
		{"ports blank", EnvExposePortRange, true, ports, def.Ports, false},
		{"ports good", EnvExposePortRange, true, ports, command.PortSettings{Low: 30000, High: 30100}, false},
		{"ports whole range", EnvExposePortRange, true, ports, command.PortSettings{Low: 1, High: 65535}, false},
		{"ports one port", EnvExposePortRange, true, ports, command.PortSettings{Low: 5000, High: 5000}, false},
		{"ports reversed", EnvExposePortRange, true, ports, def.Ports, true},
		{"ports from 0", EnvExposePortRange, true, ports, def.Ports, true},
		{"ports no dash", EnvExposePortRange, true, ports, def.Ports, true},
		{"ports letters", EnvExposePortRange, true, ports, def.Ports, true},
		{"ports past 65535", EnvExposePortRange, true, ports, def.Ports, true},
		{"ports garbage", EnvExposePortRange, true, ports, def.Ports, true},

		{"ingress unset", EnvIngressEnabled, false, ingress, false, false},
		{"ingress blank", EnvIngressEnabled, true, ingress, false, false},
		{"ingress true", EnvIngressEnabled, true, ingress, true, false},
		{"ingress 1", EnvIngressEnabled, true, ingress, true, false},
		{"ingress false", EnvIngressEnabled, true, ingress, false, false},
		{"ingress 0", EnvIngressEnabled, true, ingress, false, false},
		{"ingress yes", EnvIngressEnabled, true, ingress, false, true},
		{"ingress spaced", EnvIngressEnabled, true, ingress, false, true},
		{"ingress garbage", EnvIngressEnabled, true, ingress, false, true},

		{"email unset", EnvIngressACMEEmail, false, email, "", false},
		{"email blank", EnvIngressACMEEmail, true, email, "", false},
		{"email good", EnvIngressACMEEmail, true, email, "ops@example.com", false},
		{"email braces", EnvIngressACMEEmail, true, email, "", true},
		{"email garbage", EnvIngressACMEEmail, true, email, "", true},

		{"rps unset", EnvIngressRateLimitRPS, false, rps, 50.0, false},
		{"rps blank", EnvIngressRateLimitRPS, true, rps, 50.0, false},
		{"rps good", EnvIngressRateLimitRPS, true, rps, 2.5, false},
		{"rps zero", EnvIngressRateLimitRPS, true, rps, 0.0, false},
		{"rps above", EnvIngressRateLimitRPS, true, rps, 100000.0, true},
		{"rps infinite", EnvIngressRateLimitRPS, true, rps, 50.0, true},
		{"rps nan", EnvIngressRateLimitRPS, true, rps, 50.0, true},
		{"rps negative", EnvIngressRateLimitRPS, true, rps, 50.0, true},
		{"rps garbage", EnvIngressRateLimitRPS, true, rps, 50.0, true},

		{"burst unset", EnvIngressRateLimitBurst, false, burst, 100, false},
		{"burst blank", EnvIngressRateLimitBurst, true, burst, 100, false},
		{"burst good", EnvIngressRateLimitBurst, true, burst, 7, false},
		{"burst above", EnvIngressRateLimitBurst, true, burst, 1000000, true},
		{"burst zero", EnvIngressRateLimitBurst, true, burst, 100, true},
		{"burst garbage", EnvIngressRateLimitBurst, true, burst, 100, true},

		{"proxies unset", EnvIngressTrustedProxies, false, proxies, []string{}, false},
		{"proxies blank", EnvIngressTrustedProxies, true, proxies, []string{}, false},
		{"proxies good", EnvIngressTrustedProxies, true, proxies, []string{"10.0.0.0/8", "::1"}, false},
		{"proxies blank between", EnvIngressTrustedProxies, true, proxies, []string{"172.16.0.0/12", "10.0.0.1"}, false},
		{"proxies one bad", EnvIngressTrustedProxies, true, proxies, []string{"10.0.0.0/8", "::1"}, true},
		{"proxies zoned", EnvIngressTrustedProxies, true, proxies, []string{"10.0.0.1"}, true},
		{"proxies past 200", EnvIngressTrustedProxies, true, proxies, many[:200], true},
	}
	values := map[string]string{
		"retention blank": "  ", "retention good": "30", "retention zero": "0", "retention max": "36500",
		"retention above": "99999", "retention just above": "36501", "retention negative": "-1", "retention garbage": "soon", "retention spaced": " 30 ",
		"metrics blank": " ", "metrics off": " OFF ", "metrics on": "yes", "metrics garbage": "maybe",
		"disk blank": "", "disk zero": "0", "disk 0s": "0s", "disk good": "2h", "disk seconds rounded up": "5m1s",
		"disk under 5m": "30s", "disk above a year": "9000h", "disk overflow": "9999999999h",
		"disk negative": "-5m", "disk garbage": "hourly",
		"ports blank": " ", "ports good": " 30000 - 30100 ", "ports reversed": "30100-30000",
		"ports whole range": " 1 - 65535 ", "ports one port": "5000-5000", "ports from 0": "0-10",
		"ports no dash": "30000", "ports letters": "a-b",
		"ports past 65535": "60000-70000", "ports garbage": "lots",
		"ingress blank": " ", "ingress true": "TRUE", "ingress 1": "1", "ingress false": "false", "ingress 0": "0", "ingress yes": "yes",
		"ingress spaced": " true", "ingress garbage": "yes please",
		"email blank": " ", "email good": "ops@example.com", "email braces": "{env.SECRET}@example.com",
		"email garbage": "Ops <ops@example.com>",
		"rps blank":     "", "rps good": "2.5", "rps zero": "0", "rps above": "1e6", "rps infinite": "+Inf",
		"rps nan": "NaN", "rps negative": "-1", "rps garbage": "fast",
		"burst blank": " ", "burst good": "7", "burst above": "2000000", "burst zero": "0", "burst garbage": "x",
		"proxies blank": " , ", "proxies good": "10.0.0.0/8, ::1,", "proxies blank between": " 172.16.0.0/12, ,10.0.0.1,", "proxies one bad": "10.0.0.0/8,hunter2-secret-token,::1",
		"proxies zoned": "fe80::1%eth0,10.0.0.1", "proxies past 200": strings.Join(many, ","),
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vars := map[string]string{}
			raw := values[c.name]
			if c.set {
				vars[c.env] = raw
			}
			got := FromEnv(envOf(vars))
			if v := c.get(got.Values); !reflect.DeepEqual(v, c.want) {
				t.Fatalf("value = %#v, want %#v", v, c.want)
			}
			named := slices.ContainsFunc(got.Changed, func(p command.Problem) bool { return p.ID == "env."+c.env })
			if named != c.changed {
				t.Fatalf("changed names %s: %v, want %v (%+v)", c.env, named, c.changed, got.Changed)
			}
			if len(got.Changed) > 1 {
				t.Fatalf("changed = %+v, want at most this variable", got.Changed)
			}
			wantSet := c.set && strings.TrimSpace(raw) != ""
			if slices.Contains(got.Set, c.env) != wantSet {
				t.Fatalf("set = %v, want %s there: %v", got.Set, c.env, wantSet)
			}
			if err := got.Values.Settings().Ingress.Validate(); err != nil {
				t.Fatalf("ingress does not validate: %v", err)
			}
			checkValid(t, got.Values)
			for _, p := range got.Changed {
				if p.Severity != command.SeverityWarning || p.Section == "" {
					t.Errorf("problem %+v", p)
				}
				for _, part := range strings.Split(raw, ",") {
					if part = strings.TrimSpace(part); len(part) > 2 && strings.Contains(p.Message, part) {
						t.Errorf("message %q holds the value %q", p.Message, part)
					}
				}
			}
		})
	}

	// Set is sorted and names only present, non-blank variables.
	got := FromEnv(envOf(map[string]string{EnvIngressEnabled: "true", EnvBackupRetentionDays: "1", EnvMetricsEnabled: " "}))
	if want := []string{EnvBackupRetentionDays, EnvIngressEnabled}; !slices.Equal(got.Set, want) {
		t.Fatalf("set = %v, want %v", got.Set, want)
	}
	// Nothing set: the defaults.
	if got := FromEnv(envOf(nil)); !reflect.DeepEqual(got.Values, def) || got.Set != nil || got.Changed != nil {
		t.Fatalf("empty env = %+v", got)
	}
}

func checkValid(t *testing.T, v Values) {
	t.Helper()
	s := v.Settings()
	for name, err := range map[string]error{
		"exec": s.Exec.Validate(), "backups": s.Backups.Validate(), "monitoring": s.Monitoring.Validate(),
		"ports": s.Ports.Validate(), "ingress": s.Ingress.Validate(),
	} {
		if err != nil {
			t.Fatalf("%s does not validate: %v", name, err)
		}
	}
	if _, err := json.Marshal(s); err != nil {
		t.Fatalf("values do not encode: %v", err)
	}
}
