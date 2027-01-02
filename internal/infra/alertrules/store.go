// Package alertrules keeps the organization's alert rules on a connected
// server: the last alerts.sync snapshot ({AGENT_DATA_DIR}/alerts/snapshot.json,
// 0600).
package alertrules

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"winterflow/internal/domain/command"
	"winterflow/pkg/fsutil"
)

// Store reads and writes the snapshot. It keeps nothing in memory, so what it
// answers is what the file says.
type Store struct {
	path     string
	mu       sync.Mutex // the file
	changeMu sync.Mutex
	onChange func()
}

// New keeps the snapshot at dir/snapshot.json. dir is made with the first one.
func New(dir string) *Store { return &Store{path: filepath.Join(dir, "snapshot.json")} }

// Read answers the stored snapshot, false when there is none. It may be for
// another server id: an earlier connection of this server. The error says that
// the file can't be read.
func (s *Store) Read() (command.AlertsSyncRequest, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read()
}

func (s *Store) read() (snap command.AlertsSyncRequest, ok bool, err error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return command.AlertsSyncRequest{}, false, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &snap)
	}
	if err == nil {
		err = snap.Validate()
	}
	if err != nil {
		return command.AlertsSyncRequest{}, false, fmt.Errorf("read the alert rules: %w", err)
	}
	return snap, true, nil
}

// Revision is the revision of the snapshot for serverID, 0 without a readable
// one: revisions of other server ids mean nothing to its organization.
func (s *Store) Revision(serverID string) int64 {
	if snap, ok, _ := s.Read(); ok && serverID != "" && snap.ServerID == serverID {
		return snap.Revision
	}
	return 0
}

// Apply stores snap and reports whether it did: an older one of the same server
// id is ignored, so that a late command can't bring old rules back. It takes
// the place of a file that can't be read.
func (s *Store) Apply(snap command.AlertsSyncRequest) (bool, error) {
	stored, err := s.apply(snap)
	if !stored || err != nil {
		return false, err
	}
	s.changeMu.Lock()
	changed := s.onChange
	s.changeMu.Unlock()
	if changed != nil {
		changed()
	}
	return true, nil
}

func (s *Store) apply(snap command.AlertsSyncRequest) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok, _ := s.read(); ok && cur.ServerID == snap.ServerID && snap.Revision < cur.Revision {
		return false, nil
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return false, err
	}
	if err := fsutil.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return false, err
	}
	return true, fsutil.WriteFileOwned(s.path, raw, 0o600, ".snapshot-*.tmp")
}

// OnChange sets what is called after a snapshot was stored, in place of what
// was set before; nil for nothing. It runs on the goroutine of the command, so
// it must not wait for long, and may call the store.
func (s *Store) OnChange(f func()) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	s.onChange = f
}
