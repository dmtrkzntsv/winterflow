// Package cli is the command line of winterflow and winterflow-agent: one
// program, built under two names.
package cli

import (
	"fmt"
	"io"

	"winterflow/internal/app/agent/enroll"
	backupcli "winterflow/internal/app/backup/cli"
	"winterflow/pkg/version"
)

// Program is what the binary was built as. It is not read from argv[0], since
// ship renames files.
type Program struct {
	Name string
	// Connected: always connected to Winterflow cloud.
	Connected bool
}

var (
	Winterflow = Program{Name: "winterflow"}
	Agent      = Program{Name: "winterflow-agent", Connected: true}
)

// releaseAsset is the program's file in a GitHub release, without the
// platform: what a self-update replaces the binary with.
func (p Program) releaseAsset() string {
	if p == Agent {
		return "agent"
	}
	return "winterflow"
}

const usageText = `WinterFlow: runs and manages the apps on this server.

Usage:
  %[1]s <command> [flags]

Commands:
  serve     run the server%[2]s (flags: -env-file PATH)
  connect   connect this server to Winterflow cloud (also: enroll)
  version   print the build version
  help      show this help
`

func usage(p Program, w io.Writer) {
	alone := ""
	if p == Agent {
		alone = ", also without a command"
	}
	fmt.Fprintf(w, usageText, p.Name, alone)
}

// Main runs the program with args (without its name) and returns the
// process's exit code.
func Main(p Program, args []string, stdout, stderr io.Writer) int {
	return dispatch(p, args, stdout, stderr, serve)
}

func dispatch(p Program, args []string, stdout, stderr io.Writer, serve func(Program, []string, io.Writer) int) int {
	if len(args) == 0 {
		if p == Agent { // how its units start it
			return serve(p, nil, stderr)
		}
		usage(p, stderr)
		return 2
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "serve":
		return serve(p, args, stderr)
	case "backup":
		// Hidden: what the agent runs inside a backup helper container (the
		// binary is mounted there at /wf). Its stdout is the copy, so nothing
		// may read the config or make a logger before it.
		return backupcli.Main(args, stdout, stderr)
	case "connect", "enroll":
		dataDir, ok := prepareConnect(p, args, stderr)
		if !ok {
			return 1
		}
		code := enroll.Main(args, dataDir, stdout, stderr)
		if p.Connected {
			return code
		}
		// Enrolled already may mean that the last run ended before this.
		done := code == enroll.ExitOK
		if code == enroll.ExitAlreadyEnrolled {
			done, _ = hasHubFile(dataDir)
		}
		if done {
			noteConnected(dataDir, stdout, stderr)
		}
		return code
	case "version", "-v", "--version":
		fmt.Fprintln(stdout, version.GetVersion())
		return 0
	case "help", "-h", "--help":
		usage(p, stderr)
		return 0
	}
	fmt.Fprintf(stderr, "%s: unknown command %q\n\n", p.Name, cmd)
	usage(p, stderr)
	return 2
}
