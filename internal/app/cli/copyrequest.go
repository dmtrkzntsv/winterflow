package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/logger"
)

// copyLook is how often a request for a copy is looked for. A variable for the
// tests.
var copyLook = 5 * time.Second

// copyAtMost bounds the copy: whoever asked waits two minutes for it, from
// before it was noticed.
const copyAtMost = 110 * time.Second

// answerCopyRequests copies the database whenever another program asks for it
// (serverstate.CopyRequestFile in dataDir), until ctx is done. open answers the
// database, or why there is none. Nothing that goes wrong ends the process.
func answerCopyRequests(ctx context.Context, dataDir string, open func() (*bootstrap.Database, string), log *logger.Logger) {
	ticker := time.NewTicker(copyLook)
	defer ticker.Stop()
	var last time.Time // of a request that can't be removed
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			last = answerCopyRequest(ctx, dataDir, open, last, log)
		}
	}
}

func answerCopyRequest(ctx context.Context, dataDir string, open func() (*bootstrap.Database, string), last time.Time, log *logger.Logger) (answered time.Time) {
	request := filepath.Join(dataDir, serverstate.CopyRequestFile)
	fi, err := os.Lstat(request)
	if err != nil || fi.ModTime().Equal(last) {
		return last
	}
	defer func() {
		if p := recover(); p != nil {
			log.Error("copying the database on request panicked", "panic", p, "stack", string(debug.Stack()))
		}
		answered = time.Time{} // the next one may have the same time
		if err := os.Remove(request); err != nil && !errors.Is(err, fs.ErrNotExist) {
			answered = fi.ModTime()
			log.Warn("The request for a copy of the database can't be removed.", "file", request, "error", err)
		}
	}()
	answer := filepath.Join(dataDir, serverstate.CopyAnswerFile)
	_ = os.Remove(answer) // an earlier request's
	reason, copied := "", ""
	if d, why := open(); d == nil {
		reason = why
	} else if copied, err = rehearsalCopy(ctx, d); err != nil {
		reason = "The database can't be copied: " + sentence(err.Error())
	}
	defer func() {
		// Whoever asked took the request back: nobody is there to remove these.
		if _, err := os.Lstat(request); errors.Is(err, fs.ErrNotExist) {
			_ = os.Remove(answer)
			if copied != "" {
				_ = os.Remove(copied)
			}
		}
	}()
	if reason == "" {
		log.Info("The database was copied on request.")
		return
	}
	log.Warn("The database was not copied on request.", "reason", reason)
	if err := fsutil.WriteFileOwned(answer, []byte(reason+"\n"), 0o600, ".database-copy-*.tmp"); err != nil {
		log.Warn("Why the database was not copied can't be written down.", "file", answer, "error", err)
	}
	return
}

// rehearsalCopy answers the copy's path, "" without one.
func rehearsalCopy(ctx context.Context, d *bootstrap.Database) (string, error) {
	if d.Damaged {
		return "", errors.New("it is damaged, and a copy of it would be too")
	}
	path, err := filepath.EvalSymlinks(d.Path)
	if err != nil {
		return "", err
	}
	if err := localdb.Room(path); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, copyAtMost)
	defer cancel()
	copied := path + serverstate.RehearsalSuffix
	err = localdb.CopyTo(ctx, d.Conn, copied)
	switch {
	case err == nil:
		return copied, nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", errors.New("it took too long")
	}
	return "", err
}
