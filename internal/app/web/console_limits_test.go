package web

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeListener hands out connections from any address.
type fakeListener struct {
	net.Listener
	conns chan net.Conn
}

func (l *fakeListener) Accept() (net.Conn, error) {
	c, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

type fakeConn struct {
	net.Conn
	from   string
	closed bool
}

func (c *fakeConn) RemoteAddr() net.Addr {
	a, err := net.ResolveTCPAddr("tcp", c.from)
	if err != nil {
		panic(err)
	}
	return a
}
func (c *fakeConn) Close() error { c.closed = true; return nil }

func TestLimitConsole(t *testing.T) {
	in := &fakeListener{conns: make(chan net.Conn, 1000)}
	l := LimitConsole(in)
	// connect answers how many of n from an address were let in.
	connect := func(n int, from func(i int) string) (let []net.Conn) {
		t.Helper()
		var all []*fakeConn
		for i := range n {
			c := &fakeConn{from: from(i)}
			all = append(all, c)
			in.conns <- c
		}
		in.conns <- &fakeConn{from: "127.0.0.1:1"} // ends the round
		for {
			c, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			if addressKey(c.RemoteAddr()) == loopback && len(in.conns) == 0 {
				_ = c.Close()
				break
			}
			let = append(let, c)
		}
		shut := 0
		for _, c := range all {
			if c.closed {
				shut++
			}
		}
		if shut+len(let) != n {
			t.Errorf("%d let in and %d closed of %d", len(let), shut, n)
		}
		return let
	}
	one := connect(100, func(i int) string { return fmt.Sprintf("192.0.2.1:%d", 1000+i) })
	if len(one) != consolePerAddress {
		t.Errorf("one address has %d connections, want %d", len(one), consolePerAddress)
	}
	if got := connect(3, func(i int) string { return fmt.Sprintf("192.0.2.2:%d", 1000+i) }); len(got) != 3 {
		t.Errorf("another address got %d of 3", len(got))
	}
	if got := connect(100, func(i int) string { return fmt.Sprintf("[2001:db8::%x]:1000", i+1) }); len(got) != consolePerAddress {
		t.Errorf("one IPv6 network has %d connections, want %d", len(got), consolePerAddress)
	}
	if got := connect(300, func(i int) string { return fmt.Sprintf("198.51.100.%d:1000", i%250) }); len(got) != consoleConns-2*consolePerAddress-3 {
		t.Errorf("%d more were let in, want the rest of %d", len(got), consoleConns)
	}
	if got := connect(100, func(int) string { return "127.0.0.1:1000" }); len(got) != 100 {
		t.Errorf("a local proxy got %d of 100 when the network's are used up", len(got))
	}
	_ = one[0].Close()
	_ = one[0].Close() // counted once
	if got := connect(5, func(int) string { return "192.0.2.1:1" }); len(got) != 1 {
		t.Errorf("after one closed, %d were let in, want 1", len(got))
	}
}

// serveConsole serves h as the local UI is, with its limits, over TLS.
func serveConsole(t *testing.T, c *console) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = NewConsoleServer(context.Background(), c.deps)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func dial(t *testing.T, srv *httptest.Server) net.Conn {
	t.Helper()
	conn, err := tls.Dial("tcp", srv.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestConsoleRefusesLongHeaders(t *testing.T) {
	srv := serveConsole(t, newConsole(t, nil))
	conn := dial(t, srv)
	go func() { // the server may close before all is written
		_, _ = fmt.Fprintf(conn, "GET /_/health HTTP/1.1\r\nHost: x\r\nX-Long: %s", strings.Repeat("a", 64<<10))
	}()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("answer = %v, %v; want 431 before the headers end", resp, err)
	}
}

// A body that never ends does not keep a connection, also when nobody reads it.
// An event stream stays, and so does a slow answer to a body that came whole.
func TestConsoleBodyDeadline(t *testing.T) {
	old := consoleBodyTimeout
	consoleBodyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { consoleBodyTimeout = old })
	c := newConsole(t, nil)
	srv := serveConsole(t, c)
	session := c.signedIn(t)

	conn := dial(t, srv)
	_, _ = fmt.Fprint(conn, "POST /api/v1/app/save-app HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n{")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadAll(conn); err != nil {
		t.Errorf("the connection with the unfinished body is still open: %v", err)
	}

	for name, client := range map[string]*http.Client{"HTTP/2": srv.Client(), "HTTP/1.1": {Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}}} {
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/sse", nil)
		req.Header = session.Clone()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.ProtoMajor != map[string]int{"HTTP/2": 2, "HTTP/1.1": 1}[name] {
			t.Errorf("%s: answered with %s", name, resp.Proto)
		}
		start := time.Now()
		_, err = io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || err == nil || ctx.Err() == nil {
			t.Errorf("%s: the event stream ended by itself after %s: %d, %v", name, time.Since(start), resp.StatusCode, err)
		}
		cancel()
		resp.Body.Close()
		client.CloseIdleConnections()
	}

	slow := httptest.NewServer(bodyDeadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-r.Context().Done():
			t.Error("a slow answer was taken for a client that left")
		case <-time.After(700 * time.Millisecond):
		}
	})))
	defer slow.Close()
	resp, err := http.Post(slow.URL, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}
