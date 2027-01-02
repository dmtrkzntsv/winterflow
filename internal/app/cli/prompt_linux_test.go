package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// terminal is a real one: what is written to keys is typed there, and screen
// answers all that it showed.
func terminal(t *testing.T) (tty, keys *os.File, screen func() string) {
	t.Helper()
	keys, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skip("no terminals here:", err)
	}
	n, err := unix.IoctlGetInt(int(keys.Fd()), unix.TIOCGPTN)
	if err == nil {
		err = unix.IoctlSetPointerInt(int(keys.Fd()), unix.TIOCSPTLCK, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	tty, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var shown bytes.Buffer
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := keys.Read(buf)
			mu.Lock()
			shown.Write(buf[:n])
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { tty.Close(); keys.Close() })
	return tty, keys, func() string { mu.Lock(); defer mu.Unlock(); return shown.String() }
}

func TestPasswordIsNotEchoed(t *testing.T) {
	tty, keys, screen := terminal(t)
	hooked(t, &askOn, func() (io.Reader, bool) { return tty, term.IsTerminal(int(tty.Fd())) })
	until := func(want string) {
		for end := time.Now().Add(10 * time.Second); !strings.Contains(screen(), want); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("%q is not on the screen: %q", want, screen())
				return
			}
		}
	}
	noEcho := func() {
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			if state, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS); err == nil && state.Lflag&unix.ECHO == 0 {
				return
			}
			if time.Now().After(end) {
				t.Error("the echo stays on")
				return
			}
		}
	}
	a := newAsker(tty)
	go func() {
		until("Email address: ")
		fmt.Fprint(keys, leaverMail+"\n")
		until("Password: ")
		noEcho()
		fmt.Fprint(keys, leaverPass+"\n")
		until("Password again: ")
		noEcho()
		fmt.Fprint(keys, leaverPass+"\n")
	}()
	got, err := askAccount(context.Background(), a)
	if err != nil || got != (account{leaverMail, leaverPass}) {
		t.Errorf("%v, the address %s", err, got.email)
	}
	if s := screen(); strings.Contains(s, leaverPass) || !strings.Contains(s, leaverMail) {
		t.Errorf("on the screen: %q", s)
	}

	// Ctrl-C in the middle of one: the terminal is as before.
	ctx, stop := context.WithCancel(context.Background())
	go func() { noEcho(); stop() }()
	if _, err := a.secret(ctx, "Password: "); !errors.Is(err, context.Canceled) {
		t.Errorf("interrupted: %v", err)
	}
	if state, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS); err != nil || state.Lflag&unix.ECHO == 0 {
		t.Errorf("the echo is off afterwards: %v", err)
	}
	fmt.Fprint(keys, "\n") // ends the read
}
