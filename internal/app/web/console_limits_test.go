package web

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/pkg/cert"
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

// served is the local UI on a port, with its limits.
type served struct {
	addr  string
	conns *limitedListener
}

// serveConsole serves it as the program does, over TLS unless plain.
func serveConsole(t *testing.T, c *console, plain bool) *served {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewConsoleServer(context.Background(), c.deps)
	s := &served{addr: ln.Addr().String(), conns: LimitConsole(ln).(*limitedListener)}
	ended := make(chan struct{})
	if plain {
		go func() { defer close(ended); _ = srv.Serve(s.conns) }()
	} else {
		holder, err := cert.NewConsole(t.TempDir(), func(err error) {
			if err != nil {
				t.Error(err)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		srv.TLSConfig = &tls.Config{GetCertificate: holder.GetCertificate}
		go func() { defer close(ended); _ = srv.ServeTLS(s.conns, "", "") }()
	}
	t.Cleanup(func() {
		_ = srv.Close()
		<-ended
	})
	return s
}

// open is how many connections it has.
func (s *served) open() int {
	s.conns.mu.Lock()
	defer s.conns.mu.Unlock()
	return s.conns.open[loopback]
}

func (s *served) dial(t *testing.T) net.Conn {
	t.Helper()
	conn, err := tls.Dial("tcp", s.addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// patience is how long a test waits for what has to happen. It only matters
// when it does not.
const patience = 30 * time.Second

// setFor changes a variable until the test, and what it serves, has ended.
func setFor[T any](t *testing.T, v *T, to T) {
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

// stream opens the event stream.
func (s *served) stream(t *testing.T, session http.Header) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn := s.dial(t)
	_, _ = fmt.Fprintf(conn, "GET /api/v1/sse HTTP/1.1\r\nHost: x\r\nCookie: %s\r\n\r\n", session.Get("Cookie"))
	_ = conn.SetReadDeadline(time.Now().Add(patience))
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the event stream: %v, %v", resp, err)
	}
	return conn, bufio.NewReader(resp.Body)
}

// A visitor who offers HTTP/2, as every browser does, gets HTTP/1.1: the limits
// count connections.
func TestConsoleHasNoHTTP2(t *testing.T) {
	c := newConsole(t, nil)
	conn, err := tls.Dial("tcp", serveConsole(t, c, false).addr, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.ConnectionState().NegotiatedProtocol; got != "http/1.1" {
		t.Errorf("negotiated %q", got)
	}
	// Nor without TLS, to one who starts with HTTP/2's own first line.
	plain, err := net.Dial("tcp", serveConsole(t, c, true).addr)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	_, _ = io.WriteString(plain, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	_ = plain.SetReadDeadline(time.Now().Add(patience))
	line, err := bufio.NewReader(plain).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 ") {
		t.Errorf("answered %q, %v", line, err)
	}
}

func TestConsoleRefusesLongHeaders(t *testing.T) {
	srv := serveConsole(t, newConsole(t, nil), false)
	conn := srv.dial(t)
	go func() { // the server may close before all is written
		_, _ = fmt.Fprintf(conn, "GET /_/health HTTP/1.1\r\nHost: x\r\nX-Long: %s", strings.Repeat("a", 64<<10))
	}()
	_ = conn.SetReadDeadline(time.Now().Add(patience))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("answer = %v, %v; want 431 before the headers end", resp, err)
	}
}

// Headers that never end do not keep a connection, nor does a visitor who says
// nothing at all.
func TestConsoleHeaderDeadline(t *testing.T) {
	setFor(t, &consoleHeaderTimeout, 200*time.Millisecond)
	srv := serveConsole(t, newConsole(t, nil), true)
	for name, sent := range map[string]string{"unfinished": "GET /_/health HTTP/1.1\r\nHost: x\r\n", "nothing": ""} {
		conn, err := net.Dial("tcp", srv.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, sent)
		_ = conn.SetReadDeadline(time.Now().Add(patience))
		if _, err := io.ReadAll(conn); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("%s: the connection is still open", name)
		}
	}
}

// A body that never ends does not keep a connection, also when nobody reads it.
func TestConsoleBodyDeadline(t *testing.T) {
	setFor(t, &consoleBodyTimeout, 200*time.Millisecond)
	c := newConsole(t, nil)
	srv := serveConsole(t, c, false)
	conn := srv.dial(t)
	_, _ = fmt.Fprint(conn, "POST /api/v1/app/save-app HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n{")
	_ = conn.SetReadDeadline(time.Now().Add(patience))
	if _, err := io.ReadAll(conn); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the connection with the unfinished body is still open")
	}

	// An event stream stays: it still brings what is sent long after.
	_, events := srv.stream(t, c.signedIn(t))
	time.Sleep(3 * consoleBodyTimeout)
	c.deps.NotificationManager.Publish(c.deps.Console.UserID, model.Notification{Type: "late"})
	if line, err := events.ReadString('\n'); err != nil || !strings.Contains(line, "late") {
		t.Errorf("the event stream brought %q, %v", line, err)
	}
}

// A slow answer to a body that came whole is not taken for a visitor who left.
func TestConsoleSlowAnswer(t *testing.T) {
	setFor(t, &consoleBodyTimeout, 200*time.Millisecond)
	slow := httptest.NewServer(bodyDeadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}
		select {
		case <-r.Context().Done():
			t.Error("its context ended")
		case <-time.After(3 * consoleBodyTimeout):
		}
	})))
	defer slow.Close()
	conn, err := net.Dial("tcp", slow.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// In one piece, so the body is there as soon as the headers are.
	_, _ = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
	_ = conn.SetReadDeadline(time.Now().Add(patience))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("answer = %v, %v", resp, err)
	}
}

