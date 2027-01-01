package web

import (
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// The local UI is open to the whole network of a small server, and its visitors
// have no key yet. So what each can hold is bounded: together these come to some
// 100 MB at the very worst, and far less for one address.
const (
	consoleHeaderTimeout = 10 * time.Second
	consoleIdleTimeout   = 2 * time.Minute

	consoleHeaderBytes = 32 << 10
	consoleStreams     = 32        // at once on one HTTP/2 connection
	consoleBodyBuffer  = 256 << 10 // what an HTTP/2 connection may send ahead

	// consoleConns is how many connections may be open, and consolePerAddress
	// how many of them may be one address's, so that nobody takes them all. A
	// browser has one with HTTP/2 and up to six without. Loopback has as many
	// of its own, without a share: a proxy there brings everybody's.
	consoleConns      = 192
	consolePerAddress = 24
)

// consoleBodyTimeout is how long a request's body may take. A variable for the
// test.
var consoleBodyTimeout = 30 * time.Second

// LimitConsole bounds the connections of a connected server's local UI. One too
// many is closed at once.
func LimitConsole(ln net.Listener) net.Listener {
	return &limitedListener{Listener: ln, open: map[netip.Prefix]int{}}
}

type limitedListener struct {
	net.Listener

	mu     sync.Mutex
	open   map[netip.Prefix]int
	remote int // the sum of open without loopback's
}

// loopback is the key of every loopback address.
var loopback = netip.MustParsePrefix("127.0.0.0/8")

// addressKey is who a connection counts for. One machine has a whole /64 of
// IPv6 addresses.
func addressKey(addr net.Addr) netip.Prefix {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return netip.Prefix{}
	}
	ip := tcp.AddrPort().Addr().Unmap().WithZone("")
	switch {
	case ip.IsLoopback():
		return loopback
	case ip.Is6():
		key, _ := ip.Prefix(64)
		return key
	}
	return netip.PrefixFrom(ip, ip.BitLen())
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		key := addressKey(conn.RemoteAddr())
		if l.take(key) {
			return &limitedConn{Conn: conn, free: sync.OnceFunc(func() { l.free(key) })}, nil
		}
		_ = conn.Close()
	}
}

func (l *limitedListener) take(key netip.Prefix) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if key == loopback {
		if l.open[key] >= consoleConns {
			return false
		}
	} else {
		if l.remote >= consoleConns || l.open[key] >= consolePerAddress {
			return false
		}
		l.remote++
	}
	l.open[key]++
	return true
}

func (l *limitedListener) free(key netip.Prefix) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if key != loopback {
		l.remote--
	}
	if l.open[key]--; l.open[key] == 0 {
		delete(l.open, key)
	}
}

type limitedConn struct {
	net.Conn
	free func()
}

func (c *limitedConn) Close() error {
	defer c.free()
	return c.Conn.Close()
}

// bodyDeadline gives a request's body consoleBodyTimeout to arrive, also when
// nobody reads it: the server waits for the rest before it goes on. The server
// lifts the deadline itself once the body is there. It is not
// http.Server.ReadTimeout, which would end an event stream. It has to be the
// first middleware, to have the server's own ResponseWriter.
func bodyDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(consoleBodyTimeout))
		}
		next.ServeHTTP(w, r)
	})
}
