package cli

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"winterflow/pkg/config"
)

// Variables for the tests.
var (
	// executable is the running program's file. winterflow is not on PATH
	// where ship installed it, so what people are told to type has all of it.
	executable = os.Executable
	// shipRoot is what ship's folders are in.
	shipRoot = "/"
)

// shipService answers the settings file and the data folder that ship gave the
// service this program belongs to, which the program's own folder tells:
// /opt/<service>/<program> has /etc/<service>/<ref>.env and /var/lib/<service>.
// It answers nothing for a program that is somewhere else.
func shipService(p Program) (envFile, dataDir string) {
	exe, err := executable()
	if err != nil || filepath.Dir(filepath.Dir(exe)) != filepath.Join(shipRoot, "opt") {
		return "", ""
	}
	service, name := filepath.Base(filepath.Dir(exe)), "winterflow.env"
	if p == Agent {
		name = "agent.env"
	}
	return filepath.Join(shipRoot, "etc", service, name), filepath.Join(shipRoot, "var/lib", service)
}

// recoveryEnvFiles are the settings files recovery-key looks for, in order.
func recoveryEnvFiles(p Program) []string {
	files := []string{systemEnvFile, agentEnvFile}
	if p == Agent {
		files = []string{agentEnvFile, systemEnvFile}
	}
	own, _ := shipService(p)
	if _, err := os.Lstat(own); err == nil {
		files = slices.DeleteFunc(files, func(f string) bool { return f == own })
		files = append([]string{own}, files...)
	}
	return files
}

// sudoRecoveryKey is the start of a command line that runs recovery-key as root.
func sudoRecoveryKey(p Program) []string {
	exe, err := executable()
	if err != nil {
		exe = ""
	}
	return []string{"sudo", shellWord(cmp.Or(exe, p.Name)), "recovery-key"}
}

// makeKeyCommand is the one that makes a key for the server with envFile, or,
// when that is "", with the file recovery-key finds.
func makeKeyCommand(p Program, envFile string) string {
	out := sudoRecoveryKey(p)
	if envFile != "" {
		out = append(out, "--env-file", shellWord(envFile))
	}
	return strings.Join(out, " ")
}

// recoveryCommand is what makes a key for the server this process serves, as it
// can be typed. named and loaded are the settings file serve was told to take
// and the one it found; given says that systemd loaded the unit's. Which one
// that is, the process can't know: recovery-key then has to find it, as it does
// for the units of the installers and of ship. Where it would find another
// server's, the command asks for the file.
func recoveryCommand(p Program, named, loaded string, given bool) string {
	file := named
	if file == "" && !given && loaded == ownEnvFile {
		file = loaded
	}
	if file == "" && findsAnotherServer(p) {
		return makeKeyCommand(p, "SETTINGS_FILE")
	}
	if file == "" {
		return makeKeyCommand(p, "")
	}
	full, err := filepath.Abs(file)
	if err != nil {
		return makeKeyCommand(p, "")
	}
	for _, found := range recoveryEnvFiles(p) {
		if _, err := os.Lstat(found); err == nil {
			if samePath(found, full) {
				return makeKeyCommand(p, "")
			}
			break
		}
	}
	// Relative paths in a file of this folder count from here, for recovery-key
	// too, but only when it runs here.
	if here, err := os.Getwd(); err == nil && filepath.Dir(full) == here {
		return "cd " + shellWord(here) + " && " + makeKeyCommand(p, filepath.Base(full))
	}
	return makeKeyCommand(p, full)
}

// findsAnotherServer reports whether the settings file recovery-key finds is
// surely another server's: it can be read, and its data folder is another than
// this process has. Both have the default one where nothing names it.
func findsAnotherServer(p Program) bool {
	here, err := os.Getwd()
	if err != nil {
		return false
	}
	for _, file := range recoveryEnvFiles(p) {
		if _, err := os.Lstat(file); err != nil {
			continue
		}
		s, err := findSettings(file)
		if err != nil {
			return false
		}
		s.useServiceFolder(p, here)
		theirs, ok := fullPath(cmp.Or(s.env["AGENT_DATA_DIR"], config.DefaultAgentDataDir), s.base)
		mine, mineOK := fullPath(cmp.Or(os.Getenv("AGENT_DATA_DIR"), config.DefaultAgentDataDir), here)
		return ok && mineOK && !samePath(theirs, mine)
	}
	return false
}
