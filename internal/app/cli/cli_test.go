package cli

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"winterflow/pkg/version"
)

func TestDispatch(t *testing.T) {
	cleanEnv(t)
	t.Chdir(t.TempDir())
	const served = 42
	needs := map[Program]string{Winterflow: "--env-file", Agent: "--cert-dir, --data-dir and --env-out are required"}
	for _, p := range []Program{Winterflow, Agent} {
		for _, tt := range []struct {
			args           []string
			code           int
			stdout, stderr string // what it must hold; "" = nothing at all
		}{
			{args: []string{"serve", "x"}, code: served},
			{args: []string{"version"}, stdout: version.GetVersion() + "\n"},
			{args: []string{"-v"}, stdout: version.GetVersion() + "\n"},
			{args: []string{"--version"}, stdout: version.GetVersion() + "\n"},
			{args: []string{"help"}, stderr: p.Name + " <command> [flags]"},
			{args: []string{"-h"}, stderr: p.Name + " <command> [flags]"},
			{args: []string{"--help"}, stderr: p.Name + " <command> [flags]"},
			{args: []string{"backup"}, code: 2, stderr: "backup"},
			{args: []string{"connect"}, code: 1, stderr: needs[p]},
			{args: []string{"enroll"}, code: 1, stderr: needs[p]},
			{args: []string{"nope"}, code: 2, stderr: p.Name + `: unknown command "nope"`},
			{args: []string{"--nope"}, code: 2, stderr: p.Name + `: unknown command "--nope"`},
		} {
			t.Run(p.Name+" "+strings.Join(tt.args, " "), func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				serve := func(got Program, args []string, _ io.Writer) int {
					if got != p || len(args) != 1 || args[0] != "x" {
						t.Errorf("serve got %v, %v", got, args)
					}
					return served
				}
				if code := dispatch(p, tt.args, &stdout, &stderr, serve); code != tt.code {
					t.Errorf("exit code %d, want %d; stderr:\n%s", code, tt.code, &stderr)
				}
				if got := stdout.String(); got != tt.stdout {
					t.Errorf("stdout = %q, want %q", got, tt.stdout)
				}
				if got := stderr.String(); !strings.Contains(got, tt.stderr) || tt.stderr == "" && got != "" {
					t.Errorf("stderr = %q, want %q", got, tt.stderr)
				}
			})
		}
	}
}

// The agent's units start it without arguments.
func TestDispatchNoArguments(t *testing.T) {
	serve := func(Program, []string, io.Writer) int { return 42 }
	var stderr bytes.Buffer
	if code := dispatch(Agent, nil, io.Discard, &stderr, serve); code != 42 || stderr.Len() > 0 {
		t.Errorf("the agent did not serve: exit code %d, %s", code, &stderr)
	}
	if code := dispatch(Winterflow, nil, io.Discard, &stderr, serve); code != 2 || !strings.Contains(stderr.String(), "Usage:") {
		t.Errorf("winterflow: exit code %d, want 2 and the usage; stderr:\n%s", code, &stderr)
	}
}
