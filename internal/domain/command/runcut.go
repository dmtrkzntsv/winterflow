package command

import (
	"strings"
	"unicode/utf8"
)

// Bounds of a run record's copy (a list, an event, an MCP answer): its argv
// in total bytes, each variable's value, and the values in all.
const (
	RunArgvMax      = 512
	RunValueMax     = 256
	RunVariablesMax = 2048
)

// CutRun is r as a copy shows it: its argv cut to RunArgvMax bytes in all
// (ArgvTruncated set), each variable's value to RunValueMax and the values
// to RunVariablesMax in all. Nothing is cut inside a character; r's slices
// are never changed.
func CutRun(r Run) Run {
	return cutVariables(cutArgv(r))
}

// cutArgv cuts r's argv to RunArgvMax bytes in total, into a new slice.
func cutArgv(r Run) Run {
	total := 0
	for _, a := range r.Argv {
		total += len(a)
	}
	if total <= RunArgvMax {
		return r
	}
	var argv []string
	room := RunArgvMax
	for _, a := range r.Argv {
		if len(a) > room {
			cut := room
			for cut > 0 && !utf8.RuneStart(a[cut]) {
				cut--
			}
			if cut > 0 {
				argv = append(argv, a[:cut])
			}
			break
		}
		argv = append(argv, a)
		room -= len(a)
	}
	r.Argv, r.ArgvTruncated = argv, true
	return r
}

// cutVariables cuts r's variable values, into a new slice.
func cutVariables(r Run) Run {
	if len(r.Variables) == 0 {
		return r
	}
	vars := make([]RunVariable, len(r.Variables))
	room := RunVariablesMax
	for i, v := range r.Variables {
		v.Value = CutText(v.Value, min(RunValueMax, room))
		room -= len(v.Value)
		vars[i] = v
	}
	r.Variables = vars
	return r
}

// CutText makes s valid UTF-8 (an invalid byte reads U+FFFD) and cuts it to
// at most n bytes, never inside a character.
func CutText(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= n {
		return s
	}
	n = max(n, 0)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