// Whoever takes nothing of what is sent loses the connection, an event stream
// too. One that reads keeps it, however long ago the last event was.
func TestConsoleWriteDeadline(t *testing.T) {
	setFor(t, &consoleWriteTimeout, 300*time.Millisecond)
	c := newConsole(t, nil)
	srv := serveConsole(t, c, false)
	session := c.signedIn(t)
	send := func(text string) {
		c.deps.NotificationManager.Publish(c.deps.Console.UserID, model.Notification{Type: "test", Payload: text})
	}

	conn, events := srv.stream(t, session)
	for i := range 3 {
		time.Sleep(2 * consoleWriteTimeout)
		send(fmt.Sprint("event ", i))
		if line, err := events.ReadString('\n'); err != nil || !strings.Contains(line, fmt.Sprint("event ", i)) {
			t.Fatalf("event %d: %q, %v", i, line, err)
		}
		_, _ = events.ReadString('\n') // the empty line
	}
	conn.Close()
	gone := func(what string, more func()) {
		t.Helper()
		for end := time.Now().Add(patience); srv.open() > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s keeps its connection", what)
			}
			more()
		}
	}
	gone("a visitor who left", func() {})

	srv.stream(t, session) // and never reads again
	big := strings.Repeat("x", 1<<20)
	gone("an event stream nobody reads", func() { send(big) })
}

// The deadline is for each part of a write, and one set from outside holds.
func TestLimitedConnWrites(t *testing.T) {
	setFor(t, &consoleWriteTimeout, time.Hour)
	here, there := net.Pipe()
	defer here.Close()
	defer there.Close()
	log := &deadlines{Conn: here}
	c := &limitedConn{Conn: log, free: func() {}}
	go func() { _, _ = io.Copy(io.Discard, there) }()
	if n, err := c.Write(make([]byte, 3*consoleChunk+1)); n != 3*consoleChunk+1 || err != nil {
		t.Fatalf("wrote %d, %v", n, err)
	}
	if len(log.set) != 4 {
		t.Errorf("%d deadlines for four parts", len(log.set))
	}
	soon := time.Now().Add(time.Minute)
	for name, set := range map[string]func(time.Time) error{"SetWriteDeadline": c.SetWriteDeadline, "SetDeadline": c.SetDeadline} {
		if err := set(soon); err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write([]byte("x"))
		if last := log.set[len(log.set)-1]; !last.Equal(soon) {
			t.Errorf("%s: written with the deadline %s, want the earlier %s", name, last, soon)
		}
	}
	if err := c.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write(nil)
	if last := log.set[len(log.set)-1]; time.Until(last) < 50*time.Minute {
		t.Errorf("the deadline is %s after the other was lifted", last)
	}
}

type deadlines struct {
	net.Conn
	set []time.Time
}

func (d *deadlines) SetWriteDeadline(t time.Time) error {
	d.set = append(d.set, t)
	return d.Conn.SetWriteDeadline(t)
}
