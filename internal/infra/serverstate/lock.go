// Package serverstate has the files that say what goes on with this server and
// what it is: who runs it, who is changing it, and whether its database has an
// owner. They are read before anything else is, and by other programs than the
// one that runs the server.
package serverstate

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"winterflow/pkg/fsutil"
)

const (
	serveLockFile  = "serve.lock"
	changeLockFile = "disconnect.lock"
)

// What a running server is asked to copy its database with: it has the file for
// itself. Whoever asks makes CopyRequestFile in the agent's data folder. The
// server makes the copy, which has the database's name and RehearsalSuffix, or
// writes why it can't into CopyAnswerFile, and then removes the request.
const (
	CopyRequestFile = "database-copy.request"
	CopyAnswerFile  = "database-copy.answer"
	RehearsalSuffix = ".rehearsal"
)

// ErrRunning: another process runs this server, or keeps it from being started.
// PID is 0 when it isn't known.
type ErrRunning struct{ PID int }

func (e ErrRunning) Error() string {
	return "Winterflow is already running on this server, or is being connected" + process(e.PID) + "."
}

// ErrChanging: another command is connecting or disconnecting this server.
type ErrChanging struct{ PID int }

func (e ErrChanging) Error() string {
	return "This server is being connected or disconnected by another command" + process(e.PID) + ". Wait for it to end and run this again."
}

func process(pid int) string {
	if pid == 0 {
		return ""
	}
	return fmt.Sprintf(" (process %d)", pid)
}

// lockWait is how long a lock is waited for: Running holds it for a moment. A
// variable for the tests.
var lockWait = time.Second

// Lock makes this process the one that runs the server with that data folder,
// until release or its end. It is ErrRunning when there is one, and
// errors.ErrUnsupported on a filesystem without locks.
func Lock(dataDir string) (release func(), err error) {
	release, pid, err := take(filepath.Join(dataDir, serveLockFile))
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, ErrRunning{PID: pid}
	}
	return release, err
}

// ChangeLock makes this process the one that changes what the server belongs
// to, until release or its end. It is ErrChanging when there is one.
func ChangeLock(dataDir string) (release func(), err error) {
	release, pid, err := take(filepath.Join(dataDir, changeLockFile))
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, ErrChanging{PID: pid}
	}
	return release, err
}

// Running reports whether a process holds Lock, and which. It makes nothing. A
// server of an older release holds no lock, so it is not noticed.
func Running(dataDir string) (pid int, yes bool, err error) {
	path := filepath.Join(dataDir, serveLockFile)
	f, err := fsutil.OpenRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, fsutil.Absent(path)
	}
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	// Shared, so that two who ask don't take each other for the server.
	switch err := flock(f, syscall.LOCK_SH); {
	case err == nil:
		return 0, false, nil
	case errors.Is(err, syscall.EWOULDBLOCK):
		return readPID(f), true, nil
	default:
		return 0, false, err
	}
}

// take takes the lock at path. The file stays for good: a lock is the file's
// and not its name's, so with another one in its place two could have it. When
// somebody has it, the error is EWOULDBLOCK and pid is theirs.
func take(path string) (release func(), pid int, err error) {
	if err := fsutil.Absent(path); err != nil {
		return nil, 0, err
	}
	if err := fsutil.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, 0, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	if fi, err := f.Stat(); err != nil {
		return nil, 0, err
	} else if !fi.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s is not a file", path)
	}
	// The service has to be able to take one that root made.
	if err := fsutil.MatchOwner(f); err != nil {
		return nil, 0, err
	}
	for deadline := time.Now().Add(lockWait); ; time.Sleep(10 * time.Millisecond) {
		err = flock(f, syscall.LOCK_EX)
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			break
		}
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, readPID(f), err
	}
	if err != nil {
		return nil, 0, err
	}
	// Only for people: the lock is what counts.
	if f.Truncate(0) == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return func() { _ = f.Close() }, 0, nil // closing lets go
}

func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.ENOLCK):
			return fmt.Errorf("lock %s: %w (%w)", f.Name(), errors.ErrUnsupported, err)
		case err != nil:
			return fmt.Errorf("lock %s: %w", f.Name(), err)
		}
		return nil
	}
}

func readPID(f *os.File) int {
	raw, _ := io.ReadAll(io.NewSectionReader(f, 0, 32))
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid < 0 {
		return 0
	}
	return pid
}
