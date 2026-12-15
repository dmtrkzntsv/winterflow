// Package agentsettings is the agent's settings file,
// {AGENT_DATA_DIR}/settings.json: one JSON object per section, the first
// being exec (the limits for commands run inside app containers). The file
// is the truth; a missing file or section means defaults, and sections and
// keys the agent does not know are kept as they are on a save.
package agentsettings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"winterflow/internal/domain/command"
)

// FileName is the settings file's name inside the agent's data directory.
const FileName = "settings.json"

const sectionExec = "exec"

// Store reads and saves the settings file. Saves are serialized by mu over
// read, merge, check and rename, so the last save wins.
type Store struct {
	path string
	mu   sync.Mutex
}

// New returns the store of {dataDir}/settings.json.
func New(dataDir string) *Store {
	return &Store{path: filepath.Join(dataDir, FileName)}
}

// Get answers the settings with defaults filled in. The warning is "" when
// the file read cleanly; otherwise it names the file and what was wrong
// (the file did not parse, so defaults are answered, or a value was out of
// range or of the wrong type, so it was clamped or defaulted).
func (s *Store) Get() (command.Settings, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	top, err := s.read()
	if err != nil {
		return defaults(), err.Error() + "; using defaults"
	}
	set, warns := decode(top)
	return set, s.warning(warns)
}

// Exec answers the exec section, defaults filled in.
func (s *Store) Exec() command.ExecSettings {
	set, _ := s.Get()
	return set.Exec
}

// Save replaces the sections given in the request and answers the settings
// as saved. A value out of range, or a file that does not parse, fails the
// save and leaves the file as it was.
func (s *Store) Save(in command.SettingsSaveRequest) (command.Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	top, err := s.read()
	if err != nil {
		return command.Settings{}, err
	}
	if in.Exec != nil {
		if err := in.Exec.Validate(); err != nil {
			return command.Settings{}, fmt.Errorf("exec: %w", err)
		}
		raw, err := mergeExec(top[sectionExec], *in.Exec)
		if err != nil {
			return command.Settings{}, err
		}
		top[sectionExec] = raw
	}
	data, err := json.Marshal(top)
	if err != nil {
		return command.Settings{}, fmt.Errorf("encode %s: %w", s.path, err)
	}
	if err := writeFileAtomic(s.path, data, 0o600); err != nil {
		return command.Settings{}, fmt.Errorf("write %s: %w", s.path, err)
	}
	set, _ := decode(top)
	return set, nil
}

// read loads the file's top-level sections; a missing file is an empty set.
// The error names the file.
func (s *Store) read() (map[string]json.RawMessage, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("%s does not parse: %w", s.path, err)
	}
	if top == nil { // the file holds null
		top = map[string]json.RawMessage{}
	}
	return top, nil
}

func (s *Store) warning(warns []string) string {
	if len(warns) == 0 {
		return ""
	}
	return s.path + ": " + strings.Join(warns, "; ")
}

func defaults() command.Settings {
	return command.Settings{Exec: command.DefaultExecSettings()}
}

// decode fills the settings from the file's sections: a missing section or
// key takes its default, a value out of range is clamped, a value of the
// wrong type takes its default; each of the last two adds a warning.
func decode(top map[string]json.RawMessage) (command.Settings, []string) {
	set := defaults()
	var warns []string
	raw, ok := top[sectionExec]
	if !ok || isNull(raw) {
		return set, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return set, []string{"exec is not an object; using defaults"}
	}
	e := &set.Exec
	intField(fields, "timeout_seconds", &e.TimeoutSeconds, 1, command.MaxExecTimeoutSeconds, &warns)
	intField(fields, "output_bytes", &e.OutputBytes, command.MinExecOutputBytes, command.MaxExecOutputBytes, &warns)
	intField(fields, "per_app", &e.PerApp, 1, command.MaxExecPerApp, &warns)
	intField(fields, "per_server", &e.PerServer, 1, command.MaxExecPerServer, &warns)
	return set, warns
}

// intField reads exec.<name> into *dst (which holds the default): absent or
// null keeps the default, a non-integer keeps it with a warning, a value
// outside [lo, hi] is clamped with a warning.
func intField[T int | int64](fields map[string]json.RawMessage, name string, dst *T, lo, hi T, warns *[]string) {
	raw, ok := fields[name]
	if !ok || isNull(raw) {
		return
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		*warns = append(*warns, fmt.Sprintf("exec.%s is not an integer; using %d", name, *dst))
		return
	}
	switch {
	case v < int64(lo):
		*warns = append(*warns, fmt.Sprintf("exec.%s %d is below %d; using %d", name, v, lo, lo))
		*dst = lo
	case v > int64(hi):
		*warns = append(*warns, fmt.Sprintf("exec.%s %d is above %d; using %d", name, v, hi, hi))
		*dst = hi
	default:
		*dst = T(v)
	}
}

// mergeExec writes the saved exec values over the section's known keys and
// keeps its other keys; a section that is not an object is replaced.
func mergeExec(old json.RawMessage, e command.ExecSettings) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if len(old) > 0 && !isNull(old) {
		if err := json.Unmarshal(old, &fields); err != nil || fields == nil {
			fields = map[string]json.RawMessage{}
		}
	}
	known, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	var kv map[string]json.RawMessage
	if err := json.Unmarshal(known, &kv); err != nil {
		return nil, err
	}
	for k, v := range kv {
		fields[k] = v
	}
	return json.Marshal(fields)
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// writeFileAtomic writes data to a temp file beside path, fsyncs it and
// renames it over path, so a crash leaves either the old or the new file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".settings-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }() // no-op after the rename
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
