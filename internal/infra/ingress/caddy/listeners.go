package caddy

import (
	"net"
	"sync"
	"time"

	caddy "github.com/caddyserver/caddy/v2"
)

func init() {
	caddy.RegisterModule(&listenerWatch{})
}

// listenerWatchID is the listener wrapper both servers are configured with.
const listenerWatchID = "winterflow_watch"

// listenerLoad collects the listeners a load opens. Loads are serial
// (caddyMu). Its lock is a leaf.
var listenerLoad struct {
	sync.Mutex
	opened []*watchedListener
}

// servingListeners are the listeners of the configuration Caddy runs,
// guarded by caddyMu.
var servingListeners []*watchedListener

// listenerWatch is a Caddy listener wrapper that tells when a listener has
// closed. Caddy gives each configuration its own sockets on the same ports
// (SO_REUSEPORT) and closes the replaced ones on other goroutines, possibly
// after caddy.Load returned. Until then the kernel still hands them new
// connections, which get the previous routing or are reset by the close. Only
// new TCP connections are covered: not HTTP/3, nor the next request on a
// connection that was kept alive.
type listenerWatch struct{}

func (*listenerWatch) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "caddy.listeners." + listenerWatchID,
		New: func() caddy.Module { return new(listenerWatch) },
	}
}

func (*listenerWatch) WrapListener(l net.Listener) net.Listener {
	w := &watchedListener{Listener: l, closed: make(chan struct{})}
	listenerLoad.Lock()
	defer listenerLoad.Unlock()
	listenerLoad.opened = append(listenerLoad.opened, w)
	return w
}

// watchedListener closes closed once its socket has closed.
type watchedListener struct {
	net.Listener
	once   sync.Once
	closed chan struct{}
}

func (w *watchedListener) Close() error {
	err := w.Listener.Close()
	w.once.Do(func() { close(w.closed) })
	return err
}

// takeOpenedListeners answers the listeners opened since the last call.
func takeOpenedListeners() []*watchedListener {
	listenerLoad.Lock()
	defer listenerLoad.Unlock()
	opened := listenerLoad.opened
	listenerLoad.opened = nil
	return opened
}

// replaceListeners makes opened the serving listeners and answers the ones
// they replace: none when the load opened none, since Caddy then kept the
// running configuration. The caller holds caddyMu.
func replaceListeners(opened []*watchedListener) (replaced []*watchedListener) {
	if len(opened) == 0 {
		return nil
	}
	replaced, servingListeners = servingListeners, opened
	return replaced
}

// waitListenersClosed waits until every listener in ls has closed, at most
// wait, and answers whether they have.
func waitListenersClosed(ls []*watchedListener, wait time.Duration) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	for _, l := range ls {
		select {
		case <-l.closed:
		case <-t.C:
			return false
		}
	}
	return true
}
