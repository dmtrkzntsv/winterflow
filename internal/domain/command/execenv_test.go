package command

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"winterflow/internal/domain/compose/xwinterflow"
	"winterflow/pkg/crypto/cryptotest"
)

// secretValue is a plaintext no error text may quote.
const secretValue = "hunter2-do-not-print"

func TestValidateEnv(t *testing.T) {
	ct := cryptotest.Ciphertext(t, "s3cret")
	many := make([]ExecEnv, 51)
	for i := range many {
		many[i] = ExecEnv{Name: fmt.Sprintf("V%d", i), Value: "x"}
	}
	for name, env := range map[string][]ExecEnv{
		"bad name":             {{Name: "1X", Value: "a"}},
		"lower case":           {{Name: "user", Value: "a"}},
		"long name":            {{Name: "A" + strings.Repeat("B", 128), Value: "a"}},
		"WF_X":                 {{Name: "WF_X", Value: "a"}},
		"COMPOSE_PROJECT_NAME": {{Name: "COMPOSE_PROJECT_NAME", Value: "a"}},
		"duplicate":            {{Name: "A", Value: "1"}, {Name: "A", Value: "2"}},
		"51 entries":           many,
		"over 256 KiB":         {{Name: "A", Value: strings.Repeat("a", 200<<10)}, {Name: "B", Value: strings.Repeat("b", 60<<10)}},
		"NUL":                  {{Name: "A", Value: "a\x00b"}},
		"secret no ciphertext": {{Name: "PASS", Value: secretValue, Secret: true}},
	} {
		err := ValidateEnv(env)
		if err == nil {
			t.Errorf("%s: want an error", name)
			continue
		}
		if strings.Contains(err.Error(), secretValue) {
			t.Errorf("%s: the error quotes the value: %v", name, err)
		}
	}
	for name, env := range map[string][]ExecEnv{
		"none":             nil,
		"two":              {{Name: "USER", Value: "ann"}, {Name: "PASS", Value: ct, Secret: true}},
		"60 KiB secret":    {{Name: "BIG", Value: cryptotest.Ciphertext(t, strings.Repeat("s", 60<<10)), Secret: true}},
		"empty plain":      {{Name: "EMPTY"}},
		"50 entries":       many[:50],
		"128-byte name":    {{Name: "A" + strings.Repeat("B", 127), Value: "a"}},
		"plain with brace": {{Name: "A", Value: "{B}"}},
	} {
		if err := ValidateEnv(env); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidatePlainEnv(t *testing.T) {
	// Names and values count: 1 + 65535 is the limit.
	if err := ValidatePlainEnv([]ExecEnv{{Name: "A", Value: strings.Repeat("a", 65535)}}); err != nil {
		t.Fatalf("65536 bytes: %v", err)
	}
	if err := ValidatePlainEnv([]ExecEnv{{Name: "A", Value: strings.Repeat("a", 65535)}, {Name: "B"}}); err == nil {
		t.Fatal("65537 bytes passed")
	}
	err := ValidatePlainEnv([]ExecEnv{{Name: "PASS", Value: secretValue + "\x00", Secret: true}})
	if err == nil || strings.Contains(err.Error(), secretValue) {
		t.Fatalf("NUL: %v", err)
	}
}

func TestExpandArgv(t *testing.T) {
	env := []ExecEnv{{Name: "PASS", Value: "a b{USER}", Secret: true}, {Name: "USER", Value: "ann"}}
	out, err := ExpandArgv([]string{"t", "--p={PASS}", "{USER}", "{NOPE}", "{print $1}"}, env)
	if err != nil || !reflect.DeepEqual(out, []string{"t", "--p=a b{USER}", "ann", "{NOPE}", "{print $1}"}) {
		t.Fatalf("got %q, %v", out, err)
	}
	// awk's braces and a placeholder with no entry pass as typed.
	in := []string{"awk", "{print $1}", "{NOPE}", "{user}", "{}"}
	out, err = ExpandArgv(in, env)
	if err != nil || !reflect.DeepEqual(out, in) {
		t.Fatalf("got %q, %v", out, err)
	}
	// The same name twice in one argument; the input is not changed.
	in = []string{"echo", "{USER}:{USER}"}
	out, err = ExpandArgv(in, env)
	if err != nil || out[1] != "ann:ann" || in[1] != "{USER}:{USER}" {
		t.Fatalf("got %q, %v", out, err)
	}

	big := []ExecEnv{{Name: "BIG", Value: strings.Repeat("x", 10<<10), Secret: true}}
	many := make([]string, 200)
	for i := range many {
		many[i] = "{BIG}"
	}
	if _, err := ExpandArgv(many, big); err == nil || strings.Contains(err.Error(), "xxxx") {
		t.Fatalf("200 x 10 KiB: %v", err)
	}
	// The expander checks the budget before it appends: with room for two
	// values it makes two replacements and stops at the third.
	_, n, err := expandArgv(many, big, 25<<10)
	if err == nil || n != 2 {
		t.Fatalf("replacements = %d, err = %v; want 2 and an error", n, err)
	}
	// The input's own bounds still hold.
	if _, err := ExpandArgv(nil, env); err == nil {
		t.Fatal("an empty argv passed")
	}
	if _, err := ExpandArgv([]string{"a\x00"}, env); err == nil {
		t.Fatal("a NUL passed")
	}
}

func TestExecRequestValidateEnv(t *testing.T) {
	ct := cryptotest.Ciphertext(t, "s3cret")
	raw := ExecRequest{AppID: "a1", RunID: testRunID, Service: "app", Argv: []string{"psql", "{PASS}"},
		Env: []ExecEnv{{Name: "PGUSER", Value: "app"}, {Name: "PASS", Value: ct, Secret: true}}}
	declared := ExecRequest{AppID: "a1", RunID: testRunID, Command: "reset-password",
		Params: map[string]string{"user": "ann"}, Secrets: map[string]string{"password": ct}}
	if err := raw.Validate(); err != nil {
		t.Fatalf("raw with env: %v", err)
	}
	if err := declared.Validate(); err != nil {
		t.Fatalf("declared with secrets: %v", err)
	}
	if !raw.UsesEnv() || !declared.UsesEnv() {
		t.Fatal("UsesEnv is false for a request with values")
	}
	if (ExecRequest{Service: "app", Argv: []string{"ls"}}).UsesEnv() {
		t.Fatal("UsesEnv is true for a request without values")
	}
	with := func(base ExecRequest, f func(*ExecRequest)) ExecRequest {
		f(&base)
		return base
	}
	for name, r := range map[string]ExecRequest{
		"env beside command":         with(declared, func(r *ExecRequest) { r.Env = []ExecEnv{{Name: "A", Value: "b"}} }),
		"secrets beside argv":        with(raw, func(r *ExecRequest) { r.Secrets = map[string]string{"password": ct} }),
		"plain and secret":           with(declared, func(r *ExecRequest) { r.Params["password"] = "x" }),
		"secret not ciphertext":      with(declared, func(r *ExecRequest) { r.Secrets = map[string]string{"password": secretValue} }),
		"bad env":                    with(raw, func(r *ExecRequest) { r.Env = []ExecEnv{{Name: "WF_X", Value: "a"}} }),
		"env secret plaintext":       with(raw, func(r *ExecRequest) { r.Env = []ExecEnv{{Name: "PASS", Value: secretValue, Secret: true}} }),
		"secret named as a variable": with(declared, func(r *ExecRequest) { r.Secrets = map[string]string{"DB_PASS": ct} }),
		"secret name too long": with(declared, func(r *ExecRequest) {
			r.Secrets = map[string]string{"p" + strings.Repeat("a", 64): ct}
		}),
		"secrets over 256 KiB": with(declared, func(r *ExecRequest) {
			r.Secrets = map[string]string{"a": cryptotest.Ciphertext(t, strings.Repeat("s", 200<<10))}
		}),
	} {
		err := r.Validate()
		if err == nil {
			t.Errorf("%s: want an error", name)
			continue
		}
		if strings.Contains(err.Error(), secretValue) {
			t.Errorf("%s: the error quotes the value: %v", name, err)
		}
	}
}

// The wire names later tasks build on.
func TestExecEnvJSON(t *testing.T) {
	b, _ := json.Marshal(ExecRequest{Env: []ExecEnv{{Name: "A", Value: "b", Secret: true}},
		Secrets: map[string]string{"p": "c"}, StartedByUser: "ana@example.com"})
	for _, want := range []string{`"env":[{"name":"A","value":"b","secret":true}]`, `"secrets":{"p":"c"}`, `"started_by_user":"ana@example.com"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %s", b, want)
		}
	}
	b, _ = json.Marshal(Run{Variables: []RunVariable{{Name: "PASS", Secret: true}}, StartedByUser: "ana@example.com", StartFailed: true, UsesSecret: true})
	for _, want := range []string{`"variables":[{"name":"PASS","secret":true}]`, `"started_by_user":"ana@example.com"`, `"start_failed":true`, `"uses_secret":true`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %s", b, want)
		}
	}
	b, _ = json.Marshal(Run{})
	for _, absent := range []string{"variables", "started_by_user", "start_failed", "uses_secret"} {
		if strings.Contains(string(b), absent) {
			t.Errorf("an empty run carries %s: %s", absent, b)
		}
	}
	b, _ = json.Marshal(GetAppsStatusResponse{RunsRev: &RunsRev{Epoch: "e1", Seq: 3}})
	if !strings.Contains(string(b), `"runs_rev":{"epoch":"e1","seq":3}`) {
		t.Errorf("status: %s", b)
	}
	b, _ = json.Marshal(ExecHistoryResponse{Runs: []Run{}, Live: []RunKey{{AppID: "a", RunID: "r"}}, NextCursor: "c"})
	for _, want := range []string{`"runs":[]`, `"live":[{"app_id":"a","run_id":"r","started_at":`, `"rev":{"epoch":"","seq":0}`, `"next_cursor":"c"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %s", b, want)
		}
	}
	b, _ = json.Marshal(ExecRunEvent{Run: Run{RunID: "r"}, Rev: RunsRev{Epoch: "e", Seq: 1}})
	if !strings.Contains(string(b), `"run":{"run_id":"r"`) || !strings.Contains(string(b), `"rev":{"epoch":"e","seq":1}`) {
		t.Errorf("event: %s", b)
	}
	b, _ = json.Marshal(ExecHistoryRequest{Cursor: "c"})
	if string(b) != `{"cursor":"c"}` {
		t.Errorf("history request: %s", b)
	}
}

// command keeps its own names for the limits xwinterflow enforces.
func TestLimitsMatch(t *testing.T) {
	got := []int{MaxArgvItems, MaxArgvBytes, MaxEnvEntries, MaxEnvBytes, xwinterflow.MaxArgvItems, xwinterflow.MaxArgvBytes}
	if !reflect.DeepEqual(got, []int{256, 16384, 50, 65536, 256, 16384}) {
		t.Fatalf("limits = %v", got)
	}
}

func TestExecHistoryOffBridge(t *testing.T) {
	if !TypeExecHistory.OffBridge() || TypeExecHistory.Detached() || TypeExecHistory.OutlivesStream() {
		t.Fatal("exec.history runs off the bridge only")
	}
	if FeatureExecEnv != "exec_env" || TypeExecHistory != "exec.history" {
		t.Fatal("wire names changed")
	}
}

// TestCutRun: a record's copy is cut to its bounds, never inside a
// character, into new slices; a record within them comes back unchanged.
func TestCutRun(t *testing.T) {
	small := Run{Argv: []string{"ls", "-la"}, Variables: []RunVariable{{Name: "A", Value: "b"}, {Name: "P", Secret: true}}}
	if got := CutRun(small); !reflect.DeepEqual(got, small) {
		t.Fatalf("a small record changed: %+v", got)
	}
	long := strings.Repeat("é", 400) // 800 bytes
	in := Run{Argv: []string{"echo", long, "tail"}}
	for i := range 12 {
		in.Variables = append(in.Variables, RunVariable{Name: fmt.Sprintf("V%d", i), Value: long})
	}
	got := CutRun(in)
	total := 0
	for _, a := range got.Argv {
		total += len(a)
		if !utf8.ValidString(a) {
			t.Fatalf("argv item cut inside a character: %q", a)
		}
	}
	if total > RunArgvMax || total < RunArgvMax-1 || !got.ArgvTruncated || len(got.Argv) != 2 {
		t.Fatalf("argv = %d bytes in %d items, truncated %v", total, len(got.Argv), got.ArgvTruncated)
	}
	sum := 0
	for _, v := range got.Variables {
		if len(v.Value) > RunValueMax || !utf8.ValidString(v.Value) {
			t.Fatalf("%s = %d bytes", v.Name, len(v.Value))
		}
		sum += len(v.Value)
	}
	if sum > RunVariablesMax || len(got.Variables) != 12 || got.Variables[0].Value == "" {
		t.Fatalf("variables = %d bytes in %d entries", sum, len(got.Variables))
	}
	if len(in.Argv[1]) != 800 || in.Variables[0].Value != long || in.ArgvTruncated {
		t.Fatal("the input record was changed")
	}
	if got := CutText("ab\xffc", 3); got != "ab" {
		t.Fatalf("CutText = %q", got)
	}
}
