package dockercompose

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/logger"
)

// indexState is the revision of the agent's lists (apps, domains, storages).
type indexState struct {
	mu      sync.Mutex
	rev     command.IndexRev
	changes chan struct{} // capacity 1
}

// IndexChanged counts a change to what apps.list, domain.list or storage.list
// answers and has it reported at once. Call it once the change can be read.
func (r *Repository) IndexChanged() {
	r.index.mu.Lock()
	r.index.rev.Seq++
	r.index.mu.Unlock()
	select {
	case r.index.changes <- struct{}{}:
	default:
	}
}

// IndexRev is the lists' revision. A list answer carries the one read before
// the list was: a change during the read then shows as a newer one.
func (r *Repository) IndexRev() command.IndexRev {
	r.index.mu.Lock()
	defer r.index.mu.Unlock()
	return r.index.rev
}

// IndexChanges delivers after a change; changes not taken yet are one.
func (r *Repository) IndexChanges() <-chan struct{} { return r.index.changes }

// nextIndexEpoch is this start's epoch: now in Unix milliseconds, or one more
// than the last start's, kept in path, whichever is higher, so a clock that
// runs back at boot never makes new lists look older. It is kept before it is
// used; when that fails it is used all the same.
func nextIndexEpoch(path string, now time.Time, log *logger.Logger) int64 {
	epoch := now.UnixMilli()
	raw, err := os.ReadFile(path)
	if err == nil {
		var last int64
		if last, err = strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil {
			epoch = max(epoch, last+1)
		}
	}
	if err != nil && !os.IsNotExist(err) {
		log.Warn("the last index epoch can't be read", "error", err)
	}
	if err := fsutil.WriteFileAtomic(path, []byte(strconv.FormatInt(epoch, 10)+"\n"), 0o644, ".index-epoch-*"); err != nil {
		log.Warn("the index epoch can't be kept", "error", err)
	}
	return epoch
}
