package agentsettings

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"winterflow/internal/domain/command"
)

// The env variables the four server sections were read from before they
// moved into settings.json.
const (
	EnvBackupRetentionDays   = "BACKUP_RETENTION_DAYS"
	EnvMetricsEnabled        = "METRICS_ENABLED"
	EnvMetricsDiskInterval   = "METRICS_DISK_INTERVAL"
	EnvExposePortRange       = "EXPOSE_PORT_RANGE"
	EnvIngressEnabled        = "INGRESS_ENABLED"
	EnvIngressACMEEmail      = "INGRESS_ACME_EMAIL"
	EnvIngressRateLimitRPS   = "INGRESS_RATE_LIMIT_RPS"
	EnvIngressRateLimitBurst = "INGRESS_RATE_LIMIT_BURST"
	EnvIngressTrustedProxies = "INGRESS_TRUSTED_PROXIES"
)

// envNames are the moved variables, sorted.
var envNames = []string{
	EnvBackupRetentionDays, EnvExposePortRange, EnvIngressACMEEmail, EnvIngressEnabled,
	EnvIngressRateLimitBurst, EnvIngressRateLimitRPS, EnvIngressTrustedProxies,
	EnvMetricsDiskInterval, EnvMetricsEnabled,
}

// EnvCopy is what the env variables give for the four server sections.
type EnvCopy struct {
	// Values always pass Validate.
	Values Values
	// Set names the variables present and not blank, sorted.
	Set []string
	// Changed has one env.<NAME> warning per variable that could not be
	// used as written. No message holds the variable's value.
	Changed []command.Problem
}

// FromEnv reads the moved variables the way the agent read them before
// (so it gives what the agent ran with), then fits the result to the
// settings' bounds. lookup is os.LookupEnv or a stand-in.
func FromEnv(lookup func(string) (string, bool)) EnvCopy {
	get := func(name string) (string, bool) {
		v, ok := lookup(name)
		return v, ok && strings.TrimSpace(v) != ""
	}
	out := EnvCopy{Values: defaultValues()}
	changed := map[string]bool{}
	for _, name := range envNames {
		if _, ok := get(name); ok {
			out.Set = append(out.Set, name)
		}
	}

	if v, ok := get(EnvBackupRetentionDays); ok {
		n, err := strconv.Atoi(v)
		switch {
		case err != nil || n < 0:
			changed[EnvBackupRetentionDays] = true
		case n > command.MaxRetentionDays:
			out.Values.Backups.RetentionDays = command.MaxRetentionDays
			changed[EnvBackupRetentionDays] = true
		default:
			out.Values.Backups.RetentionDays = n
		}
	}

	if v, ok := get(EnvMetricsEnabled); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "false", "0", "no", "off":
			out.Values.Monitoring.Enabled = false
		case "true", "1", "yes", "on":
		default: // read as on, as before
			changed[EnvMetricsEnabled] = true
		}
	}

	if v, ok := get(EnvMetricsDiskInterval); ok {
		m, exact := diskIntervalMinutes(strings.TrimSpace(v))
		out.Values.Monitoring.DiskIntervalMinutes = m
		if !exact {
			changed[EnvMetricsDiskInterval] = true
		}
	}

	if v, ok := get(EnvExposePortRange); ok {
		lo, hi, cut := strings.Cut(v, "-")
		l, errL := strconv.Atoi(strings.TrimSpace(lo))
		h, errH := strconv.Atoi(strings.TrimSpace(hi))
		if !cut || errL != nil || errH != nil || l < 1 || h > command.MaxPort || l > h {
			changed[EnvExposePortRange] = true
		} else {
			out.Values.Ports = command.PortSettings{Low: l, High: h}
		}
	}

	if v, ok := get(EnvIngressEnabled); ok {
		switch strings.ToLower(v) {
		case "true", "1":
			out.Values.Ingress.Enabled = true
		case "false", "0", "no", "off":
		default: // read as off, as before
			changed[EnvIngressEnabled] = true
		}
	}

	if v, ok := get(EnvIngressACMEEmail); ok {
		in := command.DefaultIngressSettings()
		in.ACMEEmail = v
		if in.Validate() == nil {
			out.Values.Ingress.ACMEEmail = v
		} else {
			changed[EnvIngressACMEEmail] = true
		}
	}

	if v, ok := get(EnvIngressRateLimitRPS); ok {
		f, err := strconv.ParseFloat(v, 64)
		switch {
		case err != nil || !(f >= 0) || math.IsInf(f, 0): // also NaN
			changed[EnvIngressRateLimitRPS] = true
		case f > command.MaxRateLimitRPS:
			out.Values.Ingress.RateLimitRPS = command.MaxRateLimitRPS
			changed[EnvIngressRateLimitRPS] = true
		default:
			out.Values.Ingress.RateLimitRPS = f
		}
	}

	if v, ok := get(EnvIngressRateLimitBurst); ok {
		n, err := strconv.Atoi(v)
		switch {
		case err != nil || n < 1:
			changed[EnvIngressRateLimitBurst] = true
		case n > command.MaxRateLimitBurst:
			out.Values.Ingress.RateLimitBurst = command.MaxRateLimitBurst
			changed[EnvIngressRateLimitBurst] = true
		default:
			out.Values.Ingress.RateLimitBurst = n
		}
	}

	if v, ok := get(EnvIngressTrustedProxies); ok {
		proxies := []string{}
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p == "" {
				continue
			}
			one := command.DefaultIngressSettings()
			one.TrustedProxies = []string{p}
			if one.Validate() != nil || len(proxies) == command.MaxTrustedProxies {
				changed[EnvIngressTrustedProxies] = true
				continue
			}
			proxies = append(proxies, p)
		}
		out.Values.Ingress.TrustedProxies = proxies
	}

	for _, name := range envNames {
		if changed[name] {
			out.Changed = append(out.Changed, envProblem(name))
		}
	}
	return out
}

