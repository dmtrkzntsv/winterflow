package agentsettings

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/command"
)

func writeSettings(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSettingsDefaults(t *testing.T) {
	s := New(t.TempDir())
	got, warn := s.Get()
	if warn != "" {
		t.Fatalf("warning = %q, want none", warn)
	}
	if got.Exec != command.DefaultExecSettings() {
		t.Fatalf("exec = %+v, want defaults", got.Exec)
	}
	if s.Exec() != command.DefaultExecSettings() {
		t.Fatalf("Exec() = %+v, want defaults", s.Exec())
	}

	// A section with some keys missing fills the rest with defaults.
	dir := t.TempDir()
	writeSettings(t, dir, `{"exec":{"per_app":2}}`)
	got, warn = New(dir).Get()
	want := command.DefaultExecSettings()
	want.PerApp = 2
	if warn != "" || got.Exec != want {
		t.Fatalf("partial section: %+v %q, want %+v", got.Exec, warn, want)
	}
}

func TestSettingsSaveRoundTrip(t *testing.T) {
	dir := t.TempDir()
	in := command.ExecSettings{TimeoutSeconds: 600, OutputBytes: 2 << 20, PerApp: 3, PerServer: 10}
	saved, err := New(dir).Save(command.SettingsSaveRequest{Exec: &in})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Values.Exec != in {
		t.Fatalf("saved = %+v, want %+v", saved.Values.Exec, in)
	}
	got, warn := New(dir).Get()
	if warn != "" || got.Exec != in {
		t.Fatalf("reread = %+v %q, want %+v", got.Exec, warn, in)
	}
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
	// No temp file is left beside it.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("dir holds %d entries, want 1", len(entries))
	}
}

