// Package vars is the agent's shared-variables state: the last vars.sync
// snapshot ({AGENT_DATA_DIR}/vars/snapshot.json, 0600, ciphertext only),
// the resolver that turns it into effective values, and the scanner that
// finds which names an app references.
package vars

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"winterflow/internal/domain/command"
	"winterflow/pkg/fsutil"
)

// Store holds the snapshot in memory and on disk.
type Store struct {
	path   string
	mu     sync.Mutex
	cur    command.SyncVarsRequest
	loaded bool
	failed error // why the file could not be loaded
}

// NewStore keeps the snapshot at dir/snapshot.json. Nothing is read until
// first use.
func NewStore(dir string) *Store {
	return &Store{path: filepath.Join(dir, "snapshot.json")}
}

// Current returns the stored snapshot (zero before the first sync). A file
// that cannot be read or parsed counts as no snapshot; the next vars.sync
// replaces it.
func (s *Store) Current() command.SyncVarsRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	return cloneSnapshot(s.cur)
}

// Read is Current for somebody who has to know that the file cannot be read or
// parsed. It is then tried again each time.
func (s *Store) Read() (command.SyncVarsRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed != nil {
		s.loaded = false
	}
	s.loadLocked()
	return cloneSnapshot(s.cur), s.failed
}

// cloneSnapshot copies the variable slices so callers cannot mutate the
// cached snapshot.
func cloneSnapshot(snap command.SyncVarsRequest) command.SyncVarsRequest {
	snap.Org = append([]command.SharedVar(nil), snap.Org...)
	snap.Server = append([]command.SharedVar(nil), snap.Server...)
	return snap
}

// scrubSecrets returns a copy of snap in which every secret entry has an
// empty Value, so snapshot.json can only ever hold ciphertext for secrets.
func scrubSecrets(snap command.SyncVarsRequest) command.SyncVarsRequest {
	snap = cloneSnapshot(snap)
	for _, list := range [][]command.SharedVar{snap.Org, snap.Server} {
		for i := range list {
			if list[i].IsSecret {
				list[i].Value = ""
			}
		}
	}
	return snap
}

func (s *Store) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded, s.failed = true, nil
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var snap command.SyncVarsRequest
	if err == nil {
		err = json.Unmarshal(raw, &snap)
	}
	if err != nil {
		s.failed = err
		return
	}
	s.cur = snap
}

// ReadFile reads the snapshot from the disk, whatever is in memory. present is
// false only when there is no file and nothing says that there should be one: a
// server without a snapshot is not one whose variables were all deleted.
func (s *Store) ReadFile() (snap command.SyncVarsRequest, present bool, err error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return snap, false, fsutil.Absent(s.path)
	}
	if err == nil {
		err = json.Unmarshal(raw, &snap)
	}
	if err != nil {
		return command.SyncVarsRequest{}, true, err
	}
	return snap, true, nil
}

// Apply stores snap unless it is older than the stored one, so a reconnect
// sync racing a change push cannot roll values back. Each server id counts
// its own revisions: one that was connected again starts over. It reports
// whether snap was stored.
func (s *Store) Apply(snap command.SyncVarsRequest) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	snap = scrubSecrets(snap)
	another := snap.ServerID != "" && s.cur.ServerID != "" && snap.ServerID != s.cur.ServerID
	if snap.Revision < s.cur.Revision && !another {
		return false, nil
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return false, err
	}
	if err := fsutil.WriteFileAtomic(s.path, raw, 0o600, ".snapshot-*.tmp"); err != nil {
		return false, err
	}
	s.cur, s.failed = snap, nil
	return true, nil
}