// diskIntervalMinutes reads METRICS_DISK_INTERVAL as before (a Go duration
// or "0"; unparsable or negative is an hour) and fits it to whole minutes
// within the bounds, rounding up. exact is false when the value could not
// be used as written; rounding alone keeps it true.
func diskIntervalMinutes(v string) (minutes int, exact bool) {
	const def = 60
	if v == "0" {
		return 0, true
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return def, false
	}
	if d == 0 {
		return 0, true
	}
	if d < command.MinDiskIntervalMinutes*time.Minute {
		return command.MinDiskIntervalMinutes, false
	}
	if d > command.MaxDiskIntervalMinutes*time.Minute {
		return command.MaxDiskIntervalMinutes, false
	}
	m := d / time.Minute
	if d%time.Minute != 0 {
		m++
	}
	return int(m), true
}

// envSetting names the section and key each variable fed.
var envSetting = map[string][2]string{
	EnvBackupRetentionDays:   {sectionBackups, "retention_days"},
	EnvMetricsEnabled:        {sectionMonitoring, "enabled"},
	EnvMetricsDiskInterval:   {sectionMonitoring, "disk_interval_minutes"},
	EnvExposePortRange:       {sectionPorts, ""},
	EnvIngressEnabled:        {sectionIngress, "enabled"},
	EnvIngressACMEEmail:      {sectionIngress, "acme_email"},
	EnvIngressRateLimitRPS:   {sectionIngress, "rate_limit_rps"},
	EnvIngressRateLimitBurst: {sectionIngress, "rate_limit_burst"},
	EnvIngressTrustedProxies: {sectionIngress, "trusted_proxies"},
}

func envProblem(name string) command.Problem {
	where := envSetting[name]
	return command.Problem{
		ID:       "env." + name,
		Section:  where[0],
		Key:      where[1],
		Severity: command.SeverityWarning,
		Message: name + " in the server's environment can't be used as written and isn't used any more. " +
			"Check the setting here, then remove that line.",
	}
}

// envStandsIn rewords an env.<NAME> warning for while env stands in for an
// unusable last good copy: the line is still read then, so it must stay.
func envStandsIn(p command.Problem) command.Problem {
	p.Message = strings.TrimPrefix(p.ID, "env.") + " in the server's environment can't be used as written. " +
		"Check the setting here."
	return p
}

// unusedProblem is the env.unused note for the names still set that have
// no warning of their own; ok is false when there are none.
func unusedProblem(env EnvCopy) (command.Problem, bool) {
	warned := map[string]bool{}
	for _, p := range env.Changed {
		warned[strings.TrimPrefix(p.ID, "env.")] = true
	}
	var names []string
	for _, n := range env.Set {
		if !warned[n] {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return command.Problem{}, false
	}
	sort.Strings(names)
	var msg string
	if len(names) == 1 {
		msg = names[0] + " is still set in the server's environment but no longer used. " +
			"Change this option here; you can remove that line."
	} else {
		msg = strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1] +
			" are still set in the server's environment but no longer used. " +
			"Change these options here; you can remove those lines."
	}
	return command.Problem{ID: "env.unused", Section: sectionFile, Severity: command.SeverityInfo, Message: msg}, true
}