func TestSettingsKeepsUnknownSections(t *testing.T) {
	dir := t.TempDir()
	path := writeSettings(t, dir, `{"future":{"x":1,"html":"<a&b>"},"exec":{"per_app":2,"future":"keep"}}`)
	s := New(dir)
	// The keys the file leaves out take their defaults.
	got, warn := s.Get()
	if warn != "" || got.Exec.TimeoutSeconds != 300 || got.Exec.PerApp != 2 {
		t.Fatalf("Get before save = %+v %q", got.Exec, warn)
	}
	in := command.ExecSettings{TimeoutSeconds: 120, OutputBytes: 1 << 20, PerApp: 4, PerServer: 8}
	if _, err := s.Save(command.SettingsSaveRequest{Exec: &in}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	if string(top["future"]) != `{"x":1,"html":"<a&b>"}` {
		t.Fatalf("future = %s, want it byte for byte", top["future"])
	}
	var exec map[string]json.RawMessage
	if err := json.Unmarshal(top["exec"], &exec); err != nil {
		t.Fatal(err)
	}
	if string(exec["future"]) != `"keep"` {
		t.Fatalf("exec.future = %s, want kept", exec["future"])
	}
	if got, warn := s.Get(); warn != "" || got.Exec != in {
		t.Fatalf("Get after save = %+v %q, want %+v", got.Exec, warn, in)
	}

	// A save without sections changes nothing the file holds.
	if _, err := s.Save(command.SettingsSaveRequest{}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(data) {
		t.Fatalf("empty save changed the file:\n%s\n%s", data, after)
	}
}

func TestSettingsEmptySaveWritesNothing(t *testing.T) {
	dir := t.TempDir()
	got, err := New(dir).Save(command.SettingsSaveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Values.Exec != command.DefaultExecSettings() {
		t.Fatalf("exec = %+v, want defaults", got.Values.Exec)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !os.IsNotExist(err) {
		t.Fatalf("an empty save created the file (stat: %v)", err)
	}
}

func TestSettingsBadFile(t *testing.T) {
	dir := t.TempDir()
	path := writeSettings(t, dir, `{oops`)
	s := New(dir)
	got, warn := s.Get()
	if got.Exec != command.DefaultExecSettings() {
		t.Fatalf("exec = %+v, want defaults", got.Exec)
	}
	if !strings.Contains(warn, path) {
		t.Fatalf("warning %q does not name %s", warn, path)
	}
	in := command.DefaultExecSettings()
	if _, err := s.Save(command.SettingsSaveRequest{Exec: &in}); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("Save error = %v, want one naming %s", err, path)
	}
	if data, _ := os.ReadFile(path); string(data) != `{oops` {
		t.Fatalf("file changed to %q", data)
	}

	// Out-of-range values are clamped with a warning.
	const outOfRange = `{"exec":{"per_app":0,"per_server":9999,"output_bytes":1}}`
	writeSettings(t, dir, outOfRange)
	got, warn = s.Get()
	if got.Exec.PerApp != 1 || got.Exec.PerServer != 50 || got.Exec.OutputBytes != 65536 {
		t.Fatalf("clamped = %+v", got.Exec)
	}
	if got.Exec.TimeoutSeconds != 300 {
		t.Fatalf("timeout = %d, want the default", got.Exec.TimeoutSeconds)
	}
	if warn == "" {
		t.Fatal("no warning for out-of-range values")
	}

	// A save with an out-of-range value fails and changes nothing.
	bad := command.DefaultExecSettings()
	bad.PerApp = 0
	if _, err := s.Save(command.SettingsSaveRequest{Exec: &bad}); err == nil {
		t.Fatal("Save with per_app 0 succeeded")
	}
	if data, _ := os.ReadFile(path); string(data) != outOfRange {
		t.Fatalf("file changed to %q", data)
	}

	// An integer too large for int64 is clamped, not called a non-integer.
	writeSettings(t, dir, `{"exec":{"timeout_seconds":99999999999999999999,"per_app":-99999999999999999999}}`)
	got, warn = s.Get()
	if got.Exec.TimeoutSeconds != command.MaxExecTimeoutSeconds || got.Exec.PerApp != 1 {
		t.Fatalf("huge values = %+v", got.Exec)
	}
	if strings.Contains(warn, "not an integer") || !strings.Contains(warn, "above") || !strings.Contains(warn, "below") {
		t.Fatalf("huge values warning = %q", warn)
	}

	// A value of the wrong type takes its default with a warning.
	writeSettings(t, dir, `{"exec":{"per_app":"many","timeout_seconds":60}}`)
	got, warn = s.Get()
	if got.Exec.PerApp != 5 || got.Exec.TimeoutSeconds != 60 || warn == "" {
		t.Fatalf("wrong type: %+v %q", got.Exec, warn)
	}
}

func TestSettingsConcurrentSaves(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	inputs := make([]command.ExecSettings, 20)
	var wg sync.WaitGroup
	for i := range inputs {
		inputs[i] = command.ExecSettings{TimeoutSeconds: 100 + i, OutputBytes: 1 << 20, PerApp: 1 + i, PerServer: 50}
		wg.Add(1)
		go func(in command.ExecSettings) {
			defer wg.Done()
			if _, err := s.Save(command.SettingsSaveRequest{Exec: &in}); err != nil {
				t.Error(err)
			}
		}(inputs[i])
	}
	wg.Wait()
	data, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Exec command.ExecSettings `json:"exec"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("final file does not parse: %v", err)
	}
	found := false
	for _, in := range inputs {
		if in == file.Exec {
			found = true
		}
	}
	if !found {
		t.Fatalf("final exec %+v is none of the inputs", file.Exec)
	}
}

// Helpers for the settings store's copy from env and last good copy.

var copyEnv = map[string]string{
	EnvBackupRetentionDays: "30",
	EnvIngressEnabled:      "true",
	EnvIngressACMEEmail:    "ops@example.com",
	EnvExposePortRange:     "31000-31999",
}

// otherEnv differs from copyEnv in every value it shares with it.
var otherEnv = map[string]string{
	EnvBackupRetentionDays: "5",
	EnvIngressEnabled:      "false",
	EnvMetricsEnabled:      "false",
	EnvExposePortRange:     "40000-40001",
}

func initStore(t *testing.T, dir string, env map[string]string) *Store {
	t.Helper()
	s := New(dir)
	s.Init(envOf(env))
	return s
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func hasProblem(snap Snapshot, id string) bool {
	return slices.ContainsFunc(snap.Problems, func(p command.Problem) bool { return p.ID == id })
}

func problem(snap Snapshot, id string) command.Problem {
	for _, p := range snap.Problems {
		if p.ID == id {
			return p
		}
	}
	return command.Problem{}
}

// editTop rewrites settings.json through fn on its sections.
func editTop(t *testing.T, dir string, fn func(map[string]json.RawMessage)) {
	t.Helper()
	path := filepath.Join(dir, FileName)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(readBytes(t, path), &top); err != nil {
		t.Fatal(err)
	}
	fn(top)
	data, err := json.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// copied are the values copyEnv gives.
func copied() Values {
	v := defaultValues()
	v.Backups.RetentionDays = 30
	v.Ingress.Enabled = true
	v.Ingress.ACMEEmail = "ops@example.com"
	v.Ports = command.PortSettings{Low: 31000, High: 31999}
	return v
}

func sameServer(t *testing.T, got, want Values) {
	t.Helper()
	got.Exec, want.Exec = command.ExecSettings{}, command.ExecSettings{}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("values = %+v\nwant %+v", got, want)
	}
}

func TestInitCopiesOnce(t *testing.T) {
	dir := t.TempDir()
	s := initStore(t, dir, copyEnv)
	snap := s.Load()
	sameServer(t, snap.Values, copied())
	if !hasProblem(snap, "file.created") || !snap.RetentionClean {
		t.Fatalf("first copy: %+v", snap)
	}
	data := readBytes(t, filepath.Join(dir, FileName))
	if !bytes.Equal(readBytes(t, filepath.Join(dir, LastGoodFileName)), data) {
		t.Fatal("the last good copy is not the copied file")
	}

	// A later start with other env changes nothing.
	snap = initStore(t, dir, otherEnv).Load()
	sameServer(t, snap.Values, copied())
	if hasProblem(snap, "file.created") {
		t.Fatal("second store says it created the file")
	}
	if !bytes.Equal(readBytes(t, filepath.Join(dir, FileName)), data) {
		t.Fatal("the second store changed the file")
	}
	// Init runs once per store.
	s.Init(envOf(otherEnv))
	sameServer(t, s.Load().Values, copied())
}

func TestNoSecondCopy(t *testing.T) {
	t.Run("last good deleted and a section removed", func(t *testing.T) {
		dir := t.TempDir()
		initStore(t, dir, copyEnv)
		if err := os.Remove(filepath.Join(dir, LastGoodFileName)); err != nil {
			t.Fatal(err)
		}
		editTop(t, dir, func(top map[string]json.RawMessage) { delete(top, sectionIngress) })
		snap := initStore(t, dir, otherEnv).Load()
		want := copied()
		want.Ingress = command.DefaultIngressSettings() // no last good: the defaults, not env
		sameServer(t, snap.Values, want)
		if !hasProblem(snap, "section.ingress") || hasProblem(snap, "file.created") {
			t.Fatalf("problems = %+v", snap.Problems)
		}
	})
	t.Run("exec invalid from the start", func(t *testing.T) {
		dir := t.TempDir()
		writeSettings(t, dir, `{"exec":{"per_app":"many"}}`)
		initStore(t, dir, copyEnv)
		// The bad exec did not keep the last good copy from being written.
		if _, err := os.Stat(filepath.Join(dir, LastGoodFileName)); err != nil {
			t.Fatalf("no last good copy: %v", err)
		}
		editTop(t, dir, func(top map[string]json.RawMessage) {
			for _, name := range serverSections {
				delete(top, name)
			}
		})
		snap := initStore(t, dir, otherEnv).Load()
		sameServer(t, snap.Values, copied()) // from the last good copy, not env
		if snap.RetentionClean {
			t.Fatal("retention clean without it in the file")
		}
	})
}

func TestRepairedFileWinsOverPendingEnv(t *testing.T) {
	const repaired = `{"ingress":{"enabled":false,"acme_email":"","rate_limit_rps":7,"rate_limit_burst":9,"trusted_proxies":[]}}`
	wantRepaired := func() Values {
		v := defaultValues()
		v.Ingress.RateLimitRPS, v.Ingress.RateLimitBurst = 7, 9
		return v
	}
	pending := func(t *testing.T) (string, *Store) {
		dir := t.TempDir()
		writeSettings(t, dir, `{oops`)
		s := initStore(t, dir, copyEnv)
		snap := s.Load()
		sameServer(t, snap.Values, copied())
		if !hasProblem(snap, "file.copy") {
			t.Fatalf("problems = %+v", snap.Problems)
		}
		return dir, s
	}
	t.Run("exec save", func(t *testing.T) {
		dir, s := pending(t)
		writeSettings(t, dir, repaired)
		in := command.DefaultExecSettings()
		in.PerApp = 3
		snap, err := s.Save(command.SettingsSaveRequest{Exec: &in})
		if err != nil {
			t.Fatal(err)
		}
		want := wantRepaired()
		sameServer(t, snap.Values, want)
		var top map[string]json.RawMessage
		_ = json.Unmarshal(readBytes(t, filepath.Join(dir, FileName)), &top)
		for _, name := range []string{sectionBackups, sectionMonitoring, sectionPorts} {
			if _, ok := top[name]; ok {
				t.Fatalf("env section %s written: %s", name, top[name])
			}
		}
		if hasProblem(snap, "file.copy") || hasProblem(snap, "file.created") {
			t.Fatalf("problems = %+v", snap.Problems)
		}
		sameServer(t, s.Load().Values, want)
	})
	t.Run("load", func(t *testing.T) {
		dir, s := pending(t)
		writeSettings(t, dir, repaired)
		snap := s.Load()
		sameServer(t, snap.Values, wantRepaired())
		if hasProblem(snap, "file.copy") {
			t.Fatalf("problems = %+v", snap.Problems)
		}
		if got := string(readBytes(t, filepath.Join(dir, FileName))); got != repaired {
			t.Fatalf("file = %s", got)
		}
	})
	t.Run("repaired without the sections, then a save", func(t *testing.T) {
		dir, s := pending(t)
		writeSettings(t, dir, `{"exec":{"per_app":2}}`)
		// The save carries exec and backups; env fills the other three in
		// the same write.
		in := command.DefaultExecSettings()
		b := command.BackupSettingsInput{RetentionDays: 9}
		snap, err := s.Save(command.SettingsSaveRequest{Exec: &in, Backups: &b,
			Bases: map[string]string{sectionBackups: sectionBase(nil)}})
		if err != nil {
			t.Fatal(err)
		}
		want := copied()
		want.Backups.RetentionDays = 9
		sameServer(t, snap.Values, want)
		if !hasProblem(snap, "file.created") || hasProblem(snap, "file.copy") || !snap.RetentionClean {
			t.Fatalf("problems = %+v", snap.Problems)
		}
		sameServer(t, initStore(t, dir, otherEnv).Load().Values, want)
	})
}

func TestBrokenFileAndCorruptLastGood(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{oops`)
	if err := os.WriteFile(filepath.Join(dir, LastGoodFileName), []byte(`{also broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := initStore(t, dir, copyEnv).Load()
	// Both files unusable: env stands in for the copy, in memory only.
	sameServer(t, snap.Values, copied())
	if !hasProblem(snap, "file.read") || !hasProblem(snap, "file.lost") || hasProblem(snap, "file.copy") ||
		hasProblem(snap, "env.unused") || snap.RetentionClean {
		t.Fatalf("problems = %+v", snap.Problems)
	}
	if !strings.Contains(problem(snap, "file.lost").Message, "remove it") ||
		strings.Contains(problem(snap, "file.read").Message, "last good") {
		t.Fatalf("problems = %+v", snap.Problems)
	}
	if string(readBytes(t, filepath.Join(dir, FileName))) != `{oops` {
		t.Fatal("broken file rewritten")
	}
}

// settings.json without the server sections (or broken) and a last good
// copy that exists but can't be used: the copy from env was made once, so
// env is never written again, but its values stand in for the copy.
func TestUnusableLastGoodUsesEnv(t *testing.T) {
	env := map[string]string{
		EnvIngressEnabled:      "true",
		EnvBackupRetentionDays: "30",
		EnvExposePortRange:     "31000-31999",
		EnvIngressRateLimitRPS: "fast", // can't be used: the default stands in
	}
	want := defaultValues()
	want.Ingress.Enabled = true
	want.Backups.RetentionDays = 30
	want.Ports = command.PortSettings{Low: 31000, High: 31999}
	for _, file := range []string{"", `{}`, `{"exec":{"per_app":2}}`, `{oops`} {
		for _, copyText := range []string{`{also broken`, `{"exec":{}}`} {
			t.Run(file+" "+copyText, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, FileName)
				if file != "" {
					writeSettings(t, dir, file)
				}
				lastGood := filepath.Join(dir, LastGoodFileName)
				if err := os.WriteFile(lastGood, []byte(copyText), 0o600); err != nil {
					t.Fatal(err)
				}
				fileNow := func() string {
					data, err := os.ReadFile(path)
					if errors.Is(err, os.ErrNotExist) {
						return ""
					}
					if err != nil {
						t.Fatal(err)
					}
					return string(data)
				}
				check := func(snap Snapshot, want Values) {
					t.Helper()
					sameServer(t, snap.Values, want)
					if snap.RetentionClean != false || !hasProblem(snap, "file.lost") || hasProblem(snap, "env.unused") ||
						hasProblem(snap, "file.created") || hasProblem(snap, "file.copy") {
						t.Fatalf("snapshot = %+v", snap)
					}
					p := problem(snap, "file.lost")
					if p.Severity != command.SeverityError || p.Section != sectionFile {
						t.Fatalf("file.lost = %+v", p)
					}
					for _, q := range snap.Problems {
						if strings.HasPrefix(q.ID, "section.") && !strings.Contains(q.Message, "environment's values") {
							t.Fatalf("%+v does not name the environment", q)
						}
					}
					// The lines are still read: nothing says they may go.
					rps := problem(snap, "env."+EnvIngressRateLimitRPS)
					if rps.ID == "" || strings.Contains(rps.Message, "remove") || strings.Contains(rps.Message, "isn't used") {
						t.Fatalf("rps warning = %+v", rps)
					}
				}
				s := initStore(t, dir, env)
				check(s.Load(), want)
				if fileNow() != file {
					t.Fatalf("file written from env: %s", fileNow())
				}
				check(initStore(t, dir, env).Load(), want)
				if fileNow() != file {
					t.Fatalf("file written from env on a restart: %s", fileNow())
				}
				if file == `{oops` {
					return // saves are refused while the file is broken
				}

				// Ingress saved alone: the other sections stay on env, also
				// after a restart.
				in := command.IngressSettingsInput(command.DefaultIngressSettings())
				in.RateLimitBurst = 7
				snap, err := s.Save(command.SettingsSaveRequest{Ingress: &in,
					Bases: map[string]string{sectionIngress: sectionBase(nil)}})
				if err != nil {
					t.Fatal(err)
				}
				saved := want
				saved.Ingress = command.IngressSettings(in)
				check(snap, saved)
				var top map[string]json.RawMessage
				if err := json.Unmarshal([]byte(fileNow()), &top); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{sectionBackups, sectionMonitoring, sectionPorts} {
					if _, ok := top[name]; ok {
						t.Fatalf("env section %s written: %s", name, top[name])
					}
				}
				s = initStore(t, dir, env)
				check(s.Load(), saved)
				if string(readBytes(t, lastGood)) != copyText {
					t.Fatal("last good copy rewritten from an unclean file")
				}

				// All four saved: the copy is rewritten and the state ends.
				snap = s.Load()
				b := command.BackupSettingsInput(want.Backups)
				m := command.MonitoringSettingsInput(want.Monitoring)
				pt := command.PortSettingsInput(want.Ports)
				snap, err = s.Save(command.SettingsSaveRequest{Backups: &b, Monitoring: &m, Ports: &pt, Bases: snap.Bases})
				if err != nil {
					t.Fatal(err)
				}
				sameServer(t, snap.Values, saved)
				if hasProblem(snap, "file.lost") || !snap.RetentionClean {
					t.Fatalf("after saving all: %+v", snap)
				}
				if !bytes.Equal(readBytes(t, lastGood), readBytes(t, path)) {
					t.Fatal("last good copy not rewritten")
				}
				snap = initStore(t, dir, env).Load()
				if hasProblem(snap, "file.lost") || !hasProblem(snap, "env.unused") ||
					!strings.Contains(problem(snap, "env."+EnvIngressRateLimitRPS).Message, "remove that line") {
					t.Fatalf("after restart: %+v", snap.Problems)
				}
			})
		}
	}
}

func TestLeftoverReportsAfterRestart(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{EnvIngressEnabled: "true", EnvIngressRateLimitRPS: "fast", EnvBackupRetentionDays: "30"}
	initStore(t, dir, env)

	snap := initStore(t, dir, env).Load()
	if p := problem(snap, "env."+EnvIngressRateLimitRPS); p.Severity != command.SeverityWarning || p.Section != sectionIngress {
		t.Fatalf("rps warning = %+v", p)
	}
	unused := problem(snap, "env.unused")
	if unused.Severity != command.SeverityInfo ||
		!strings.Contains(unused.Message, EnvIngressEnabled) ||
		!strings.Contains(unused.Message, EnvBackupRetentionDays) ||
		strings.Contains(unused.Message, EnvIngressRateLimitRPS) {
		t.Fatalf("unused = %+v", unused)
	}
	for _, p := range snap.Problems {
		if strings.Contains(p.Message, "fast") || strings.Contains(p.Message, "30") {
			t.Fatalf("problem %+v holds a value", p)
		}
		if strings.Contains(p.Message, "`") { // the UI shows messages as typed
			t.Fatalf("problem %+v holds a backtick", p)
		}
	}

	// Once the lines are removed, the reports go.
	snap = initStore(t, dir, map[string]string{EnvIngressEnabled: "true"}).Load()
	if hasProblem(snap, "env."+EnvIngressRateLimitRPS) {
		t.Fatal("rps warning without its line")
	}
	if p := problem(snap, "env.unused"); !strings.Contains(p.Message, EnvIngressEnabled) || strings.Contains(p.Message, EnvBackupRetentionDays) {
		t.Fatalf("unused = %+v", p)
	}
	snap = initStore(t, dir, nil).Load()
	for _, p := range snap.Problems {
		if strings.HasPrefix(p.ID, "env.") {
			t.Fatalf("problem %+v without env lines", p)
		}
	}
}

func TestInitKeepsExecAndUnknown(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{"exec":{"per_app":2,"later":true},"future":{"a":"<b>"}}`)
	snap := initStore(t, dir, copyEnv).Load()
	sameServer(t, snap.Values, copied())
	if snap.Values.Exec.PerApp != 2 {
		t.Fatalf("exec = %+v", snap.Values.Exec)
	}
	var top map[string]json.RawMessage
	_ = json.Unmarshal(readBytes(t, filepath.Join(dir, FileName)), &top)
	if string(top["future"]) != `{"a":"<b>"}` || !strings.Contains(string(top["exec"]), `"later":true`) {
		t.Fatalf("file = %s", readBytes(t, filepath.Join(dir, FileName)))
	}
}

func TestInitBrokenFile(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{oops`)
	snap := initStore(t, dir, copyEnv).Load()
	sameServer(t, snap.Values, copied())
	if !hasProblem(snap, "file.copy") || !hasProblem(snap, "file.read") || snap.RetentionClean ||
		!hasProblem(snap, "backups.cleanup") || hasProblem(snap, "env.unused") {
		t.Fatalf("snapshot = %+v", snap)
	}
	if string(readBytes(t, filepath.Join(dir, FileName))) != `{oops` {
		t.Fatal("broken file rewritten")
	}
	// Repaired by hand into an empty object: the next start copies.
	writeSettings(t, dir, `{}`)
	snap = initStore(t, dir, copyEnv).Load()
	sameServer(t, snap.Values, copied())
	if !hasProblem(snap, "file.created") || hasProblem(snap, "file.copy") || !snap.RetentionClean {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestInitUnwritable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	snap := initStore(t, dir, copyEnv).Load()
	sameServer(t, snap.Values, copied())
	if !hasProblem(snap, "file.copy") || snap.RetentionClean || hasProblem(snap, "file.read") {
		t.Fatalf("snapshot = %+v", snap)
	}
	if days, clean := initStore(t, dir, copyEnv).Retention(); days != 30 || clean {
		t.Fatalf("retention = %d %v", days, clean)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	snap = initStore(t, dir, copyEnv).Load()
	if !hasProblem(snap, "file.created") || hasProblem(snap, "file.copy") || !snap.RetentionClean {
		t.Fatalf("after repair: %+v", snap)
	}
}

func TestBrokenFileUsesLastGood(t *testing.T) {
	dir := t.TempDir()
	initStore(t, dir, copyEnv)
	writeSettings(t, dir, `{"ingress":`)
	snap := initStore(t, dir, otherEnv).Load()
	sameServer(t, snap.Values, copied())
	if !snap.Values.Ingress.Enabled {
		t.Fatal("ingress switched off")
	}
	if !hasProblem(snap, "file.read") || snap.RetentionClean || hasProblem(snap, "section.ingress") {
		t.Fatalf("problems = %+v", snap.Problems)
	}
}

func TestSectionRemovedLater(t *testing.T) {
	dir := t.TempDir()
	s := initStore(t, dir, copyEnv)
	editTop(t, dir, func(top map[string]json.RawMessage) {
		delete(top, sectionIngress)
		top[sectionPorts] = json.RawMessage(`{"low":"x","high":31999}`)
	})
	for _, snap := range []Snapshot{s.Load(), initStore(t, dir, otherEnv).Load()} {
		sameServer(t, snap.Values, copied())
		if !hasProblem(snap, "section.ingress") || !hasProblem(snap, "value.ports.low") ||
			hasProblem(snap, "value.ports.high") {
			t.Fatalf("problems = %+v", snap.Problems)
		}
		if !strings.Contains(problem(snap, "section.ingress").Message, "last good") {
			t.Fatalf("section problem = %+v", problem(snap, "section.ingress"))
		}
		if p := problem(snap, "value.ports.low"); strings.Contains(p.Message, "`") || !strings.Contains(p.Message, "The low value in the ports section") {
			t.Fatalf("value problem = %+v", p)
		}
	}
}

func TestBothFilesRemoved(t *testing.T) {
	dir := t.TempDir()
	running := initStore(t, dir, copyEnv)
	for _, name := range []string{FileName, LastGoodFileName} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	// The store already running never copies from env again: the defaults.
	if snap := running.Load(); !reflect.DeepEqual(snap.Values, defaultValues()) || snap.RetentionClean {
		t.Fatalf("running store: %+v", snap)
	}
	for _, name := range []string{FileName, LastGoodFileName} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s written by a load: %v", name, err)
		}
	}
	snap := initStore(t, dir, otherEnv).Load()
	want := defaultValues()
	want.Backups.RetentionDays = 5
	want.Monitoring.Enabled = false
	want.Ports = command.PortSettings{Low: 40000, High: 40001}
	sameServer(t, snap.Values, want)
	if p := problem(snap, "file.created"); p.Severity != command.SeverityInfo || !strings.Contains(p.Message, "environment") {
		t.Fatalf("created = %+v", p)
	}
	// Without env lines it says the defaults were used.
	for _, name := range []string{FileName, LastGoodFileName} {
		_ = os.Remove(filepath.Join(dir, name))
	}
	if p := problem(initStore(t, dir, nil).Load(), "file.created"); !strings.Contains(p.Message, "default") {
		t.Fatalf("created = %+v", p)
	}
}

// settings.json gone but the last good copy kept: a fresh store does not
// copy from env, and the last good values apply.
func TestFileRemovedLastGoodKept(t *testing.T) {
	dir := t.TempDir()
	initStore(t, dir, copyEnv)
	if err := os.Remove(filepath.Join(dir, FileName)); err != nil {
		t.Fatal(err)
	}
	snap := initStore(t, dir, otherEnv).Load()
	sameServer(t, snap.Values, copied())
	if hasProblem(snap, "file.created") || hasProblem(snap, "file.copy") || snap.RetentionClean {
		t.Fatalf("snapshot = %+v", snap)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("settings.json written: %v", err)
	}
}

// Init reads env before it takes the store's lock: a lookup that reads the
// store does not deadlock.
func TestInitReadsEnvOutsideTheLock(t *testing.T) {
	s := New(t.TempDir())
	done := make(chan struct{})
	go func() {
		s.Init(func(name string) (string, bool) {
			s.Load()
			return copyEnv[name], copyEnv[name] != ""
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Init holds the lock while it reads env")
	}
	sameServer(t, s.Load().Values, copied())
}

func TestBadValueNeverBecomesLastGood(t *testing.T) {
	dir := t.TempDir()
	s := initStore(t, dir, copyEnv)
	good := readBytes(t, filepath.Join(dir, LastGoodFileName))
	editTop(t, dir, func(top map[string]json.RawMessage) {
		top[sectionBackups] = json.RawMessage(`{"retention_days":-3}`)
	})
	snap := s.Load()
	if snap.Values.Backups.RetentionDays != 30 || snap.RetentionClean || !hasProblem(snap, "value.backups.retention_days") {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !bytes.Equal(readBytes(t, filepath.Join(dir, LastGoodFileName)), good) {
		t.Fatal("a bad value became the last good copy")
	}
	// Ports out of order are a bad value too.
	editTop(t, dir, func(top map[string]json.RawMessage) {
		top[sectionBackups] = json.RawMessage(`{"retention_days":30}`)
		top[sectionPorts] = json.RawMessage(`{"low":2000,"high":1000}`)
	})
	snap = s.Load()
	if snap.Values.Ports != copied().Ports || !hasProblem(snap, "value.ports.low") {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !bytes.Equal(readBytes(t, filepath.Join(dir, LastGoodFileName)), good) {
		t.Fatal("ports out of order became the last good copy")
	}
	// A clean edit becomes the last good copy.
	editTop(t, dir, func(top map[string]json.RawMessage) {
		top[sectionPorts] = json.RawMessage(`{"low":1000,"high":2000}`)
	})
	s.Load()
	if !bytes.Equal(readBytes(t, filepath.Join(dir, LastGoodFileName)), readBytes(t, filepath.Join(dir, FileName))) {
		t.Fatal("a clean edit did not become the last good copy")
	}
}

func TestRetentionClean(t *testing.T) {
	dir := t.TempDir()
	s := initStore(t, dir, copyEnv)
	if days, clean := s.Retention(); days != 30 || !clean {
		t.Fatalf("good: %d %v", days, clean)
	}
	if hasProblem(s.Load(), "backups.cleanup") {
		t.Fatal("cleanup paused with a good value")
	}
	for name, edit := range map[string]func(map[string]json.RawMessage){
		"bad": func(top map[string]json.RawMessage) {
			top[sectionBackups] = json.RawMessage(`{"retention_days":99999}`)
		},
		"wrong type":  func(top map[string]json.RawMessage) { top[sectionBackups] = json.RawMessage(`{"retention_days":"1"}`) },
		"missing key": func(top map[string]json.RawMessage) { top[sectionBackups] = json.RawMessage(`{}`) },
		"missing":     func(top map[string]json.RawMessage) { delete(top, sectionBackups) },
	} {
		edit := edit
		t.Run(name, func(t *testing.T) {
			editTop(t, dir, edit)
			if days, clean := s.Retention(); days != 30 || clean {
				t.Fatalf("%d %v", days, clean)
			}
			p := problem(s.Load(), "backups.cleanup")
			if p.Severity != command.SeverityError || p.Section != sectionBackups {
				t.Fatalf("cleanup problem = %+v", p)
			}
			editTop(t, dir, func(top map[string]json.RawMessage) {
				top[sectionBackups] = json.RawMessage(`{"retention_days":30}`)
			})
		})
	}
	writeSettings(t, dir, `{oops`)
	if days, clean := s.Retention(); days != 30 || clean {
		t.Fatalf("broken: %d %v", days, clean)
	}
}

func TestSaveStaleBase(t *testing.T) {
	dir := t.TempDir()
	s := initStore(t, dir, copyEnv)
	snap := s.Load()
	path := filepath.Join(dir, FileName)
	before := readBytes(t, path)
	in := command.IngressSettingsInput(copied().Ingress)
	in.ACMEEmail = "new@example.com"

	for name, bases := range map[string]map[string]string{
		"missing":   nil,
		"different": {sectionIngress: "0000000000000000"},
		"other":     {sectionBackups: snap.Bases[sectionBackups]},
	} {
		if _, err := s.Save(command.SettingsSaveRequest{Ingress: &in, Bases: bases}); !errors.Is(err, ErrStale) {
			t.Fatalf("%s base: err = %v, want ErrStale", name, err)
		}
		if !bytes.Equal(readBytes(t, path), before) {
			t.Fatalf("%s base changed the file", name)
		}
	}
	// Someone else changed ingress meanwhile.
	editTop(t, dir, func(top map[string]json.RawMessage) {
		top[sectionIngress] = json.RawMessage(`{"enabled":false,"acme_email":"","rate_limit_rps":50,"rate_limit_burst":100,"trusted_proxies":[]}`)
	})
	if _, err := s.Save(command.SettingsSaveRequest{Ingress: &in, Bases: snap.Bases}); !errors.Is(err, ErrStale) {
		t.Fatalf("err = %v, want ErrStale", err)
	}
	// With the current base the save goes through.
	saved, err := s.Save(command.SettingsSaveRequest{Ingress: &in, Bases: s.Load().Bases})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Values.Ingress.ACMEEmail != "new@example.com" || saved.Bases[sectionIngress] == snap.Bases[sectionIngress] {
		t.Fatalf("saved = %+v", saved)
	}
	// Exec needs no base.
	e := command.DefaultExecSettings()
	if _, err := s.Save(command.SettingsSaveRequest{Exec: &e}); err != nil {
		t.Fatal(err)
	}
	// The base does not depend on key order or spacing.
	if sectionBase(json.RawMessage(`{"a":1, "b":[1,2]}`)) != sectionBase(json.RawMessage(`{"b":[1,2],"a":1}`)) ||
		sectionBase(nil) != sectionBase(json.RawMessage(`null`)) || len(sectionBase(nil)) != 16 {
		t.Fatal("bases are not canonical")
	}
}

func TestSaveTwoSectionsKeepsBoth(t *testing.T) {
	dir := t.TempDir()
	s := initStore(t, dir, copyEnv)
	editTop(t, dir, func(top map[string]json.RawMessage) {
		top[sectionIngress] = json.RawMessage(`{"enabled":true,"acme_email":"","rate_limit_rps":50,"rate_limit_burst":100,"trusted_proxies":[],"later":1}`)
	})
	snap := s.Load()
	b := command.BackupSettingsInput{RetentionDays: 7}
	m := command.MonitoringSettingsInput{Enabled: false, DiskIntervalMinutes: 0}
	if _, err := s.Save(command.SettingsSaveRequest{Backups: &b, Bases: snap.Bases}); err != nil {
		t.Fatal(err)
	}
	// A second save from the same read, of another section, still goes.
	saved, err := s.Save(command.SettingsSaveRequest{Monitoring: &m, Bases: snap.Bases})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Values.Backups.RetentionDays != 7 || saved.Values.Monitoring != command.MonitoringSettings(m) {
		t.Fatalf("saved = %+v", saved.Values)
	}
	// Both in one save.
	b.RetentionDays, m.DiskIntervalMinutes = 8, 30
	saved, err = s.Save(command.SettingsSaveRequest{Backups: &b, Monitoring: &m, Bases: saved.Bases})
	if err != nil {
		t.Fatal(err)
	}
	got := initStore(t, dir, otherEnv).Load().Values
	if got.Backups.RetentionDays != 8 || got.Monitoring.DiskIntervalMinutes != 30 || !got.Ingress.Enabled {
		t.Fatalf("reread = %+v", got)
	}
	if !strings.Contains(string(readBytes(t, filepath.Join(dir, FileName))), `"later":1`) {
		t.Fatal("unknown ingress key dropped")
	}
	// An invalid section fails the save and changes nothing.
	before := readBytes(t, filepath.Join(dir, FileName))
	p := command.PortSettingsInput{Low: 2, High: 1}
	if _, err := s.Save(command.SettingsSaveRequest{Ports: &p, Bases: saved.Bases}); err == nil {
		t.Fatal("ports out of order saved")
	}
	if !bytes.Equal(readBytes(t, filepath.Join(dir, FileName)), before) {
		t.Fatal("refused save changed the file")
	}
}

func TestSaveRefusedWhileBroken(t *testing.T) {
	dir := t.TempDir()
	s := initStore(t, dir, copyEnv)
	bases := s.Load().Bases
	path := writeSettings(t, dir, `{"backups":`)
	b := command.BackupSettingsInput{RetentionDays: 1}
	e := command.DefaultExecSettings()
	for _, in := range []command.SettingsSaveRequest{{Backups: &b, Bases: bases}, {Exec: &e}} {
		if _, err := s.Save(in); err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("err = %v, want one naming %s", err, path)
		}
		if string(readBytes(t, path)) != `{"backups":` {
			t.Fatal("broken file overwritten")
		}
	}
	if s.Load().Bases != nil {
		t.Fatal("bases answered for a broken file")
	}
}

func TestFilesAre0600(t *testing.T) {
	dir := t.TempDir()
	s := initStore(t, dir, copyEnv)
	b := command.BackupSettingsInput{RetentionDays: 3}
	if _, err := s.Save(command.SettingsSaveRequest{Backups: &b, Bases: s.Load().Bases}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{FileName, LastGoodFileName} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v", name, fi.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("dir holds %d entries, want 2", len(entries))
	}
}

func TestLoadBeforeInit(t *testing.T) {
	dir := t.TempDir()
	// Nothing is copied before Init: missing sections are the defaults.
	snap := New(dir).Load()
	sameServer(t, snap.Values, defaultValues())
	if _, err := os.Stat(filepath.Join(dir, FileName)); !os.IsNotExist(err) {
		t.Fatal("Load before Init wrote the file")
	}
	// A last good copy is used before Init too.
	initStore(t, dir, copyEnv)
	editTop(t, dir, func(top map[string]json.RawMessage) { delete(top, sectionIngress) })
	sameServer(t, New(dir).Load().Values, copied())
}
