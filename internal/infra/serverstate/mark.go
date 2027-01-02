package serverstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"

	"winterflow/pkg/fsutil"
)

// MarkFile is in the certificate folder, which is often on another disk than the
// data: it outlives a database that is lost.
const MarkFile = "database.mark"

// States of a Mark.
const (
	// Claiming: the first account is being made. A database that is there and
	// sound but without an account may still be registered; a missing one may
	// have been lost with the account in it.
	Claiming = "claiming"
	// Owned: the database has an account. One without, or none, was lost.
	Owned = "owned"
)

// Mark says that a standalone's database has an owner, so that a database that
// is missing is never taken for a new server that anybody may claim.
type Mark struct {
	ServerID string `json:"server_id"`
	State    string `json:"state"`
}

// WriteMark writes the mark, which is on the disk when it returns.
func WriteMark(certDir string, m Mark) error {
	if m.State != Claiming && m.State != Owned {
		return fmt.Errorf("unknown state %q", m.State)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := fsutil.MkdirAll(certDir, 0o755); err != nil {
		return err
	}
	return fsutil.WriteFileOwned(filepath.Join(certDir, MarkFile), append(raw, '\n'), 0o600, ".database-mark-*.tmp")
}

// ReadMark answers the mark, nil when there is none. One that is there and can't
// be read is an error: it may say that the server has an owner.
func ReadMark(certDir string) (*Mark, error) {
	path := filepath.Join(certDir, MarkFile)
	f, err := fsutil.OpenRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fsutil.Absent(path)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return nil, err
	}
	var m Mark
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s can't be understood: %w", path, err)
	}
	if m.State != Claiming && m.State != Owned {
		return nil, fmt.Errorf("%s says %q, which this release doesn't know", path, m.State)
	}
	return &m, nil
}
