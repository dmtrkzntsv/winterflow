// Package hubfile is the format of hub.json, where the agent keeps the hub it
// connects to and the id that the server was enrolled under.
package hubfile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// File is what hub.json holds.
type File struct {
	Host         string    `json:"host"`
	Port         string    `json:"port"`
	Fingerprints []string  `json:"fingerprints"`
	Pinned       bool      `json:"pinned,omitempty"`
	RefreshedAt  time.Time `json:"refreshed_at,omitzero"`
	// ServerID is empty in a file from before enrolling wrote it.
	ServerID ServerID `json:"server_id,omitempty"`
}

// ServerID reads anything but a plain server id as none, without failing the
// rest of the file.
type ServerID string

func (id *ServerID) UnmarshalJSON(raw []byte) error {
	var s string
	if json.Unmarshal(raw, &s) != nil || !ValidServerID(s) {
		s = ""
	}
	*id = ServerID(s)
	return nil
}

var serverIDRe = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// ValidServerID reports whether id can be a server's. It also ends up in an
// environment file read by systemd.
func ValidServerID(id string) bool { return serverIDRe.MatchString(id) }

// Path is hub.json in the agent's data folder.
func Path(dataDir string) string { return filepath.Join(dataDir, "hub.json") }

// Read reads the file at path. It does not wait for a pipe in its place.
func Read(path string) (f File, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return f, err
	}
	if !fi.Mode().IsRegular() {
		return f, fmt.Errorf("%s is not a file", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return File{}, err
	}
	return f, nil
}

// EnrolledServerID is the server id that enrolling wrote to the hub.json in
// dataDir, "" when there is none or it can't be read.
func EnrolledServerID(dataDir string) string {
	f, err := Read(Path(dataDir))
	if err != nil {
		return ""
	}
	return string(f.ServerID)
}
