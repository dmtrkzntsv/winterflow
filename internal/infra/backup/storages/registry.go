// Package storages keeps the agent's storage registrations under
// {AGENT_DATA_DIR}/storages/: one <name>.json per storage, mode 0600 in a
// 0700 folder, each written atomically (temp file, fsync, rename, folder
// fsync). An S3 secret stays ECIES ciphertext at rest; it is decrypted only
// in memory, or into an app's 0600 gitignored storage.env at deploy. The
// folder is the source of truth the API's server_storages index mirrors.
package storages

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"winterflow/internal/domain/model"
	"winterflow/pkg/fsutil"
)

// Registry reads and writes the storages/ folder. Methods are safe for
// concurrent use.
type Registry struct {
	dir string
	mu  sync.Mutex
}

func NewRegistry(dir string) *Registry { return &Registry{dir: dir} }

func (r *Registry) path(name string) string { return filepath.Join(r.dir, name+".json") }

// List returns every storage, sorted by name. A file that does not parse,
// fails validation, or names another storage than its file name is skipped
// and logged: one damaged file must not hide the others.
func (r *Registry) List() ([]model.Storage, error) {
	list, _, _, err := r.list()
	return list, err
}

// ListPartial is List that also names the storages it passes over, for a
// reader that keeps what it knows of them. A .json file whose name is no
// storage's is an error: it may be one under a damaged name.
func (r *Registry) ListPartial() (list []model.Storage, unreadable []string, err error) {
	list, unreadable, unnamed, err := r.list()
	if err == nil && len(unnamed) > 0 {
		err = fmt.Errorf("These files in the storages folder are not named after a storage: %s.", strings.Join(unnamed, ", "))
	}
	if err != nil {
		return nil, nil, err
	}
	return list, unreadable, nil
}

// list reads the folder: unreadable names the storages whose file gives
// none, unnamed the .json files whose name is no storage's.
func (r *Registry) list() (out []model.Storage, unreadable, unnamed []string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, fmt.Errorf("read storages: %w", err)
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		s, err := r.read(name)
		if err != nil {
			if model.ValidateStorageName(name) != nil {
				unnamed = append(unnamed, e.Name())
			} else {
				unreadable = append(unreadable, name)
			}
			slog.Warn("skipping unreadable storage registration", "file", e.Name(), "error", err)
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sort.Strings(unreadable)
	return out, unreadable, unnamed, nil
}

// read loads and checks one registration; callers hold r.mu.
func (r *Registry) read(name string) (model.Storage, error) {
	raw, err := os.ReadFile(r.path(name))
	if err != nil {
		return model.Storage{}, err
	}
	var s model.Storage
	if err := json.Unmarshal(raw, &s); err != nil {
		return model.Storage{}, err
	}
	if s.Name != name {
		return model.Storage{}, fmt.Errorf("names %q", s.Name)
	}
	if err := s.Validate(); err != nil {
		return model.Storage{}, err
	}
	return s, nil
}

// Get returns the storage named name; ok is false when there is none.
func (r *Registry) Get(name string) (model.Storage, bool, error) {
	if err := model.ValidateStorageName(name); err != nil {
		return model.Storage{}, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, err := r.read(name)
	if errors.Is(err, fs.ErrNotExist) {
		return model.Storage{}, false, nil
	}
	if err != nil {
		return model.Storage{}, false, fmt.Errorf("read storage %s: %w", name, err)
	}
	return s, true, nil
}

// Save writes (or replaces) a storage as given: callers resolve the
// "<encrypted>" placeholder first, so the stored secret is ciphertext. A
// non-nil check sees the storage currently stored under the same name
// (exists false when there is none) and refuses the write by returning an
// error. The check and the write happen under one lock, so two saves can't
// both pass a "the name is free" check.
func (r *Registry) Save(s model.Storage, check func(prev model.Storage, exists bool) error) error {
	s = s.Normalized()
	if err := s.Validate(); err != nil {
		return err
	}
	if s.S3 != nil && s.S3.SecretAccessKey == model.EncryptedSecret {
		return errors.New("refusing to store the <encrypted> placeholder as a secret")
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if check != nil {
		prev, err := r.read(s.Name)
		exists := err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read storage %s: %w", s.Name, err)
		}
		if err := check(prev, exists); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return fmt.Errorf("create storages dir: %w", err)
	}
	return fsutil.WriteFile(r.path(s.Name), raw, 0o600)
}

// Delete removes a storage and reports whether it existed.
func (r *Registry) Delete(name string) (bool, error) {
	if err := model.ValidateStorageName(name); err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	err := os.Remove(r.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("delete storage %s: %w", name, err)
	}
	fsutil.SyncDir(r.dir)
	return true, nil
}
