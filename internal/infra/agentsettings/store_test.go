package agentsettings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
	if saved.Exec != in {
		t.Fatalf("saved = %+v, want %+v", saved.Exec, in)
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
	path := writeSettings(t, dir, `{"ingress":{"x":1,"html":"<a&b>"},"exec":{"per_app":2,"future":"keep"}}`)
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
	if string(top["ingress"]) != `{"x":1,"html":"<a&b>"}` {
		t.Fatalf("ingress = %s, want it byte for byte", top["ingress"])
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
	if got.Exec != command.DefaultExecSettings() {
		t.Fatalf("exec = %+v, want defaults", got.Exec)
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
