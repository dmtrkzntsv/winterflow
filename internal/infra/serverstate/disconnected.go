package serverstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"winterflow/pkg/fsutil"
)

const (
	// DisconnectedFile is in the agent's data folder. With it the server is a
	// standalone, whatever else says that it is connected to Winterflow cloud.
	DisconnectedFile = "disconnected.json"
	// GivenUpFile is what DisconnectedFile becomes when the server couldn't be
	// made a standalone and is connected as before.
	GivenUpFile = "disconnected.failed"

	// disconnectedTemp are the files it is written through. A crash can leave one
	// with the password's hash.
	disconnectedTemp = ".disconnected-*.tmp"
)

// Disconnected says that the server left Winterflow cloud. Its database is made
// a standalone's by the next start. PasswordHash is a secret, which is only in
// the file until that is done. Never log it.
type Disconnected struct {
	ID       string `json:"id"`
	ServerID string `json:"server_id"`
	// Email and PasswordHash are what the owner signs in with.
	Email        string    `json:"email"`
	PasswordHash string    `json:"password_hash,omitempty"`
	At           time.Time `json:"at"`
	// HadDatabase: the server had a database when it was disconnected. One that is
	// missing is then on a disk that isn't there, and no new one may take its place.
	HadDatabase bool `json:"had_database,omitempty"`
	Finished    bool `json:"finished"`
	// Converted: the database has its owner, and the cloud may have been told.
	// From then on the server is never a connected one again, also when the
	// database is lost after that.
	Converted bool `json:"converted,omitempty"`
	// Reason is why it was given up, only in GivenUpFile.
	Reason string `json:"reason,omitempty"`
}

// ReadDisconnected answers what the file says, nil when there is none. One that
// is there and can't be read is an error: nobody may take the server for a
// connected one then, nor for one without an owner.
func ReadDisconnected(dataDir string) (*Disconnected, error) {
	d, err := readDisconnected(filepath.Join(dataDir, DisconnectedFile))
	if err != nil || d == nil {
		return nil, err
	}
	if !d.Finished && (d.Email == "" || d.PasswordHash == "") {
		return nil, fmt.Errorf("%s lacks the account it is about", filepath.Join(dataDir, DisconnectedFile))
	}
	return d, nil
}

// ReadGivenUp answers the disconnect that was given up last, nil without one.
func ReadGivenUp(dataDir string) (*Disconnected, error) {
	return readDisconnected(filepath.Join(dataDir, GivenUpFile))
}

func readDisconnected(path string) (*Disconnected, error) {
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
	var d Disconnected
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("%s can't be understood: %w", path, err)
	}
	if d.ID == "" || d.ServerID == "" {
		return nil, fmt.Errorf("%s lacks the id of the disconnect or of the server", path)
	}
	return &d, nil
}

// Commit takes the server out of Winterflow cloud: from here on the next start
// is a standalone's. The file is on the disk when it returns, with the owner of
// like (agent.key), so that the service can read it. fs.ErrExist means that the
// server was disconnected before, which stays as it is.
func Commit(dataDir string, d Disconnected, like string) error {
	if d.ID == "" || d.ServerID == "" || d.Email == "" || d.PasswordHash == "" || d.Finished || d.Converted {
		return errors.New("disconnect: the id, the server or the account is missing")
	}
	raw, err := marshalDisconnected(d)
	if err != nil {
		return err
	}
	if err := removeDisconnectedTemps(dataDir); err != nil {
		return err
	}
	if err := fsutil.WriteNew(filepath.Join(dataDir, DisconnectedFile), raw, 0o600, disconnectedTemp, like); err != nil {
		return err
	}
	// Why an earlier one failed is of no use any more. One that stays has that
	// one's id.
	_ = os.Remove(filepath.Join(dataDir, GivenUpFile))
	return nil
}

// MarkConverted writes down that there is no way back to Winterflow cloud.
func MarkConverted(dataDir string) error {
	d, err := ReadDisconnected(dataDir)
	if err != nil {
		return err
	}
	if d == nil {
		return errors.New("the server is not disconnected")
	}
	if d.Converted || d.Finished {
		return nil
	}
	d.Converted = true
	return replaceDisconnected(dataDir, DisconnectedFile, *d)
}

// Finish writes down that the server is a standalone now. Nothing has the
// password's hash any more but its database.
func Finish(dataDir string) error {
	d, err := ReadDisconnected(dataDir)
	if err != nil {
		return err
	}
	if d == nil {
		return errors.New("the server is not disconnected")
	}
	if !d.Finished {
		d.Finished, d.Converted, d.PasswordHash = true, false, ""
		if err := replaceDisconnected(dataDir, DisconnectedFile, *d); err != nil {
			return err
		}
	}
	return removeDisconnectedTemps(dataDir)
}

// GiveUp makes the server the connected one it was, and keeps why. Wherever it
// ends, the server is either disconnected as before or connected.
func GiveUp(dataDir, reason string) error {
	d, err := ReadDisconnected(dataDir)
	if err != nil {
		return err
	}
	if d == nil {
		return nil
	}
	if d.Converted || d.Finished {
		return errors.New("the server can't be connected again: Winterflow cloud may know that it left")
	}
	d.PasswordHash, d.Reason = "", reason
	if err := replaceDisconnected(dataDir, GivenUpFile, *d); err != nil {
		return err
	}
	if err := removeDisconnectedTemps(dataDir); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dataDir, DisconnectedFile)); err != nil {
		return err
	}
	fsutil.SyncDir(dataDir)
	return nil
}

func marshalDisconnected(d Disconnected) ([]byte, error) {
	raw, err := json.Marshal(d)
	return append(raw, '\n'), err
}

func replaceDisconnected(dataDir, name string, d Disconnected) error {
	raw, err := marshalDisconnected(d)
	if err != nil {
		return err
	}
	return fsutil.WriteFileOwned(filepath.Join(dataDir, name), raw, 0o600, disconnectedTemp)
}

// ForgetCutCommit removes what a Commit that was cut left of a server that is
// still connected: the password's hash. Another process may be in the middle of
// one, which then holds ChangeLock, and nothing is removed.
func ForgetCutCommit(dataDir string) error {
	if temps, err := disconnectedTemps(dataDir); err != nil || len(temps) == 0 {
		return err
	}
	release, err := ChangeLock(dataDir)
	switch {
	case errors.As(err, new(ErrChanging)):
		return nil
	case errors.Is(err, errors.ErrUnsupported):
		// A commit that loses its file changes nothing and says so.
	case err != nil:
		return err
	default:
		defer release()
	}
	return removeDisconnectedTemps(dataDir)
}

// madeTemp are the names that disconnectedTemp makes.
var madeTemp = regexp.MustCompile(`^\.disconnected-[0-9]+\.tmp$`)

func disconnectedTemps(dataDir string) (names []string, err error) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if madeTemp.MatchString(e.Name()) && e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

func removeDisconnectedTemps(dataDir string) error {
	names, err := disconnectedTemps(dataDir)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := os.Remove(filepath.Join(dataDir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	fsutil.SyncDir(dataDir)
	return nil
}
