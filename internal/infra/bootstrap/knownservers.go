package bootstrap

import (
	"context"
	"errors"
	"sync"
	"time"

	"winterflow/internal/domain/model"
)

const (
	knownServersTTL = time.Minute
	// knownServersMax bounds the cache: ids come off the bus, so a flood of
	// forged ones must not grow it without limit.
	knownServersMax = 4096
	// knownServersTimeout bounds one lookup: every event waits for its own.
	knownServersTimeout = 5 * time.Second
)

type serverLookup interface {
	ServerHub(ctx context.Context, serverID string) (string, error)
}

// knownServers answers "is this a server of ours" for the events consumer. A
// "yes" is asked anew for every event, one read by primary key: another API
// process can take a server out of the cloud at any moment and can't clear a
// cache here. A "no" is kept for a minute, so the stragglers of a server that
// is gone and a flood of forged ids cost no query each.
type knownServers struct {
	lookup serverLookup
	ttl    time.Duration
	now    func() time.Time

	mu sync.Mutex
	// absent holds until when an id is known not to be there.
	absent map[string]time.Time
}

func newKnownServers(l serverLookup) *knownServers {
	return &knownServers{lookup: l, ttl: knownServersTTL, now: time.Now, absent: map[string]time.Time{}}
}

// inCloud reports whether a lookup found a server: one that is gone, or left
// the cloud, is not there any more for whatever its agent still sends. Any
// other error is returned.
func inCloud(err error) (bool, error) {
	if errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrServerDisconnected) {
		return false, nil
	}
	return err == nil, err
}

// known reports whether serverID exists and is in the cloud. A lookup error
// lets the event through (a DB blip must not discard good samples): the writes
// an event leads to check the server themselves.
func (k *knownServers) known(ctx context.Context, serverID string) bool {
	if k.gone(serverID) {
		return false
	}
	lctx, cancel := context.WithTimeout(ctx, knownServersTimeout)
	defer cancel()
	_, err := k.lookup.ServerHub(lctx, serverID)
	exists, err := inCloud(err)
	if err != nil || exists {
		return true
	}
	k.Forget(serverID)
	return false
}

// gone reports whether serverID is known not to be there, from memory alone.
func (k *knownServers) gone(serverID string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	until, ok := k.absent[serverID]
	return ok && k.now().Before(until)
}

// Forget marks serverID as not there. This process also calls it right after
// it took the server out of the cloud, before the other caches forget it, so an
// event in flight then cannot fill them again (eventSink.handle).
func (k *knownServers) Forget(serverID string) {
	now := k.now()
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.absent) >= knownServersMax {
		for id, until := range k.absent {
			if !now.Before(until) {
				delete(k.absent, id)
			}
		}
		if len(k.absent) >= knownServersMax {
			clear(k.absent)
		}
	}
	k.absent[serverID] = now.Add(k.ttl)
}
