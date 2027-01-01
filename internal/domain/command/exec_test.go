package command

import (
	"encoding/json"
	"strings"
	"testing"
)

const testRunID = "0b6f7c1e-5d2a-4c3b-9e8f-112233445566"

func TestExecRequestValidate(t *testing.T) {
	raw := ExecRequest{AppID: "a1", RunID: testRunID, Service: "app", Argv: []string{"php", "occ", "status"}}
	declared := ExecRequest{AppID: "a1", RunID: testRunID, Command: "occ-status", Params: map[string]string{"user": "admin"}}

	many := make([]string, 257)
	for i := range many {
		many[i] = "x"
	}
	big := []string{strings.Repeat("a", 9<<10), strings.Repeat("b", 8<<10)}

	with := func(base ExecRequest, f func(*ExecRequest)) ExecRequest {
		f(&base)
		return base
	}
	for name, r := range map[string]ExecRequest{
		"missing app id":       with(raw, func(r *ExecRequest) { r.AppID = "" }),
		"missing run id":       with(raw, func(r *ExecRequest) { r.RunID = "" }),
		"app id traversal":     with(raw, func(r *ExecRequest) { r.AppID = "../x" }),
		"run id traversal":     with(raw, func(r *ExecRequest) { r.RunID = "../x" }),
		"run id too short":     with(raw, func(r *ExecRequest) { r.RunID = "short" }),
		"run id too long":      with(raw, func(r *ExecRequest) { r.RunID = strings.Repeat("a", 65) }),
		"command and argv":     with(raw, func(r *ExecRequest) { r.Command = "occ-status" }),
		"command and service":  with(declared, func(r *ExecRequest) { r.Service = "app" }),
		"neither":              {AppID: "a1", RunID: testRunID},
		"service without argv": with(raw, func(r *ExecRequest) { r.Argv = nil }),
		"argv without service": with(raw, func(r *ExecRequest) { r.Service = "" }),
		"bad service name":     with(raw, func(r *ExecRequest) { r.Service = "-x" }),
		"params on raw":        with(raw, func(r *ExecRequest) { r.Params = map[string]string{"a": "b"} }),
		"NUL in argv":          with(raw, func(r *ExecRequest) { r.Argv = []string{"sh", "a\x00b"} }),
		"257 args":             with(raw, func(r *ExecRequest) { r.Argv = many }),
		"17 KiB of argv":       with(raw, func(r *ExecRequest) { r.Argv = big }),
		"negative timeout":     with(raw, func(r *ExecRequest) { r.TimeoutSeconds = -1 }),
		"NUL in user":          with(raw, func(r *ExecRequest) { r.User = "a\x00b" }),
		"NUL in workdir":       with(raw, func(r *ExecRequest) { r.Workdir = "/tmp\x00b" }),
		"long user":            with(raw, func(r *ExecRequest) { r.User = strings.Repeat("u", 4097) }),
		"long workdir":         with(raw, func(r *ExecRequest) { r.Workdir = "/" + strings.Repeat("w", 4096) }),
	} {
		err := r.Validate()
		if err == nil {
			t.Errorf("%s: want an error", name)
		} else if strings.Contains(err.Error(), "\x00") || strings.Contains(err.Error(), "uuuu") || strings.Contains(err.Error(), "wwww") {
			t.Errorf("%s: the error quotes the value: %v", name, err)
		}
	}
	for name, r := range map[string]ExecRequest{
		"raw":               with(raw, func(r *ExecRequest) { r.TimeoutSeconds = 60; r.User = "www-data"; r.Workdir = "/var/www" }),
		"declared":          declared,
		"256 args":          with(raw, func(r *ExecRequest) { r.Argv = many[:256] }),
		"4096-byte workdir": with(raw, func(r *ExecRequest) { r.Workdir = "/" + strings.Repeat("w", 4095) }),
	} {
		if err := r.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A declared command runs as the user and in the folder it declares: a
// request may not name either beside it.
func TestExecRequestDeclaredRefusesUserAndWorkdir(t *testing.T) {
	declared := ExecRequest{AppID: "a1", RunID: testRunID, Command: "occ-status", TimeoutSeconds: 30}
	if err := declared.Validate(); err != nil {
		t.Fatalf("a declared command with a timeout: %v", err)
	}
	for name, f := range map[string]func(*ExecRequest){
		"user":    func(r *ExecRequest) { r.User = "root" },
		"workdir": func(r *ExecRequest) { r.Workdir = "/" },
	} {
		r := declared
		f(&r)
		err := r.Validate()
		if err == nil || !strings.Contains(err.Error(), "give no user or workdir") {
			t.Errorf("%s beside a command: %v", name, err)
		}
	}
}

func TestValidateArgv(t *testing.T) {
	if err := ValidateArgv(nil); err == nil {
		t.Error("empty argv: want an error")
	}
	if err := ValidateArgv([]string{strings.Repeat("a", 16<<10)}); err != nil {
		t.Errorf("exactly 16 KiB: %v", err)
	}
	if err := ValidateArgv([]string{strings.Repeat("a", 16<<10+1)}); err == nil {
		t.Error("16 KiB + 1: want an error")
	}
}

func TestValidRunID(t *testing.T) {
	for _, id := range []string{testRunID, "abcdefgh", strings.Repeat("A", 64)} {
		if !ValidRunID(id) {
			t.Errorf("%q should be valid", id)
		}
	}
	for _, id := range []string{"", "abcdefg", strings.Repeat("A", 65), "abcdefgh/", "abcd.efgh", "abcd_efgh"} {
		if ValidRunID(id) {
			t.Errorf("%q should be invalid", id)
		}
	}
}

func TestExecGetRequestValidate(t *testing.T) {
	ok := ExecGetRequest{AppID: "a1", RunID: testRunID, Offset: 10, MaxBytes: 4096}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]ExecGetRequest{
		"negative offset":    {AppID: "a1", RunID: testRunID, Offset: -1},
		"negative max bytes": {AppID: "a1", RunID: testRunID, MaxBytes: -1},
		"bad app id":         {AppID: "../x", RunID: testRunID},
		"bad run id":         {AppID: "a1", RunID: "../x"},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestExecStopAndListRequestValidate(t *testing.T) {
	if err := (ExecStopRequest{AppID: "a1", RunID: testRunID}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (ExecListRequest{AppID: "a1"}).Validate(); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]interface{ Validate() error }{
		"stop bad app": ExecStopRequest{AppID: "../x", RunID: testRunID},
		"stop bad run": ExecStopRequest{AppID: "a1", RunID: "short"},
		"list bad app": ExecListRequest{AppID: ""},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestExecSettingsValidate(t *testing.T) {
	d := DefaultExecSettings()
	if d != (ExecSettings{TimeoutSeconds: 300, OutputBytes: 1 << 20, PerApp: 5, PerServer: 50}) {
		t.Fatalf("defaults: %+v", d)
	}
	if err := d.Validate(); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if err := (ExecSettings{TimeoutSeconds: 1, OutputBytes: 65536, PerApp: 1, PerServer: 1}).Validate(); err != nil {
		t.Errorf("minimums: %v", err)
	}
	if err := (ExecSettings{TimeoutSeconds: 86400, OutputBytes: 64 << 20, PerApp: 50, PerServer: 50}).Validate(); err != nil {
		t.Errorf("ceilings: %v", err)
	}
	for name, f := range map[string]func(*ExecSettings){
		"timeout 0":       func(s *ExecSettings) { s.TimeoutSeconds = 0 },
		"timeout 86401":   func(s *ExecSettings) { s.TimeoutSeconds = 86401 },
		"output 65535":    func(s *ExecSettings) { s.OutputBytes = 65535 },
		"output 64 MiB+1": func(s *ExecSettings) { s.OutputBytes = 64<<20 + 1 },
		"per app 0":       func(s *ExecSettings) { s.PerApp = 0 },
		"per app 51":      func(s *ExecSettings) { s.PerApp = 51 },
		"per server 0":    func(s *ExecSettings) { s.PerServer = 0 },
		"per server 51":   func(s *ExecSettings) { s.PerServer = 51 },
	} {
		s := DefaultExecSettings()
		f(&s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestOffBridgeExec(t *testing.T) {
	for _, typ := range []Type{TypeAppExec, TypeExecStop} {
		if !typ.OffBridge() {
			t.Errorf("%s should run off the bridge", typ)
		}
		if typ.Detached() {
			t.Errorf("%s answers at once: it is not detached", typ)
		}
	}
	for _, typ := range []Type{TypeExecGet, TypeExecList, TypeSettingsGet} {
		if typ.OffBridge() {
			t.Errorf("%s should run on the bridge", typ)
		}
	}
}

func TestOutlivesStream(t *testing.T) {
	for typ, want := range map[Type]bool{
		TypeBackupRun:     true,
		TypeBackupRestore: true,
		TypeVarsReload:    true,
		TypeAppExec:       true,
		TypeExecStop:      true,
		TypeExecGet:       false,
		TypeExecList:      false,
		TypeProcessList:   false,
		TypeAppSave:       false,
		TypeAppDelete:     true,
		TypeAppsStatus:    false,
		TypeSettingsSave:  true,
		HubMove:           false,
	} {
		if got := typ.OutlivesStream(); got != want {
			t.Errorf("%s.OutlivesStream() = %v, want %v", typ, got, want)
		}
	}
}

// Browsers read a run record: exit_code and ended_at are always present
// (null while running); the agent-side ids stay out when empty.
func TestRunStatusKnown(t *testing.T) {
	for _, s := range []RunStatus{RunStarting, RunRunning, RunExited, RunTimedOut, RunStopped, RunLost} {
		if !s.Known() {
			t.Errorf("%s: want known", s)
		}
	}
	for _, s := range []RunStatus{"", "done", "Running"} {
		if s.Known() {
			t.Errorf("%q: want unknown", s)
		}
	}
}

func TestRunJSON(t *testing.T) {
	b, err := json.Marshal(Run{RunID: testRunID, AppID: "a1", Service: "app", Argv: []string{"true"}, Status: RunRunning})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"run_id":"` + testRunID + `"`, `"status":"running"`, `"exit_code":null`, `"ended_at":null`, `"output_bytes":0`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in %s", want, s)
		}
	}
	for _, gone := range []string{"container_id", "exec_id", "argv_truncated"} {
		if strings.Contains(s, gone) {
			t.Errorf("%s should be omitted: %s", gone, s)
		}
	}
	b, err = json.Marshal(Settings{Exec: DefaultExecSettings()})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"exec":{"timeout_seconds":300,"output_bytes":1048576,"per_app":5,"per_server":50}}`; string(b) != want {
		t.Errorf("settings JSON %s, want %s", b, want)
	}
}
