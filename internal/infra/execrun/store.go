package execrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/pkg/fsutil"
)

// Dir has the runs and their output, in the agent's data folder.
const Dir = "exec"

// Store keeps run records at {dataDir}/exec/<app-id>/<run-id>.json (0600,
// replaced by rename), beside each run's output log.
type Store struct {
	dir string
}

// NewStore keeps records under dataDir/exec.
func NewStore(dataDir string) *Store {
	return &Store{dir: filepath.Join(dataDir, Dir)}
}

// Dir is app appID's folder, where its records and logs live. It does not
// check the id: the caller validates it (command.ValidAppID) first.
func (s *Store) Dir(appID string) string {
	return filepath.Join(s.dir, filepath.Base(appID))
}

func (s *Store) recordPath(appID, runID string) string {
	return filepath.Join(s.Dir(appID), filepath.Base(runID)+".json")
}

func checkIDs(appID, runID string) error {
	if !command.ValidAppID(appID) {
		return fmt.Errorf("invalid app id %q", appID)
	}
	if !command.ValidRunID(runID) {
		return fmt.Errorf("invalid run id %q", runID)
	}
	return nil
}

func checkAppID(appID string) error {
	if !command.ValidAppID(appID) {
		return fmt.Errorf("invalid app id %q", appID)
	}
	return nil
}

// Put writes r's record, creating the app's folder (0700) when missing.
func (s *Store) Put(r command.Run) error {
	if err := checkIDs(r.AppID, r.RunID); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.recordPath(r.AppID, r.RunID), data, 0o600, filepath.Base(r.RunID)+".json.tmp*")
}

// Get reads a run's record; ok is false when there is none.
func (s *Store) Get(appID, runID string) (r command.Run, ok bool, err error) {
	if err := checkIDs(appID, runID); err != nil {
		return command.Run{}, false, err
	}
	data, err := os.ReadFile(s.recordPath(appID, runID))
	if errors.Is(err, os.ErrNotExist) {
		return command.Run{}, false, nil
	}
	if err != nil {
		return command.Run{}, false, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return command.Run{}, false, fmt.Errorf("run record %s: %w", filepath.Base(runID), err)
	}
	return r, true, nil
}

// List is an app's records, newest first. A record that does not parse,
// or names another run or app, is skipped; other files are ignored.
func (s *Store) List(appID string) ([]command.Run, error) {
	if err := checkAppID(appID); err != nil {
		return nil, err
	}
	dir := s.Dir(appID)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var runs []command.Run
	for _, e := range entries {
		runID, isRecord := strings.CutSuffix(e.Name(), ".json")
		if !isRecord || !command.ValidRunID(runID) || !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue // removed meanwhile, or unreadable: not listed
		}
		var r command.Run
		if json.Unmarshal(data, &r) != nil || r.RunID != runID || r.AppID != appID {
			continue
		}
		runs = append(runs, r)
	}
	slices.SortFunc(runs, func(a, b command.Run) int {
		if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
			return c
		}
		return strings.Compare(b.RunID, a.RunID)
	})
	return runs, nil
}

// appsFrom is the app folders whose names are from or later, in name order.
func (s *Store) appsFrom(from string) ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var apps []string
	for _, e := range entries {
		if e.IsDir() && command.ValidAppID(e.Name()) && e.Name() >= from {
			apps = append(apps, e.Name())
		}
	}
	return apps, nil
}

// All is every app's records, for the agent's start sweep.
func (s *Store) All() ([]command.Run, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var runs []command.Run
	for _, e := range entries {
		if !e.IsDir() || !command.ValidAppID(e.Name()) {
			continue
		}
		app, err := s.List(e.Name())
		if err != nil {
			return nil, err
		}
		runs = append(runs, app...)
	}
	return runs, nil
}

// ended reports a run whose process is over.
func ended(st command.RunStatus) bool {
	return st != command.RunStarting && st != command.RunRunning
}

// staleTempAge is how old a record's temp file must be before Prune takes
// it for a crashed write's leftover.
const staleTempAge = time.Minute

// Prune removes the records and logs of an app's ended runs beyond the
// newest keepEnded, and record temp files a crashed write left behind;
// live runs are never removed.
func (s *Store) Prune(appID string, keepEnded int) error {
	if keepEnded < 0 {
		return errors.New("keepEnded must not be negative")
	}
	runs, err := s.List(appID)
	if err != nil {
		return err
	}
	dir := s.Dir(appID)
	removeStaleTemps(dir)
	kept := 0
	for _, r := range runs {
		if !ended(r.Status) {
			continue
		}
		if kept < keepEnded {
			kept++
			continue
		}
		// The log first: a record whose log is gone reads as empty output,
		// a log without a record would never be removed.
		if err := removeOutput(dir, r.RunID); err != nil {
			return err
		}
		if err := os.Remove(s.recordPath(appID, r.RunID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// removeStaleTemps removes record temp files (<run>.json.tmp*) older than
// staleTempAge, best-effort.
func removeStaleTemps(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.Contains(e.Name(), ".json.tmp") || !e.Type().IsRegular() {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > staleTempAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// RemoveApp removes an app's folder with every record and log in it.
func (s *Store) RemoveApp(appID string) error {
	if err := checkAppID(appID); err != nil {
		return err
	}
	return os.RemoveAll(s.Dir(appID))
}
